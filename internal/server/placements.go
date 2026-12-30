package server

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// readPlacements returns the placements that match a condition on p. $1 is the warehouse, and args start at $2.
func readPlacements(ctx context.Context, q querier, w warehouse, condition string, args ...any) ([]api.Placement, error) {
	now := time.Now()
	rows, _ := q.Query(ctx, `
		SELECT p.id, p.version, p.loose_units, p.total_units, `+boxesOfP+`, p.quantity_recorded_at, `+reservedOfP+`,
			p.last_seen_at, p.reported_missing_at, s.id, s.code, s.name, s.photo_url, l.id, c.id, c.code, l.level
		FROM placements p JOIN skus s ON s.id = p.sku_id JOIN locations l ON l.id = p.location_id JOIN columns c ON c.id = l.column_id
		WHERE p.warehouse_id = $1 AND `+condition+`
		ORDER BY s.code, p.last_seen_at DESC, p.id`, append([]any{w.id}, args...)...)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (p api.Placement, err error) {
		var loose, total *int
		var boxes []api.BoxCount
		var locationID, columnID uuid.UUID
		var columnCode string
		var level int
		err = row.Scan(&p.Id, &p.Version, &loose, &total, &boxes, &p.QuantityRecordedAt, &p.ReservedUnits,
			&p.LastSeenAt, &p.ReportedMissingAt, &p.Sku.Id, &p.Sku.Code, &p.Sku.Name, &p.Sku.PhotoUrl,
			&locationID, &columnID, &columnCode, &level)
		p.Quantity = quantityFrom(boxes, loose, total)
		p.Location = w.locationRef(locationID, columnID, columnCode, level)
		p.PossiblyOutdated = w.possiblyOutdated(columnID, p.LastSeenAt, now)
		return p, err
	})
}

func readPlacement(ctx context.Context, q querier, w warehouse, id uuid.UUID) (api.Placement, error) {
	found, err := readPlacements(ctx, q, w, "p.id = $2", id)
	if err != nil {
		return api.Placement{}, err
	}
	return found[0], nil
}

// modeAt returns the stock mode that applies at a location.
func modeAt(ctx context.Context, tx pgx.Tx, w warehouse, locationID uuid.UUID) (api.StockMode, error) {
	var columnID uuid.UUID
	err := tx.QueryRow(ctx, "SELECT column_id FROM locations WHERE id = $1", locationID).Scan(&columnID)
	mode, _ := w.stockRulesAt(columnID)
	return mode, err
}

var errNoUnits = invalid(api.FieldError{Field: "quantity", Code: "no_units"})

func (s *server) PlaceStock(w http.ResponseWriter, r *http.Request, params api.PlaceStockParams) {
	var body api.PlaceStockRequest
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
		var known bool
		err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM skus WHERE id = $1 AND warehouse_id = $2)", body.SkuId, wh.id).Scan(&known)
		if err != nil {
			return nil, err
		}
		if !known {
			return nil, errNotFound
		}
		if err := lockLocations(ctx, tx, wh.id, body.LocationId); err != nil {
			return nil, err
		}
		mode, err := modeAt(ctx, tx, wh, body.LocationId)
		if err != nil {
			return nil, err
		}
		if body.Quantity == nil && mode == api.Fixed {
			return nil, conflict("quantity_required")
		}
		id, err := ensurePlacement(ctx, tx, wh.id, body.SkuId, body.LocationId)
		if err != nil {
			return nil, err
		}
		locked, err := lockPlacements(ctx, tx, id)
		if err != nil {
			return nil, err
		}
		p := locked[id]

		change := stockChange{present: true, reason: api.StockMovementReasonPlaced, note: body.Note}
		if p.state.Present {
			change.quantity = p.state.Quantity
		}
		if body.Quantity != nil {
			placed := quantityOf(*body.Quantity)
			if placed.TotalUnits == 0 {
				return nil, errNoUnits
			}
			if left := p.left(); p.state.Present && left != nil {
				placed = addQuantity(*left, placed, 1)
			}
			change.quantity, change.entered = &placed, true
		}
		if err := applyChange(ctx, tx, p, change); err != nil {
			return nil, err
		}
		return readPlacement(ctx, tx, wh, id)
	})
}

