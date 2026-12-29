package server

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// addOrder creates an order with lines such as "SKU001 3". An unknown SKU gives an unresolved line.
func addOrder(t *testing.T, number string, lines ...string) uuid.UUID {
	t.Helper()
	id := insert(t, insertOrder, number)
	for _, line := range lines {
		sku, units, _ := strings.Cut(line, " ")
		execOwner(t, `INSERT INTO order_lines (order_id, sku_code, sku_id, ordered_units)
			VALUES ($1, $2, (SELECT id FROM skus WHERE code = $2), $3::text::bigint)`, id, sku, units)
	}
	return id
}

func order(t *testing.T, token string, id uuid.UUID) api.OrderDetail {
	t.Helper()
	return decode[api.OrderDetail](t, call("GET", "/orders/"+id.String(), token, ""), 200)
}

func orderCommand(token string, id uuid.UUID, command, body string) *httptest.ResponseRecorder {
	return post(token, "/orders/"+id.String()+"/"+command, uuid.NewString(), body)
}

func started(t *testing.T, token string, id uuid.UUID) api.OrderDetail {
	t.Helper()
	return decode[api.OrderDetail](t, orderCommand(token, id, "picking/start", ""), 200)
}

func lineOf(t *testing.T, d api.OrderDetail, sku string) api.OrderLine {
	t.Helper()
	for _, n := range d.Lines {
		if n.SkuCode == sku {
			return n
		}
	}
	t.Fatalf("no line for %s in %+v", sku, d.Lines)
	return api.OrderLine{}
}

// at is the body of a pick or a return. Without a location, the picker did not say where.
func at(line api.OrderLine, location *uuid.UUID, units int) string {
	where := "null"
	if location != nil {
		where = fmt.Sprintf("%q", location)
	}
	return fmt.Sprintf(`{"lineId":%q,"locationId":%s,"units":%d}`, line.Id, where, units)
}

// tasks shows what to take and where, line by line, such as "SKU001 3 A03-2".
func tasks(d api.OrderDetail) string {
	var list []string
	for _, n := range d.Lines {
		for _, task := range n.Tasks {
			list = append(list, fmt.Sprintf("%s %d %s", n.SkuCode, task.Units, task.Location.Code))
		}
	}
	return strings.Join(list, ", ")
}

func others(n api.OrderLine) string {
	var list []string
	for _, place := range n.OtherLocations {
		list = append(list, fmt.Sprintf("%s %v", place.Location.Code, place.RecordedNow))
	}
	return strings.Join(list, ", ")
}

func wantText(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s = %q, want %q", what, got, want)
	}
}

func seenAgo(t *testing.T, placement uuid.UUID, ago string) {
	t.Helper()
	execOwner(t, "UPDATE placements SET last_seen_at = now() - $2::interval WHERE id = $1", placement, ago)
}

func TestOrderShowsWhereToGo(t *testing.T) {
	c := newCountTest(t)
	// The second column stands behind the first, so it is walked to later.
	behind := decode[api.Column](t, createColumn(c.admin, uuid.NewString(), strings.Replace(columnBody("A00", 1), `"yMm":`, `"yMm":9`, 1)), 201).Levels[0].Id
	addSku(t, "SKU003")
	seenAgo(t, c.placed1.Id, "8 days")
	recent := place(t, c.admin, c.sku2, behind, "")
	id := addOrder(t, "1001", "SKU003 2", "SKU002 2", "SKU001 3", "SKU999 4")

	d := order(t, c.staff, id)
	wantText(t, "tasks", tasks(d), "SKU001 3 A01-1, SKU002 2 A00-1") // AC-1, and FR-16
	if d.Order.Status != api.OrderStatusOpen || d.Order.LineCount != 4 || d.Session != nil {
		t.Errorf("order = %+v, session %+v", d.Order, d.Session)
	}
	if n := lineOf(t, d, "SKU001"); !n.Tasks[0].PossiblyOutdated || n.LocationUnknown { // AC-18
		t.Errorf("line = %+v", n)
	}
	wantText(t, "other locations", others(lineOf(t, d, "SKU002")), "A01-1 true") // AC-19
	if n := lineOf(t, d, "SKU003"); !n.LocationUnknown || n.Unresolved {
		t.Errorf("no known location: %+v", n)
	}
	if n := lineOf(t, d, "SKU999"); !n.Unresolved || n.SkuId != nil || n.MissingUnits != 4 { // FR-29
		t.Errorf("unknown SKU: %+v", n)
	}
	seenAgo(t, recent.Id, "1 day") // now A01-1 was seen later
	wantText(t, "tasks", tasks(order(t, c.staff, id)), "SKU001 3 A01-1, SKU002 2 A01-1")

	wantProblem(t, call("GET", "/orders/"+uuid.NewString(), c.staff, ""), 404, "not_found")
	execOwner(t, "UPDATE warehouses SET stock_mode = 'fixed'")
	wantProblem(t, call("GET", "/orders/"+id.String(), c.staff, ""), 501, "not_implemented")
	wantProblem(t, orderCommand(c.staff, id, "picking/start", ""), 501, "not_implemented")
}

