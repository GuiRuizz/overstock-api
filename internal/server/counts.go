package server

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// belongsTo is the condition for location l to be part of count c: all that exist now, or for an ended
// count, all that existed when it ended. The ID of a location holds the time of its creation.
// shortcut: a level removed before the end of a count and added again later looks as if it had been
// there; store the locations with the count if that ever matters.
const belongsTo = `(l.warehouse_id = c.warehouse_id
	AND uuid_extract_timestamp(l.id) <= coalesce(c.ended_at, 'infinity')
	AND (l.removed_at IS NULL OR l.removed_at > c.ended_at))`

// notFoundIn is the condition for SKU f to have stock in the ERP and not be found in the count (FR-41).
func notFoundIn(countParameter string) string {
	return `(f.erp_units > 0 AND NOT EXISTS (
		SELECT FROM count_entries e WHERE e.count_id = ` + countParameter + ` AND e.sku_id = f.id AND e.listed))`
}

// readCounts returns the counts that match a condition on c. $1 is the warehouse, and args start at $2.
func readCounts(ctx context.Context, q querier, warehouseID uuid.UUID, condition string, args ...any) ([]api.Count, error) {
	rows, _ := q.Query(ctx, `
		SELECT c.id, c.status, c.with_quantities, c.started_at, u.display_name, c.ended_at,
			(SELECT count(*) FROM locations l JOIN count_locations v ON v.location_id = l.id AND v.count_id = c.id WHERE `+belongsTo+`),
			(SELECT count(*) FROM locations l WHERE `+belongsTo+`)
		FROM counts c JOIN users u ON u.id = c.started_by
		WHERE c.warehouse_id = $1 AND `+condition, append([]any{warehouseID}, args...)...)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c api.Count, err error) {
		err = row.Scan(&c.Id, &c.Status, &c.WithQuantities, &c.StartedAt, &c.StartedBy, &c.EndedAt, &c.VisitedLocations, &c.TotalLocations)
		return c, err
	})
}

func readCount(ctx context.Context, q querier, warehouseID, id uuid.UUID) (api.Count, error) {
	found, err := readCounts(ctx, q, warehouseID, "c.id = $2", id)
	if err == nil && len(found) == 0 {
		err = errNotFound
	}
	if err != nil {
		return api.Count{}, err
	}
	return found[0], nil
}

func (s *server) ListCounts(w http.ResponseWriter, r *http.Request, params api.ListCountsParams) {
	limit := pageLimit(params.Limit)
	before, err := decodeIDCursor(params.Cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	list, err := readCounts(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id,
		"($2::uuid IS NULL OR c.id < $2) ORDER BY c.id DESC LIMIT $3", before, limit+1)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items, next := cutPage(list, limit, func(c api.Count) string { return c.Id.String() })
	writeJSON(w, http.StatusOK, api.CountPage{Items: items, NextCursor: next})
}

func (s *server) GetCount(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	count, err := readCount(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, count)
}

func (s *server) StartCount(w http.ResponseWriter, r *http.Request, params api.StartCountParams) {
	var body api.CountStart
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	requestHash, err := hashRequest(r, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, params.IdempotencyKey, requestHash, http.StatusCreated, func(ctx context.Context, tx pgx.Tx) (any, error) {
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR SHARE")
		if err != nil {
			return nil, err
		}
		if wh.mode != api.Volatile {
			return nil, conflict("mode_not_volatile")
		}
		// The update changes nothing. It makes PostgreSQL return the open count, even if it was started
		// by another request at this moment.
		var id uuid.UUID
		var existed bool
		err = tx.QueryRow(ctx, `
			INSERT INTO counts (warehouse_id, status, with_quantities, started_by) VALUES ($1, 'open', $2, $3)
			ON CONFLICT (warehouse_id) WHERE status = 'open' DO UPDATE SET status = 'open'
			RETURNING id, old.id IS NOT NULL`, wh.id, body.WithQuantities, currentSession(ctx).user.Id).Scan(&id, &existed)
		if err != nil {
			return nil, err
		}
		if existed {
			return nil, problemError{Status: http.StatusConflict, Code: "count_in_progress", CountId: &id}
		}
		return readCount(ctx, tx, wh.id, id)
	})
}

// lockOpenCount checks that the count is open. Those who finish locations share the lock; to end the
// count, take it alone.
func lockOpenCount(ctx context.Context, tx pgx.Tx, warehouseID, id uuid.UUID, lock string) (withQuantities bool, err error) {
	var status api.CountStatus
	err = tx.QueryRow(ctx, "SELECT status, with_quantities FROM counts WHERE id = $1 AND warehouse_id = $2 "+lock, id, warehouseID).
		Scan(&status, &withQuantities)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, errNotFound
	}
	if err == nil && status != api.CountStatusOpen {
		err = conflict("count_closed")
	}
	return withQuantities, err
}

