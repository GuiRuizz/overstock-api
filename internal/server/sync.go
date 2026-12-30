package server

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/internal/api"
	"github.com/GuiRuizz/overstock-api/internal/erp"
)

// A large ERP takes many pages: the test system of SAP already needs more than 4 minutes.
const syncTimeout = 20 * time.Minute

// syncErrors are the codes a run can fail with, and what they mean. The ERP's own words only go to the log.
var syncErrors = map[string]string{
	"source_unavailable":  "The ERP could not be reached. The next sync tries again.",
	"needs_administrator": "The ERP refused the connection. An administrator must connect it again.",
	"invalid_data":        "The ERP sent data that Overstock cannot use. Nothing was imported.",
	"interrupted":         "The server stopped during the sync. Nothing was imported.",
	"internal":            "Overstock failed to save the data. Nothing was imported.",
}

// Syncer imports from the ERPs, one run at a time for each company. This works because there is one API
// process.
type Syncer struct {
	db       *pgxpool.Pool
	source   erp.Source  // the fake, for companies that connected no ERP; nil without it
	secrets  cipher.AEAD // encrypts the credentials; nil when no ERP can be connected
	client   *http.Client
	interval time.Duration
	wake     chan struct{}
	busy     sync.Map // the runs in progress, by ID
}

// NewSyncer takes the key that encrypts the credentials of ERPs. Without one, no ERP can be connected.
func NewSyncer(db *pgxpool.Pool, source erp.Source, credentialsKey []byte, interval time.Duration) (*Syncer, error) {
	y := &Syncer{db: db, source: source, client: erp.NewClient(), interval: interval, wake: make(chan struct{}, 1)}
	if len(credentialsKey) == 0 {
		return y, nil
	}
	if len(credentialsKey) != 32 {
		return nil, errors.New("the key for ERP credentials must have 32 bytes")
	}
	block, err := aes.NewCipher(credentialsKey)
	if err != nil {
		return nil, err
	}
	y.secrets, err = cipher.NewGCMWithRandomNonce(block)
	return y, err
}

// wakeUp makes Run look for open runs now. If a wake-up is already waiting, that one is enough.
func (y *Syncer) wakeUp() {
	select {
	case y.wake <- struct{}{}:
	default:
	}
}

// Run syncs now, then on schedule and on demand, until ctx ends.
func (y *Syncer) Run(ctx context.Context) {
	// A run left over from a process that stopped would block every later one.
	_, err := y.db.Exec(ctx, `
		UPDATE sync_runs SET status = 'failed', error_code = 'interrupted', finished_at = clock_timestamp()
		WHERE status = 'running'`)
	if err != nil {
		slog.ErrorContext(ctx, "cannot close interrupted syncs", "error", err)
	}
	var open sync.WaitGroup
	defer open.Wait()
	ticker := time.NewTicker(y.interval)
	defer ticker.Stop()
	for scheduled := true; ; {
		if scheduled {
			if err := y.openScheduled(ctx); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "cannot start the scheduled syncs", "error", err)
			}
		}
		// Not waited for, so a slow ERP does not hold up the other companies.
		open.Go(func() { y.runOpen(ctx) })
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			scheduled = true
		case <-y.wake:
			scheduled = false
		}
	}
}

// openScheduled opens a run for each company, except right after a long one, so its ERP gets a pause.
func (y *Syncer) openScheduled(ctx context.Context) error {
	_, err := y.db.Exec(ctx, `
		INSERT INTO sync_runs (warehouse_id) SELECT id FROM warehouses w
		WHERE active AND ($1 OR EXISTS (SELECT FROM erp_connections WHERE warehouse_id = w.id))
			AND NOT EXISTS (SELECT FROM sync_runs WHERE warehouse_id = w.id AND finished_at > now() - $2::interval
				AND error_code IS DISTINCT FROM 'interrupted')
		ON CONFLICT (warehouse_id) WHERE status = 'running' DO NOTHING`, y.source != nil, y.interval/2)
	return err
}

const runColumns = "id, status, started_at, finished_at, created, updated, error_code"

func scanRun(row pgx.CollectableRow) (run api.SyncRun, err error) {
	var code *string
	err = row.Scan(&run.Id, &run.Status, &run.StartedAt, &run.FinishedAt, &run.Created, &run.Updated, &code)
	if code != nil {
		run.Error = &api.SyncError{OccurredAt: *run.FinishedAt, Code: *code, Message: syncErrors[*code]}
	}
	return run, err
}

