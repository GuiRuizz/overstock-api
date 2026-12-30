package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

func columnBody(code string, levels int) string {
	return fmt.Sprintf(`{"code":%q,"xMm":-100,"yMm":200,"widthMm":900,"depthMm":600,"heightMm":2000,"rotationDeg":90,"levelCount":%d}`,
		code, levels)
}

func createColumn(token, key, body string) *httptest.ResponseRecorder {
	r := newRequest("POST", basePath+"/columns", token, body)
	r.Header.Set("Idempotency-Key", key)
	return serveTest(testAPI, r)
}

func newColumn(t *testing.T, token, code string, levels int) api.Column {
	t.Helper()
	return decode[api.Column](t, createColumn(token, uuid.NewString(), columnBody(code, levels)), 201)
}

func patchColumn(token string, id uuid.UUID, version int, change string) *httptest.ResponseRecorder {
	return call("PATCH", "/columns/"+id.String(), token, fmt.Sprintf(`{"version":%d,%s}`, version, change))
}

func removeColumn(token string, id uuid.UUID, version int) *httptest.ResponseRecorder {
	return call("DELETE", fmt.Sprintf("/columns/%s?version=%d", id, version), token, "")
}

func TestColumns(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	key := uuid.NewString()
	first := createColumn(admin, key, columnBody("A03", 2))
	column := decode[api.Column](t, first, 201)
	if column.Code != "A03" || column.XMm != -100 || column.YMm != 200 || column.WidthMm != 900 || column.DepthMm != 600 ||
		column.HeightMm != 2000 || column.RotationDeg != 90 || column.Version != 1 || len(column.Levels) != 2 {
		t.Fatalf("column = %+v", column)
	}
	if l := column.Levels[1]; l.Code != "A03-2" || l.Level != 2 || l.ColumnId != column.Id || l.StockMode != api.Fixed {
		t.Errorf("level = %+v", l)
	}
	if again := createColumn(admin, key, columnBody("A03", 2)); again.Code != 201 || again.Body.String() != first.Body.String() {
		t.Errorf("retry = %d %s", again.Code, again.Body)
	}
	wantProblem(t, createColumn(admin, key, columnBody("A03", 3)), 422, "idempotency_key_reused")
	wantProblem(t, createColumn(admin, uuid.NewString(), columnBody("A03", 1)), 409, "column_code_taken")
	for _, body := range []string{columnBody("a03", 1), columnBody("B01", 0), columnBody("B01", 51)} {
		wantProblem(t, createColumn(admin, uuid.NewString(), body), 400, "validation_failed")
	}

	other := newColumn(t, admin, "B01", 1)
	wantProblem(t, patchColumn(admin, other.Id, 1, `"code":"A03"`), 409, "column_code_taken")
	wantProblem(t, patchColumn(admin, uuid.New(), 1, `"xMm":1`), 404, "not_found")

	// Omitted fields keep their value. A level that comes back is the same location.
	fewer := decode[api.Column](t, patchColumn(admin, column.Id, 1, `"xMm":5,"levelCount":1`), 200)
	if fewer.XMm != 5 || fewer.YMm != 200 || fewer.Version != 2 || len(fewer.Levels) != 1 {
		t.Errorf("one level: %+v", fewer)
	}
	wantProblem(t, call("GET", "/locations/"+column.Levels[1].Id.String(), admin, ""), 404, "not_found")
	more := decode[api.Column](t, patchColumn(admin, column.Id, 2, `"code":"C09","levelCount":3`), 200)
	if len(more.Levels) != 3 || more.Levels[1].Id != column.Levels[1].Id || more.Levels[2].Code != "C09-3" {
		t.Errorf("three levels: %+v", more)
	}
	wantProblem(t, patchColumn(admin, column.Id, 2, `"xMm":1`), 409, "version_conflict")

	wantProblem(t, removeColumn(admin, column.Id, 2), 409, "version_conflict")
	if w := removeColumn(admin, column.Id, 3); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	wantProblem(t, removeColumn(admin, column.Id, 4), 404, "not_found")
	wantProblem(t, call("DELETE", "/columns/"+other.Id.String(), admin, ""), 400, "validation_failed")
	newColumn(t, admin, "C09", 1) // the code is free again
}