// findPlacement returns the SKU and location of a placement, which never change.
func findPlacement(ctx context.Context, tx pgx.Tx, warehouseID, id uuid.UUID) (skuID, locationID uuid.UUID, err error) {
	err = tx.QueryRow(ctx, "SELECT sku_id, location_id FROM placements WHERE id = $1 AND warehouse_id = $2", id, warehouseID).
		Scan(&skuID, &locationID)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotFound
	}
	return skuID, locationID, err
}

func (s *server) MoveStock(w http.ResponseWriter, r *http.Request, placementID uuid.UUID, params api.MoveStockParams) {
	var body api.MoveRequest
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
		skuID, fromID, err := findPlacement(ctx, tx, wh.id, placementID)
		if err != nil {
			return nil, err
		}
		if fromID == body.ToLocationId {
			return nil, invalid(api.FieldError{Field: "toLocationId", Code: "same_location"})
		}
		if err := lockLocations(ctx, tx, wh.id, body.ToLocationId, fromID); err != nil {
			return nil, err
		}
		toID, err := ensurePlacement(ctx, tx, wh.id, skuID, body.ToLocationId)
		if err != nil {
			return nil, err
		}
		locked, err := lockPlacements(ctx, tx, placementID, toID)
		if err != nil {
			return nil, err
		}
		from, to := locked[placementID], locked[toID]
		if !from.state.Present {
			return nil, errNotFound // it left, perhaps by a move at the same moment
		}
		mode, err := modeAt(ctx, tx, wh, fromID)
		if err != nil {
			return nil, err
		}

		out, moved, err := planMove(mode, from, body.Quantity)
		if err != nil {
			return nil, err
		}
		in := stockChange{present: true, quantity: moved, reason: api.StockMovementReasonMovedIn}
		if to.state.Present {
			in.quantity = nil // unknown, unless both are known
			if left := to.left(); left != nil && moved != nil {
				sum := addQuantity(*left, *moved, 1)
				in.quantity, in.entered = &sum, true
			}
		}
		if moved != nil {
			out.units, in.units = &moved.TotalUnits, &moved.TotalUnits
		}
		out.note, in.note = body.Note, body.Note
		if err := applyChange(ctx, tx, from, out); err != nil {
			return nil, err
		}
		if err := applyChange(ctx, tx, to, in); err != nil {
			return nil, err
		}

		var result api.MoveResult
		if result.To, err = readPlacement(ctx, tx, wh, toID); err != nil {
			return nil, err
		}
		if out.present {
			left, err := readPlacement(ctx, tx, wh, placementID)
			if err != nil {
				return nil, err
			}
			result.From = &left
		}
		return result, nil
	})
}

// planMove returns what happens at the source, and the quantity that moves, nil when unknown.
func planMove(mode api.StockMode, from placement, asked *api.QuantityInput) (out stockChange, moved *api.StockQuantity, err error) {
	out.reason = api.StockMovementReasonMovedOut
	recorded := from.left()
	if asked == nil {
		if from.reservedUnits > 0 {
			return out, nil, conflict("stock_reserved")
		}
		return out, recorded, nil
	}
	quantity := quantityOf(*asked)
	if quantity.TotalUnits == 0 {
		return out, nil, errNoUnits
	}
	enough := false
	var left api.StockQuantity
	if recorded != nil {
		left, enough = takeQuantity(*recorded, quantity)
		// The same total in another mix, such as 24 loose from 2 boxes of 12, is also everything.
		if !enough && mode == api.Volatile && quantity.TotalUnits == recorded.TotalUnits {
			left, enough = emptyQuantity(), true
		}
	}
	switch {
	case enough:
		if left.TotalUnits < from.reservedUnits {
			return out, nil, conflict("stock_reserved")
		}
		out.present, out.quantity, out.entered = left.TotalUnits > 0, &left, true
	case mode == api.Fixed:
		return out, nil, conflict("insufficient_stock")
	default:
		// More than was recorded, or nothing was: some may be left, but nobody knows how much.
		out.present = true
	}
	return out, &quantity, nil
}