// openRun returns the run in progress of a company, or a new one. The update changes nothing; it only makes
// PostgreSQL return the existing row, even if it ends at this moment.
func openRun(ctx context.Context, q querier, warehouseID uuid.UUID) (api.SyncRun, error) {
	rows, _ := q.Query(ctx, `
		INSERT INTO sync_runs (warehouse_id) VALUES ($1)
		ON CONFLICT (warehouse_id) WHERE status = 'running' DO UPDATE SET status = 'running'
		RETURNING `+runColumns, warehouseID)
	return pgx.CollectExactlyOneRow(rows, scanRun)
}

// runOpen does the open runs, all at the same time. Each run ends by itself, whatever happens to the
// others.
func (y *Syncer) runOpen(ctx context.Context) {
	rows, _ := y.db.Query(ctx, "SELECT id, warehouse_id FROM sync_runs WHERE status = 'running' ORDER BY id")
	runs, err := pgx.CollectRows(rows, pgx.RowToStructByPos[openSync])
	if err != nil {
		if ctx.Err() == nil {
			slog.ErrorContext(ctx, "cannot read the open syncs", "error", err)
		}
		return
	}
	var all sync.WaitGroup
	for _, run := range runs {
		if _, started := y.busy.LoadOrStore(run.ID, true); started {
			continue
		}
		all.Go(func() {
			defer y.busy.Delete(run.ID)
			y.runOne(ctx, run)
		})
	}
	all.Wait()
}

type openSync struct{ ID, WarehouseID uuid.UUID }

// runOne does a run and records how it ended.
func (y *Syncer) runOne(ctx context.Context, run openSync) {
	id := run.ID
	err := y.importAll(ctx, run)
	if errors.Is(err, errConnectionChanged) {
		err = y.importAll(ctx, run)
	}
	if err == nil || ctx.Err() != nil {
		return // if the server is stopping, Run closes this run at the next start
	}
	code := "internal"
	switch {
	case errors.Is(err, erp.ErrUnavailable), errors.Is(err, context.DeadlineExceeded):
		code = "source_unavailable"
	case errors.Is(err, erp.ErrNeedsAdministrator):
		code = "needs_administrator"
	case errors.Is(err, erp.ErrInvalidData):
		code = "invalid_data"
	}
	slog.ErrorContext(ctx, "sync failed", "sync_run_id", id, "code", code, "error", err)
	_, err = y.db.Exec(ctx, "UPDATE sync_runs SET status = 'failed', error_code = $2, finished_at = clock_timestamp() WHERE id = $1", id, code)
	if err != nil {
		slog.ErrorContext(ctx, "cannot record the failed sync", "sync_run_id", id, "error", err)
	}
}

