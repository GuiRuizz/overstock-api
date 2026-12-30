package server

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// sessionLength is how long an order stays with its picker after the last change (FR-20).
const sessionLength = 2 * time.Hour

// picking is an order that this transaction has locked, for one command.
type picking struct {
	tx      pgx.Tx
	wh      warehouse
	orderID uuid.UUID
	status  api.OrderStatus // open, picked or cancelled
	picker  *uuid.UUID      // nil when nobody is picking the order
	userID  uuid.UUID
}

// changeOrder runs a command on an order and answers with the order as it is afterwards.
func (s *server) changeOrder(w http.ResponseWriter, r *http.Request, id, key uuid.UUID, body any,
	change func(context.Context, picking) error,
) {
	if body != nil {
		if err := readJSON(r, body); err != nil {
			writeError(w, r, err)
			return
		}
	}
	requestHash, err := hashRequest(r, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, key, requestHash, http.StatusOK, func(ctx context.Context, tx pgx.Tx) (any, error) {
		userID := currentSession(ctx).user.Id
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR SHARE")
		if err != nil {
			return nil, err
		}
		p := picking{tx: tx, wh: wh, orderID: id, userID: userID}
		err = tx.QueryRow(ctx, "SELECT status FROM orders WHERE id = $1 AND warehouse_id = $2 FOR UPDATE", id, wh.id).Scan(&p.status)
		if errors.Is(err, pgx.ErrNoRows) {
			err = errNotFound
		}
		if err != nil {
			return nil, err
		}
		// A second statement, because the first would not show a session that began while it waited.
		err = tx.QueryRow(ctx, `
			SELECT (SELECT picker_id FROM picking_sessions WHERE order_id = $1 AND expires_at > clock_timestamp())`, id).Scan(&p.picker)
		if err != nil {
			return nil, err
		}
		if err := change(ctx, p); err != nil {
			return nil, err
		}
		// Not one that has expired, because others may have reserved its units since.
		_, err = tx.Exec(ctx, `
			UPDATE picking_sessions SET expires_at = clock_timestamp() + $3::interval
			WHERE order_id = $1 AND picker_id = $2 AND expires_at > clock_timestamp()`,
			id, userID, sessionLength)
		if err != nil {
			return nil, err
		}
		return readOrder(ctx, tx, wh, id)
	})
}

// checkPicker makes sure that the user is picking the order now.
func (p picking) checkPicker() error {
	switch {
	case p.status == api.OrderStatusCancelled:
		return conflict("order_cancelled")
	case p.status == api.OrderStatusPicked:
		return conflict("order_completed")
	case p.picker == nil:
		return conflict("session_expired")
	case *p.picker != p.userID:
		return problemError{Status: http.StatusForbidden, Code: "not_session_owner"}
	}
	return nil
}

type orderLine struct {
	id              uuid.UUID
	skuID           *uuid.UUID
	ordered, picked int
}

// line returns a line of the order. The lock on the order protects its lines too.
func (p picking) line(ctx context.Context, id uuid.UUID) (n orderLine, err error) {
	err = p.tx.QueryRow(ctx, "SELECT id, sku_id, ordered_units, picked_units FROM order_lines WHERE id = $1 AND order_id = $2", id, p.orderID).
		Scan(&n.id, &n.skuID, &n.ordered, &n.picked)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errNotFound
	}
	if err == nil && n.skuID == nil {
		err = invalid(api.FieldError{Field: "lineId", Code: "unresolved"})
	}
	return n, err
}

func (p picking) addPicked(ctx context.Context, lineID uuid.UUID, units int) error {
	_, err := p.tx.Exec(ctx, "UPDATE order_lines SET picked_units = picked_units + $2 WHERE id = $1", lineID, units)
	return err
}

func (p picking) endSession(ctx context.Context) error {
	_, err := p.tx.Exec(ctx, "DELETE FROM picking_sessions WHERE order_id = $1", p.orderID)
	return err
}

