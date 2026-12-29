package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/internal/api"
	"github.com/GuiRuizz/overstock-api/internal/erp"
)

const syncTimeout = 2 * time.Minute

// syncErrors are the codes a run can fail with, and what they mean. The ERP's own words only go to the log.
var syncErrors = map[string]string{
	"source_unavailable":  "The ERP could not be reached. The next sync tries again.",
	"needs_administrator": "The ERP refused the connection. An administrator must connect it again.",
	"invalid_data":        "The ERP sent data that Overstock cannot use. Nothing was imported.",
	"interrupted":         "The server stopped during the sync. Nothing was imported.",
	"internal":            "Overstock failed to save the data. Nothing was imported.",
}

// Syncer imports from the ERP, one run at a time. This works because there is one API process.
type Syncer struct {
	db       *pgxpool.Pool
	source   erp.Source // nil when nothing is connected
	interval time.Duration
	wake     chan struct{}
}

func NewSyncer(db *pgxpool.Pool, source erp.Source, interval time.Duration) *Syncer {
	return &Syncer{db: db, source: source, interval: interval, wake: make(chan struct{}, 1)}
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
	if y.source == nil {
		return
	}
	ticker := time.NewTicker(y.interval)
	defer ticker.Stop()
	for scheduled := true; ; {
		if scheduled {
			if _, err := openRun(ctx, y.db); err != nil && ctx.Err() == nil {
				slog.ErrorContext(ctx, "cannot start the scheduled sync", "error", err)
			}
		}
		y.runOpen(ctx)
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

const runColumns = "id, status, started_at, finished_at, created, updated, error_code"

func scanRun(row pgx.CollectableRow) (run api.SyncRun, err error) {
	var code *string
	err = row.Scan(&run.Id, &run.Status, &run.StartedAt, &run.FinishedAt, &run.Created, &run.Updated, &code)
	if code != nil {
		run.Error = &api.SyncError{OccurredAt: *run.FinishedAt, Code: *code, Message: syncErrors[*code]}
	}
	return run, err
}

// openRun returns the run in progress, or a new one. The update changes nothing; it only makes
// PostgreSQL return the existing row, even if it ends at this moment.
func openRun(ctx context.Context, q querier) (api.SyncRun, error) {
	rows, _ := q.Query(ctx, `
		INSERT INTO sync_runs (warehouse_id) SELECT id FROM warehouses
		ON CONFLICT (warehouse_id) WHERE status = 'running' DO UPDATE SET status = 'running'
		RETURNING `+runColumns)
	return pgx.CollectExactlyOneRow(rows, scanRun)
}

// runOpen does the open run, if there is one, and records how it ended.
func (y *Syncer) runOpen(ctx context.Context) {
	var id uuid.UUID
	err := y.db.QueryRow(ctx, "SELECT id FROM sync_runs WHERE status = 'running'").Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return
	}
	if err == nil {
		err = y.importAll(ctx, id)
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
func (y *Syncer) importAll(ctx context.Context, runID uuid.UUID) error {
	ctx, cancel := context.WithTimeout(ctx, syncTimeout)
	defer cancel()
	products, err := y.source.Products(ctx)
	if err != nil {
		return err
	}
	stock, err := y.source.Stock(ctx)
	if err != nil {
		return err
	}
	if err := checkImport(products, stock); err != nil {
		return err
	}
	return inTx(ctx, y.db, func(tx pgx.Tx) error {
		// Both statements touch only rows that differ, so a repeated sync changes nothing (AC-11).
		added, altered, err := countChanges(tx.Query(ctx, `
			INSERT INTO skus AS s (warehouse_id, erp_id, code, name, barcode, photo_url, active)
			SELECT w.id, p."erpId", p.sku, p.name, p.barcode, p."photoUrl", p.active
			FROM warehouses w, json_to_recordset($1::json)
				AS p ("erpId" text, sku text, name text, barcode text, "photoUrl" text, active boolean)
			ON CONFLICT (warehouse_id, erp_id) DO UPDATE SET code = excluded.code, name = excluded.name,
				barcode = excluded.barcode, photo_url = excluded.photo_url, active = excluded.active
			WHERE (s.code, s.name, s.barcode, s.photo_url, s.active)
				IS DISTINCT FROM (excluded.code, excluded.name, excluded.barcode, excluded.photo_url, excluded.active)
			RETURNING old.id IS NULL`, products))
		if err != nil {
			return err
		}
		// A figure for an unknown product is left out. If the product is new, the next sync brings both.
		figuresAdded, figuresAltered, err := countChanges(tx.Query(ctx, `
			UPDATE skus s SET erp_units = f.units
			FROM warehouses w, json_to_recordset($1::json) AS f ("erpId" text, units bigint)
			WHERE s.warehouse_id = w.id AND s.erp_id = f."erpId" AND s.erp_units IS DISTINCT FROM f.units
			RETURNING old.erp_units IS NULL`, stock))
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			UPDATE sync_runs SET status = 'succeeded', created = $2, updated = $3, finished_at = clock_timestamp() WHERE id = $1`,
			runID, added+figuresAdded, altered+figuresAltered)
		return err
	})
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

func checkImport(products []erp.Product, stock []erp.Stock) error {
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
	return nil
}

func (s *server) StartSync(w http.ResponseWriter, r *http.Request, params api.StartSyncParams) {
	requestHash, err := hashRequest(r, nil)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, params.IdempotencyKey, requestHash, http.StatusAccepted, func(ctx context.Context, tx pgx.Tx) (any, error) {
		if s.syncer.source == nil {
			return nil, conflict("not_connected")
		}
		return openRun(ctx, tx)
	})
	// After the commit, so the run can be found. If a wake-up is already waiting, that one is enough.
	select {
	case s.syncer.wake <- struct{}{}:
	default:
	}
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

func (s *server) GetErpConnection(w http.ResponseWriter, r *http.Request) {
	warehouseID := currentSession(r.Context()).user.Warehouse.Id
	connection := api.ErpConnection{State: api.NotConnected}
	if _, fake := s.syncer.source.(*erp.Fake); fake {
		connection.Provider = new("fake")
	}
	var latestCode *string
	err := s.db.QueryRow(r.Context(), `
		SELECT (SELECT finished_at FROM sync_runs WHERE warehouse_id = $1 AND status = 'succeeded' ORDER BY id DESC LIMIT 1),
			(SELECT id FROM sync_runs WHERE warehouse_id = $1 AND status = 'running'),
			(SELECT error_code FROM sync_runs WHERE warehouse_id = $1 AND status <> 'running' ORDER BY id DESC LIMIT 1)`,
		warehouseID).Scan(&connection.LastSuccessfulSyncAt, &connection.RunningSyncId, &latestCode)
	if err != nil {
		writeError(w, r, err)
		return
	}
	if s.syncer.source != nil {
		connection.State = api.Connected
		if latestCode != nil && *latestCode == "needs_administrator" {
			connection.State = api.ActionRequired
		}
	}
	rows, _ := s.db.Query(r.Context(), "SELECT "+runColumns+` FROM sync_runs
		WHERE warehouse_id = $1 AND status = 'failed' ORDER BY id DESC LIMIT 1`, warehouseID)
	failed, err := pgx.CollectExactlyOneRow(rows, scanRun)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		writeError(w, r, err)
		return
	}
	connection.LastError = failed.Error
	writeJSON(w, http.StatusOK, connection)
}