// AC-13. The role test covers every operation; this one sends a request that would otherwise work.
func TestStaffCannotEditTheLayout(t *testing.T) {
	resetWarehouse(t)
	column := newColumn(t, adminToken(t), "A01", 1)
	staff := signIn(t, addUser(t, api.Staff).Username)
	wantProblem(t, createColumn(staff, uuid.NewString(), columnBody("A02", 1)), 403, "role_not_allowed")
	wantProblem(t, patchColumn(staff, column.Id, 1, `"xMm":1`), 403, "role_not_allowed")
	wantProblem(t, removeColumn(staff, column.Id, 1), 403, "role_not_allowed")
	if layout := decode[api.Layout](t, call("GET", "/layout", staff, ""), 200); len(layout.Columns) != 1 || layout.Columns[0].Version != 1 {
		t.Errorf("layout = %+v", layout)
	}
}

// AC-15.
func TestLevelsWithStockStay(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	column := newColumn(t, admin, "A03", 3)
	placement := insert(t, insertPlacement, addSku(t, "SKU001"), column.Levels[1].Id, true, 63)
	insert(t, insertPlacement, addSku(t, "SKU002"), column.Levels[1].Id, true, nil)
	insert(t, insertPlacement, addSku(t, "SKU003"), column.Levels[2].Id, false, nil) // it left

	for name, w := range map[string]*httptest.ResponseRecorder{
		"fewer levels": patchColumn(admin, column.Id, 1, `"levelCount":1`),
		"delete":       removeColumn(admin, column.Id, 1),
	} {
		p := wantProblem(t, w, 409, "location_not_empty")
		if p.Contents == nil || len(*p.Contents) != 2 {
			t.Fatalf("%s: %s", name, w.Body)
		}
		known, unknown := (*p.Contents)[0], (*p.Contents)[1]
		if known.LocationCode != "A03-2" || known.SkuCode != "SKU001" || known.Name != "Trousers" ||
			known.TotalUnits == nil || *known.TotalUnits != 63 || unknown.SkuCode != "SKU002" || unknown.TotalUnits != nil {
			t.Errorf("%s: %s", name, w.Body)
		}
	}
	if n := count(t, "SELECT count(*) FROM locations WHERE removed_at IS NULL"); n != 3 {
		t.Errorf("%d levels left", n)
	}

	decode[api.Column](t, patchColumn(admin, column.Id, 1, `"levelCount":2`), 200)
	if _, err := ownerDB.Exec(t.Context(), "UPDATE placements SET present = false"); err != nil {
		t.Fatal(err)
	}
	if w := removeColumn(admin, column.Id, 2); w.Code != http.StatusNoContent {
		t.Errorf("delete an emptied column = %d %s", w.Code, w.Body)
	}
	if n := count(t, "SELECT count(*) FROM placements WHERE id = $1", placement); n != 1 {
		t.Error("the placement is gone")
	}
}

func TestLayoutETag(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	get := func(etag string) *httptest.ResponseRecorder {
		r := newRequest("GET", basePath+"/layout", admin, "")
		if etag != "" {
			r.Header.Set("If-None-Match", etag)
		}
		return serveTest(testAPI, r)
	}
	if empty := decode[api.Layout](t, get(""), 200); empty.Columns == nil || len(empty.Columns) != 0 {
		t.Errorf("empty layout = %+v", empty)
	}
	column := newColumn(t, admin, "B01", 2)
	newColumn(t, admin, "A01", 1)
	w := get("")
	if layout := decode[api.Layout](t, w, 200); len(layout.Columns) != 2 || layout.Columns[0].Code != "A01" {
		t.Errorf("layout = %+v", layout)
	}
	etag := w.Header().Get("ETag")
	for _, header := range []string{etag, "W/" + etag, `"x", ` + etag} {
		if w := get(header); w.Code != http.StatusNotModified || w.Body.Len() != 0 || w.Header().Get("ETag") != etag {
			t.Errorf("If-None-Match %s = %d %s", header, w.Code, w.Body)
		}
	}

	decode[api.Column](t, patchColumn(admin, column.Id, 1, `"xMm":1`), 200)
	w = get(etag)
	decode[api.Layout](t, w, 200)
	etag = w.Header().Get("ETag")
	decode[api.StockSettings](t, patchSettings(t, admin, `"stockMode":"volatile"`), 200)
	if layout := decode[api.Layout](t, get(etag), 200); layout.Columns[0].Levels[0].StockMode != api.Volatile {
		t.Errorf("levels keep the old mode: %+v", layout.Columns[0])
	}
}