// seen records that the SKU is at the location, and returns the placement as it was before.
func (p picking) seen(ctx context.Context, skuID, locationID uuid.UUID, change stockChange) (placement, error) {
	id, err := ensurePlacement(ctx, p.tx, p.wh.id, skuID, locationID)
	if err != nil {
		return placement{}, err
	}
	locked, err := lockPlacements(ctx, p.tx, id)
	if err != nil {
		return placement{}, err
	}
	before := locked[id]
	change.present, change.orderID = true, &p.orderID
	if before.state.Present {
		change.quantity = before.state.Quantity
	}
	return before, applyChange(ctx, p.tx, before, change)
}

func (s *server) StartPicking(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.StartPickingParams) {
	s.changeOrder(w, r, id, params.IdempotencyKey, nil, func(ctx context.Context, p picking) error {
		switch {
		case p.status != api.OrderStatusOpen:
			return conflict("order_not_open")
		case p.picker != nil && *p.picker != p.userID:
			return conflict("order_being_picked")
		case p.picker != nil:
			return nil
		}
		_, err := p.tx.Exec(ctx, `
			DELETE FROM picking_sessions WHERE (order_id = $1 OR picker_id = $2) AND expires_at <= clock_timestamp()`, id, p.userID)
		if err != nil {
			return err
		}
		// The update changes nothing. It makes PostgreSQL return the order that the picker already has,
		// even if another request started it at this moment.
		var current uuid.UUID
		err = p.tx.QueryRow(ctx, `
			INSERT INTO picking_sessions (order_id, picker_id, expires_at) VALUES ($1, $2, clock_timestamp() + $3::interval)
			ON CONFLICT (picker_id) DO UPDATE SET picker_id = excluded.picker_id RETURNING order_id`,
			id, p.userID, sessionLength).Scan(&current)
		if err == nil && current != id {
			err = problemError{Status: http.StatusConflict, Code: "picker_busy", OrderId: &current}
		}
		if err != nil {
			return err
		}
		return p.reserve(ctx)
	})
}

func (s *server) ReallocatePicking(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ReallocatePickingParams) {
	s.changeOrder(w, r, id, params.IdempotencyKey, nil, func(ctx context.Context, p picking) error {
		if err := p.checkPicker(); err != nil {
			return err
		}
		return p.reserve(ctx)
	})
}

func (s *server) ReleasePicking(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ReleasePickingParams) {
	s.changeOrder(w, r, id, params.IdempotencyKey, nil, func(ctx context.Context, p picking) error {
		err := p.checkPicker()
		if p.picker != nil && currentSession(ctx).user.Role == api.AccountAdmin {
			err = nil
		}
		if err != nil {
			return err
		}
		return p.endSession(ctx)
	})
}

func (s *server) CompletePicking(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.CompletePickingParams) {
	var body api.CompleteRequest
	s.changeOrder(w, r, id, params.IdempotencyKey, &body, func(ctx context.Context, p picking) error {
		if err := p.checkPicker(); err != nil {
			return err
		}
		var returns, missing, reserved bool
		err := p.tx.QueryRow(ctx, `
			SELECT coalesce(bool_or(picked_units > ordered_units), false), coalesce(bool_or(picked_units < ordered_units), false),
				EXISTS (SELECT FROM reservations WHERE order_id = $1 AND units > 0)
			FROM order_lines WHERE order_id = $1`, id).Scan(&returns, &missing, &reserved)
		switch {
		case err != nil:
			return err
		case returns:
			return conflict("returns_pending")
		case reserved:
			return conflict("tasks_open")
		case missing && !body.AcceptMissing:
			return conflict("units_missing")
		}
		if _, err := p.tx.Exec(ctx, "UPDATE orders SET status = 'picked' WHERE id = $1", id); err != nil {
			return err
		}
		return p.endSession(ctx)
	})
}

