package server

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// hold reserves units at a placement for a new order that somebody else is picking.
func hold(t *testing.T, placement uuid.UUID, units int) {
	t.Helper()
	id := insert(t, insertOrder, "held")
	line := insert(t, `INSERT INTO order_lines (order_id, sku_code, sku_id, ordered_units)
		SELECT $1, s.code, s.id, $3 FROM placements p JOIN skus s ON s.id = p.sku_id WHERE p.id = $2`, id, placement, units)
	execOwner(t, "INSERT INTO picking_sessions (order_id, picker_id, expires_at) VALUES ($1, $2, now() + interval '1 hour')",
		id, addUser(t, api.Staff).Id)
	execOwner(t, "INSERT INTO reservations VALUES ($1, $2, $3, $4)", id, line, placement, units)
}

// fixedTest is a warehouse in fixed mode. Column A01 has two levels, and A02, walked to later, has one.
type fixedTest struct {
	*testing.T
	admin, staff     string
	low, high, other uuid.UUID
	sku              uuid.UUID
}

func newFixedTest(t *testing.T) (f fixedTest) {
	t.Helper()
	resetWarehouse(t)
	f.T = t
	f.admin = adminToken(t)
	f.staff = signIn(t, addUser(t, api.Staff).Username)
	setMode(t, f.admin, "fixed")
	levels := newColumn(t, f.admin, "A01", 2).Levels
	f.low, f.high = levels[0].Id, levels[1].Id
	f.other = decode[api.Column](t, createColumn(f.admin, uuid.NewString(), strings.Replace(columnBody("A02", 1), `"yMm":`, `"yMm":9`, 1)), 201).Levels[0].Id
	f.sku = addSku(t, "SKU001")
	return f
}

func (f fixedTest) do(token string, order uuid.UUID, command, body string) api.OrderDetail {
	f.Helper()
	return decode[api.OrderDetail](f.T, orderCommand(token, order, command, body), 200)
}

func (f fixedTest) report(order uuid.UUID, line api.OrderLine, from uuid.UUID, found string) *httptest.ResponseRecorder {
	if found != "" {
		found = fmt.Sprintf(`,"foundAtLocationId":%q`, found)
	}
	return orderCommand(f.staff, order, "not-found-reports", fmt.Sprintf(`{"lineId":%q,"locationId":%q%s}`, line.Id, from, found))
}

// stock shows what is at a location, such as "1x12 +2 =14, 3 reserved".
func (f fixedTest) stock(location uuid.UUID) string {
	f.Helper()
	var list []string
	for _, p := range decode[api.LocationContents](f.T, call("GET", "/locations/"+location.String(), f.admin, ""), 200).Placements {
		s := fmt.Sprintf("%s, %d reserved", show(p.Quantity), p.ReservedUnits)
		if p.ReportedMissingAt != nil {
			s += ", missing"
		}
		list = append(list, s)
	}
	return strings.Join(list, "; ")
}

func (f fixedTest) missing() (list []uuid.UUID) {
	f.Helper()
	cursor := ""
	for {
		page := decode[api.PlacementPage](f.T, call("GET", "/placements/reported-missing?limit=1"+cursor, f.admin, ""), 200)
		for _, p := range page.Items {
			list = append(list, p.Location.Id)
		}
		if page.NextCursor == nil {
			return list
		}
		cursor = "&cursor=" + *page.NextCursor
	}
}

func TestAllocate(t *testing.T) {
	for _, test := range []struct {
		name, free string // level:units
		units      int
		want       string
	}{
		{"one place covers it", "1:2 1:5", 3, "0 3"},                   // AC-3
		{"the largest first", "1:2 1:5", 6, "1 5"},                     // AC-4
		{"the lowest level that covers it", "3:9 2:4 1:3", 4, "0 4 0"}, // not the largest
		{"as few places as possible", "1:1 1:4 1:2 1:5", 9, "0 4 0 5"},
		{"not enough", "1:2 1:0", 3, "2 0"}, // AC-6
		{"nothing to take", "1:2", 0, "0"},
	} {
		var places []seenAt
		for i, place := range strings.Fields(test.free) {
			p := seenAt{placementID: uuid.New(), x: i}
			if _, err := fmt.Sscanf(place, "%d:%d", &p.Location.Level, &p.free); err != nil {
				t.Fatal(err)
			}
			places = append(places, p)
		}
		chosen := allocate(places, test.units)
		var got []string
		for _, p := range places {
			got = append(got, fmt.Sprint(chosen[p.placementID]))
		}
		wantText(t, test.name, strings.Join(got, " "), test.want)
	}
}

