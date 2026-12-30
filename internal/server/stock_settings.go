package server

import (
	"context"
	"net/http"
	"time"
	_ "time/tzdata" // the server's system may have no time zones

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	openapi_types "github.com/oapi-codegen/runtime/types"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

type warehouse struct {
	id           uuid.UUID
	mode         api.StockMode
	intervalDays int
	chosenAt     *time.Time
	timeZone     *time.Location
	version      int
}

// loadWarehouse reads the warehouse. In a transaction, lock is `FOR SHARE` to change the layout or
// stock, and `FOR UPDATE` to change the settings.
func loadWarehouse(ctx context.Context, q querier, id uuid.UUID, lock string) (w warehouse, err error) {
	var zone string
	err = q.QueryRow(ctx, `
		SELECT id, stock_mode, count_interval_days, stock_mode_chosen_at, time_zone, version
		FROM warehouses WHERE id = $1 `+lock, id).
		Scan(&w.id, &w.mode, &w.intervalDays, &w.chosenAt, &zone, &w.version)
	if err != nil {
		return w, err
	}
	w.timeZone, err = time.LoadLocation(zone)
	return w, err
}

// stockRulesAt is the only place that says which mode and count interval apply at a location.
// Today they are the same everywhere. FR-46 will let a column have its own.
func (w warehouse) stockRulesAt(_ /* columnID */ uuid.UUID) (mode api.StockMode, intervalDays int) {
	return w.mode, w.intervalDays
}

// possiblyOutdated tells whether something last seen in this column is older than the interval (FR-42).
func (w warehouse) possiblyOutdated(columnID uuid.UUID, lastSeen, now time.Time) bool {
	mode, days := w.stockRulesAt(columnID)
	return mode == api.Volatile && w.day(now).After(w.day(lastSeen).AddDate(0, 0, days))
}

// day returns the calendar day in the warehouse, as midnight UTC so days can be compared and added.
func (w warehouse) day(t time.Time) time.Time {
	year, month, day := t.In(w.timeZone).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

// schedule returns the next count (FR-37). It is nil in fixed mode.
func (w warehouse) schedule(lastCompleted *time.Time, now time.Time) *api.CountSchedule {
	if w.mode != api.Volatile || w.chosenAt == nil {
		return nil
	}
	due := w.day(*w.chosenAt)
	if lastCompleted != nil && !lastCompleted.Before(*w.chosenAt) {
		due = w.day(*lastCompleted).AddDate(0, 0, w.intervalDays)
	}
	status := api.DueToday
	switch today := w.day(now); {
	case today.Before(due):
		status = api.Upcoming
	case today.After(due):
		status = api.Overdue
	}
	return &api.CountSchedule{LastCompletedAt: lastCompleted, DueDate: openapi_types.Date{Time: due}, Status: status}
}

func readStockSettings(ctx context.Context, q querier, w warehouse) (api.StockSettings, error) {
	settings := api.StockSettings{
		StockMode: w.mode, CountIntervalDays: w.intervalDays, Chosen: w.chosenAt != nil,
		TimeZone: w.timeZone.String(), Version: w.version,
	}
	var lastCompleted *time.Time
	err := q.QueryRow(ctx, `
		SELECT (SELECT id FROM counts WHERE warehouse_id = $1 AND status = 'open'),
			(SELECT max(ended_at) FROM counts WHERE warehouse_id = $1 AND status = 'completed')`, w.id).
		Scan(&settings.OpenCountId, &lastCompleted)
	settings.Schedule = w.schedule(lastCompleted, time.Now())
	return settings, err
}

func (s *server) GetStockSettings(w http.ResponseWriter, r *http.Request) {
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	settings, err := readStockSettings(r.Context(), s.db, wh)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

func (s *server) UpdateStockSettings(w http.ResponseWriter, r *http.Request) {
	var body api.StockSettingsUpdate
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	var settings api.StockSettings
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if wh.version != body.Version {
			return conflict("version_conflict")
		}
		if body.StockMode != nil && *body.StockMode != wh.mode {
			change := changeToVolatile
			if *body.StockMode == api.Fixed {
				change = changeToFixed
			}
			if err := change(ctx, tx, wh.id); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `
			UPDATE warehouses SET
				stock_mode_chosen_at = CASE
					WHEN stock_mode_chosen_at IS NULL OR stock_mode <> coalesce($2, stock_mode) THEN now()
					ELSE stock_mode_chosen_at END,
				stock_mode = coalesce($2, stock_mode),
				count_interval_days = coalesce($3, count_interval_days),
				version = version + 1
			WHERE id = $1`, wh.id, body.StockMode, body.CountIntervalDays)
		if err != nil {
			return err
		}
		if wh, err = loadWarehouse(ctx, tx, wh.id, ""); err != nil {
			return err
		}
		settings, err = readStockSettings(ctx, tx, wh)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, settings)
}

// changeToVolatile ends the reservations and the missing reports. Orders being picked continue without them.
func changeToVolatile(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		DELETE FROM reservations r USING placements p WHERE p.id = r.placement_id AND p.warehouse_id = $1`, warehouseID)
	if err != nil {
		return err
	}
	// Only fixed mode keeps SKUs recorded where they were not found.
	_, err = tx.Exec(ctx, `
		UPDATE placements SET reported_missing_at = NULL, version = version + 1
		WHERE warehouse_id = $1 AND reported_missing_at IS NOT NULL`, warehouseID)
	return err
}

// changeToFixed checks the conditions of FR-44. The caller holds the warehouse lock alone, so nothing
// they depend on can change before the commit.
// It also takes the units picked since each location was counted off its quantity.
func changeToFixed(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID) error {
	var openCount *uuid.UUID
	var picking, noStock, fullCount bool
	err := tx.QueryRow(ctx, `
		SELECT (SELECT id FROM counts WHERE warehouse_id = $1 AND status = 'open'),
			EXISTS (SELECT FROM orders o WHERE o.warehouse_id = $1 AND `+beingPicked+`),
			NOT EXISTS (SELECT FROM placements WHERE warehouse_id = $1 AND present),
			NOT EXISTS (SELECT FROM placements WHERE warehouse_id = $1 AND present AND total_units IS NULL)
			AND EXISTS (
				SELECT FROM (
					SELECT * FROM counts WHERE warehouse_id = $1 AND status = 'completed'
					ORDER BY ended_at DESC LIMIT 1
				) c
				WHERE c.with_quantities AND c.ended_at >= now() - interval '24 hours'
				AND NOT EXISTS (
					SELECT FROM locations l WHERE l.warehouse_id = $1 AND l.removed_at IS NULL
					AND NOT EXISTS (SELECT FROM count_locations v WHERE v.count_id = c.id AND v.location_id = l.id)
				)
			)`, warehouseID).Scan(&openCount, &picking, &noStock, &fullCount)
	switch {
	case err != nil:
		return err
	case openCount != nil:
		return problemError{Status: http.StatusConflict, Code: "count_in_progress", CountId: openCount}
	case picking:
		return conflict("orders_being_picked")
	case !noStock && !fullCount:
		return conflict("full_count_required")
	}
	rows, _ := tx.Query(ctx, "SELECT id FROM placements WHERE warehouse_id = $1 AND present AND picked_units <> 0", warehouseID)
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	picked, err := lockPlacements(ctx, tx, ids...)
	if err != nil {
		return err
	}
	for _, p := range picked {
		left := pickFrom(*p.state.Quantity, p.pickedUnits)
		err := applyChange(ctx, tx, p, stockChange{
			present: left.TotalUnits > 0, quantity: &left, entered: true, notSeen: true, reason: api.StockMovementReasonModeChanged,
		})
		if err != nil {
			return err
		}
	}
	return nil
}
