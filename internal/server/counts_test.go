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

func startCount(token string, withQuantities bool) *httptest.ResponseRecorder {
	return post(token, "/counts", uuid.NewString(), fmt.Sprintf(`{"withQuantities":%v}`, withQuantities))
}

func openCount(t *testing.T, token string, withQuantities bool) api.Count {
	t.Helper()
	return decode[api.Count](t, startCount(token, withQuantities), 201)
}

// found lists SKUs for finish. Each is an ID, or an ID and a quantity separated by a space.
func found(skus ...string) string {
	var list []string
	for _, sku := range skus {
		id, quantity, has := strings.Cut(sku, " ")
		if has {
			quantity = `,"quantity":` + quantity
		}
		list = append(list, fmt.Sprintf(`{"skuId":%q%s}`, id, quantity))
	}
	return "[" + strings.Join(list, ",") + "]"
}

func finishAt(token string, countID, location uuid.UUID, version int, skus string) *httptest.ResponseRecorder {
	return post(token, fmt.Sprintf("/counts/%s/locations/%s/finish", countID, location), uuid.NewString(),
		fmt.Sprintf(`{"version":%d,"skus":%s}`, version, skus))
}

// finish sends the version that the location has now.
func finish(t *testing.T, token string, countID, location uuid.UUID, skus string) api.FinishLocationResult {
	t.Helper()
	return decode[api.FinishLocationResult](t, finishAt(token, countID, location, locationVersion(t, token, location), skus), 200)
}

const (
	acceptIncomplete = `{"acceptIncomplete":true}`
	onlyComplete     = `{"acceptIncomplete":false}`
)

func complete(token string, countID uuid.UUID, body string) *httptest.ResponseRecorder {
	return post(token, "/counts/"+countID.String()+"/complete", uuid.NewString(), body)
}

func cancel(token string, countID uuid.UUID) *httptest.ResponseRecorder {
	return post(token, "/counts/"+countID.String()+"/cancel", uuid.NewString(), "")
}

func countLocations(t *testing.T, token string, countID uuid.UUID, query string) string {
	t.Helper()
	var codes []string
	for _, item := range decode[api.CountLocations](t, call("GET", "/counts/"+countID.String()+"/locations?"+query, token, ""), 200).Items {
		codes = append(codes, item.Location.Code)
	}
	return strings.Join(codes, " ")
}

func notFoundSkus(t *testing.T, token string, countID uuid.UUID) string {
	t.Helper()
	var codes []string
	for _, sku := range decode[api.SkuPage](t, call("GET", "/counts/"+countID.String()+"/not-found-skus", token, ""), 200).Items {
		codes = append(codes, sku.Code)
	}
	return strings.Join(codes, " ")
}

func skusAt(t *testing.T, token string, location uuid.UUID) string {
	t.Helper()
	var codes []string
	for _, p := range decode[api.LocationContents](t, call("GET", "/locations/"+location.String(), token, ""), 200).Placements {
		codes = append(codes, p.Sku.Code)
	}
	return strings.Join(codes, " ")
}

