package server

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// seenBefore is how many places where a SKU is not recorded any more are offered as places to look.
const seenBefore = 5

// readOrders returns the orders that match a condition on o. $1 is the warehouse, and args start at $2.
func readOrders(ctx context.Context, q querier, warehouseID uuid.UUID, condition string, args ...any) ([]api.OrderSummary, error) {
	rows, _ := q.Query(ctx, `
		SELECT * FROM (
			SELECT o.id, o.number, CASE WHEN o.status = 'open' AND `+beingPicked+` THEN 'picking' ELSE o.status END AS status,
				o.status <> 'picked' AND EXISTS (SELECT FROM order_lines n WHERE n.order_id = o.id AND n.picked_units > n.ordered_units)
					AS returns_pending,
				(SELECT count(*) FROM order_lines n WHERE n.order_id = o.id AND `+lineCounts+`), o.imported_at
			FROM orders o WHERE o.warehouse_id = $1 AND `+condition, append([]any{warehouseID}, args...)...)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (o api.OrderSummary, err error) {
		err = row.Scan(&o.Id, &o.Number, &o.Status, &o.ReturnsPending, &o.LineCount, &o.ImportedAt)
		return o, err
	})
}

const (
	beingPicked = `EXISTS (SELECT FROM picking_sessions v WHERE v.order_id = o.id AND v.expires_at > clock_timestamp())`
	// A line that the ERP took out of the order counts only while something picked for it must go back.
	lineCounts = `(n.ordered_units > 0 OR n.picked_units > 0 OR o.status = 'cancelled')`
)

func (s *server) ListOrders(w http.ResponseWriter, r *http.Request, params api.ListOrdersParams) {
	limit := pageLimit(params.Limit)
	after, err := decodeIDCursor(params.Cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	// The first comparison repeats the one on f in terms of the stored status, which has an index.
	list, err := readOrders(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, `
			($2::text IS NULL OR o.status = CASE $2 WHEN 'picking' THEN 'open' ELSE $2 END)
			AND ($3::text IS NULL OR starts_with(o.number, $3)) AND ($4::uuid IS NULL OR o.id > $4)
		) f WHERE ($2 IS NULL OR f.status = $2) AND ($5::boolean IS NULL OR f.returns_pending = $5)
		ORDER BY f.id LIMIT $6`, params.Status, params.Number, after, params.ReturnsPending, limit+1)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items, next := cutPage(list, limit, func(o api.OrderSummary) string { return o.Id.String() })
	writeJSON(w, http.StatusOK, api.OrderPage{Items: items, NextCursor: next})
}

func (s *server) GetOrder(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	detail, err := readOrder(r.Context(), s.db, wh, id)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, detail)
}

// seenAt is a place where a SKU is or was, with its position in the room.
type seenAt struct {
	api.OtherLocation
	room uuid.UUID
	x, y int
	// In fixed mode, free is the units there that no order holds.
	placementID uuid.UUID
	free        int
}