func TestPickInFixedMode(t *testing.T) {
	f := newFixedTest(t)
	place(t, f.admin, f.sku, f.low, quantity("1x12", 2))
	place(t, f.admin, f.sku, f.other, quantity("", 20))
	id := addOrder(t, "1001", "SKU001 30", "SKU999 1")

	d := order(t, f.staff, id)
	wantText(t, "preview", tasks(d), "SKU001 10 A01-1, SKU001 20 A02-1") // in walking order
	wantText(t, "stock", f.stock(f.low), "1x12 +2 =14, 0 reserved")
	n := lineOf(t, started(t, f.staff, id), "SKU001")
	wantText(t, "stock once started", f.stock(f.low), "1x12 +2 =14, 10 reserved")
	if n.MissingUnits != 0 || n.LocationUnknown || len(n.OtherLocations) != 0 {
		t.Errorf("line = %+v", n)
	}

	wantProblem(t, orderCommand(f.staff, id, "picks", at(n, nil, 1)), 400, "validation_failed")
	wantProblem(t, orderCommand(f.staff, id, "picks", at(n, &f.high, 1)), 409, "not_reserved_here")
	wantProblem(t, orderCommand(f.staff, id, "picks", at(n, &f.low, 11)), 409, "not_reserved_here")
	wantProblem(t, orderCommand(f.staff, id, "picks", at(n, &f.low, 31)), 409, "units_exceed_line")
	wantProblem(t, orderCommand(f.staff, id, "picking/complete", `{"acceptMissing":true}`), 409, "tasks_open")

	key := uuid.NewString()
	for range 2 { // AC-5 and AC-8
		d = decode[api.OrderDetail](t, post(f.staff, "/orders/"+id.String()+"/picks", key, at(n, &f.low, 3)), 200)
	}
	wantText(t, "stock after the pick", f.stock(f.low), "+11 =11, 7 reserved")
	wantText(t, "tasks", tasks(d), "SKU001 7 A01-1, SKU001 20 A02-1")
	m := movements(t, f.admin, "skuId="+f.sku.String())[0]
	if m.Reason != api.StockMovementReasonPicked || *m.Units != 3 || *m.OrderId != id || show(m.After.Quantity) != "+11 =11" {
		t.Errorf("history = %+v", m)
	}

	// The undo closes the box again.
	pick := lineOf(t, d, "SKU001").Picks[0]
	d = f.do(f.staff, id, "picks/"+pick.Id.String()+"/undo", "")
	wantText(t, "stock after the undo", f.stock(f.low), "1x12 +2 =14, 10 reserved")
	wantText(t, "tasks after the undo", tasks(d), "SKU001 10 A01-1, SKU001 20 A02-1")

	// Not when its loose units have gone since.
	d = f.do(f.staff, id, "picks", at(n, &f.low, 3))
	p := decode[api.LocationContents](t, call("GET", "/locations/"+f.low.String(), f.admin, ""), 200).Placements[0]
	decode[api.MoveResult](t, move(f.staff, p.Id, f.high, quantity("", 4)), 200)
	f.do(f.staff, id, "picks/"+lineOf(t, d, "SKU001").Picks[0].Id.String()+"/undo", "")
	wantText(t, "stock with loose units", f.stock(f.low), "+10 =10, 10 reserved")

	f.do(f.staff, id, "picks", at(n, &f.low, 10)) // everything that was there
	wantText(t, "empty place", f.stock(f.low), "")
	f.do(f.staff, id, "picks", at(n, &f.other, 20))
	wantProblem(t, orderCommand(f.staff, id, "picking/complete", `{"acceptMissing":false}`), 409, "units_missing") // SKU999
	d = f.do(f.staff, id, "picking/complete", `{"acceptMissing":true}`)
	wantText(t, "tasks of a picked order", tasks(d), "")
	if len(d.Lines) != 2 || d.Lines[0].SkuCode != "SKU001" {
		t.Errorf("lines = %+v", d.Lines)
	}
}