func execOwner(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := ownerDB.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

// countTest is a volatile warehouse with column A01 of two levels, and SKU001 and SKU002 on level 1.
type countTest struct {
	admin, staff string
	low, high    uuid.UUID
	sku1, sku2   uuid.UUID
	placed1      api.Placement
}

func newCountTest(t *testing.T) (c countTest) {
	t.Helper()
	resetWarehouse(t)
	c.admin = adminToken(t)
	c.staff = signIn(t, addUser(t, api.Staff).Username)
	setMode(t, c.admin, "volatile")
	levels := newColumn(t, c.admin, "A01", 2).Levels
	c.low, c.high = levels[0].Id, levels[1].Id
	c.sku1, c.sku2 = addSku(t, "SKU001"), addSku(t, "SKU002")
	c.placed1 = place(t, c.admin, c.sku1, c.low, quantity("1x12", 0))
	place(t, c.admin, c.sku2, c.low, "")
	return c
}

func TestStartCount(t *testing.T) {
	c := newCountTest(t)
	key := uuid.NewString()
	first := post(c.staff, "/counts", key, `{"withQuantities":false}`)
	started := decode[api.Count](t, first, 201)
	if started.Status != api.CountStatusOpen || started.StartedBy != "Test" || started.TotalLocations != 2 || started.VisitedLocations != 0 || started.EndedAt != nil {
		t.Errorf("count = %+v", started)
	}
	if again := post(c.staff, "/counts", key, `{"withQuantities":false}`); again.Body.String() != first.Body.String() {
		t.Errorf("retry = %s", again.Body)
	}
	if p := decode[struct{ CountID uuid.UUID }](t, startCount(c.admin, true), 409); p.CountID != started.Id {
		t.Errorf("countId = %v", p.CountID)
	}
	if settings := getSettings(t, c.staff); settings.OpenCountId == nil || *settings.OpenCountId != started.Id {
		t.Errorf("settings = %+v", settings)
	}
	wantProblem(t, patchSettings(t, c.admin, `"stockMode":"fixed"`), 409, "count_in_progress")
	wantProblem(t, cancel(c.staff, started.Id), 403, "role_not_allowed")
	wantProblem(t, call("GET", "/counts/"+uuid.NewString(), c.staff, ""), 404, "not_found")

	resetWarehouse(t)
	wantProblem(t, startCount(c.staff, false), 409, "mode_not_volatile")
}

// AC-17, and what goes to the history.
func TestFinishLocations(t *testing.T) {
	c := newCountTest(t)
	other := newColumn(t, c.admin, "A03", 1).Levels[0].Id
	started := openCount(t, c.staff, false)
	recordsBefore := len(movements(t, c.admin, ""))

	r := finish(t, c.staff, started.Id, c.low, found(c.sku2.String()))
	if r.Count.VisitedLocations != 1 || r.Count.TotalLocations != 3 || len(r.Contents.Placements) != 1 || r.Contents.Placements[0].Sku.Code != "SKU002" {
		t.Errorf("result = %+v", r)
	}
	r = finish(t, c.staff, started.Id, other, found(c.sku1.String()+" "+quantity("", 7)))
	wantQuantity(t, r.Contents.Placements[0], "+7 =7")
	detail := decode[api.SkuDetail](t, call("GET", "/skus/"+c.sku1.String(), c.staff, ""), 200)
	if len(detail.Placements) != 1 || detail.Placements[0].Location.Code != "A03-1" {
		t.Errorf("SKU001 = %+v", detail.Placements)
	}

	list := movements(t, c.admin, "")
	if n := len(list) - recordsBefore; n != 2 || list[0].Reason != "count_added" || list[1].Reason != "count_removed" {
		t.Errorf("%d new records, %+v", n, list[:2])
	}
	if n := count(t, "SELECT count(*) FROM placements WHERE id = $1 AND last_seen_at = $2", c.placed1.Id, c.placed1.LastSeenAt); n != 1 {
		t.Error("a SKU that was gone has a new last-seen time")
	}
}

func TestUnchangedLocationIsConfirmedTwice(t *testing.T) {
	c := newCountTest(t)
	started := openCount(t, c.staff, false)
	records := len(movements(t, c.admin, ""))
	version := locationVersion(t, c.staff, c.low)
	same := found(c.sku1.String(), c.sku2.String())
	results := whileLocked(t, lockLocation, c.low,
		func() *httptest.ResponseRecorder { return finishAt(c.staff, started.Id, c.low, version, same) },
		func() *httptest.ResponseRecorder { return finishAt(c.admin, started.Id, c.low, version, same) })
	for _, w := range results {
		r := decode[api.FinishLocationResult](t, w, 200)
		if r.Contents.Version != version || r.Count.VisitedLocations != 1 {
			t.Errorf("result = %+v", r)
		}
		p := r.Contents.Placements[0]
		wantQuantity(t, p, "1x12 +0 =12") // the quantity recorded before
		if !p.LastSeenAt.After(c.placed1.LastSeenAt) || !p.QuantityRecordedAt.Equal(*c.placed1.QuantityRecordedAt) {
			t.Errorf("placement = %+v", p)
		}
	}
	if n := len(movements(t, c.admin, "")); n != records {
		t.Errorf("%d records for an unchanged location", n-records)
	}
}

func TestTwoPeopleFinishTheSameLocation(t *testing.T) {
	c := newCountTest(t)
	started := openCount(t, c.staff, false)
	version := locationVersion(t, c.staff, c.low)
	results := whileLocked(t, lockLocation, c.low,
		func() *httptest.ResponseRecorder {
			return finishAt(c.staff, started.Id, c.low, version, found(c.sku1.String()))
		},
		func() *httptest.ResponseRecorder {
			return finishAt(c.admin, started.Id, c.low, version, found(c.sku2.String()))
		})
	decode[api.FinishLocationResult](t, results[0], 200)
	wantProblem(t, results[1], 409, "version_conflict")
	if got := skusAt(t, c.staff, c.low); got != "SKU001" {
		t.Errorf("contents = %s", got)
	}
}

func TestMoveDuringACount(t *testing.T) {
	c := newCountTest(t)
	started := openCount(t, c.staff, false)
	version := locationVersion(t, c.staff, c.low)
	same := found(c.sku1.String(), c.sku2.String())
	results := whileLocked(t, lockLocation, c.low,
		func() *httptest.ResponseRecorder { return move(c.admin, c.placed1.Id, c.high, "") },
		func() *httptest.ResponseRecorder { return finishAt(c.staff, started.Id, c.low, version, same) })
	decode[api.MoveResult](t, results[0], 200)
	wantProblem(t, results[1], 409, "version_conflict")
	if low, high := skusAt(t, c.staff, c.low), skusAt(t, c.staff, c.high); low != "SKU002" || high != "SKU001" {
		t.Errorf("level 1 has %s, level 2 has %s", low, high)
	}

	// What a pick will do: renew the last-seen time and nothing else. That is no conflict.
	version = locationVersion(t, c.staff, c.low)
	execOwner(t, "UPDATE placements SET last_seen_at = now()")
	decode[api.FinishLocationResult](t, finishAt(c.staff, started.Id, c.low, version, found(c.sku2.String())), 200)
}

func TestFinishRefused(t *testing.T) {
	c := newCountTest(t)
	started := openCount(t, c.staff, true)
	version := locationVersion(t, c.staff, c.low)
	some := " " + quantity("", 1)
	for name, test := range map[string]struct {
		skus   string
		status int
		code   string
	}{
		"no quantity":  {found(c.sku1.String()), 409, "quantity_required"},
		"no units":     {found(c.sku1.String() + " " + quantity("", 0)), 400, "validation_failed"},
		"repeated SKU": {found(c.sku1.String()+some, c.sku1.String()+some), 400, "validation_failed"},
		"unknown SKU":  {found(uuid.NewString() + some), 404, "not_found"},
	} {
		t.Run(name, func(t *testing.T) {
			wantProblem(t, finishAt(c.staff, started.Id, c.low, version, test.skus), test.status, test.code)
		})
	}
	wantProblem(t, finishAt(c.staff, uuid.New(), c.low, version, "[]"), 404, "not_found")
	wantProblem(t, finishAt(c.staff, started.Id, uuid.New(), 1, "[]"), 404, "not_found")
	spare := newColumn(t, c.admin, "B01", 1)
	removeColumn(c.admin, spare.Id, 1)
	wantProblem(t, finishAt(c.staff, started.Id, spare.Levels[0].Id, 1, "[]"), 409, "location_removed")
	if got := skusAt(t, c.staff, c.low); got != "SKU001 SKU002" {
		t.Errorf("contents = %s", got)
	}
}

func TestFinishRetries(t *testing.T) {
	c := newCountTest(t)
	started := openCount(t, c.staff, false)
	path := fmt.Sprintf("/counts/%s/locations/%s/finish", started.Id, c.high)
	body := fmt.Sprintf(`{"version":%d,"skus":%s}`, locationVersion(t, c.staff, c.high), found(c.sku1.String()))
	key := uuid.NewString()
	send := func() *httptest.ResponseRecorder { return post(c.staff, path, key, body) }
	results := whileLocked(t, lockLocation, c.high, send, send)
	if results[0].Code != 200 || results[1].Body.String() != results[0].Body.String() {
		t.Errorf("got %d %s and %d %s", results[0].Code, results[0].Body, results[1].Code, results[1].Body)
	}
	if n := count(t, "SELECT count(*) FROM stock_movements WHERE reason = 'count_added'"); n != 1 {
		t.Errorf("%d records", n)
	}
}

func TestCountProgressAndCompletion(t *testing.T) {
	c := newCountTest(t)
	// Walking order is Y, then X, then code. New columns are at X -100 and Y 200.
	first := newColumn(t, c.admin, "Z01", 1)
	decode[api.Column](t, patchColumn(c.admin, first.Id, 1, `"yMm":0`), 200)
	left := newColumn(t, c.admin, "M01", 1)
	decode[api.Column](t, patchColumn(c.admin, left.Id, 1, `"xMm":-500`), 200)
	execOwner(t, "UPDATE skus SET erp_units = 5")
	execOwner(t, "UPDATE warehouses SET stock_mode_chosen_at = now() - interval '9 days'")
	if s := getSettings(t, c.staff).Schedule; s.Status != api.Overdue {
		t.Errorf("before the count: %+v", s)
	}

	started := openCount(t, c.staff, false)
	if got := countLocations(t, c.staff, started.Id, ""); got != "Z01-1 M01-1 A01-1 A01-2" {
		t.Errorf("walking order = %s", got)
	}
	finish(t, c.staff, started.Id, c.low, found(c.sku1.String()))
	if got := countLocations(t, c.staff, started.Id, "visited=false"); got != "Z01-1 M01-1 A01-2" {
		t.Errorf("still to do = %s", got)
	}
	if got := countLocations(t, c.staff, started.Id, "visited=true"); got != "A01-1" {
		t.Errorf("done = %s", got)
	}
	if got := notFoundSkus(t, c.staff, started.Id); got != "SKU002" {
		t.Errorf("not found = %s", got)
	}
	wantProblem(t, complete(c.staff, started.Id, onlyComplete), 409, "count_incomplete")
	for _, location := range []uuid.UUID{first.Levels[0].Id, left.Levels[0].Id, c.high} {
		finish(t, c.staff, started.Id, location, "[]")
	}
	// Every location was visited, but one SKU with stock was not found.
	wantProblem(t, complete(c.staff, started.Id, onlyComplete), 409, "count_incomplete")
	// The list sent last is the one that counts here, so a mistake can be put right.
	finish(t, c.staff, started.Id, c.high, found(c.sku2.String()))
	if got := notFoundSkus(t, c.staff, started.Id); got != "" {
		t.Errorf("not found = %s", got)
	}

	wantProblem(t, call("GET", "/counts/"+started.Id.String()+"/result", c.admin, ""), 409, "count_not_completed")
	done := decode[api.Count](t, complete(c.staff, started.Id, onlyComplete), 200)
	if done.Status != api.CountStatusCompleted || done.EndedAt == nil || done.VisitedLocations != 4 {
		t.Errorf("completed = %+v", done)
	}
	settings := getSettings(t, c.staff)
	if s := settings.Schedule; s.Status != api.Upcoming || !s.LastCompletedAt.Equal(*done.EndedAt) || settings.OpenCountId != nil {
		t.Errorf("after the count: %+v", settings)
	}
	wantProblem(t, complete(c.staff, started.Id, acceptIncomplete), 409, "count_closed")
	wantProblem(t, cancel(c.admin, started.Id), 409, "count_closed")
	wantProblem(t, finishAt(c.staff, started.Id, c.high, locationVersion(t, c.staff, c.high), "[]"), 409, "count_closed")

	// A later change of the layout does not change an ended count.
	newColumn(t, c.admin, "N01", 1)
	removeColumn(c.admin, first.Id, 2)
	after := decode[api.Count](t, call("GET", "/counts/"+started.Id.String(), c.staff, ""), 200)
	if after.TotalLocations != 4 || after.VisitedLocations != 4 {
		t.Errorf("after a layout change: %+v", after)
	}
	if got := countLocations(t, c.staff, started.Id, ""); got != "Z01-1 M01-1 A01-1 A01-2" {
		t.Errorf("locations after a layout change = %s", got)
	}

	second := openCount(t, c.staff, false)
	page := decode[api.CountPage](t, call("GET", "/counts?limit=1", c.staff, ""), 200)
	if len(page.Items) != 1 || page.Items[0].Id != second.Id || page.NextCursor == nil {
		t.Fatalf("first page = %+v", page)
	}
	page = decode[api.CountPage](t, call("GET", "/counts?limit=1&cursor="+*page.NextCursor, c.staff, ""), 200)
	if len(page.Items) != 1 || page.Items[0].Id != started.Id || page.NextCursor != nil {
		t.Errorf("second page = %+v", page)
	}
}

func TestCompletingWhileSomeoneFinishesALocation(t *testing.T) {
	c := newCountTest(t)
	version := locationVersion(t, c.staff, c.low)
	var id uuid.UUID
	finishing := func() *httptest.ResponseRecorder {
		return finishAt(c.staff, id, c.low, version, found(c.sku1.String(), c.sku2.String()))
	}
	completing := func() *httptest.ResponseRecorder { return complete(c.admin, id, acceptIncomplete) }

	// The person at the shelf got there first: completing waits, and includes the location.
	id = openCount(t, c.staff, false).Id
	results := whileLocked(t, lockLocation, c.low, finishing, completing)
	decode[api.FinishLocationResult](t, results[0], 200)
	if done := decode[api.Count](t, results[1], 200); done.VisitedLocations != 1 {
		t.Errorf("completed = %+v", done)
	}

	// The count ended first: the location is refused and nothing changes.
	id = openCount(t, c.staff, false).Id
	results = whileLocked(t, "SELECT FROM counts WHERE id = $1 FOR UPDATE", id, completing, finishing)
	decode[api.Count](t, results[0], 200)
	wantProblem(t, results[1], 409, "count_closed")
	if n := count(t, "SELECT count(*) FROM count_locations WHERE count_id = $1", id); n != 0 {
		t.Error("a location was added to a count that had ended")
	}
}

func TestCancelledCount(t *testing.T) {
	c := newCountTest(t)
	due := getSettings(t, c.staff).Schedule.DueDate
	started := openCount(t, c.staff, true)
	finish(t, c.staff, started.Id, c.low, found(c.sku1.String()+" "+quantity("", 4)))
	finish(t, c.staff, started.Id, c.high, "[]")
	cancelled := decode[api.Count](t, cancel(c.admin, started.Id), 200)
	if cancelled.Status != api.CountStatusCancelled || cancelled.EndedAt == nil {
		t.Errorf("cancelled = %+v", cancelled)
	}
	settings := getSettings(t, c.staff)
	if settings.OpenCountId != nil || settings.Schedule.LastCompletedAt != nil || settings.Schedule.DueDate != due {
		t.Errorf("settings = %+v, schedule %+v", settings, settings.Schedule)
	}
	if got := skusAt(t, c.staff, c.low); got != "SKU001" {
		t.Errorf("a finished location was not kept: %s", got)
	}
	wantProblem(t, call("GET", "/counts/"+started.Id.String()+"/result", c.admin, ""), 409, "count_not_completed")
	wantProblem(t, patchSettings(t, c.admin, `"stockMode":"fixed"`), 409, "full_count_required")
}

// AC-22 from end to end: the full count opens the way to fixed mode.
func TestFullCountAllowsFixedMode(t *testing.T) {
	c := newCountTest(t)
	wantProblem(t, patchSettings(t, c.admin, `"stockMode":"fixed"`), 409, "full_count_required")
	started := openCount(t, c.staff, true)
	finish(t, c.staff, started.Id, c.low, found(c.sku1.String()+" "+quantity("2x12", 1), c.sku2.String()+" "+quantity("", 3)))
	finish(t, c.staff, started.Id, c.high, "[]")
	decode[api.Count](t, complete(c.staff, started.Id, onlyComplete), 200)
	if s := decode[api.StockSettings](t, patchSettings(t, c.admin, `"stockMode":"fixed"`), 200); s.StockMode != api.Fixed {
		t.Errorf("settings = %+v", s)
	}
}

func TestCountResult(t *testing.T) {
	c := newCountTest(t)
	// SKU001 is recorded in both places and found in one. SKU002 is found only where it was not recorded.
	place(t, c.admin, c.sku1, c.high, "")
	far := newColumn(t, c.admin, "B01", 2).Levels
	place(t, c.admin, addSku(t, "SKU003"), far[1].Id, "") // not visited, so it does not count either way
	started := openCount(t, c.staff, false)
	finish(t, c.staff, started.Id, c.low, "[]")
	finish(t, c.staff, started.Id, c.high, found(c.sku1.String()))
	finish(t, c.staff, started.Id, far[0].Id, found(c.sku2.String()))
	// Finishing again does not change the result, which is about the first look.
	finish(t, c.staff, started.Id, c.low, found(c.sku2.String()))
	decode[api.Count](t, complete(c.staff, started.Id, acceptIncomplete), 200)
	path := "/counts/" + started.Id.String() + "/result"
	result := decode[api.CountResult](t, call("GET", path, c.admin, ""), 200)
	if result.RecordedProducts != 2 || result.FoundProducts != 1 || *result.FoundPercent != 50 || result.Suggestion != api.Shorter {
		t.Errorf("result = %+v", result)
	}
	wantProblem(t, call("GET", path, c.staff, ""), 403, "role_not_allowed")
}

func TestSuggestionLimits(t *testing.T) {
	for _, test := range []struct {
		recorded, found, days, percent int
		want                           api.CountResultSuggestion
	}{
		{30, 15, 7, 50, api.Shorter}, // AC-21
		{200, 118, 7, 59, api.Shorter},
		{200, 119, 7, 60, api.None}, // 59.5 is shown as 60
		{100, 90, 7, 90, api.None},
		{1000, 904, 7, 90, api.None},
		{1000, 905, 7, 91, api.Longer},
		{3, 0, 1, 0, api.None}, // one day is the shortest
		{3, 0, 2, 0, api.Shorter},
		{3, 3, 90, 100, api.None},
		{3, 3, 89, 100, api.Longer},
	} {
		got := countResult(test.recorded, test.found, test.days)
		if *got.FoundPercent != test.percent || got.Suggestion != test.want {
			t.Errorf("%+v gives %d%% %s", test, *got.FoundPercent, got.Suggestion)
		}
	}
	if empty := countResult(0, 0, 7); empty.FoundPercent != nil || empty.Suggestion != api.None {
		t.Errorf("nothing recorded = %+v", empty)
	}
}

// The contract allows 1000 SKUs at one location, and a response may take 5 seconds.
func TestFinishingALargeLocation(t *testing.T) {
	c := newCountTest(t)
	started := openCount(t, c.staff, false)
	execOwner(t, `INSERT INTO skus (warehouse_id, erp_id, code, name)
		SELECT w.id, n::text, 'BIG' || n, 'Big' FROM warehouses w, generate_series(1, 1000) n`)
	var ids []string
	if err := ownerDB.QueryRow(t.Context(), "SELECT array_agg(id::text) FROM skus WHERE name = 'Big'").Scan(&ids); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"new", "unchanged"} {
		start := time.Now()
		finish(t, c.staff, started.Id, c.high, found(ids...))
		t.Logf("1000 %s SKUs: %s", step, time.Since(start))
		if time.Since(start) > 5*time.Second {
			t.Errorf("1000 %s SKUs took %s", step, time.Since(start))
		}
	}
}
