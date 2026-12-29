package server

import (
	"fmt"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

func post(token, path, key, body string) *httptest.ResponseRecorder {
	r := newRequest("POST", basePath+path, token, body)
	r.Header.Set("Idempotency-Key", key)
	return serveTest(testAPI, r)
}

// quantity writes the JSON of a quantity. quantity("5x12 2x20", 3) is 5 boxes of 12, 2 boxes of 20 and 3 loose units.
func quantity(boxes string, loose int) string {
	var list []string
	for _, box := range strings.Fields(boxes) {
		count, size, _ := strings.Cut(box, "x")
		list = append(list, fmt.Sprintf(`{"unitsPerBox":%s,"count":%s}`, size, count))
	}
	return fmt.Sprintf(`{"boxes":[%s],"looseUnits":%d}`, strings.Join(list, ","), loose)
}

func placeBody(sku, location uuid.UUID, quantity string) string {
	if quantity != "" {
		quantity = `,"quantity":` + quantity
	}
	return fmt.Sprintf(`{"skuId":%q,"locationId":%q%s}`, sku, location, quantity)
}

func place(t *testing.T, token string, sku, location uuid.UUID, quantity string) api.Placement {
	t.Helper()
	return decode[api.Placement](t, post(token, "/placements", uuid.NewString(), placeBody(sku, location, quantity)), 201)
}

func move(token string, placement, to uuid.UUID, quantity string) *httptest.ResponseRecorder {
	if quantity != "" {
		quantity = `,"quantity":` + quantity
	}
	return post(token, "/placements/"+placement.String()+"/moves", uuid.NewString(), fmt.Sprintf(`{"toLocationId":%q%s}`, to, quantity))
}

func correct(token string, p api.Placement, quantity, extra string) *httptest.ResponseRecorder {
	return post(token, "/placements/"+p.Id.String()+"/corrections", uuid.NewString(),
		fmt.Sprintf(`{"version":%d,"quantity":%s,"reason":"Counted again"%s}`, p.Version, quantity, extra))
}

// show gives a quantity as "5x12 2x20 +3 =103", or "unknown".
func show(q *api.StockQuantity) string {
	if q == nil {
		return "unknown"
	}
	s := ""
	for _, box := range q.Boxes {
		s += fmt.Sprintf("%dx%d ", box.Count, box.UnitsPerBox)
	}
	return fmt.Sprintf("%s+%d =%d", s, q.LooseUnits, q.TotalUnits)
}

func wantQuantity(t *testing.T, p api.Placement, want string) {
	t.Helper()
	if got := show(p.Quantity); got != want {
		t.Errorf("quantity = %s, want %s", got, want)
	}
}

func setMode(t *testing.T, token, mode string) {
	t.Helper()
	decode[api.StockSettings](t, patchSettings(t, token, fmt.Sprintf(`"stockMode":%q`, mode)), 200)
}

func locationVersion(t *testing.T, token string, id uuid.UUID) int {
	t.Helper()
	return decode[api.LocationContents](t, call("GET", "/locations/"+id.String(), token, ""), 200).Version
}

func movements(t *testing.T, token, query string) []api.StockMovement {
	t.Helper()
	return decode[api.StockMovementPage](t, call("GET", "/stock-movements?"+query, token, ""), 200).Items
}

func TestPlaceStock(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	column := newColumn(t, admin, "A03", 2)
	at := column.Levels[1].Id
	sku := addSku(t, "SKU001")

	// Fixed mode, AC-2.
	wantProblem(t, post(admin, "/placements", uuid.NewString(), placeBody(sku, at, "")), 409, "quantity_required")
	key := uuid.NewString()
	first := post(admin, "/placements", key, placeBody(sku, at, quantity("3x12 2x12", 3)))
	p := decode[api.Placement](t, first, 201)
	wantQuantity(t, p, "5x12 +3 =63")
	if again := post(admin, "/placements", key, placeBody(sku, at, quantity("3x12 2x12", 3))); again.Body.String() != first.Body.String() {
		t.Errorf("retry = %d %s", again.Code, again.Body)
	}
	p = place(t, admin, sku, at, quantity("2x20", 0))
	wantQuantity(t, p, "5x12 2x20 +3 =103")
	if p.Location.Code != "A03-2" || p.Sku.Code != "SKU001" || p.QuantityRecordedAt == nil {
		t.Errorf("placement = %+v", p)
	}
	if v := locationVersion(t, admin, at); v != 3 {
		t.Errorf("location version = %d after two changes", v)
	}

	// Several SKUs at one location and several locations for one SKU (FR-5).
	other := place(t, admin, addSku(t, "SKU002"), at, quantity("", 1))
	place(t, admin, sku, column.Levels[0].Id, quantity("", 7))
	detail := decode[api.SkuDetail](t, call("GET", "/skus/"+sku.String(), admin, ""), 200)
	if len(detail.Placements) != 2 || *detail.Sku.PlacedUnits != 110 {
		t.Errorf("detail = %+v", detail)
	}

	for name, body := range map[string]string{
		"no units":  placeBody(sku, at, quantity("", 0)),
		"zero box":  placeBody(sku, at, quantity("0x12", 1)),
		"negative":  placeBody(sku, at, quantity("", -1)),
		"null":      placeBody(sku, at, "null"),
		"long note": strings.TrimSuffix(placeBody(sku, at, quantity("", 1)), "}") + `,"note":"` + strings.Repeat("x", 301) + `"}`,
	} {
		t.Run(name, func(t *testing.T) {
			wantProblem(t, post(admin, "/placements", uuid.NewString(), body), 400, "validation_failed")
		})
	}
	wantProblem(t, post(admin, "/placements", uuid.NewString(), placeBody(uuid.New(), at, quantity("", 1))), 404, "not_found")
	wantProblem(t, post(admin, "/placements", uuid.NewString(), placeBody(sku, uuid.New(), quantity("", 1))), 404, "not_found")
	spare := newColumn(t, admin, "B01", 1)
	removeColumn(admin, spare.Id, 1)
	wantProblem(t, post(admin, "/placements", uuid.NewString(), placeBody(sku, spare.Levels[0].Id, quantity("", 1))), 409, "location_removed")

	// Volatile mode: the quantity is optional, and leaving it out keeps the recorded one and its date.
	setMode(t, admin, "volatile")
	version := locationVersion(t, admin, at)
	seen := place(t, admin, other.Sku.Id, at, "")
	wantQuantity(t, seen, "+1 =1")
	if !seen.LastSeenAt.After(other.LastSeenAt) || !seen.QuantityRecordedAt.Equal(*other.QuantityRecordedAt) || seen.Version != other.Version {
		t.Errorf("seen again: %+v, before %+v", seen, other)
	}
	if v := locationVersion(t, admin, at); v != version {
		t.Error("a last-seen time changed the version of the location")
	}
	unknown := place(t, admin, addSku(t, "SKU003"), at, "")
	if unknown.Quantity != nil || unknown.QuantityRecordedAt != nil {
		t.Errorf("unknown = %+v", unknown)
	}
	wantQuantity(t, place(t, admin, unknown.Sku.Id, at, quantity("1x6", 0)), "1x6 +0 =6")
}

func TestMoveInFixedMode(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	staff := signIn(t, addUser(t, api.Staff).Username)
	levels := newColumn(t, admin, "A01", 3).Levels
	sku := addSku(t, "SKU001")
	p := place(t, admin, sku, levels[0].Id, quantity("5x12 2x20", 3))

	part := decode[api.MoveResult](t, move(staff, p.Id, levels[1].Id, quantity("2x12 1x20", 1)), 200)
	wantQuantity(t, *part.From, "3x12 1x20 +2 =58")
	wantQuantity(t, part.To, "2x12 1x20 +1 =45")

	// Enough units, but not in boxes of that size.
	wantProblem(t, move(staff, p.Id, levels[1].Id, quantity("", 5)), 409, "insufficient_stock")
	wantProblem(t, move(staff, p.Id, levels[1].Id, quantity("4x12", 0)), 409, "insufficient_stock")
	wantProblem(t, move(staff, p.Id, levels[0].Id, ""), 400, "validation_failed")
	wantProblem(t, move(staff, p.Id, levels[1].Id, quantity("", 0)), 400, "validation_failed")
	wantProblem(t, move(staff, p.Id, uuid.New(), ""), 404, "not_found")
	wantProblem(t, move(staff, uuid.New(), levels[1].Id, ""), 404, "not_found")

	if _, err := ownerDB.Exec(t.Context(), "UPDATE placements SET reserved_units = 50 WHERE id = $1", p.Id); err != nil {
		t.Fatal(err)
	}
	wantProblem(t, move(staff, p.Id, levels[1].Id, ""), 409, "stock_reserved")
	wantProblem(t, move(staff, p.Id, levels[1].Id, quantity("1x12", 0)), 409, "stock_reserved")
	left := decode[api.MoveResult](t, move(staff, p.Id, levels[1].Id, quantity("", 2)), 200)
	if left.From.ReservedUnits != 50 {
		t.Errorf("reserved = %d", left.From.ReservedUnits)
	}
	if _, err := ownerDB.Exec(t.Context(), "UPDATE placements SET reserved_units = 0"); err != nil {
		t.Fatal(err)
	}

	all := decode[api.MoveResult](t, move(staff, p.Id, levels[1].Id, ""), 200)
	if all.From != nil {
		t.Errorf("still at the source: %+v", all.From)
	}
	wantQuantity(t, all.To, "5x12 2x20 +3 =103")
	wantProblem(t, move(staff, p.Id, levels[2].Id, ""), 404, "not_found")
}

func TestMoveInVolatileMode(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	setMode(t, admin, "volatile")
	levels := newColumn(t, admin, "A01", 4).Levels
	sku := addSku(t, "SKU001")

	// As AC-17: the SKU leaves one location and is shown only at the other.
	p := place(t, admin, sku, levels[0].Id, "")
	moved := decode[api.MoveResult](t, move(admin, p.Id, levels[1].Id, ""), 200)
	wantQuantity(t, moved.To, "unknown")
	detail := decode[api.SkuDetail](t, call("GET", "/skus/"+sku.String(), admin, ""), 200)
	if moved.From != nil || len(detail.Placements) != 1 || detail.Placements[0].Location.Code != "A01-2" {
		t.Errorf("from %+v, now at %+v", moved.From, detail.Placements)
	}
	if n := count(t, "SELECT count(*) FROM placements WHERE id = $1 AND NOT present", p.Id); n != 1 {
		t.Error("the earlier place was forgotten")
	}

	p = place(t, admin, addSku(t, "SKU002"), levels[0].Id, quantity("2x12", 4))
	less := decode[api.MoveResult](t, move(admin, p.Id, levels[1].Id, quantity("1x12", 0)), 200)
	wantQuantity(t, *less.From, "1x12 +4 =16")
	more := decode[api.MoveResult](t, move(admin, p.Id, levels[1].Id, quantity("", 30)), 200)
	wantQuantity(t, *more.From, "unknown")
	wantQuantity(t, more.To, "1x12 +30 =42")
	// What is left is unknown, so moving all of it makes the target unknown too.
	rest := decode[api.MoveResult](t, move(admin, p.Id, levels[1].Id, ""), 200)
	wantQuantity(t, rest.To, "unknown")

	p = place(t, admin, addSku(t, "SKU003"), levels[0].Id, quantity("2x12", 4))
	all := decode[api.MoveResult](t, move(admin, p.Id, levels[2].Id, quantity("2x12", 4)), 200)
	if all.From != nil {
		t.Errorf("still at the source: %+v", all.From)
	}
	p = place(t, admin, addSku(t, "SKU004"), levels[0].Id, quantity("2x12", 0))
	otherMix := decode[api.MoveResult](t, move(admin, p.Id, levels[2].Id, quantity("", 24)), 200)
	if otherMix.From != nil {
		t.Errorf("all was moved as loose units, and the source still has %+v", otherMix.From)
	}
	wantQuantity(t, otherMix.To, "+24 =24")

	// A known quantity that joins an unknown one gives an unknown one. Both sides were seen now, and
	// only the side with a known quantity has a date for it.
	sku = addSku(t, "SKU005")
	unknown := place(t, admin, sku, levels[3].Id, "")
	p = place(t, admin, sku, levels[0].Id, quantity("2x12", 0))
	before := time.Now()
	_, err := ownerDB.Exec(t.Context(), `UPDATE placements SET last_seen_at = last_seen_at - interval '9 days',
		quantity_recorded_at = quantity_recorded_at - interval '9 days' WHERE sku_id = $1`, sku)
	if err != nil {
		t.Fatal(err)
	}
	joined := decode[api.MoveResult](t, move(admin, p.Id, levels[3].Id, quantity("1x12", 0)), 200)
	wantQuantity(t, *joined.From, "1x12 +0 =12")
	wantQuantity(t, joined.To, "unknown")
	recent := func(at time.Time) bool { return at.After(before.Add(-time.Minute)) }
	if joined.To.Id != unknown.Id || !recent(joined.From.LastSeenAt) || !recent(joined.To.LastSeenAt) {
		t.Errorf("last seen: source %s, target %s", joined.From.LastSeenAt, joined.To.LastSeenAt)
	}
	if joined.From.QuantityRecordedAt == nil || !recent(*joined.From.QuantityRecordedAt) || joined.To.QuantityRecordedAt != nil {
		t.Errorf("quantity recorded: source %v, target %v", joined.From.QuantityRecordedAt, joined.To.QuantityRecordedAt)
	}
}

func TestCorrectPlacement(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	at := newColumn(t, admin, "A01", 1).Levels[0].Id
	p := place(t, admin, addSku(t, "SKU001"), at, quantity("5x12", 3))
	wantProblem(t, correct(signIn(t, addUser(t, api.Staff).Username), p, quantity("", 1), ""), 403, "role_not_allowed")
	wantProblem(t, correct(admin, p, "null", ""), 409, "quantity_required")

	_, err := ownerDB.Exec(t.Context(), "UPDATE placements SET reserved_units = 40, reported_missing_at = now()")
	if err != nil {
		t.Fatal(err)
	}
	wantProblem(t, correct(admin, p, quantity("2x12", 0), ""), 409, "stock_reserved")
	fixed := decode[api.Placement](t, correct(admin, p, quantity("2x12", 0), `,"releaseReservations":true`), 200)
	wantQuantity(t, fixed, "2x12 +0 =24")
	if fixed.ReservedUnits != 24 || fixed.ReportedMissingAt != nil || fixed.Version != p.Version+1 {
		t.Errorf("corrected = %+v", fixed)
	}
	wantProblem(t, correct(admin, p, quantity("", 1), ""), 409, "version_conflict")

	// Zero means gone. It was not seen, so the last-seen time stays.
	gone := decode[api.Placement](t, correct(admin, fixed, quantity("", 0), `,"releaseReservations":true`), 200)
	wantQuantity(t, gone, "+0 =0")
	if !gone.LastSeenAt.Equal(fixed.LastSeenAt) {
		t.Error("a SKU that was not there was seen")
	}
	if c := decode[api.LocationContents](t, call("GET", "/locations/"+at.String(), admin, ""), 200); len(c.Placements) != 0 {
		t.Errorf("contents = %+v", c.Placements)
	}

	setMode(t, admin, "volatile")
	back := place(t, admin, p.Sku.Id, at, quantity("", 9))
	wantQuantity(t, back, "+9 =9")
	unknown := decode[api.Placement](t, correct(admin, back, "null", ""), 200)
	wantQuantity(t, unknown, "unknown")
	if unknown.QuantityRecordedAt != nil {
		t.Error("an unknown quantity has a date")
	}
}

func TestStockHistory(t *testing.T) {
	resetWarehouse(t)
	who := addUser(t, api.Admin)
	admin := signIn(t, who.Username)
	column := newColumn(t, admin, "A01", 2)
	sku := addSku(t, "SKU001")
	p := place(t, admin, sku, column.Levels[0].Id, quantity("1x12", 2))
	r := decode[api.MoveResult](t, post(admin, "/placements/"+p.Id.String()+"/moves", uuid.NewString(),
		fmt.Sprintf(`{"toLocationId":%q,"note":"Shelf repair"}`, column.Levels[1].Id)), 200)
	decode[api.Column](t, patchColumn(admin, column.Id, 1, `"code":"Z09"`), 200)
	decode[api.Placement](t, correct(admin, r.To, quantity("", 5), ""), 200)

	all := movements(t, admin, "")
	var got []string
	for _, m := range all {
		units, note := "-", "-"
		if m.Units != nil {
			units = fmt.Sprint(*m.Units)
		}
		if m.Note != nil {
			note = *m.Note
		}
		got = append(got, fmt.Sprintf("%s %s %v %s > %v %s, %s, %s", m.Reason, m.LocationCode, m.Before.Present, show(m.Before.Quantity),
			m.After.Present, show(m.After.Quantity), units, note))
		if m.UserId != who.Id || m.UserName != who.DisplayName || m.SkuCode != "SKU001" || time.Since(m.OccurredAt) > time.Minute {
			t.Errorf("record = %+v", m)
		}
	}
	want := []string{
		"corrected Z09-2 true 1x12 +2 =14 > true +5 =5, -, Counted again",
		"moved_in A01-2 false unknown > true 1x12 +2 =14, 14, Shelf repair",
		"moved_out A01-1 true 1x12 +2 =14 > false unknown, 14, Shelf repair",
		"placed A01-1 false unknown > true 1x12 +2 =14, -, -",
	}
	if !slices.Equal(got, want) {
		t.Errorf("history:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}

	moment := url.QueryEscape(all[1].OccurredAt.Format(time.RFC3339Nano))
	for query, n := range map[string]int{
		"skuId=" + sku.String():                      4,
		"skuId=" + uuid.NewString():                  0,
		"locationId=" + column.Levels[0].Id.String(): 2,
		"userId=" + uuid.NewString():                 0,
		"from=" + moment:                             2,
		"to=" + moment:                               2,
		"limit=3":                                    3,
	} {
		if list := movements(t, admin, query); len(list) != n {
			t.Errorf("%s gives %d records, want %d", query, len(list), n)
		}
	}
	page := decode[api.StockMovementPage](t, call("GET", "/stock-movements?limit=3", admin, ""), 200)
	next := movements(t, admin, "limit=3&cursor="+*page.NextCursor)
	if len(next) != 1 || next[0].Id != all[3].Id {
		t.Errorf("second page = %+v", next)
	}
	wantProblem(t, call("GET", "/stock-movements?cursor=eA", admin, ""), 400, "validation_failed")
}

func TestHistoryCannotBeChanged(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	place(t, admin, addSku(t, "SKU001"), newColumn(t, admin, "A01", 1).Levels[0].Id, quantity("", 1))
	for _, sql := range []string{"UPDATE stock_movements SET note = 'x'", "DELETE FROM stock_movements", "TRUNCATE stock_movements"} {
		// The API's user has no permission, and the trigger stops even the owner.
		if _, err := testDB.Exec(t.Context(), sql); err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Errorf("%s as the API: %v", sql, err)
		}
		if _, err := ownerDB.Exec(t.Context(), sql); err == nil || !strings.Contains(err.Error(), "cannot be changed") {
			t.Errorf("%s as the owner: %v", sql, err)
		}
	}
}

func TestTotalMustMatchBoxes(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	p := place(t, admin, addSku(t, "SKU001"), newColumn(t, admin, "A01", 1).Levels[0].Id, quantity("2x12", 1))
	for _, sql := range []string{
		"UPDATE placements SET total_units = 26 WHERE id = $1",
		"DELETE FROM placement_boxes WHERE placement_id = $1",
		"UPDATE placements SET loose_units = NULL, total_units = NULL, quantity_recorded_at = NULL WHERE id = $1",
	} {
		if _, err := ownerDB.Exec(t.Context(), sql, p.Id); err == nil || !strings.Contains(err.Error(), "differs from its boxes") {
			t.Errorf("%s: %v", sql, err)
		}
	}
}

// whileLocked holds a row lock, starts the requests one by one, and releases the lock once all of them wait.
func whileLocked(t *testing.T, lock string, id uuid.UUID, requests ...func() *httptest.ResponseRecorder) []*httptest.ResponseRecorder {
	t.Helper()
	tx, err := ownerDB.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), lock, id); err != nil {
		t.Fatal(err)
	}
	results := make([]*httptest.ResponseRecorder, len(requests))
	var wg sync.WaitGroup
	for i, request := range requests {
		wg.Go(func() { results[i] = request() })
		waitForBlocked(t, i+1)
	}
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	return results
}