func TestShortageInFixedMode(t *testing.T) {
	f := newFixedTest(t)
	place(t, f.admin, f.sku, f.low, quantity("", 2))
	id := addOrder(t, "1001", "SKU001 3")
	n := started(t, f.staff, id).Lines[0]
	if n.MissingUnits != 1 || n.Tasks[0].Units != 2 { // AC-6
		t.Fatalf("line = %+v", n)
	}
	place(t, f.admin, f.sku, f.other, quantity("", 5))
	d := f.do(f.staff, id, "picking/reallocate", "")
	wantText(t, "tasks", tasks(d), "SKU001 2 A01-1, SKU001 1 A02-1")
	if d.Lines[0].MissingUnits != 0 {
		t.Errorf("line = %+v", d.Lines[0])
	}
	wantProblem(t, orderCommand(f.admin, id, "picking/reallocate", ""), 403, "not_session_owner")

	// A correction can take reserved units away. The order then lacks them.
	p := decode[api.LocationContents](t, call("GET", "/locations/"+f.low.String(), f.admin, ""), 200).Placements[0]
	wantProblem(t, correct(f.admin, p, quantity("", 1), ""), 409, "stock_reserved")
	decode[api.Placement](t, correct(f.admin, p, quantity("", 1), `,"releaseReservations":true`), 200)
	d = order(t, f.staff, id)
	wantText(t, "tasks after the correction", tasks(d), "SKU001 1 A01-1, SKU001 1 A02-1")
	if d.Lines[0].MissingUnits != 1 {
		t.Errorf("line = %+v", d.Lines[0])
	}
}

func TestReservationsEnd(t *testing.T) {
	f := newFixedTest(t)
	place(t, f.admin, f.sku, f.low, quantity("", 3))
	one, two := addOrder(t, "1001", "SKU001 2"), addOrder(t, "1002", "SKU001 2")

	// AC-7: at the same moment, one gets 2 and the other gets 1.
	start := func(token string, id uuid.UUID) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder { return orderCommand(token, id, "picking/start", "") }
	}
	missing := 0
	for _, w := range whileLocked(t, "SELECT FROM placements WHERE sku_id = $1 FOR UPDATE", f.sku, start(f.staff, one), start(f.admin, two)) {
		missing += decode[api.OrderDetail](t, w, 200).Lines[0].MissingUnits
	}
	if missing != 1 {
		t.Errorf("%d units missing in both orders, want 1", missing)
	}
	wantText(t, "both started", f.stock(f.low), "+3 =3, 3 reserved")

	f.do(f.staff, one, "picking/release", "")
	f.do(f.admin, two, "picking/reallocate", "")
	wantText(t, "one released", f.stock(f.low), "+3 =3, 2 reserved")
	execOwner(t, "UPDATE picking_sessions SET expires_at = now()")
	wantText(t, "expired", f.stock(f.low), "+3 =3, 0 reserved")
	if n := started(t, f.staff, one).Lines[0]; n.MissingUnits != 0 {
		t.Errorf("the units of an expired session are not free: %+v", n)
	}
	wantProblem(t, orderCommand(f.admin, two, "picks", at(order(t, f.admin, two).Lines[0], &f.low, 1)), 409, "session_expired")
	if n := started(t, f.admin, two).Lines[0]; n.MissingUnits != 1 {
		t.Errorf("after a new start: %+v", n)
	}
}

func TestReportNotFoundInFixedMode(t *testing.T) {
	f := newFixedTest(t)
	place(t, f.admin, f.sku, f.low, quantity("1x12", 0))
	place(t, f.admin, f.sku, f.high, quantity("", 3))
	id, waiting := addOrder(t, "1001", "SKU001 5"), addOrder(t, "1002", "SKU001 2")
	n := started(t, f.staff, id).Lines[0]
	started(t, f.admin, waiting)
	wantText(t, "both hold units there", f.stock(f.low), "1x12 +0 =12, 7 reserved")
	wantProblem(t, f.report(id, n, f.high, ""), 409, "not_reserved_here")

	d := decode[api.OrderDetail](t, f.report(id, n, f.low, ""), 200)
	wantText(t, "tasks", tasks(d), "SKU001 3 A01-2")
	wantText(t, "other locations", others(d.Lines[0]), "A01-1 false")
	if d.Lines[0].MissingUnits != 2 {
		t.Errorf("line = %+v", d.Lines[0])
	}
	wantText(t, "reported place", f.stock(f.low), "1x12 +0 =12, 0 reserved, missing")
	if n := order(t, f.admin, waiting).Lines[0]; n.MissingUnits != 2 {
		t.Errorf("the other order still goes there: %+v", n)
	}

	// Found somewhere else: the units that the order needs move there.
	d = decode[api.OrderDetail](t, f.report(id, n, f.high, f.other.String()), 200)
	wantText(t, "tasks", tasks(d), "SKU001 3 A02-1")
	wantText(t, "found place", f.stock(f.other), "+3 =3, 3 reserved")
	wantText(t, "place it left", f.stock(f.high), "")
	if got := f.missing(); len(got) != 1 || got[0] != f.low {
		t.Errorf("reported missing = %v, want only %s", got, f.low)
	}
	wantProblem(t, call("GET", "/placements/reported-missing", f.staff, ""), 403, "role_not_allowed")

	p := decode[api.LocationContents](t, call("GET", "/locations/"+f.low.String(), f.admin, ""), 200).Placements[0]
	decode[api.Placement](t, correct(f.admin, p, quantity("", 4), ""), 200)
	if got := f.missing(); got != nil {
		t.Errorf("still reported missing: %v", got)
	}
	wantText(t, "tasks after the correction", tasks(f.do(f.admin, waiting, "picking/reallocate", "")), "SKU001 2 A01-1")
}