// readOrder returns the order with what to take and from where. In fixed mode that is what the order holds
// while somebody picks it, and what it would hold otherwise.
func readOrder(ctx context.Context, q querier, w warehouse, id uuid.UUID) (d api.OrderDetail, err error) {
	found, err := readOrders(ctx, q, w.id, "o.id = $2) f", id)
	if err == nil && len(found) == 0 {
		err = errNotFound
	}
	if err != nil {
		return d, err
	}
	d.Order = found[0]
	if d.Order.Status == api.OrderStatusPicking {
		var session api.PickingSession
		err := q.QueryRow(ctx, `
			SELECT v.picker_id, u.display_name, v.started_at, v.expires_at
			FROM picking_sessions v JOIN users u ON u.id = v.picker_id WHERE v.order_id = $1`, id).
			Scan(&session.PickerId, &session.PickerName, &session.StartedAt, &session.ExpiresAt)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return d, err
		}
		if err == nil {
			d.Session = &session
		} else {
			d.Order.Status = api.OrderStatusOpen // it ended between the two reads
		}
	}

	rows, _ := q.Query(ctx, `
		SELECT n.id, n.sku_id, n.sku_code, s.name, s.photo_url, s.barcode, n.ordered_units, n.picked_units
		FROM order_lines n JOIN orders o ON o.id = n.order_id LEFT JOIN skus s ON s.id = n.sku_id
		WHERE n.order_id = $1 AND `+lineCounts+` ORDER BY n.sku_code`, id)
	d.Lines, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (n api.OrderLine, err error) {
		err = row.Scan(&n.Id, &n.SkuId, &n.SkuCode, &n.Name, &n.PhotoUrl, &n.Barcode, &n.OrderedUnits, &n.PickedUnits)
		return n, err
	})
	if err != nil {
		return d, err
	}
	places, err := readPlaces(ctx, q, w, id)
	if err != nil {
		return d, err
	}
	picks, err := readPicks(ctx, q, w, id)
	if err != nil {
		return d, err
	}
	var held map[uuid.UUID]map[uuid.UUID]int
	if w.mode == api.Fixed && d.Session != nil {
		if held, err = readReservations(ctx, q, id); err != nil {
			return d, err
		}
	}

	for i := range d.Lines {
		n := &d.Lines[i]
		left := max(n.OrderedUnits-n.PickedUnits, 0)
		n.Tasks, n.OtherLocations, n.Picks = []api.PickTask{}, []api.OtherLocation{}, []api.Pick{}
		if d.Order.Status != api.OrderStatusPicked {
			n.ReturnUnits = max(n.PickedUnits-n.OrderedUnits, 0)
		}
		if n.SkuId == nil {
			n.Unresolved, n.MissingUnits = true, left
			continue
		}
		var units map[uuid.UUID]int
		if w.mode == api.Fixed {
			if units = held[n.Id]; d.Order.Status == api.OrderStatusOpen {
				units = allocate(places[*n.SkuId], left)
			}
			n.MissingUnits = max(left-sumUnits(units), 0)
		}
		before := 0
		for _, place := range places[*n.SkuId] {
			switch {
			case units[place.placementID] > 0:
				n.Tasks = append(n.Tasks, api.PickTask{
					Location: place.Location, Units: units[place.placementID], LastSeenAt: place.LastSeenAt, PossiblyOutdated: place.PossiblyOutdated,
				})
			case w.mode != api.Fixed && place.RecordedNow && left > 0 && len(n.Tasks) == 0:
				n.Tasks = append(n.Tasks, api.PickTask{
					Location: place.Location, Units: left, LastSeenAt: place.LastSeenAt, PossiblyOutdated: place.PossiblyOutdated,
				})
			case place.RecordedNow:
				n.OtherLocations = append(n.OtherLocations, place.OtherLocation)
			case before < seenBefore:
				before++
				n.OtherLocations = append(n.OtherLocations, place.OtherLocation)
			}
		}
		slices.SortFunc(n.Tasks, func(a, b api.PickTask) int {
			return compareWalk(placeAt(places[*n.SkuId], a.Location.Id), placeAt(places[*n.SkuId], b.Location.Id))
		})
		n.LocationUnknown = w.mode != api.Fixed && left > 0 && len(n.Tasks) == 0
		for _, pick := range picks[n.Id] {
			// Units that went back to a shelf cannot be undone as well.
			if d.Order.Status != api.OrderStatusPicked && d.Order.Status != api.OrderStatusCancelled && pick.Units <= n.PickedUnits {
				n.Picks = append(n.Picks, pick)
			}
		}
	}
	first := map[uuid.UUID]*seenAt{}
	for _, n := range d.Lines {
		if n.SkuId != nil {
			first[n.Id] = firstPlace(w.mode, places[*n.SkuId], n.Tasks, picks[n.Id])
		}
	}
	slices.SortFunc(d.Lines, func(a, b api.OrderLine) int {
		return cmp.Or(compareWalk(first[a.Id], first[b.Id]), cmp.Compare(a.SkuCode, b.SkuCode))
	})
	return d, nil
}

// firstPlace is where to take the line from, also after it was picked, so that lines keep their order.
func firstPlace(mode api.StockMode, places []seenAt, tasks []api.PickTask, picks []api.Pick) (first *seenAt) {
	if mode != api.Fixed {
		if len(places) > 0 && places[0].RecordedNow {
			first = &places[0]
		}
		return first
	}
	closer := func(id uuid.UUID) {
		if place := placeAt(places, id); compareWalk(place, first) < 0 {
			first = place
		}
	}
	for _, task := range tasks {
		closer(task.Location.Id)
	}
	for _, pick := range picks {
		if pick.Location != nil {
			closer(pick.Location.Id)
		}
	}
	return first
}

