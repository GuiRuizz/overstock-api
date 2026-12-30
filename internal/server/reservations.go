package server

import (
	"cmp"
	"context"
	"errors"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// reservedOfP selects the units of placement p that orders hold now.
const reservedOfP = `(
	SELECT coalesce(sum(r.units), 0)::bigint FROM reservations r JOIN picking_sessions v ON v.order_id = r.order_id
	WHERE r.placement_id = p.id AND v.expires_at > clock_timestamp())`

// allocate chooses where to take units from (FR-15) and takes them off what is free there: one place that
// has them all, the lowest level first, or else the places with the most units. It returns the units by
// placement, which are fewer than asked when there is not enough.
func allocate(places []seenAt, units int) map[uuid.UUID]int {
	chosen := map[uuid.UUID]int{}
	var free []*seenAt
	for i := range places {
		if places[i].free > 0 {
			free = append(free, &places[i])
		}
	}
	slices.SortFunc(free, func(a, b *seenAt) int {
		// Places that have everything are equally good, so only the level tells them apart.
		return cmp.Or(cmp.Compare(min(b.free, units), min(a.free, units)), cmp.Compare(a.Location.Level, b.Location.Level), compareWalk(a, b))
	})
	for _, place := range free {
		if units <= 0 {
			break
		}
		taken := min(place.free, units)
		chosen[place.placementID] = taken
		place.free -= taken
		units -= taken
	}
	return chosen
}

// readReservations returns the units that an order holds, by line and placement.
func readReservations(ctx context.Context, q querier, orderID uuid.UUID) (map[uuid.UUID]map[uuid.UUID]int, error) {
	held := map[uuid.UUID]map[uuid.UUID]int{}
	rows, _ := q.Query(ctx, "SELECT line_id, placement_id, units FROM reservations WHERE order_id = $1 AND units > 0", orderID)
	var lineID, placementID uuid.UUID
	var units int
	_, err := pgx.ForEachRow(rows, []any{&lineID, &placementID, &units}, func() error {
		if held[lineID] == nil {
			held[lineID] = map[uuid.UUID]int{}
		}
		held[lineID][placementID] = units
		return nil
	})
	return held, err
}

func sumUnits(byPlacement map[uuid.UUID]int) (sum int) {
	for _, units := range byPlacement {
		sum += units
	}
	return sum
}

// lockStock locks every placement of the order's SKUs, so that two orders cannot reserve the same units (AC-7).
func (p picking) lockStock(ctx context.Context) error {
	_, err := p.tx.Exec(ctx, `
		SELECT FROM placements WHERE sku_id IN (SELECT sku_id FROM order_lines WHERE order_id = $1) ORDER BY id FOR UPDATE`, p.orderID)
	return err
}

// reserve holds what the order still needs, as far as there is stock for it. It does nothing in volatile mode.
func (p picking) reserve(ctx context.Context) error {
	if p.wh.mode != api.Fixed {
		return nil
	}
	if err := p.lockStock(ctx); err != nil {
		return err
	}
	places, err := readPlaces(ctx, p.tx, p.wh, p.orderID)
	if err != nil {
		return err
	}
	held, err := readReservations(ctx, p.tx, p.orderID)
	if err != nil {
		return err
	}
	rows, _ := p.tx.Query(ctx, `
		SELECT id, sku_id, ordered_units, picked_units FROM order_lines
		WHERE order_id = $1 AND sku_id IS NOT NULL AND ordered_units > picked_units ORDER BY sku_code`, p.orderID)
	lines, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (n orderLine, err error) {
		err = row.Scan(&n.id, &n.skuID, &n.ordered, &n.picked)
		return n, err
	})
	if err != nil {
		return err
	}
	for _, n := range lines {
		for placementID, units := range allocate(places[*n.skuID], n.ordered-n.picked-sumUnits(held[n.id])) {
			if err := p.hold(ctx, n.id, placementID, units); err != nil {
				return err
			}
		}
	}
	return nil
}

// hold adds units to what a line has reserved at a placement, which the caller has locked.
func (p picking) hold(ctx context.Context, lineID, placementID uuid.UUID, units int) error {
	_, err := p.tx.Exec(ctx, `
		INSERT INTO reservations AS r (order_id, line_id, placement_id, units) VALUES ($1, $2, $3, $4)
		ON CONFLICT (line_id, placement_id) DO UPDATE SET units = r.units + excluded.units`, p.orderID, lineID, placementID, units)
	return err
}

// takeReserved takes units that the line has reserved off the quantity at the location (FR-17).
func (p picking) takeReserved(ctx context.Context, line orderLine, body api.PickRequest) error {
	if body.LocationId == nil {
		return invalid(api.FieldError{Field: "locationId", Code: "required"})
	}
	if err := lockLocations(ctx, p.tx, p.wh.id, *body.LocationId); err != nil {
		return err
	}
	from, held, err := p.lockReserved(ctx, line, *body.LocationId)
	if err != nil {
		return err
	}
	if body.Units > held || body.Units > from.state.Quantity.TotalUnits {
		return conflict("not_reserved_here")
	}
	_, err = p.tx.Exec(ctx, "UPDATE reservations SET units = units - $3 WHERE line_id = $1 AND placement_id = $2", line.id, from.id, body.Units)
	if err != nil {
		return err
	}
	left := pickFrom(*from.state.Quantity, body.Units)
	err = applyChange(ctx, p.tx, from, stockChange{
		present: left.TotalUnits > 0, quantity: &left, reason: api.StockMovementReasonPicked, units: &body.Units, orderID: &p.orderID,
	})
	if err != nil {
		return err
	}
	if err := p.addPicked(ctx, line.id, body.Units); err != nil {
		return err
	}
	_, err = p.tx.Exec(ctx, `
		INSERT INTO picks (line_id, location_id, units, present_before, seen_before, seen_after, taken)
		SELECT $1, location_id, $3, true, $4, last_seen_at, $5 FROM placements WHERE id = $2`,
		line.id, from.id, body.Units, from.lastSeenAt, addQuantity(*from.state.Quantity, left, -1))
	return err
}