func TestListOrders(t *testing.T) {
	c := newCountTest(t)
	list := func(query string) string {
		t.Helper()
		var numbers []string
		for _, o := range decode[api.OrderPage](t, call("GET", "/orders?"+query, c.staff, ""), 200).Items {
			numbers = append(numbers, fmt.Sprintf("%s %s", o.Number, o.Status))
		}
		return strings.Join(numbers, ", ")
	}
	first := addOrder(t, "1001", "SKU001 1")
	addOrder(t, "1002", "SKU001 1")
	done := addOrder(t, "2001", "SKU001 1")
	started(t, c.staff, first)
	execOwner(t, "UPDATE orders SET status = 'picked' WHERE id = $1", done)
	wantText(t, "all", list(""), "1001 picking, 1002 open, 2001 picked")
	wantText(t, "open", list("status=open"), "1002 open")
	wantText(t, "picking", list("status=picking"), "1001 picking")
	wantText(t, "picked", list("status=picked"), "2001 picked")
	wantText(t, "by number", list("number=100"), "1001 picking, 1002 open")
	wantText(t, "literal", list("number=%25"), "")

	page := decode[api.OrderPage](t, call("GET", "/orders?limit=2", c.staff, ""), 200)
	wantText(t, "next page", list("limit=2&cursor="+*page.NextCursor), "2001 picked")

	execOwner(t, "UPDATE order_lines SET picked_units = 5 WHERE order_id <> $1", first)
	wantText(t, "returns", list("returnsPending=true"), "1002 open") // not the one that was completed
	execOwner(t, "UPDATE picking_sessions SET expires_at = now()")
	wantText(t, "expired", list("status=open"), "1001 open, 1002 open")
}

func TestPickingSession(t *testing.T) {
	c := newCountTest(t)
	other := signIn(t, addUser(t, api.Staff).Username)
	one, two := addOrder(t, "1001", "SKU001 3"), addOrder(t, "1002", "SKU001 3")
	n := order(t, c.staff, one).Lines[0]
	wantProblem(t, orderCommand(c.staff, one, "picks", at(n, nil, 1)), 409, "session_expired")

	d := started(t, c.staff, one)
	if d.Order.Status != api.OrderStatusPicking || d.Session == nil || d.Session.PickerName != "Test" ||
		time.Until(d.Session.ExpiresAt) < sessionLength-time.Minute {
		t.Fatalf("started: %+v, session %+v", d.Order, d.Session)
	}
	started(t, c.staff, one) // resumes
	wantProblem(t, orderCommand(other, one, "picking/start", ""), 409, "order_being_picked")
	if p := wantProblem(t, orderCommand(c.staff, two, "picking/start", ""), 409, "picker_busy"); p.OrderId == nil || *p.OrderId != one {
		t.Errorf("orderId = %v, want %s", p.OrderId, one)
	}
	for command, body := range map[string]string{
		"picks": at(n, nil, 1), "picking/release": "", "picking/complete": `{"acceptMissing":true}`,
		"not-found-reports": fmt.Sprintf(`{"lineId":%q,"locationId":%q}`, n.Id, c.low),
	} {
		wantProblem(t, orderCommand(other, one, command, body), 403, "not_session_owner")
	}

	// Every change moves the end 2 hours ahead, and picked units stay picked when the session ends.
	execOwner(t, "UPDATE picking_sessions SET expires_at = now() + interval '1 minute'")
	d = decode[api.OrderDetail](t, orderCommand(c.staff, one, "picks", at(n, nil, 1)), 200)
	if time.Until(d.Session.ExpiresAt) < sessionLength-time.Minute {
		t.Errorf("not renewed: %v", d.Session.ExpiresAt)
	}
	execOwner(t, "UPDATE picking_sessions SET expires_at = now()")
	wantProblem(t, orderCommand(c.staff, one, "picks", at(n, nil, 1)), 409, "session_expired")
	if d := started(t, other, one); d.Lines[0].PickedUnits != 1 || d.Lines[0].Tasks[0].Units != 2 {
		t.Errorf("after another picker took over: %+v", d.Lines[0])
	}
	if d := decode[api.OrderDetail](t, orderCommand(c.admin, one, "picking/release", ""), 200); d.Session != nil || d.Order.Status != api.OrderStatusOpen {
		t.Errorf("released by an administrator: %+v", d)
	}
	started(t, other, two)
}