// importAll saves all the data and the result of the run together, or nothing.
func (y *Syncer) importAll(ctx context.Context, run openSync) error {
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	source, connection, err := y.sourceOf(ctx, run.WarehouseID)
	if err != nil {
		return err
	}
	if c, ok := source.(io.Closer); ok {
		defer c.Close() // a failure only leaves a session in the ERP, which ends by itself
	}
	start := time.Now()
	products, err := source.Products(ctx)
	if err != nil {
		return err
	}
	productsRead := time.Now()
	stock, err := source.Stock(ctx)
	if err != nil {
		return err
	}
	stockRead := time.Now()
	orders, err := source.Orders(ctx)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "ERP read", "sync_run_id", run.ID, "provider", connection.Provider,
		"products", len(products), "products_ms", productsRead.Sub(start).Milliseconds(), "stock", len(stock), "stock_ms", stockRead.Sub(productsRead).Milliseconds(),
		"orders", len(orders), "orders_ms", time.Since(stockRead).Milliseconds())
	if err := checkImport(products, stock, orders); err != nil {
		return err
	}
	return inTx(ctx, y.db, func(tx pgx.Tx) error {
		if err := connection.stillCurrent(ctx, tx); err != nil {
			return err
		}
		if err := leavePreviousERP(ctx, tx, connection, products); err != nil {
			return err
		}
		// Both statements touch only rows that differ, so a repeated sync changes nothing (AC-11).
		added, altered, err := countChanges(tx.Query(ctx, `
			INSERT INTO skus AS s (warehouse_id, erp_id, code, name, barcode, photo_url, active)
			SELECT $2::uuid, p."erpId", p.sku, p.name, p.barcode, p."photoUrl", p.active
			FROM json_to_recordset($1::json)
				AS p ("erpId" text, sku text, name text, barcode text, "photoUrl" text, active boolean)
			ON CONFLICT (warehouse_id, erp_id) DO UPDATE SET code = excluded.code, name = excluded.name,
				barcode = excluded.barcode, photo_url = excluded.photo_url, active = excluded.active
			WHERE (s.code, s.name, s.barcode, s.photo_url, s.active)
				IS DISTINCT FROM (excluded.code, excluded.name, excluded.barcode, excluded.photo_url, excluded.active)
			RETURNING old.id IS NULL`, products, run.WarehouseID))
		if err != nil {
			return err
		}
		// A figure for an unknown product is left out. If the product is new, the next sync brings both.
		figuresAdded, figuresAltered, err := countChanges(tx.Query(ctx, `
			UPDATE skus s SET erp_units = f.units
			FROM json_to_recordset($1::json) AS f ("erpId" text, units bigint)
			WHERE s.warehouse_id = $2 AND s.erp_id = f."erpId" AND s.erp_units IS DISTINCT FROM f.units
			RETURNING old.erp_units IS NULL`, stock, run.WarehouseID))
		if err != nil {
			return err
		}
		ordersGone := 0
		if connection.Provider != "" {
			// A real ERP gives every order that is ready. One that is missing was cancelled, delivered or held.
			if ordersGone, err = cancelOrders(ctx, tx, run.WarehouseID, orders); err != nil {
				return err
			}
		}
		ordersAdded, ordersAltered, err := importOrders(ctx, tx, run.WarehouseID, orders)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE sync_runs SET status = 'succeeded', created = $2, updated = $3, finished_at = clock_timestamp() WHERE id = $1`,
			run.ID, added+figuresAdded+ordersAdded, altered+figuresAltered+ordersAltered+ordersGone)
		return err
	})
}

// importOrders adds new orders and changes those that are not picked yet (FR-26). An order that was
// picked or cancelled stays as it is. Every statement touches only rows that differ (AC-11).
func importOrders(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID, orders []erp.Order) (added, altered int, err error) {
	const received = `json_to_recordset($1::json) AS e ("erpId" text, number text, cancelled boolean, lines json)`
	// The order is locked before its lines, as in every picking command.
	_, err = tx.Exec(ctx, `
		SELECT FROM orders WHERE warehouse_id = $2 AND status = 'open' AND erp_id IN (SELECT e."erpId" FROM `+received+`)
		ORDER BY id FOR UPDATE`, orders, warehouseID)
	if err != nil {
		return 0, 0, err
	}
	for _, change := range []string{
		`INSERT INTO orders AS o (warehouse_id, erp_id, number, status)
		SELECT $2::uuid, e."erpId", e.number, 'open' FROM ` + received + ` WHERE NOT e.cancelled
		ON CONFLICT (warehouse_id, erp_id) DO UPDATE SET number = excluded.number
		WHERE o.status = 'open' AND o.number <> excluded.number
		RETURNING old.id IS NULL`,

		`UPDATE orders o SET status = 'cancelled' FROM ` + received + `
		WHERE o.warehouse_id = $2 AND o.erp_id = e."erpId" AND e.cancelled AND o.status = 'open'
		RETURNING false`,

		`INSERT INTO order_lines AS n (order_id, sku_code, ordered_units)
		SELECT o.id, l.sku, sum(l.units) FROM ` + received + ` 
			JOIN orders o ON o.warehouse_id = $2 AND o.erp_id = e."erpId" AND o.status = 'open',
			json_to_recordset(e.lines) AS l (sku text, units bigint)
		GROUP BY o.id, l.sku ORDER BY o.id, l.sku
		ON CONFLICT (order_id, sku_code) DO UPDATE SET ordered_units = excluded.ordered_units
		WHERE n.ordered_units <> excluded.ordered_units
		RETURNING old.id IS NULL`,

		`UPDATE order_lines n SET ordered_units = 0 FROM orders o, ` + received + `
		WHERE n.order_id = o.id AND o.warehouse_id = $2 AND o.erp_id = e."erpId" AND n.ordered_units > 0 AND (o.status = 'cancelled' OR (
			o.status = 'open' AND NOT EXISTS (SELECT FROM json_to_recordset(e.lines) AS l (sku text) WHERE l.sku = n.sku_code)
		))
		RETURNING false`,
	} {
		new, changed, err := countChanges(tx.Query(ctx, change, orders, warehouseID))
		if err != nil {
			return 0, 0, err
		}
		added, altered = added+new, altered+changed
	}
	// Codes can repeat. Active products win, and if several still have the code, nobody can tell which is meant.
	_, err = tx.Exec(ctx, `
		UPDATE order_lines n SET sku_id = m.id FROM orders o, (
			SELECT code, (array_agg(id))[1] AS id FROM (
				SELECT id, code, rank() OVER (PARTITION BY code ORDER BY active DESC) AS place FROM skus WHERE warehouse_id = $1
			) s WHERE place = 1 GROUP BY code HAVING count(*) = 1
		) m
		WHERE n.order_id = o.id AND o.warehouse_id = $1 AND o.status = 'open' AND n.sku_id IS NULL AND m.code = n.sku_code`, warehouseID)
	if err != nil {
		return 0, 0, err
	}
	_, err = tx.Exec(ctx, "DELETE FROM picking_sessions v USING orders o WHERE o.id = v.order_id AND o.status = 'cancelled'")
	if err != nil {
		return 0, 0, err
	}
	return added, altered, trimToLines(ctx, tx, warehouseID)
}

func countChanges(rows pgx.Rows, _ error) (added, altered int, err error) {
	var isNew bool
	_, err = pgx.ForEachRow(rows, []any{&isNew}, func() error {
		if isNew {
			added++
		} else {
			altered++
		}
		return nil
	})
	return added, altered, err
}

func checkImport(products []erp.Product, stock []erp.Stock, orders []erp.Order) error {
	seen := map[string]bool{}
	for i, p := range products {
		if p.ErpID == "" || p.SKU == "" || p.Name == "" {
			return fmt.Errorf("%w: product %d has no ID, SKU or name", erp.ErrInvalidData, i)
		}
		if seen[p.ErpID] {
			return fmt.Errorf("%w: product %q is repeated", erp.ErrInvalidData, p.ErpID)
		}
		seen[p.ErpID] = true
	}
	seen = map[string]bool{}
	for _, f := range stock {
		if seen[f.ErpID] {
			return fmt.Errorf("%w: the stock of product %q is repeated", erp.ErrInvalidData, f.ErpID)
		}
		seen[f.ErpID] = true
	}
	seen = map[string]bool{}
	for i, o := range orders {
		if o.ErpID == "" || o.Number == "" {
			return fmt.Errorf("%w: order %d has no ID or number", erp.ErrInvalidData, i)
		}
		if seen[o.ErpID] {
			return fmt.Errorf("%w: order %q is repeated", erp.ErrInvalidData, o.ErpID)
		}
		seen[o.ErpID] = true
		for _, line := range o.Lines {
			if line.SKU == "" || line.Units <= 0 {
				return fmt.Errorf("%w: order %q has a line without SKU or units", erp.ErrInvalidData, o.ErpID)
			}
		}
	}
	return nil
}

func (s *server) StartSync(w http.ResponseWriter, r *http.Request, params api.StartSyncParams) {
	requestHash, err := hashRequest(r, nil)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, params.IdempotencyKey, requestHash, http.StatusAccepted, func(ctx context.Context, tx pgx.Tx) (any, error) {
		warehouseID := currentSession(ctx).user.Warehouse.Id
		if s.syncer.source == nil {
			if _, err := readConnection(ctx, tx, warehouseID); err != nil {
				return nil, err
			}
		}
		return openRun(ctx, tx, warehouseID)
	})
	s.syncer.wakeUp() // after the commit, so the run can be found
}

func (s *server) GetSyncRun(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	rows, _ := s.db.Query(r.Context(), "SELECT "+runColumns+" FROM sync_runs WHERE id = $1 AND warehouse_id = $2",
		id, currentSession(r.Context()).user.Warehouse.Id)
	run, err := pgx.CollectExactlyOneRow(rows, scanRun)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotFound
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, run)
}

func (s *server) GetSyncStatus(w http.ResponseWriter, r *http.Request) {
	var status api.SyncStatus
	// Stale means that neither of the last two finished runs succeeded, or that the last success is
	// older than three intervals, as when nothing runs any more.
	err := s.db.QueryRow(r.Context(), `
		WITH success AS (
			SELECT finished_at FROM sync_runs WHERE warehouse_id = $1 AND status = 'succeeded' ORDER BY id DESC LIMIT 1
		)
		SELECT (SELECT finished_at FROM success),
			EXISTS (SELECT FROM success WHERE finished_at < clock_timestamp() - 3 * $2::interval) OR NOT EXISTS (
				SELECT FROM (
					SELECT status FROM sync_runs WHERE warehouse_id = $1 AND status <> 'running' ORDER BY id DESC LIMIT 2
				) latest WHERE status = 'succeeded'
			)`, currentSession(r.Context()).user.Warehouse.Id, s.syncer.interval).Scan(&status.LastSuccessfulSyncAt, &status.Stale)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, status)
}
