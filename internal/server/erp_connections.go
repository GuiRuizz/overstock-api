package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
	"github.com/GuiRuizz/overstock-api/internal/erp"
)

const (
	webhookPath = basePath + "/webhooks/erp/"
	// Below the time that the server has to answer a request.
	erpCheckTimeout = 25 * time.Second
)

var errConnectionChanged = errors.New("the ERP connection changed during the sync")

// erpConnection is how a company gets its data. The provider is empty for the fake.
type erpConnection struct {
	WarehouseID                      uuid.UUID
	Provider, BaseURL, Company, Site string
	Credentials                      []byte // encrypted
	ConnectedAt                      time.Time
	HasWebhook                       bool
}

func readConnection(ctx context.Context, q querier, warehouseID uuid.UUID) (c erpConnection, err error) {
	rows, _ := q.Query(ctx, `
		SELECT warehouse_id, provider, base_url, company, site, credentials, connected_at, webhook_hash IS NOT NULL
		FROM erp_connections WHERE warehouse_id = $1`, warehouseID)
	c, err = pgx.CollectExactlyOneRow(rows, pgx.RowToStructByPos[erpConnection])
	if errors.Is(err, pgx.ErrNoRows) {
		err = conflict("not_connected")
	}
	return c, err
}

// source identifies where the IDs of products and orders come from.
func (c erpConnection) source() string {
	if c.Provider == "" {
		return "fake"
	}
	return c.Provider + " " + c.BaseURL + " " + c.Company
}

// stillCurrent holds the connection until the end of the transaction, or says that it changed.
func (c erpConnection) stillCurrent(ctx context.Context, tx pgx.Tx) error {
	var connectedAt time.Time
	err := tx.QueryRow(ctx, "SELECT connected_at FROM erp_connections WHERE warehouse_id = $1 FOR SHARE", c.WarehouseID).Scan(&connectedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if !connectedAt.Equal(c.ConnectedAt) {
		return errConnectionChanged
	}
	return nil
}

// sourceOf returns the ERP of a company, or the fake.
func (y *Syncer) sourceOf(ctx context.Context, warehouseID uuid.UUID) (erp.Source, erpConnection, error) {
	c, err := readConnection(ctx, y.db, warehouseID)
	if e := (problemError{}); errors.As(err, &e) {
		if y.source == nil {
			return nil, c, fmt.Errorf("%w: nothing is connected", erp.ErrNeedsAdministrator)
		}
		return y.source, erpConnection{WarehouseID: warehouseID}, nil
	}
	if err != nil {
		return nil, c, err
	}
	settings := erp.Settings{Provider: c.Provider, BaseURL: c.BaseURL, Company: c.Company, Site: c.Site}
	if y.secrets == nil {
		return nil, c, fmt.Errorf("%w: the server has no key for the credentials", erp.ErrNeedsAdministrator)
	}
	plain, err := y.secrets.Open(nil, nil, c.Credentials, warehouseID[:])
	if err != nil || json.Unmarshal(plain, &settings.Credentials) != nil {
		return nil, c, fmt.Errorf("%w: the credentials were encrypted with another key", erp.ErrNeedsAdministrator)
	}
	source, err := erp.New(settings, y.client)
	return source, c, err
}

// leavePreviousERP prepares for data from another ERP. Products that have one same SKU code in both stay
// the same product, with their places in the warehouse. The others become inactive.
func leavePreviousERP(ctx context.Context, tx pgx.Tx, c erpConnection, products []erp.Product) error {
	var previous *string
	err := tx.QueryRow(ctx, "SELECT erp_source FROM warehouses WHERE id = $1", c.WarehouseID).Scan(&previous)
	if err != nil || previous != nil && *previous == c.source() {
		return err
	}
	if _, err := tx.Exec(ctx, "UPDATE warehouses SET erp_source = $2 WHERE id = $1", c.WarehouseID, c.source()); err != nil || previous == nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE skus SET erp_id = 'previous:' || id, active = false, erp_units = NULL WHERE warehouse_id = $1`, c.WarehouseID)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		UPDATE skus s SET erp_id = p.erp_id
		FROM (
			SELECT sku, min("erpId") AS erp_id FROM json_to_recordset($2::json) AS r ("erpId" text, sku text)
			GROUP BY sku HAVING count(*) = 1
		) p
		WHERE s.warehouse_id = $1 AND s.code = p.sku
			AND NOT EXISTS (SELECT FROM skus d WHERE d.warehouse_id = $1 AND d.code = s.code AND d.id <> s.id)`, c.WarehouseID, products)
	if err != nil {
		return err
	}
	if _, err := cancelOrders(ctx, tx, c.WarehouseID, []erp.Order{}); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE orders SET erp_id = 'previous:' || id WHERE warehouse_id = $1", c.WarehouseID)
	return err
}