const lockLocation = "SELECT FROM locations WHERE id = $1 FOR UPDATE"

func TestSimultaneousMovesOfTheSameStock(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	levels := newColumn(t, admin, "A01", 3).Levels
	p := place(t, admin, addSku(t, "SKU001"), levels[0].Id, quantity("", 5))
	results := whileLocked(t, lockLocation, levels[0].Id,
		func() *httptest.ResponseRecorder { return move(admin, p.Id, levels[1].Id, quantity("", 3)) },
		func() *httptest.ResponseRecorder { return move(admin, p.Id, levels[2].Id, quantity("", 3)) })
	decode[api.MoveResult](t, results[0], 200)
	wantProblem(t, results[1], 409, "insufficient_stock")
	if n := count(t, "SELECT sum(total_units) FROM placements"); n != 5 {
		t.Errorf("%d units, want 5", n)
	}
}

func TestSimultaneousRetriesOfOneMove(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	levels := newColumn(t, admin, "A01", 2).Levels
	p := place(t, admin, addSku(t, "SKU001"), levels[0].Id, quantity("", 5))
	key, body := uuid.NewString(), fmt.Sprintf(`{"toLocationId":%q,"quantity":%s}`, levels[1].Id, quantity("", 2))
	again := func() *httptest.ResponseRecorder {
		return post(admin, "/placements/"+p.Id.String()+"/moves", key, body)
	}
	results := whileLocked(t, lockLocation, levels[0].Id, again, again, again)
	for _, w := range results {
		if w.Code != 200 || w.Body.String() != results[0].Body.String() {
			t.Errorf("got %d %s", w.Code, w.Body)
		}
	}
	if n := count(t, "SELECT total_units FROM placements WHERE id = $1", p.Id); n != 3 {
		t.Errorf("%d units left, want 3", n)
	}
	if n := len(movements(t, admin, "")); n != 3 {
		t.Errorf("%d records, want 3", n)
	}
}