func (s *server) ConfirmPick(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ConfirmPickParams) {
	var body api.PickRequest
	s.changeOrder(w, r, id, params.IdempotencyKey, &body, func(ctx context.Context, p picking) error {
		if err := p.checkPicker(); err != nil {
			return err
		}
		line, err := p.line(ctx, body.LineId)
		if err != nil {
			return err
		}
		if body.Units > line.ordered-line.picked {
			return conflict("units_exceed_line")
		}
		if p.wh.mode == api.Fixed {
			return p.takeReserved(ctx, line, body)
		}
		if err := p.addPicked(ctx, line.id, body.Units); err != nil {
			return err
		}
		if body.LocationId == nil {
			_, err := p.tx.Exec(ctx, "INSERT INTO picks (line_id, units) VALUES ($1, $2)", line.id, body.Units)
			return err
		}
		if err := lockLocations(ctx, p.tx, p.wh.id, *body.LocationId); err != nil {
			return err
		}
		before, err := p.seen(ctx, *line.skuID, *body.LocationId,
			stockChange{reason: api.StockMovementReasonPicked, units: &body.Units, pickedUnits: body.Units})
		if err != nil {
			return err
		}
		_, err = p.tx.Exec(ctx, `
			INSERT INTO picks (line_id, location_id, units, present_before, seen_before, seen_after)
			SELECT $1, location_id, $3, $4, $5, last_seen_at FROM placements WHERE id = $2`,
			line.id, before.id, body.Units, before.state.Present, before.lastSeenAt)
		return err
	})
}

func (s *server) UndoPick(w http.ResponseWriter, r *http.Request, id, pickID uuid.UUID, params api.UndoPickParams) {
	s.changeOrder(w, r, id, params.IdempotencyKey, nil, func(ctx context.Context, p picking) error {
		if err := p.checkPicker(); err != nil {
			return err
		}
		var units, picked int
		var lineID uuid.UUID
		var undone bool
		var placementID *uuid.UUID
		var presentBefore *bool
		var seenBefore, seenAfter *time.Time
		var ordered int
		var taken *api.StockQuantity
		err := p.tx.QueryRow(ctx, `
			SELECT k.units, k.line_id, n.picked_units, k.undone_at IS NOT NULL, k.present_before, k.seen_before, k.seen_after, p.id,
				n.ordered_units, k.taken
			FROM picks k JOIN order_lines n ON n.id = k.line_id
				LEFT JOIN placements p ON p.sku_id = n.sku_id AND p.location_id = k.location_id
			WHERE k.id = $1 AND n.order_id = $2`, pickID, id).
			Scan(&units, &lineID, &picked, &undone, &presentBefore, &seenBefore, &seenAfter, &placementID, &ordered, &taken)
		if errors.Is(err, pgx.ErrNoRows) {
			err = errNotFound
		}
		if err == nil && (undone || units > picked) {
			err = conflict("pick_already_undone") // or the units went back to a shelf
		}
		if err != nil {
			return err
		}
		if _, err := p.tx.Exec(ctx, "UPDATE picks SET undone_at = clock_timestamp() WHERE id = $1", pickID); err != nil {
			return err
		}
		if err := p.addPicked(ctx, lineID, -units); err != nil || placementID == nil {
			return err
		}

		_, locationID, err := findPlacement(ctx, p.tx, p.wh.id, *placementID)
		if err != nil {
			return err
		}
		if err := lockLocations(ctx, p.tx, p.wh.id, locationID); err != nil {
			return err
		}
		locked, err := lockPlacements(ctx, p.tx, *placementID)
		if err != nil {
			return err
		}
		at := locked[*placementID]
		// A pick from before the change to fixed mode was taken off the quantity then. One from before the
		// change to volatile mode was taken off when it was made.
		if p.wh.mode == api.Fixed || taken != nil {
			if err := p.putBack(ctx, at, units, taken, api.StockMovementReasonPickUndone); err != nil || p.wh.mode != api.Fixed {
				return err
			}
			held, err := readReservations(ctx, p.tx, id)
			if err != nil {
				return err
			}
			// Less than was picked if the ERP reduced the line.
			if again := min(units, ordered-picked+units-sumUnits(held[lineID])); again > 0 {
				return p.hold(ctx, lineID, at.id, again)
			}
			return nil
		}
		// Seen there again since, such as by a count, means that the record does not rest on this pick.
		restore := at.lastSeenAt.Equal(*seenAfter)
		err = applyChange(ctx, p.tx, at, stockChange{
			present: at.state.Present && (*presentBefore || !restore), quantity: at.state.Quantity, notSeen: true,
			reason: api.StockMovementReasonPickUndone, units: &units, pickedUnits: -units, orderID: &p.orderID,
		})
		if err != nil || !restore {
			return err
		}
		_, err = p.tx.Exec(ctx, "UPDATE placements SET last_seen_at = $2 WHERE id = $1", at.id, seenBefore)
		return err
	})
}