// cancelOrders cancels the open orders that are not among those received. They lose the ERP's ID, so an
// order that was only held comes back as a new one. importOrders does the rest.
func cancelOrders(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID, received []erp.Order) (int, error) {
	const gone = `warehouse_id = $1 AND status = 'open'
		AND erp_id NOT IN (SELECT "erpId" FROM json_to_recordset($2::json) AS r ("erpId" text))`
	// In the same order as importOrders, and before the lines.
	if _, err := tx.Exec(ctx, "SELECT FROM orders WHERE "+gone+" ORDER BY id FOR UPDATE", warehouseID, received); err != nil {
		return 0, err
	}
	rows, _ := tx.Query(ctx, "UPDATE orders SET status = 'cancelled', erp_id = 'previous:' || id WHERE "+gone+" RETURNING id", warehouseID, received)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return 0, err
	}
	_, err = tx.Exec(ctx, "UPDATE order_lines SET ordered_units = 0 WHERE order_id = ANY($1)", ids)
	return len(ids), err
}

func (s *server) GetErpConnection(w http.ResponseWriter, r *http.Request) {
	connection, err := s.describeConnection(r.Context(), currentSession(r.Context()).user.Warehouse.Id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, connection)
}

func (s *server) describeConnection(ctx context.Context, warehouseID uuid.UUID) (api.ErpConnection, error) {
	connection := api.ErpConnection{State: api.NotConnected}
	if _, fake := s.syncer.source.(*erp.Fake); fake {
		connection.Provider = new("fake")
	}
	if s.syncer.source != nil {
		connection.State = api.Connected
	}
	c, err := readConnection(ctx, s.db, warehouseID)
	if e := (problemError{}); err == nil {
		connection.State = api.Connected
		connection.Provider, connection.BaseUrl, connection.HasWebhook = &c.Provider, &c.BaseURL, c.HasWebhook
		if c.Company != "" {
			connection.Company = &c.Company
		}
		if c.Site != "" {
			connection.Site = &c.Site
		}
	} else if !errors.As(err, &e) {
		return connection, err
	}
	// What happened with the connection before this one says nothing about this one.
	var latestCode *string
	err = s.db.QueryRow(ctx, `
		SELECT (SELECT finished_at FROM sync_runs WHERE warehouse_id = $1 AND status = 'succeeded' AND finished_at >= $2 ORDER BY id DESC LIMIT 1),
			(SELECT id FROM sync_runs WHERE warehouse_id = $1 AND status = 'running'),
			(SELECT error_code FROM sync_runs WHERE warehouse_id = $1 AND status <> 'running' AND finished_at >= $2 ORDER BY id DESC LIMIT 1)`,
		warehouseID, c.ConnectedAt).Scan(&connection.LastSuccessfulSyncAt, &connection.RunningSyncId, &latestCode)
	if err != nil {
		return connection, err
	}
	if connection.State == api.Connected && latestCode != nil && *latestCode == "needs_administrator" {
		connection.State = api.ActionRequired
	}
	rows, _ := s.db.Query(ctx, "SELECT "+runColumns+` FROM sync_runs
		WHERE warehouse_id = $1 AND status = 'failed' AND finished_at >= $2 ORDER BY id DESC LIMIT 1`, warehouseID, c.ConnectedAt)
	failed, err := pgx.CollectExactlyOneRow(rows, scanRun)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return connection, err
	}
	connection.LastError = failed.Error
	return connection, nil
}

// erpSettings checks what an administrator typed.
func erpSettings(body api.ErpConnectionInput) (erp.Settings, error) {
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	settings := erp.Settings{
		Provider: string(body.Provider), BaseURL: strings.TrimRight(strings.TrimSpace(body.BaseUrl), "/"),
		Company: strings.TrimSpace(text(body.Company)), Site: strings.TrimSpace(text(body.Site)),
		Credentials: erp.Credentials{Username: strings.TrimSpace(text(body.Username)), Password: text(body.Password), APIKey: strings.TrimSpace(text(body.ApiKey))},
	}
	var wrong []api.FieldError
	address, err := url.Parse(settings.BaseURL)
	if err != nil || address.Scheme != "https" || address.Hostname() == "" || address.User != nil || address.RawQuery != "" || address.Fragment != "" {
		wrong = append(wrong, api.FieldError{Field: "baseUrl", Code: "invalid"})
	}
	for _, field := range settings.Missing() {
		wrong = append(wrong, api.FieldError{Field: field, Code: "required"})
	}
	// Some of these go into headers.
	for field, value := range map[string]string{
		"company": settings.Company, "site": settings.Site, "username": settings.Username, "password": settings.Password, "apiKey": settings.APIKey,
	} {
		if strings.ContainsFunc(value, unicode.IsControl) {
			wrong = append(wrong, api.FieldError{Field: field, Code: "invalid"})
		}
	}
	if len(wrong) > 0 {
		return settings, invalid(wrong...)
	}
	return settings, nil
}