func TestMoveRacingWithTheRemovalOfALevel(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	column := newColumn(t, admin, "A03", 2)
	p := place(t, admin, addSku(t, "SKU001"), column.Levels[0].Id, quantity("", 5))
	moveUp := func() *httptest.ResponseRecorder { return move(admin, p.Id, column.Levels[1].Id, "") }
	lower := func() *httptest.ResponseRecorder { return patchColumn(admin, column.Id, 1, `"levelCount":1`) }

	// Holding the upper level makes both wait. A wrong lock order would now end in a deadlock, which
	// PostgreSQL takes a second to notice.
	start := time.Now()
	results := whileLocked(t, lockLocation, column.Levels[1].Id, lower, moveUp)
	if waited := time.Since(start); waited > 900*time.Millisecond {
		t.Errorf("took %s, probably a deadlock", waited)
	}
	decode[api.Column](t, results[0], 200)
	wantProblem(t, results[1], 409, "location_removed")

	decode[api.Column](t, patchColumn(admin, column.Id, 2, `"levelCount":2`), 200)
	lower = func() *httptest.ResponseRecorder { return patchColumn(admin, column.Id, 3, `"levelCount":1`) }
	results = whileLocked(t, lockLocation, column.Levels[1].Id, moveUp, lower)
	decode[api.MoveResult](t, results[0], 200)
	wantProblem(t, results[1], 409, "location_not_empty")
}