func (s *server) ListCountLocations(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ListCountLocationsParams) {
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	if _, err := readCount(r.Context(), s.db, wh.id, id); err != nil {
		writeError(w, r, err)
		return
	}
	// Walking order, as when picking: by Y, then X, then code.
	rows, _ := s.db.Query(r.Context(), `
		SELECT l.id, k.id, k.code, l.level, v.finished_at, u.display_name
		FROM counts c JOIN locations l ON `+belongsTo+` JOIN columns k ON k.id = l.column_id
			LEFT JOIN count_locations v ON v.count_id = c.id AND v.location_id = l.id
			LEFT JOIN users u ON u.id = v.finished_by
		WHERE c.id = $1 AND ($2::boolean IS NULL OR $2 = (v.count_id IS NOT NULL))
		ORDER BY k.room_id, k.y_mm, k.x_mm, k.code, l.level`, id, params.Visited)
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (item api.CountLocation, err error) {
		var locationID, columnID uuid.UUID
		var columnCode string
		var level int
		err = row.Scan(&locationID, &columnID, &columnCode, &level, &item.FinishedAt, &item.FinishedBy)
		item.Location = wh.locationRef(locationID, columnID, columnCode, level)
		item.Visited = item.FinishedAt != nil
		return item, err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.CountLocations{Items: items})
}

func (s *server) FinishCountLocation(w http.ResponseWriter, r *http.Request, countID, locationID uuid.UUID, params api.FinishCountLocationParams) {
	var body api.FinishLocationRequest
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	requestHash, err := hashRequest(r, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, params.IdempotencyKey, requestHash, http.StatusOK, func(ctx context.Context, tx pgx.Tx) (any, error) {
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR SHARE")
		if err != nil {
			return nil, err
		}
		withQuantities, err := lockOpenCount(ctx, tx, wh.id, countID, "FOR SHARE")
		if err != nil {
			return nil, err
		}
		if err := lockLocations(ctx, tx, wh.id, locationID); err != nil {
			return nil, err
		}
		var version int
		if err := tx.QueryRow(ctx, "SELECT version FROM locations WHERE id = $1", locationID).Scan(&version); err != nil {
			return nil, err
		}
		if version != body.Version {
			return nil, conflict("version_conflict")
		}

		listed := map[uuid.UUID]*api.StockQuantity{}
		ids := []uuid.UUID{}
		for _, sku := range body.Skus {
			if _, repeated := listed[sku.SkuId]; repeated {
				return nil, invalid(api.FieldError{Field: "skus", Code: "repeated_sku"})
			}
			var quantity *api.StockQuantity
			if sku.Quantity != nil {
				counted := quantityOf(*sku.Quantity)
				if counted.TotalUnits == 0 {
					return nil, invalid(api.FieldError{Field: "skus", Code: "no_units"})
				}
				quantity = &counted
			} else if withQuantities {
				return nil, conflict("quantity_required")
			}
			listed[sku.SkuId] = quantity
			ids = append(ids, sku.SkuId)
		}
		if err := recordFound(ctx, tx, wh, countID, locationID, listed, ids); err != nil {
			return nil, err
		}

		var result api.FinishLocationResult
		if result.Contents, err = readContents(ctx, tx, wh, locationID); err != nil {
			return nil, err
		}
		result.Count, err = readCount(ctx, tx, wh.id, countID)
		return result, err
	})
}