// lockReserved locks the stock of the order and returns the placement of the line at a location, with the
// units that the line holds there.
func (p picking) lockReserved(ctx context.Context, line orderLine, locationID uuid.UUID) (at placement, units int, err error) {
	if err := p.lockStock(ctx); err != nil {
		return at, 0, err
	}
	var id uuid.UUID
	err = p.tx.QueryRow(ctx, `
		SELECT p.id, r.units FROM placements p JOIN reservations r ON r.placement_id = p.id
		WHERE p.sku_id = $1 AND p.location_id = $2 AND r.line_id = $3 AND r.units > 0`, line.skuID, locationID, line.id).Scan(&id, &units)
	if errors.Is(err, pgx.ErrNoRows) {
		err = conflict("not_reserved_here")
	}
	if err != nil {
		return at, 0, err
	}
	locked, err := lockPlacements(ctx, p.tx, id)
	return locked[id], units, err
}

// putBack adds units to a placement that the caller has locked. Taken is what the pick took off it. Boxes
// that it opened are closed again if their units are still there. Otherwise all units go back as loose units.
func (p picking) putBack(ctx context.Context, to placement, units int, taken *api.StockQuantity, reason api.StockMovementReason) error {
	change := stockChange{present: true, reason: reason, units: &units, orderID: &p.orderID}
	if to.state.Quantity != nil {
		sum := pickFrom(*to.state.Quantity, -units)
		if taken != nil {
			if closed := addQuantity(*to.state.Quantity, *taken, 1); closed.LooseUnits >= 0 {
				sum = closed
			}
		}
		change.quantity = &sum
	}
	return applyChange(ctx, p.tx, to, change)
}

// reportReservedMissing marks the placement, so that no order is sent to it until an administrator corrects
// it (FR-19). The line gets its units from the place where they were found, or from others.
func (p picking) reportReservedMissing(ctx context.Context, line orderLine, body api.NotFoundReport) error {
	from, units, err := p.lockReserved(ctx, line, body.LocationId)
	if err != nil {
		return err
	}
	// Other orders have nothing to take there either. They see the units as missing and can look again.
	if _, err := p.tx.Exec(ctx, "UPDATE reservations SET units = 0 WHERE placement_id = $1", from.id); err != nil {
		return err
	}
	left := *from.state.Quantity
	if body.FoundAtLocationId != nil {
		left = pickFrom(left, units)
	}
	err = applyChange(ctx, p.tx, from, stockChange{
		present: left.TotalUnits > 0, quantity: &left, notSeen: true, markMissing: true,
		reason: api.StockMovementReasonNotFound, units: &units, orderID: &p.orderID,
	})
	if err != nil {
		return err
	}
	if body.FoundAtLocationId != nil {
		foundID, err := ensurePlacement(ctx, p.tx, p.wh.id, *line.skuID, *body.FoundAtLocationId)
		if err != nil {
			return err
		}
		locked, err := lockPlacements(ctx, p.tx, foundID)
		if err != nil {
			return err
		}
		if err := p.putBack(ctx, locked[foundID], units, nil, api.StockMovementReasonFound); err != nil {
			return err
		}
		if err := p.hold(ctx, line.id, foundID, units); err != nil {
			return err
		}
	}
	return p.reserve(ctx)
}

// trimToLines ends the reservations that lines do not need any more, after a change in the ERP.
func trimToLines(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		UPDATE reservations r SET units = greatest(k.needed - k.before, 0) FROM (
			SELECT h.line_id, h.placement_id, greatest(n.ordered_units - n.picked_units, 0) AS needed,
				(sum(h.units) OVER (PARTITION BY h.line_id ORDER BY h.units DESC, h.placement_id) - h.units)::bigint AS before
			FROM reservations h JOIN order_lines n ON n.id = h.line_id JOIN orders o ON o.id = n.order_id WHERE o.warehouse_id = $1
		) k
		WHERE k.line_id = r.line_id AND k.placement_id = r.placement_id AND r.units > greatest(k.needed - k.before, 0)`, warehouseID)
	return err
}

// trimToStock ends the reservations at a placement above the units that are left there. The orders that
// started first keep theirs.
func trimToStock(ctx context.Context, tx pgx.Tx, placementID uuid.UUID, total int) error {
	_, err := tx.Exec(ctx, `
		UPDATE reservations r SET units = greatest($2 - k.before, 0) FROM (
			SELECT h.line_id, (sum(h.units) OVER (ORDER BY v.started_at, h.line_id) - h.units)::bigint AS before
			FROM reservations h JOIN picking_sessions v ON v.order_id = h.order_id
			WHERE h.placement_id = $1 AND v.expires_at > clock_timestamp()
		) k
		WHERE r.placement_id = $1 AND k.line_id = r.line_id AND r.units > greatest($2 - k.before, 0)`, placementID, total)
	return err
}