func (s *server) ConnectErp(w http.ResponseWriter, r *http.Request) {
	var body api.ErpConnectionInput
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	settings, err := erpSettings(body)
	if err == nil && s.syncer.secrets == nil {
		err = problemError{Status: http.StatusServiceUnavailable, Code: "erp_connections_unavailable"}
	}
	if err == nil {
		err = s.checkERP(r.Context(), settings)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	ctx, warehouseID := r.Context(), currentSession(r.Context()).user.Warehouse.Id
	plain, err := json.Marshal(settings.Credentials)
	if err != nil {
		writeError(w, r, err)
		return
	}
	// Tied to the company, so a copy in the row of another one cannot be read.
	encrypted := s.syncer.secrets.Seal(nil, nil, plain, warehouseID[:])
	err = inTx(ctx, s.db, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO erp_connections (warehouse_id, provider, base_url, company, site, credentials) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (warehouse_id) DO UPDATE SET provider = excluded.provider, base_url = excluded.base_url,
				company = excluded.company, site = excluded.site, credentials = excluded.credentials, connected_at = excluded.connected_at`,
			warehouseID, settings.Provider, settings.BaseURL, settings.Company, settings.Site, encrypted)
		if err != nil {
			return err
		}
		_, err = openRun(ctx, tx, warehouseID)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.syncer.wakeUp()
	s.GetErpConnection(w, r)
}

// checkERP tells the administrator why an ERP cannot be connected.
func (s *server) checkERP(ctx context.Context, settings erp.Settings) error {
	ctx, cancel := context.WithTimeout(ctx, erpCheckTimeout)
	defer cancel()
	err := erp.Check(ctx, settings, s.syncer.client)
	if err == nil {
		return nil
	}
	slog.WarnContext(ctx, "ERP check failed", "request_id", requestID(ctx), "provider", settings.Provider, "error", err)
	code := "erp_unexpected_answer"
	switch {
	case errors.Is(err, erp.ErrUnavailable):
		code = "erp_unreachable"
	case errors.Is(err, erp.ErrNeedsAdministrator):
		code = "erp_refused"
	case errors.Is(err, erp.ErrNoData):
		code = "erp_no_data"
	case !errors.Is(err, erp.ErrInvalidData):
		return err
	}
	return problemError{Status: http.StatusUnprocessableEntity, Code: code}
}

func (s *server) DisconnectErp(w http.ResponseWriter, r *http.Request) {
	_, err := s.db.Exec(r.Context(), "DELETE FROM erp_connections WHERE warehouse_id = $1", currentSession(r.Context()).user.Warehouse.Id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) CreateErpWebhook(w http.ResponseWriter, r *http.Request) {
	secret := rand.Text()
	hash := sha256.Sum256([]byte(secret))
	tag, err := s.db.Exec(r.Context(), "UPDATE erp_connections SET webhook_hash = $2 WHERE warehouse_id = $1",
		currentSession(r.Context()).user.Warehouse.Id, hash[:])
	if err == nil && tag.RowsAffected() == 0 {
		err = conflict("not_connected")
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.ErpWebhook{Secret: secret})
}

// webhookCompany returns the active company that a webhook belongs to.
func (s *server) webhookCompany(ctx context.Context, secret string) (id uuid.UUID, err error) {
	hash := sha256.Sum256([]byte(secret))
	err = s.db.QueryRow(ctx, `
		SELECT w.id FROM erp_connections c JOIN warehouses w ON w.id = c.warehouse_id WHERE c.webhook_hash = $1 AND w.active`, hash[:]).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotFound
	}
	return id, err
}

func (s *server) VerifyErpWebhook(w http.ResponseWriter, r *http.Request, secret string, params api.VerifyErpWebhookParams) {
	if _, err := s.webhookCompany(r.Context(), secret); err != nil {
		writeError(w, r, err)
		return
	}
	token := ""
	if params.XB1WebhookToken != nil {
		token = *params.XB1WebhookToken
	}
	writeJSON(w, http.StatusOK, map[string]string{"Challenge": token})
}

func (s *server) ReceiveErpWebhook(w http.ResponseWriter, r *http.Request, secret string) {
	id, err := s.webhookCompany(r.Context(), secret)
	if err == nil {
		// Without the pause, an ERP that calls for each order would be read all the time.
		_, err = s.db.Exec(r.Context(), `
			INSERT INTO sync_runs (warehouse_id) SELECT $1
			WHERE NOT EXISTS (SELECT FROM sync_runs WHERE warehouse_id = $1 AND started_at > clock_timestamp() - interval '30 seconds')
			ON CONFLICT (warehouse_id) WHERE status = 'running' DO NOTHING`, id)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.syncer.wakeUp()
	w.WriteHeader(http.StatusNoContent)
}