// The ERP reduces an order, and cancels it, while it is being picked.
func TestImportEndsReservations(t *testing.T) {
	s := newSyncTest(t, nil)
	f := fixedTest{T: t, admin: s.admin}
	write := func(order string) {
		s.write(strings.Replace(twoProducts, "{", `{"orders":[{"erpId":"a","number":"1001",`+order+`}],`, 1))
		if run := s.sync(); run.Status != api.Succeeded {
			t.Fatalf("sync = %+v", run)
		}
	}
	setMode(t, s.admin, "fixed")
	levels := newColumn(t, s.admin, "A01", 2).Levels
	write(`"lines":[{"sku":"SKU001","units":9}]`)
	sku := decode[api.SkuPage](t, s.call("GET", "/skus?q=SKU001", ""), 200).Items[0].Id
	place(t, s.admin, sku, levels[0].Id, quantity("", 5))
	place(t, s.admin, sku, levels[1].Id, quantity("", 4))
	id := decode[api.OrderPage](t, s.call("GET", "/orders", ""), 200).Items[0].Id
	n := started(t, s.admin, id).Lines[0]
	f.do(s.admin, id, "picks", at(n, &levels[0].Id, 2))

	write(`"lines":[{"sku":"SKU001","units":6}]`)
	d := order(t, s.admin, id)
	wantText(t, "tasks", tasks(d), "SKU001 4 A01-2")
	wantText(t, "stock", f.stock(levels[0].Id), "+3 =3, 0 reserved")
	f.do(s.admin, id, "picks", at(n, &levels[1].Id, 1))
	write(`"lines":[{"sku":"SKU001","units":2}]`)
	d = order(t, s.admin, id)
	if n := d.Lines[0]; n.ReturnUnits != 1 || len(n.Tasks) != 0 {
		t.Fatalf("reduced: %+v", n)
	}
	// An undo gives back only what the line still needs, which is nothing.
	d = f.do(s.admin, id, "picks/"+d.Lines[0].Picks[1].Id.String()+"/undo", "")
	wantText(t, "tasks after the undo", tasks(d), "")
	wantText(t, "stock after the undo", f.stock(levels[1].Id), "+4 =4, 0 reserved")

	write(`"cancelled":true`)
	d = f.do(s.admin, id, "returns", at(n, &levels[1].Id, 2))
	wantText(t, "stock after the return", f.stock(levels[1].Id), "+6 =6, 0 reserved")
	if d.Order.ReturnsPending || d.Session != nil {
		t.Errorf("cancelled: %+v", d)
	}
}

// A pick can be undone after the mode changed. It goes back to the quantity it was taken from.
func TestUndoAfterChangeToVolatile(t *testing.T) {
	f := newFixedTest(t)
	place(t, f.admin, f.sku, f.low, quantity("1x12", 0))
	id := addOrder(t, "1001", "SKU001 12")
	d := f.do(f.staff, id, "picks", at(started(t, f.staff, id).Lines[0], &f.low, 12))
	wantText(t, "stock", f.stock(f.low), "")
	setMode(t, f.admin, "volatile")
	d = f.do(f.staff, id, "picks/"+d.Lines[0].Picks[0].Id.String()+"/undo", "")
	wantText(t, "tasks", tasks(d), "SKU001 12 A01-1")
	wantText(t, "stock after the undo", f.stock(f.low), "1x12 +0 =12, 0 reserved")
}