func (s *server) CorrectPlacement(w http.ResponseWriter, r *http.Request, placementID uuid.UUID, params api.CorrectPlacementParams) {
	var body api.CorrectionRequest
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
		_, locationID, err := findPlacement(ctx, tx, wh.id, placementID)
		if err != nil {
			return nil, err
		}
		if err := lockLocations(ctx, tx, wh.id, locationID); err != nil {
			return nil, err
		}
		locked, err := lockPlacements(ctx, tx, placementID)
		if err != nil {
			return nil, err
		}
		p := locked[placementID]
		if p.version != body.Version {
			return nil, conflict("version_conflict")
		}
		if !p.state.Present {
			return nil, errNotFound
		}

		change := stockChange{
			present: true, entered: true, clearMissing: true, reason: api.StockMovementReasonCorrected, note: &body.Reason,
		}
		if body.Quantity == nil {
			mode, err := modeAt(ctx, tx, wh, locationID)
			if err != nil {
				return nil, err
			}
			if mode == api.Fixed {
				return nil, conflict("quantity_required")
			}
		} else {
			counted := quantityOf(*body.Quantity)
			if counted.TotalUnits < p.reservedUnits {
				if body.ReleaseReservations == nil || !*body.ReleaseReservations {
					return nil, conflict("stock_reserved")
				}
				if err := trimToStock(ctx, tx, p.id, counted.TotalUnits); err != nil {
					return nil, err
				}
			}
			change.quantity = &counted
			change.present = counted.TotalUnits > 0
			change.notSeen = !change.present
		}
		if err := applyChange(ctx, tx, p, change); err != nil {
			return nil, err
		}
		return readPlacement(ctx, tx, wh, placementID)
	})
}

func (s *server) ListReportedPlacements(w http.ResponseWriter, r *http.Request, params api.ListReportedPlacementsParams) {
	limit := pageLimit(params.Limit)
	after, err := decodeIDCursor(params.Cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	list, err := readPlacements(r.Context(), s.db, wh, `p.id IN (
		SELECT id FROM placements WHERE warehouse_id = $1 AND reported_missing_at IS NOT NULL AND ($2::uuid IS NULL OR id > $2)
		ORDER BY id LIMIT $3)`, after, limit+1)
	if err != nil {
		writeError(w, r, err)
		return
	}
	slices.SortFunc(list, func(a, b api.Placement) int { return bytes.Compare(a.Id[:], b.Id[:]) })
	items, next := cutPage(list, limit, func(p api.Placement) string { return p.Id.String() })
	writeJSON(w, http.StatusOK, api.PlacementPage{Items: items, NextCursor: next})
}

func (s *server) ListStockMovements(w http.ResponseWriter, r *http.Request, params api.ListStockMovementsParams) {
	limit := pageLimit(params.Limit)
	before, err := decodeIDCursor(params.Cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	rows, _ := s.db.Query(r.Context(), `
		SELECT m.id, m.occurred_at, m.user_id, u.display_name, m.sku_id, s.code, m.location_id, m.location_code,
			m.before, m.after, m.units, m.reason, m.note, m.order_id
		FROM stock_movements m JOIN users u ON u.id = m.user_id JOIN skus s ON s.id = m.sku_id
		WHERE m.warehouse_id = $1
			AND ($2::uuid IS NULL OR m.sku_id = $2) AND ($3::uuid IS NULL OR m.location_id = $3)
			AND ($4::uuid IS NULL OR m.user_id = $4)
			AND ($5::timestamptz IS NULL OR m.occurred_at >= $5) AND ($6::timestamptz IS NULL OR m.occurred_at < $6)
			AND ($7::uuid IS NULL OR m.id < $7)
		ORDER BY m.id DESC LIMIT $8`,
		currentSession(r.Context()).user.Warehouse.Id, params.SkuId, params.LocationId, params.UserId, params.From, params.To,
		before, limit+1)
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (m api.StockMovement, err error) {
		err = row.Scan(&m.Id, &m.OccurredAt, &m.UserId, &m.UserName, &m.SkuId, &m.SkuCode, &m.LocationId, &m.LocationCode,
			&m.Before, &m.After, &m.Units, &m.Reason, &m.Note, &m.OrderId)
		return m, err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	items, next := cutPage(list, limit, func(m api.StockMovement) string { return m.Id.String() })
	writeJSON(w, http.StatusOK, api.StockMovementPage{Items: items, NextCursor: next})
}
