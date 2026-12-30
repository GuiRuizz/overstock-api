package server

import (
	"context"
	"reflect"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// quantityOf adds up what a user entered. Boxes of the same size become one entry, smallest size first.
func quantityOf(in api.QuantityInput) api.StockQuantity {
	return addQuantity(emptyQuantity(), api.StockQuantity{Boxes: in.Boxes, LooseUnits: in.LooseUnits}, 1)
}

func emptyQuantity() api.StockQuantity {
	return api.StockQuantity{Boxes: []api.BoxCount{}}
}

// addQuantity returns a plus b times sign.
func addQuantity(a, b api.StockQuantity, sign int) api.StockQuantity {
	bySize := map[int]int{}
	for _, box := range a.Boxes {
		bySize[box.UnitsPerBox] += box.Count
	}
	for _, box := range b.Boxes {
		bySize[box.UnitsPerBox] += sign * box.Count
	}
	sum := emptyQuantity()
	sum.LooseUnits = a.LooseUnits + sign*b.LooseUnits
	sum.TotalUnits = sum.LooseUnits
	for size, n := range bySize {
		if n != 0 {
			sum.Boxes = append(sum.Boxes, api.BoxCount{UnitsPerBox: size, Count: n})
			sum.TotalUnits += size * n
		}
	}
	slices.SortFunc(sum.Boxes, func(x, y api.BoxCount) int { return x.UnitsPerBox - y.UnitsPerBox })
	return sum
}

// takeQuantity returns what is left. It is not enough if any box size, or the loose units, falls short.
func takeQuantity(from, taken api.StockQuantity) (left api.StockQuantity, enough bool) {
	left = addQuantity(from, taken, -1)
	enough = left.LooseUnits >= 0 && !slices.ContainsFunc(left.Boxes, func(b api.BoxCount) bool { return b.Count < 0 })
	return left, enough
}

// pickFrom takes units as a picker would: loose units first, then boxes opened one at a time, smallest
// size first (FR-17). It never goes below zero. Negative units are put back, as loose units.
func pickFrom(from api.StockQuantity, units int) api.StockQuantity {
	left := api.StockQuantity{LooseUnits: from.LooseUnits}
	for _, box := range from.Boxes {
		if short := units - left.LooseUnits; short > 0 {
			opened := min(box.Count, (short+box.UnitsPerBox-1)/box.UnitsPerBox)
			box.Count -= opened
			left.LooseUnits += opened * box.UnitsPerBox
		}
		left.Boxes = append(left.Boxes, box)
	}
	left.LooseUnits = max(left.LooseUnits-units, 0)
	return addQuantity(left, emptyQuantity(), 1)
}

// placement is a row that this transaction has locked. A SKU that has left has a quantity of zero.
type placement struct {
	id, skuID, locationID uuid.UUID
	state                 api.StockState
	reservedUnits         int
	// pickedUnits were taken since the quantity was recorded, in volatile mode.
	pickedUnits int
	lastSeenAt  time.Time
	version     int
}

// left is the quantity after the units picked since it was recorded. It is nil when that is unknown,
// and when it would be nothing although the SKU is still recorded there.
func (p placement) left() *api.StockQuantity {
	if p.state.Quantity == nil || p.pickedUnits == 0 {
		return p.state.Quantity
	}
	left := pickFrom(*p.state.Quantity, p.pickedUnits)
	if left.TotalUnits == 0 {
		return nil
	}
	return &left
}

// lockLocations locks the locations by ID and checks that they exist. Target must not be removed.
func lockLocations(ctx context.Context, tx pgx.Tx, warehouseID, target uuid.UUID, others ...uuid.UUID) error {
	ids := append(others, target)
	rows, _ := tx.Query(ctx, `
		SELECT id, removed_at IS NOT NULL FROM locations WHERE id = ANY($1) AND warehouse_id = $2 ORDER BY id FOR UPDATE`,
		ids, warehouseID)
	var id uuid.UUID
	var removed, targetRemoved bool
	tag, err := pgx.ForEachRow(rows, []any{&id, &removed}, func() error {
		targetRemoved = targetRemoved || (id == target && removed)
		return nil
	})
	if err != nil {
		return err
	}
	if int(tag.RowsAffected()) != len(ids) {
		return errNotFound
	}
	if targetRemoved {
		return conflict("location_removed")
	}
	return nil
}

// ensurePlacements makes the rows of SKUs at a location exist, empty if they are new. The location must be locked.
func ensurePlacements(ctx context.Context, tx pgx.Tx, warehouseID, locationID uuid.UUID, skuIDs ...uuid.UUID) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO placements (warehouse_id, sku_id, location_id, present, loose_units, total_units, quantity_recorded_at, last_seen_at)
		SELECT $1, unnest($3::uuid[]), $2, false, 0, 0, clock_timestamp(), clock_timestamp() ON CONFLICT (sku_id, location_id) DO NOTHING`,
		warehouseID, locationID, skuIDs)
	return err
}

func ensurePlacement(ctx context.Context, tx pgx.Tx, warehouseID, skuID, locationID uuid.UUID) (id uuid.UUID, err error) {
	if err := ensurePlacements(ctx, tx, warehouseID, locationID, skuID); err != nil {
		return id, err
	}
	err = tx.QueryRow(ctx, "SELECT id FROM placements WHERE sku_id = $1 AND location_id = $2", skuID, locationID).Scan(&id)
	return id, err
}

// lockPlacements locks the rows by ID and returns them by ID.
func lockPlacements(ctx context.Context, tx pgx.Tx, ids ...uuid.UUID) (map[uuid.UUID]placement, error) {
	if _, err := tx.Exec(ctx, "SELECT FROM placements WHERE id = ANY($1) ORDER BY id FOR UPDATE", ids); err != nil {
		return nil, err
	}
	// A second statement, because the first would show boxes as they were before it waited for the lock.
	rows, _ := tx.Query(ctx, `
		SELECT p.id, p.sku_id, p.location_id, p.present, `+reservedOfP+`, p.picked_units, p.last_seen_at, p.version, p.loose_units, p.total_units, `+boxesOfP+`
		FROM placements p WHERE p.id = ANY($1)`, ids)
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (p placement, err error) {
		var loose, total *int
		var boxes []api.BoxCount
		err = row.Scan(&p.id, &p.skuID, &p.locationID, &p.state.Present, &p.reservedUnits, &p.pickedUnits, &p.lastSeenAt, &p.version, &loose, &total, &boxes)
		p.state.Quantity = quantityFrom(boxes, loose, total)
		return p, err
	})
	locked := map[uuid.UUID]placement{}
	for _, p := range list {
		locked[p.id] = p
	}
	return locked, err
}

// boxesOfP selects the boxes of placement p as JSON, smallest size first.
const boxesOfP = `(
	SELECT coalesce(json_agg(json_build_object('unitsPerBox', b.units_per_box, 'count', b.boxes) ORDER BY b.units_per_box), '[]')
	FROM placement_boxes b WHERE b.placement_id = p.id)`

func quantityFrom(boxes []api.BoxCount, loose, total *int) *api.StockQuantity {
	if total == nil {
		return nil
	}
	return &api.StockQuantity{Boxes: boxes, LooseUnits: *loose, TotalUnits: *total}
}

// stockChange is what happens to one placement, and what the history says about it.
type stockChange struct {
	present bool
	// quantity is nil when unknown. It is ignored when the SKU is not present any more.
	quantity *api.StockQuantity
	// entered means that a user gave the quantity now, even if it is the same as before.
	entered bool
	// notSeen keeps the last-seen time.
	notSeen      bool
	clearMissing bool
	// markMissing reports that a picker did not find the SKU there, in fixed mode.
	markMissing bool
	// onlyIfChanged leaves the history alone when the SKU and quantity stay the same.
	onlyIfChanged bool
	reason        api.StockMovementReason
	units         *int
	note          *string
	orderID       *uuid.UUID
	// pickedUnits is added to the units taken since the quantity was recorded, unless that starts again.
	pickedUnits int
}

// applyChange is the only code that writes a placement and its history. The caller has locked the
// warehouse, the location and the placement, in that order.
func applyChange(ctx context.Context, tx pgx.Tx, p placement, c stockChange) error {
	after := api.StockState{Present: c.present, Quantity: c.quantity}
	if !c.present {
		empty := emptyQuantity()
		after.Quantity = &empty
	}
	changed := !reflect.DeepEqual(p.state, after)
	var loose, total *int
	if after.Quantity != nil {
		loose, total = &after.Quantity.LooseUnits, &after.Quantity.TotalUnits
	}
	_, err := tx.Exec(ctx, `
		UPDATE placements SET present = $2, loose_units = $3, total_units = $4,
			quantity_recorded_at = CASE WHEN $4::bigint IS NULL THEN NULL WHEN $5 THEN clock_timestamp() ELSE quantity_recorded_at END,
			last_seen_at = CASE WHEN $6 THEN last_seen_at ELSE clock_timestamp() END,
			picked_units = CASE WHEN $4::bigint IS NULL OR $5 THEN 0 ELSE picked_units + $8 END,
			reported_missing_at = CASE WHEN $7 THEN NULL WHEN $9 THEN clock_timestamp() ELSE reported_missing_at END,
			version = version + CASE WHEN $5 OR $7 OR $9 THEN 1 ELSE 0 END
		WHERE id = $1`,
		p.id, after.Present, loose, total, changed || c.entered, c.notSeen, c.clearMissing || !c.present, c.pickedUnits, c.markMissing)
	if err != nil {
		return err
	}
	if changed {
		if _, err := tx.Exec(ctx, "DELETE FROM placement_boxes WHERE placement_id = $1", p.id); err != nil {
			return err
		}
		if after.Quantity != nil {
			for _, box := range after.Quantity.Boxes {
				_, err := tx.Exec(ctx, "INSERT INTO placement_boxes (placement_id, units_per_box, boxes) VALUES ($1, $2, $3)",
					p.id, box.UnitsPerBox, box.Count)
				if err != nil {
					return err
				}
			}
		}
		if _, err := tx.Exec(ctx, "UPDATE locations SET version = version + 1 WHERE id = $1", p.locationID); err != nil {
			return err
		}
	}
	if c.onlyIfChanged && !changed {
		return nil
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO stock_movements (warehouse_id, user_id, sku_id, location_id, location_code, before, after, units, reason, note, order_id)
		SELECT l.warehouse_id, $2, $3, l.id, c.code || '-' || l.level, $4, $5, $6, $7, $8, $9
		FROM locations l JOIN columns c ON c.id = l.column_id WHERE l.id = $1`,
		p.locationID, currentSession(ctx).user.Id, p.skuID, historyState(p.state), historyState(after), c.units, c.reason, c.note, c.orderID)
	return err
}

// historyState leaves out the quantity of a SKU that is not there, as the contract says.
func historyState(s api.StockState) api.StockState {
	if !s.Present {
		s.Quantity = nil
	}
	return s
}