func (s *server) ReportItemNotFound(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ReportItemNotFoundParams) {
	var body api.NotFoundReport
	s.changeOrder(w, r, id, params.IdempotencyKey, &body, func(ctx context.Context, p picking) error {
		if err := p.checkPicker(); err != nil {
			return err
		}
		line, err := p.line(ctx, body.LineId)
		if err != nil {
			return err
		}
		if body.FoundAtLocationId == nil {
			err = lockLocations(ctx, p.tx, p.wh.id, body.LocationId)
		} else if *body.FoundAtLocationId == body.LocationId {
			err = invalid(api.FieldError{Field: "foundAtLocationId", Code: "same_location"})
		} else {
			err = lockLocations(ctx, p.tx, p.wh.id, *body.FoundAtLocationId, body.LocationId)
		}
		if err != nil {
			return err
		}
		if p.wh.mode == api.Fixed {
			return p.reportReservedMissing(ctx, line, body)
		}
		ids := make([]uuid.UUID, 0, 2)
		if body.FoundAtLocationId != nil {
			foundID, err := ensurePlacement(ctx, p.tx, p.wh.id, *line.skuID, *body.FoundAtLocationId)
			if err != nil {
				return err
			}
			ids = append(ids, foundID)
		}
		var missingID uuid.UUID
		err = p.tx.QueryRow(ctx, "SELECT id FROM placements WHERE sku_id = $1 AND location_id = $2 AND present", line.skuID, body.LocationId).
			Scan(&missingID)
		if errors.Is(err, pgx.ErrNoRows) {
			err = conflict("not_recorded_here")
		}
		if err != nil {
			return err
		}
		// Both at once, so that they are locked in the usual order.
		locked, err := lockPlacements(ctx, p.tx, append(ids, missingID)...)
		if err != nil {
			return err
		}
		err = applyChange(ctx, p.tx, locked[missingID],
			stockChange{notSeen: true, reason: api.StockMovementReasonNotFound, orderID: &p.orderID})
		if err != nil || body.FoundAtLocationId == nil {
			return err
		}
		_, err = p.seen(ctx, *line.skuID, *body.FoundAtLocationId, stockChange{reason: api.StockMovementReasonFound})
		return err
	})
}

// ReturnPickedUnits needs no session, because the order may be cancelled and anyone can put units back.
func (s *server) ReturnPickedUnits(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ReturnPickedUnitsParams) {
	var body api.ReturnRequest
	s.changeOrder(w, r, id, params.IdempotencyKey, &body, func(ctx context.Context, p picking) error {
		line, err := p.line(ctx, body.LineId)
		if err != nil {
			return err
		}
		if p.status == api.OrderStatusPicked || body.Units > line.picked-line.ordered {
			return conflict("units_exceed_return")
		}
		if err := p.addPicked(ctx, line.id, -body.Units); err != nil {
			return err
		}
		if err := lockLocations(ctx, p.tx, p.wh.id, body.LocationId); err != nil {
			return err
		}
		if p.wh.mode == api.Fixed {
			id, err := ensurePlacement(ctx, p.tx, p.wh.id, *line.skuID, body.LocationId)
			if err != nil {
				return err
			}
			locked, err := lockPlacements(ctx, p.tx, id)
			if err != nil {
				return err
			}
			return p.putBack(ctx, locked[id], body.Units, nil, api.StockMovementReasonReturned)
		}
		_, err = p.seen(ctx, *line.skuID, body.LocationId,
			stockChange{reason: api.StockMovementReasonReturned, units: &body.Units, pickedUnits: -body.Units})
		return err
	})
}