func TestTwoPickersStartTheSameOrder(t *testing.T) {
	c := newCountTest(t)
	id := addOrder(t, "1001", "SKU001 3")
	start := func(token string) func() *httptest.ResponseRecorder {
		return func() *httptest.ResponseRecorder { return orderCommand(token, id, "picking/start", "") }
	}
	codes := map[int]int{}
	for _, w := range whileLocked(t, "SELECT FROM orders WHERE id = $1 FOR UPDATE", id, start(c.staff), start(c.admin)) {
		codes[w.Code]++
	}
	if codes[200] != 1 || codes[409] != 1 {
		t.Errorf("answers = %v, want one of each", codes)
	}
}

func TestPickAndUndo(t *testing.T) {
	c := newCountTest(t)
	seenAgo(t, c.placed1.Id, "5 days")
	id := addOrder(t, "1001", "SKU001 3")
	n := started(t, c.staff, id).Lines[0]
	seen := n.Tasks[0].LastSeenAt

	key := uuid.NewString()
	var d api.OrderDetail
	for range 2 { // AC-8
		d = decode[api.OrderDetail](t, post(c.staff, "/orders/"+id.String()+"/picks", key, at(n, &c.low, 2)), 200)
	}
	n = d.Lines[0]
	if n.PickedUnits != 2 || n.Tasks[0].Units != 1 || len(n.Picks) != 1 || n.Picks[0].Location.Code != "A01-1" || time.Since(n.Tasks[0].LastSeenAt) > time.Minute {
		t.Errorf("after the pick: %+v", n)
	}
	p := decode[api.SkuDetail](t, call("GET", "/skus/"+c.sku1.String(), c.staff, ""), 200).Placements[0]
	wantQuantity(t, p, "1x12 +0 =12") // AC-20
	m := movements(t, c.admin, "skuId="+c.sku1.String())[0]
	if m.Reason != api.StockMovementReasonPicked || *m.Units != 2 || m.OrderId == nil || *m.OrderId != id {
		t.Errorf("history = %+v", m)
	}
	wantProblem(t, orderCommand(c.staff, id, "picks", at(n, &c.low, 2)), 409, "units_exceed_line")

	// The rest was somewhere else, which is recorded (FR-19). Undoing it takes that record away again.
	d = decode[api.OrderDetail](t, orderCommand(c.staff, id, "picks", at(n, &c.high, 1)), 200)
	wantText(t, "SKUs at the other place", skusAt(t, c.staff, c.high), "SKU001")
	wantText(t, "tasks", tasks(d), "")
	undo := func(pick api.Pick) *httptest.ResponseRecorder {
		return orderCommand(c.staff, id, "picks/"+pick.Id.String()+"/undo", "")
	}
	decode[api.OrderDetail](t, undo(d.Lines[0].Picks[1]), 200)
	wantText(t, "SKUs there after the undo", skusAt(t, c.staff, c.high), "")
	d2 := decode[api.OrderDetail](t, undo(d.Lines[0].Picks[0]), 200).Lines[0]
	if d2.PickedUnits != 0 || len(d2.Picks) != 0 || d2.Tasks[0].Units != 3 || !d2.Tasks[0].LastSeenAt.Equal(seen) {
		t.Errorf("after the undo: %+v, want last seen %v", d2, seen)
	}
	wantProblem(t, undo(d.Lines[0].Picks[0]), 409, "pick_already_undone")

	// Seen again after the pick, so the undo keeps the newer time.
	d = decode[api.OrderDetail](t, orderCommand(c.staff, id, "picks", at(n, &c.low, 1)), 200)
	place(t, c.admin, c.sku1, c.low, "")
	if n := decode[api.OrderDetail](t, undo(d.Lines[0].Picks[0]), 200).Lines[0]; time.Since(n.Tasks[0].LastSeenAt) > time.Minute {
		t.Errorf("the undo lost a newer sighting: %v", n.Tasks[0].LastSeenAt)
	}
}