// recordFound makes the listed SKUs the contents of the location, and keeps what the count needs.
// A nil quantity keeps the one recorded before.
func recordFound(ctx context.Context, tx pgx.Tx, w warehouse, countID, locationID uuid.UUID,
	listed map[uuid.UUID]*api.StockQuantity, ids []uuid.UUID,
) error {
	var known int
	if err := tx.QueryRow(ctx, "SELECT count(*) FROM skus WHERE id = ANY($1) AND warehouse_id = $2", ids, w.id).Scan(&known); err != nil {
		return err
	}
	if known != len(ids) {
		return errNotFound
	}
	if err := ensurePlacements(ctx, tx, w.id, locationID, ids...); err != nil {
		return err
	}
	rows, _ := tx.Query(ctx, "SELECT id FROM placements WHERE location_id = $1 AND (present OR sku_id = ANY($2))", locationID, ids)
	placementIDs, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return err
	}
	placements, err := lockPlacements(ctx, tx, placementIDs...)
	if err != nil {
		return err
	}

	// This also finds out whether the location is finished for the first time in this count.
	var first bool
	err = tx.QueryRow(ctx, `
		INSERT INTO count_locations (count_id, location_id, finished_at, finished_by) VALUES ($1, $2, clock_timestamp(), $3)
		ON CONFLICT (count_id, location_id) DO UPDATE SET finished_at = excluded.finished_at, finished_by = excluded.finished_by
		RETURNING old.count_id IS NULL`, countID, locationID, currentSession(ctx).user.Id).Scan(&first)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "UPDATE count_entries SET listed = false WHERE count_id = $1 AND location_id = $2", countID, locationID)
	if err != nil {
		return err
	}
	for _, p := range placements {
		quantity, isListed := listed[p.skuID]
		_, err := tx.Exec(ctx, `
			INSERT INTO count_entries (count_id, location_id, sku_id, recorded, found, listed) VALUES ($1, $2, $3, $4, $5, $6)
			ON CONFLICT (count_id, location_id, sku_id) DO UPDATE SET listed = excluded.listed`,
			countID, locationID, p.skuID, first && p.state.Present, first && isListed, isListed)
		if err != nil {
			return err
		}

		change := stockChange{onlyIfChanged: true, present: isListed, notSeen: !isListed, quantity: quantity, entered: quantity != nil}
		switch {
		case !isListed:
			change.reason = api.StockMovementReasonCountRemoved
		case !p.state.Present:
			change.reason = api.StockMovementReasonCountAdded
		default:
			change.reason = api.StockMovementReasonCountChanged
			if quantity == nil {
				change.quantity = p.state.Quantity
			}
		}
		if err := applyChange(ctx, tx, p, change); err != nil {
			return err
		}
	}
	return nil
}

func (s *server) ListSkusNotFoundInCount(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ListSkusNotFoundInCountParams) {
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	if _, err := readCount(r.Context(), s.db, wh.id, id); err != nil {
		writeError(w, r, err)
		return
	}
	page, err := readSkuPage(r.Context(), s.db, wh, params.Limit, params.Cursor, notFoundIn("$6"), id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *server) CompleteCount(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.CompleteCountParams) {
	var body api.CountComplete
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	s.endCount(w, r, id, params.IdempotencyKey, body, api.CountStatusCompleted, func(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID) error {
		if body.AcceptIncomplete {
			return nil
		}
		count, err := readCount(ctx, tx, warehouseID, id)
		if err != nil {
			return err
		}
		var notFound bool
		err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM skus f WHERE f.warehouse_id = $1 AND "+notFoundIn("$2")+")", warehouseID, id).
			Scan(&notFound)
		if err == nil && (notFound || count.VisitedLocations < count.TotalLocations) {
			err = conflict("count_incomplete")
		}
		return err
	})
}

func (s *server) CancelCount(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.CancelCountParams) {
	s.endCount(w, r, id, params.IdempotencyKey, nil, api.CountStatusCancelled, func(context.Context, pgx.Tx, uuid.UUID) error { return nil })
}

func (s *server) endCount(w http.ResponseWriter, r *http.Request, id, key uuid.UUID, body any, status api.CountStatus,
	check func(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID) error,
) {
	requestHash, err := hashRequest(r, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, key, requestHash, http.StatusOK, func(ctx context.Context, tx pgx.Tx) (any, error) {
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR SHARE")
		if err != nil {
			return nil, err
		}
		if _, err := lockOpenCount(ctx, tx, wh.id, id, "FOR UPDATE"); err != nil {
			return nil, err
		}
		if err := check(ctx, tx, wh.id); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(ctx, "UPDATE counts SET status = $2, ended_at = clock_timestamp() WHERE id = $1", id, status); err != nil {
			return nil, err
		}
		return readCount(ctx, tx, wh.id, id)
	})
}

func (s *server) GetCountResult(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	count, err := readCount(r.Context(), s.db, wh.id, id)
	if err == nil && count.Status != api.CountStatusCompleted {
		err = conflict("count_not_completed")
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	// Found in one of several recorded places is enough.
	var recorded, found int
	err = s.db.QueryRow(r.Context(), `
		SELECT count(DISTINCT sku_id), count(DISTINCT sku_id) FILTER (WHERE found)
		FROM count_entries WHERE count_id = $1 AND recorded`, id).Scan(&recorded, &found)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, countResult(recorded, found, wh.intervalDays))
}

// countResult gives the share of products still in place (FR-43). The suggestion uses the rounded share.
func countResult(recorded, found, intervalDays int) api.CountResult {
	result := api.CountResult{RecordedProducts: recorded, FoundProducts: found, Suggestion: api.None}
	if recorded == 0 {
		return result
	}
	percent := (200*found + recorded) / (2 * recorded)
	result.FoundPercent = &percent
	switch {
	case percent < 60 && intervalDays > 1:
		result.Suggestion = api.Shorter
	case percent > 90 && intervalDays < 90:
		result.Suggestion = api.Longer
	}
	return result
}