func listSkus(t *testing.T, token, query string) (codes string) {
	t.Helper()
	for _, sku := range decode[api.SkuPage](t, call("GET", "/skus?"+query, token, ""), 200).Items {
		codes += sku.Code + " "
	}
	return strings.TrimSpace(codes)
}

func TestSkus(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	at := newColumn(t, admin, "A01", 1).Levels[0].Id
	add := func(code, name string, barcode *string, units *int) uuid.UUID {
		return insert(t, `INSERT INTO skus (warehouse_id, erp_id, code, name, barcode, erp_units)
			SELECT id, gen_random_uuid(), $1, $2, $3, $4 FROM warehouses`, code, name, barcode, units)
	}
	barcode, fifty, twenty, zero := "7891234567895", 50, 20, 0
	short := add("SKU001", "Calça Azul 100%", &barcode, &fifty)
	over := add("SKU002", "Camisa", nil, &twenty)
	add("SKU003", "Tênis", nil, &zero)
	none := add("SKU004", "Meia", nil, nil)
	add("SKU005", "Boné", nil, &twenty)
	for _, id := range []uuid.UUID{short, over, none} {
		place(t, admin, id, at, quantity("2x12", 6))
	}

	for query, want := range map[string]string{
		"":                              "SKU001 SKU002 SKU003 SKU004 SKU005",
		"q=" + url.QueryEscape("CALÇA"): "SKU001",
		"q=calca":                       "SKU001",
		"q=" + url.QueryEscape("cálcã"): "SKU001",
		"q=" + url.QueryEscape("%"):     "SKU001",
		"q=" + url.QueryEscape("_"):     "",
		"q=345678":                      "SKU001",
		"q=sku00":                       "SKU001 SKU002 SKU003 SKU004 SKU005",
		"list=needs_location":           "SKU001 SKU005", // AC-9
		"list=overplaced":               "SKU002",        // AC-10
		"list=overplaced&q=azul":        "",
	} {
		if got := listSkus(t, admin, query); got != want {
			t.Errorf("fixed, %q: %s, want %s", query, got, want)
		}
	}
	figures := func(id uuid.UUID) string {
		s := decode[api.SkuDetail](t, call("GET", "/skus/"+id.String(), admin, ""), 200).Sku
		if s.PlacedUnits == nil || s.UnplacedUnits == nil || s.OverplacedUnits == nil {
			return fmt.Sprintf("none, needs %v", s.NeedsLocation)
		}
		return fmt.Sprintf("%d placed, %d unplaced, %d overplaced, needs %v", *s.PlacedUnits, *s.UnplacedUnits, *s.OverplacedUnits, s.NeedsLocation)
	}
	for id, want := range map[uuid.UUID]string{
		short: "30 placed, 20 unplaced, 0 overplaced, needs true",
		over:  "30 placed, 0 unplaced, 10 overplaced, needs false",
		none:  "30 placed, 0 unplaced, 0 overplaced, needs false",
	} {
		if got := figures(id); got != want {
			t.Errorf("figures = %s, want %s", got, want)
		}
	}
	wantProblem(t, call("GET", "/skus/"+uuid.NewString(), admin, ""), 404, "not_found")
	wantProblem(t, call("GET", "/skus?list=other", admin, ""), 400, "validation_failed")
	wantProblem(t, call("GET", "/skus?cursor=eA", admin, ""), 400, "validation_failed")

	// Two SKUs can have one code, and no page skips or repeats one.
	add("SKU002", "Camisa antiga", nil, nil)
	var codes []string
	for cursor := ""; ; {
		page := decode[api.SkuPage](t, call("GET", "/skus?limit=2&cursor="+cursor, admin, ""), 200)
		for _, s := range page.Items {
			codes = append(codes, s.Code)
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if got := strings.Join(codes, " "); got != "SKU001 SKU002 SKU002 SKU003 SKU004 SKU005" {
		t.Errorf("pages = %s", got)
	}

	// An inactive product is only found, never asked for a place.
	inactive := insert(t, `INSERT INTO skus (warehouse_id, erp_id, code, name, barcode, erp_units, active)
		SELECT id, gen_random_uuid(), 'SÃO-6', 'BONÉ de Lã CAFÉ', 'é-99', 20, false FROM warehouses`)
	checkInactive := func(needLocation string) {
		t.Helper()
		for query, want := range map[string]string{
			"list=needs_location": needLocation, "q=sao": "SÃO-6", "q=la%20cafe": "SÃO-6", "q=E-99": "SÃO-6", "q=BONE": "SKU005 SÃO-6",
			"q=" + url.QueryEscape("LÃ"): "SÃO-6", "": "SKU001 SKU002 SKU002 SKU003 SKU004 SKU005 SÃO-6",
		} {
			if got := listSkus(t, admin, query); got != want {
				t.Errorf("with an inactive product, %q: %s, want %s", query, got, want)
			}
		}
		if s := decode[api.SkuDetail](t, call("GET", "/skus/"+inactive.String(), admin, ""), 200).Sku; s.Active || s.NeedsLocation {
			t.Errorf("inactive product = %+v", s)
		}
	}
	checkInactive("SKU001 SKU005")

	setMode(t, admin, "volatile")
	checkInactive("SKU005")
	if got := listSkus(t, admin, "list=overplaced"); got != "" {
		t.Errorf("volatile, overplaced: %s", got)
	}
	if got := figures(short); got != "none, needs false" {
		t.Errorf("volatile figures = %s", got)
	}
}

func TestFailedChangeLeavesNoTrace(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	at := newColumn(t, admin, "A01", 1).Levels[0].Id
	sku := addSku(t, "SKU001")
	// The history refuses the record, so the placement must not change either.
	if _, err := ownerDB.Exec(t.Context(), "ALTER TABLE stock_movements ADD CONSTRAINT broken CHECK (reason <> 'placed') NOT VALID"); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := ownerDB.Exec(t.Context(), "ALTER TABLE stock_movements DROP CONSTRAINT broken"); err != nil {
			t.Error(err)
		}
	}()
	key := uuid.NewString()
	wantProblem(t, post(admin, "/placements", key, placeBody(sku, at, quantity("", 1))), 500, "internal")
	if n := count(t, "SELECT (SELECT count(*) FROM placements) + (SELECT count(*) FROM idempotency_keys WHERE key = $1)", key); n != 0 {
		t.Errorf("%d rows left by a failed request", n)
	}
}