func TestReportNotFound(t *testing.T) {
	c := newCountTest(t)
	id := addOrder(t, "1001", "SKU001 3")
	n := started(t, c.staff, id).Lines[0]
	report := func(from uuid.UUID, found *uuid.UUID) *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"lineId":%q,"locationId":%q}`, n.Id, from)
		if found != nil {
			body = fmt.Sprintf(`{"lineId":%q,"locationId":%q,"foundAtLocationId":%q}`, n.Id, from, *found)
		}
		return orderCommand(c.staff, id, "not-found-reports", body)
	}
	wantProblem(t, report(c.high, nil), 409, "not_recorded_here")
	wantProblem(t, report(c.low, &c.low), 400, "validation_failed")

	d := decode[api.OrderDetail](t, report(c.low, &c.high), 200)
	wantText(t, "tasks", tasks(d), "SKU001 3 A01-2")
	wantText(t, "other locations", others(d.Lines[0]), "A01-1 false")
	d = decode[api.OrderDetail](t, report(c.high, nil), 200)
	if !d.Lines[0].LocationUnknown {
		t.Errorf("line = %+v", d.Lines[0])
	}
	wantText(t, "other locations", others(d.Lines[0]), "A01-2 false, A01-1 false")
	var reasons []string
	for _, m := range movements(t, c.admin, "skuId="+c.sku1.String()) {
		reasons = append(reasons, string(m.Reason))
	}
	wantText(t, "history", strings.Join(reasons, " "), "not_found found not_found placed")
}

func TestCompleteOrder(t *testing.T) {
	c := newCountTest(t)
	id := addOrder(t, "1001", "SKU001 3", "SKU999 1")
	d := started(t, c.staff, id)
	n := lineOf(t, d, "SKU001")
	wantProblem(t, orderCommand(c.staff, id, "picks", at(lineOf(t, d, "SKU999"), nil, 1)), 400, "validation_failed")
	d = decode[api.OrderDetail](t, orderCommand(c.staff, id, "picks", at(n, nil, 3)), 200)
	pick := lineOf(t, d, "SKU001").Picks[0]
	if pick.Location != nil {
		t.Errorf("location = %+v, want none", pick.Location)
	}
	wantProblem(t, orderCommand(c.staff, id, "picking/complete", `{"acceptMissing":false}`), 409, "units_missing")
	d = decode[api.OrderDetail](t, orderCommand(c.staff, id, "picking/complete", `{"acceptMissing":true}`), 200)
	if d.Order.Status != api.OrderStatusPicked || d.Session != nil || len(lineOf(t, d, "SKU001").Picks) != 0 {
		t.Errorf("completed: %+v", d)
	}
	wantProblem(t, orderCommand(c.staff, id, "picks/"+pick.Id.String()+"/undo", ""), 409, "order_completed")
	wantProblem(t, orderCommand(c.staff, id, "picking/start", ""), 409, "order_not_open")
	started(t, c.staff, addOrder(t, "1002", "SKU001 1")) // the picker is free again
}

func TestLevelWithAPickThatCanBeUndone(t *testing.T) {
	c := newCountTest(t)
	id := addOrder(t, "1001", "SKU001 3")
	n := started(t, c.staff, id).Lines[0]
	decode[api.OrderDetail](t, orderCommand(c.staff, id, "picks", at(n, &c.high, 1)), 200)
	decode[api.OrderDetail](t, orderCommand(c.staff, id, "not-found-reports", fmt.Sprintf(`{"lineId":%q,"locationId":%q}`, n.Id, c.high)), 200)
	column := decode[api.Layout](t, call("GET", "/layout", c.admin, ""), 200).Columns[0]
	shrink := func() *httptest.ResponseRecorder {
		return patchColumn(c.admin, column.Id, column.Version, `"levelCount":1`)
	}
	wantProblem(t, shrink(), 409, "location_in_use")
	decode[api.OrderDetail](t, orderCommand(c.staff, id, "picking/complete", `{"acceptMissing":true}`), 200)
	decode[api.Column](t, shrink(), 200)
}

// Picks do not change a quantity in volatile mode, so whatever builds on that quantity takes them off first.
func TestPickedUnitsAreTakenOffLater(t *testing.T) {
	c := newCountTest(t)
	execOwner(t, "UPDATE skus SET erp_units = 0")
	id := addOrder(t, "1001", "SKU001 5", "SKU002 9")
	d := started(t, c.staff, id)
	pick := func(sku string, units int) {
		t.Helper()
		decode[api.OrderDetail](t, orderCommand(c.staff, id, "picks", at(lineOf(t, d, sku), &c.low, units)), 200)
	}
	pick("SKU001", 3) // 1 box of 12 leaves 9 loose
	moved := decode[api.MoveResult](t, move(c.staff, c.placed1.Id, c.high, quantity("", 4)), 200)
	wantQuantity(t, *moved.From, "+5 =5")
	wantQuantity(t, moved.To, "+4 =4")

	counted := openCount(t, c.admin, true).Id
	finish(t, c.staff, counted, c.high, found())
	finish(t, c.staff, counted, c.low, found(c.sku1.String()+" "+quantity("1x12", 2), c.sku2.String()+" "+quantity("", 6)))
	decode[api.Count](t, complete(c.staff, counted, onlyComplete), 200)
	pick("SKU001", 2)
	pick("SKU002", 9) // more than was counted
	decode[api.OrderDetail](t, orderCommand(c.staff, id, "picking/release", ""), 200)
	decode[api.StockSettings](t, patchSettings(t, c.admin, `"stockMode":"fixed"`), 200)
	contents := decode[api.LocationContents](t, call("GET", "/locations/"+c.low.String(), c.admin, ""), 200).Placements
	if len(contents) != 1 {
		t.Fatalf("contents = %+v, want only SKU001", contents)
	}
	wantQuantity(t, contents[0], "1x12 +0 =12")
	if m := movements(t, c.admin, "skuId="+c.sku2.String())[0]; m.Reason != api.StockMovementReasonModeChanged || m.After.Present {
		t.Errorf("history = %+v", m)
	}
}

func TestPickFrom(t *testing.T) {
	for _, test := range []struct {
		boxes string
		loose int
		units int
		want  string
	}{
		{"1x12", 2, 3, "+11 =11"}, // AC-5
		{"5x12 2x20", 3, 70, "1x20 +13 =33"},
		{"1x12", 2, 2, "1x12 +0 =12"},
		{"1x12", 2, 99, "+0 =0"},
		{"1x12", 2, -3, "1x12 +5 =17"},
	} {
		var from api.QuantityInput
		from.LooseUnits = test.loose
		for box := range strings.FieldsSeq(test.boxes) {
			var b api.BoxCount
			if _, err := fmt.Sscanf(box, "%dx%d", &b.Count, &b.UnitsPerBox); err != nil {
				t.Fatal(err)
			}
			from.Boxes = append(from.Boxes, b)
		}
		left := pickFrom(quantityOf(from), test.units)
		wantText(t, fmt.Sprintf("%s and %d loose, minus %d", test.boxes, test.loose, test.units), show(&left), test.want)
	}
}

func TestImportOrders(t *testing.T) {
	s := newSyncTest(t, nil)
	setMode(t, s.admin, "volatile")
	shelf := newColumn(t, s.admin, "A01", 1).Levels[0].Id
	write := func(orders string) {
		s.write(strings.Replace(twoProducts, "{", `{"orders":[`+orders+`],`, 1))
	}
	rows := func() (all string) {
		t.Helper()
		err := testDB.QueryRow(t.Context(), `SELECT string_agg(o.xmin::text || o::text || n.xmin::text || n::text, ';' ORDER BY n.id)
			FROM orders o JOIN order_lines n ON n.order_id = o.id`).Scan(&all)
		if err != nil {
			t.Fatal(err)
		}
		return all
	}
	write(`{"erpId":"a","number":"1001","lines":[{"sku":"SKU001","units":3},{"sku":"SKU002","units":1},{"sku":"SKU001","units":1},{"sku":"SKU003","units":1}]},
		{"erpId":"b","number":"1002","cancelled":true,"lines":[{"sku":"SKU001","units":3}]}, {"erpId":"c","number":"1003"}`)
	s.wantRun("first", s.sync(), 4+2+3, 0) // products and figures, orders, lines
	page := decode[api.OrderPage](t, s.call("GET", "/orders", ""), 200).Items
	if len(page) != 2 || page[0].Number != "1001" || page[0].LineCount != 3 || page[1].LineCount != 0 {
		t.Fatalf("orders = %+v", page)
	}
	id := page[0].Id
	d := order(t, s.admin, id)
	if n := lineOf(t, d, "SKU001"); n.OrderedUnits != 4 || n.Unresolved || !lineOf(t, d, "SKU003").Unresolved {
		t.Errorf("lines = %+v", d.Lines)
	}
	before := rows()
	s.wantRun("again", s.sync(), 0, 0) // AC-11
	if rows() != before {
		t.Error("a repeated sync wrote orders again")
	}

	// Reduced while it is being picked: what is too much must go back (FR-30).
	started(t, s.admin, id)
	decode[api.OrderDetail](t, orderCommand(s.admin, id, "picks", at(lineOf(t, d, "SKU001"), &shelf, 4)), 200)
	write(`{"erpId":"a","number":"1001","lines":[{"sku":"SKU001","units":1}]}`)
	s.wantRun("reduced", s.sync(), 0, 3)
	d = order(t, s.admin, id)
	if n := lineOf(t, d, "SKU001"); len(d.Lines) != 1 || n.ReturnUnits != 3 || !d.Order.ReturnsPending || d.Session == nil {
		t.Fatalf("reduced: %+v", d)
	}
	wantProblem(t, orderCommand(s.admin, id, "picking/complete", `{"acceptMissing":true}`), 409, "returns_pending")
	d = decode[api.OrderDetail](t, orderCommand(s.admin, id, "returns", at(d.Lines[0], &shelf, 3)), 200)
	if n := d.Lines[0]; n.ReturnUnits != 0 || n.PickedUnits != 1 || len(n.Picks) != 0 {
		t.Errorf("returned: %+v", n)
	}

	// Cancelled while it is being picked.
	write(`{"erpId":"a","number":"1001","cancelled":true}`)
	s.wantRun("cancelled", s.sync(), 0, 2)
	d = order(t, s.admin, id)
	if d.Order.Status != api.OrderStatusCancelled || d.Session != nil || lineOf(t, d, "SKU001").ReturnUnits != 1 {
		t.Errorf("cancelled: %+v", d)
	}
	wantProblem(t, orderCommand(s.admin, id, "picks", at(lineOf(t, d, "SKU001"), &shelf, 1)), 409, "order_cancelled")
	wantProblem(t, orderCommand(s.admin, id, "returns", at(lineOf(t, d, "SKU001"), &shelf, 2)), 409, "units_exceed_return")
	d = decode[api.OrderDetail](t, orderCommand(s.admin, id, "returns", at(lineOf(t, d, "SKU001"), &shelf, 1)), 200)
	if d.Order.ReturnsPending {
		t.Errorf("still pending: %+v", d)
	}

	write(`{"erpId":"a","number":"1001","lines":[{"sku":"SKU001","units":0}]}`)
	if run := s.sync(); run.Status != api.Failed || run.Error.Code != "invalid_data" {
		t.Errorf("a line without units: %+v", run)
	}
}