func TestFloorSize(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	w := call("GET", "/layout", admin, "")
	if layout := decode[api.Layout](t, w, 200); layout.Floor != nil {
		t.Errorf("floor before it is set = %+v", layout.Floor)
	}
	etag := w.Header().Get("ETag")
	want := api.FloorSize{WidthMm: 20000, DepthMm: 12500}
	if got := decode[api.FloorSize](t, call("PUT", "/layout/floor", admin, `{"widthMm":20000,"depthMm":12500}`), 200); got != want {
		t.Errorf("answer = %+v", got)
	}
	w = call("GET", "/layout", admin, "")
	if layout := decode[api.Layout](t, w, 200); layout.Floor == nil || *layout.Floor != want || w.Header().Get("ETag") == etag {
		t.Errorf("layout = %+v, ETag %s", layout, w.Header().Get("ETag"))
	}
	wantProblem(t, call("PUT", "/layout/floor", admin, `{"widthMm":999,"depthMm":12500}`), 400, "validation_failed")
	staff := signIn(t, addUser(t, api.Staff).Username)
	wantProblem(t, call("PUT", "/layout/floor", staff, `{"widthMm":20000,"depthMm":12500}`), 403, "role_not_allowed")
}

func TestLocationContents(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	column := newColumn(t, admin, "A03", 2)
	path := "/locations/" + column.Levels[0].Id.String()
	if empty := decode[api.LocationContents](t, call("GET", path, admin, ""), 200); empty.Version != 1 || empty.Placements == nil ||
		len(empty.Placements) != 0 || empty.Location != column.Levels[0] {
		t.Errorf("empty = %+v", empty)
	}

	known := insert(t, insertPlacement, addSku(t, "SKU001"), column.Levels[0].Id, true, 103)
	insert(t, insertPlacement, addSku(t, "SKU002"), column.Levels[0].Id, false, nil)
	_, err := ownerDB.Exec(t.Context(), `
		WITH b AS (INSERT INTO placement_boxes (placement_id, units_per_box, boxes) VALUES ($1, 20, 2), ($1, 12, 5))
		UPDATE placements SET loose_units = 3 WHERE id = $1`, known)
	if err != nil {
		t.Fatal(err)
	}
	hold(t, known, 4)
	contents := decode[api.LocationContents](t, call("GET", path, admin, ""), 200)
	if len(contents.Placements) != 1 {
		t.Fatalf("contents = %+v", contents)
	}
	p := contents.Placements[0]
	if p.Id != known || p.Sku.Code != "SKU001" || p.Quantity == nil || p.Quantity.TotalUnits != 103 || p.Quantity.LooseUnits != 3 ||
		fmt.Sprint(p.Quantity.Boxes) != "[{5 12} {2 20}]" || p.QuantityRecordedAt == nil || p.ReservedUnits != 4 || p.PossiblyOutdated {
		t.Errorf("placement = %+v, quantity %+v", p, p.Quantity)
	}

	decode[api.StockSettings](t, patchSettings(t, admin, `"stockMode":"volatile","countIntervalDays":3`), 200)
	_, err = ownerDB.Exec(t.Context(), `
		WITH b AS (DELETE FROM placement_boxes WHERE placement_id = $1)
		UPDATE placements SET last_seen_at = now() - interval '5 days', loose_units = NULL, total_units = NULL,
			quantity_recorded_at = NULL WHERE id = $1`, known)
	if err != nil {
		t.Fatal(err)
	}
	p = decode[api.LocationContents](t, call("GET", path, admin, ""), 200).Placements[0]
	if !p.PossiblyOutdated || p.Quantity != nil || p.ReservedUnits != 0 {
		t.Errorf("volatile placement = %+v", p)
	}

	wantProblem(t, call("GET", "/locations/"+uuid.NewString(), admin, ""), 404, "not_found")
	wantProblem(t, call("GET", "/locations/x", admin, ""), 400, "validation_failed")
}

func TestSimultaneousColumnEdits(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	column := newColumn(t, admin, "A01", 1)
	tx, err := testDB.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), "SELECT FROM columns WHERE id = $1 FOR UPDATE", column.Id); err != nil {
		t.Fatal(err)
	}
	results := make([]*httptest.ResponseRecorder, 2)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i] = patchColumn(admin, column.Id, 1, fmt.Sprintf(`"xMm":%d`, i)) })
	}
	waitForBlocked(t, 2)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	winner, loser := results[0], results[1]
	if winner.Code != 200 {
		winner, loser = loser, winner
	}
	if decode[api.Column](t, winner, 200).Version != 2 {
		t.Errorf("winner = %s", winner.Body)
	}
	wantProblem(t, loser, 409, "version_conflict")
}