func placeAt(places []seenAt, locationID uuid.UUID) *seenAt {
	i := slices.IndexFunc(places, func(p seenAt) bool { return p.Location.Id == locationID })
	if i < 0 {
		return nil
	}
	return &places[i]
}

// compareWalk puts places in walking order, as counts do: room by room, oldest first, and then by Y, then X, then code. Unknown places go last.
func compareWalk(a, b *seenAt) int {
	switch {
	case a == nil && b == nil:
		return 0
	case a == nil:
		return 1
	case b == nil:
		return -1
	}
	return cmp.Or(bytes.Compare(a.room[:], b.room[:]), cmp.Compare(a.y, b.y), cmp.Compare(a.x, b.x), cmp.Compare(a.Location.Code, b.Location.Code))
}

// readPlaces returns where each SKU of the order is recorded, then where it was before, each most
// recently seen first. A place where the SKU was reported missing is one where it was before.
func readPlaces(ctx context.Context, q querier, w warehouse, orderID uuid.UUID) (map[uuid.UUID][]seenAt, error) {
	now := time.Now()
	places := map[uuid.UUID][]seenAt{}
	rows, _ := q.Query(ctx, `
		SELECT p.sku_id, p.present AND p.reported_missing_at IS NULL AS recorded, p.id,
			CASE WHEN $2 AND p.present AND p.reported_missing_at IS NULL THEN greatest(p.total_units - `+reservedOfP+`, 0) ELSE 0 END,
			p.last_seen_at, l.id, c.id, c.code, l.level, c.room_id, c.x_mm, c.y_mm
		FROM placements p JOIN locations l ON l.id = p.location_id JOIN columns c ON c.id = l.column_id
		WHERE p.sku_id IN (SELECT n.sku_id FROM order_lines n WHERE n.order_id = $1) AND l.removed_at IS NULL
		ORDER BY recorded DESC, p.last_seen_at DESC, p.id`, orderID, w.mode == api.Fixed)
	var skuID, locationID, columnID uuid.UUID
	var columnCode string
	var level int
	var place seenAt
	_, err := pgx.ForEachRow(rows, []any{
		&skuID, &place.RecordedNow, &place.placementID, &place.free, &place.LastSeenAt, &locationID, &columnID, &columnCode, &level, &place.room, &place.x, &place.y,
	}, func() error {
		place.Location = w.locationRef(locationID, columnID, columnCode, level)
		place.PossiblyOutdated = w.possiblyOutdated(columnID, place.LastSeenAt, now)
		places[skuID] = append(places[skuID], place)
		return nil
	})
	return places, err
}

// readPicks returns the confirmations of an order that were not undone, by line.
func readPicks(ctx context.Context, q querier, w warehouse, orderID uuid.UUID) (map[uuid.UUID][]api.Pick, error) {
	picks := map[uuid.UUID][]api.Pick{}
	rows, _ := q.Query(ctx, `
		SELECT k.line_id, k.id, k.units, k.confirmed_at, l.id, c.id, c.code, l.level
		FROM picks k JOIN order_lines n ON n.id = k.line_id
			LEFT JOIN locations l ON l.id = k.location_id LEFT JOIN columns c ON c.id = l.column_id
		WHERE n.order_id = $1 AND k.undone_at IS NULL ORDER BY k.id`, orderID)
	var lineID uuid.UUID
	var pick api.Pick
	var locationID, columnID *uuid.UUID
	var columnCode *string
	var level *int
	_, err := pgx.ForEachRow(rows, []any{&lineID, &pick.Id, &pick.Units, &pick.ConfirmedAt, &locationID, &columnID, &columnCode, &level}, func() error {
		pick.Location = nil
		if locationID != nil {
			location := w.locationRef(*locationID, *columnID, *columnCode, *level)
			pick.Location = &location
		}
		picks[lineID] = append(picks[lineID], pick)
		return nil
	})
	return picks, err
}
