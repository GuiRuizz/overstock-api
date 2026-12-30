package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// insert adds a row as the owner of the tables, for data that the API cannot write yet.
func insert(t *testing.T, sql string, args ...any) (id uuid.UUID) {
	t.Helper()
	if err := ownerDB.QueryRow(t.Context(), sql+" RETURNING id", args...).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// resetWarehouse gives the test an empty warehouse that has not chosen a mode.
func resetWarehouse(t *testing.T) {
	t.Helper()
	// Not t.Context(), which has ended when a test cleans up.
	_, err := ownerDB.Exec(context.Background(), `
		ALTER TABLE stock_movements DISABLE TRIGGER stock_movements_insert_only;
		TRUNCATE stock_movements, erp_connections, sync_runs, picks, reservations, picking_sessions, order_lines, orders, count_entries, count_locations, counts, placement_boxes, placements, skus, locations, columns, rooms;
		ALTER TABLE stock_movements ENABLE TRIGGER stock_movements_insert_only;
		UPDATE warehouses SET stock_mode = DEFAULT, count_interval_days = DEFAULT, stock_mode_chosen_at = NULL, version = 1, erp_source = NULL;
		INSERT INTO rooms (warehouse_id, name) SELECT id, 'Sala principal' FROM warehouses`)
	if err != nil {
		t.Fatal(err)
	}
}

func adminToken(t *testing.T) string {
	t.Helper()
	return signIn(t, addUser(t, api.Admin).Username)
}

func getSettings(t *testing.T, token string) api.StockSettings {
	t.Helper()
	return decode[api.StockSettings](t, call("GET", "/stock-settings", token, ""), 200)
}

func patchSettings(t *testing.T, token, change string) *httptest.ResponseRecorder {
	t.Helper()
	return call("PATCH", "/stock-settings", token, fmt.Sprintf(`{"version":%d,%s}`, getSettings(t, token).Version, change))
}

const (
	insertCount = `INSERT INTO counts (warehouse_id, status, with_quantities, started_at, started_by, ended_at)
		SELECT w.id, $1, $2, now() - interval '30 days', (SELECT id FROM users LIMIT 1), now() - $3::interval FROM warehouses w`
	insertOrder     = "INSERT INTO orders (warehouse_id, erp_id, number, status) SELECT id, gen_random_uuid(), $1, 'open' FROM warehouses"
	insertPlacement = `INSERT INTO placements (warehouse_id, sku_id, location_id, present, loose_units, total_units,
			quantity_recorded_at, last_seen_at)
		SELECT id, $1, $2, $3, $4::bigint, $4::bigint, CASE WHEN $4::bigint IS NOT NULL THEN now() END, now() FROM warehouses`
)

func addSku(t *testing.T, code string) uuid.UUID {
	t.Helper()
	return insert(t, "INSERT INTO skus (warehouse_id, erp_id, code, name) SELECT id, gen_random_uuid(), $1, 'Trousers' FROM warehouses", code)
}

func visitAll(t *testing.T, countID uuid.UUID) {
	t.Helper()
	_, err := ownerDB.Exec(t.Context(), `
		INSERT INTO count_locations (count_id, location_id, finished_at, finished_by)
		SELECT $1, id, now(), (SELECT id FROM users LIMIT 1) FROM locations WHERE removed_at IS NULL
		ON CONFLICT DO NOTHING`, countID)
	if err != nil {
		t.Fatal(err)
	}
}

// AC-16, and the calendar day of São Paulo rather than of UTC.
func TestCountSchedule(t *testing.T) {
	zone, err := time.LoadLocation("America/Sao_Paulo")
	if err != nil {
		t.Fatal(err)
	}
	at := func(s string) time.Time {
		parsed, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	chosen := at("2026-12-01T15:00:00Z")
	// Still the 10th in São Paulo.
	completed := at("2026-12-11T02:30:00Z")
	beforeChosen := at("2026-11-20T12:00:00Z")
	w := warehouse{mode: api.Volatile, intervalDays: 3, chosenAt: &chosen, timeZone: zone}

	for _, test := range []struct {
		last     *time.Time
		now, due string
		status   api.CountScheduleStatus
	}{
		{&completed, "2026-12-13T02:59:00Z", "2026-12-13", api.Upcoming},
		{&completed, "2026-12-13T03:00:00Z", "2026-12-13", api.DueToday},
		{&completed, "2026-12-14T02:59:00Z", "2026-12-13", api.DueToday},
		{&completed, "2026-12-14T03:00:00Z", "2026-12-13", api.Overdue},
		{nil, "2026-12-01T16:00:00Z", "2026-12-01", api.DueToday},
		{&beforeChosen, "2026-12-02T16:00:00Z", "2026-12-01", api.Overdue},
	} {
		got := w.schedule(test.last, at(test.now))
		if got.DueDate.String() != test.due || got.Status != test.status || got.LastCompletedAt != test.last {
			t.Errorf("at %s: due %s %s, want %s %s", test.now, got.DueDate, got.Status, test.due, test.status)
		}
	}
	if w.possiblyOutdated(uuid.Nil, completed, at("2026-12-14T02:59:00Z")) {
		t.Error("outdated on the last day of the interval")
	}
	if !w.possiblyOutdated(uuid.Nil, completed, at("2026-12-14T03:00:00Z")) {
		t.Error("not outdated after the interval")
	}

	w.mode = api.Fixed
	if w.schedule(&completed, at("2026-12-20T00:00:00Z")) != nil || w.possiblyOutdated(uuid.Nil, chosen, completed) {
		t.Error("fixed mode has a schedule or outdated places")
	}
}

func TestStockSettings(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	first := getSettings(t, admin)
	if first.Chosen || first.StockMode != api.Fixed || first.CountIntervalDays != 7 || first.Schedule != nil ||
		first.TimeZone != "America/Sao_Paulo" || first.OpenCountId != nil {
		t.Errorf("before choosing: %+v", first)
	}

	chosen := decode[api.StockSettings](t, patchSettings(t, admin, `"stockMode":"volatile","countIntervalDays":3`), 200)
	if !chosen.Chosen || chosen.StockMode != api.Volatile || chosen.CountIntervalDays != 3 || chosen.Version != first.Version+1 ||
		chosen.Schedule == nil || chosen.Schedule.Status != api.DueToday || chosen.Schedule.LastCompletedAt != nil {
		t.Errorf("after choosing: %+v", chosen)
	}
	wantProblem(t, call("PATCH", "/stock-settings", admin, `{"version":1,"countIntervalDays":5}`), 409, "version_conflict")
	for _, days := range []string{"0", "91", "1.5"} {
		wantProblem(t, patchSettings(t, admin, `"countIntervalDays":`+days), 400, "validation_failed")
	}

	// Changing the interval moves the due date at once, and does not choose the mode again.
	exec := func(sql string, args ...any) {
		if _, err := ownerDB.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec("UPDATE warehouses SET stock_mode_chosen_at = now() - interval '20 days'")
	insert(t, insertCount, "completed", false, "4 days")
	insert(t, insertCount, "cancelled", false, "1 day") // does not move the due date
	open := insert(t, insertCount, "open", false, nil)
	settings := getSettings(t, admin)
	if last := settings.Schedule.LastCompletedAt; last == nil || time.Since(*last) < 3*24*time.Hour {
		t.Errorf("last completed at %v", last)
	}
	if settings.Schedule.Status != api.Overdue || settings.OpenCountId == nil || *settings.OpenCountId != open {
		t.Errorf("4 days after a count, every 3 days: %+v", settings)
	}
	later := decode[api.StockSettings](t, patchSettings(t, admin, `"countIntervalDays":10`), 200)
	if later.Schedule.Status != api.Upcoming || !later.Schedule.DueDate.After(settings.Schedule.DueDate.Time) {
		t.Errorf("every 10 days: %+v", later.Schedule)
	}
}

func TestChangeToFixedNeedsAFullCount(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	toFixed := func() *httptest.ResponseRecorder { return patchSettings(t, admin, `"stockMode":"fixed"`) }
	toVolatile := func() {
		t.Helper()
		if s := decode[api.StockSettings](t, patchSettings(t, admin, `"stockMode":"volatile"`), 200); s.StockMode != api.Volatile {
			t.Fatalf("mode = %s", s.StockMode)
		}
	}
	refused := func(why, code string) api.Problem {
		t.Helper()
		p := wantProblem(t, toFixed(), 409, code)
		if mode := getSettings(t, admin).StockMode; mode != api.Volatile {
			t.Fatalf("%s: mode = %s", why, mode)
		}
		return p
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := ownerDB.Exec(t.Context(), sql, args...); err != nil {
			t.Fatal(err)
		}
	}

	toVolatile()
	decode[api.StockSettings](t, toFixed(), 200) // no stock, so no count
	toVolatile()

	column := newColumn(t, admin, "A01", 2)
	placement := insert(t, insertPlacement, addSku(t, "SKU001"), column.Levels[0].Id, true, nil)
	refused("no count", "full_count_required")

	cancelled := insert(t, insertCount, "cancelled", true, "1 hour")
	visitAll(t, cancelled)
	exec("UPDATE placements SET loose_units = 5, total_units = 5, quantity_recorded_at = now()")
	refused("the full count was cancelled", "full_count_required")
	exec("UPDATE placements SET loose_units = NULL, total_units = NULL, quantity_recorded_at = NULL")

	partial := insert(t, insertCount, "completed", true, "3 hours")
	visitAll(t, partial)
	refused("unknown quantity", "full_count_required")
	exec("UPDATE placements SET loose_units = 5, total_units = 5, quantity_recorded_at = now() WHERE id = $1", placement)

	exec("DELETE FROM count_locations WHERE location_id = $1", column.Levels[1].Id)
	refused("a location was not visited", "full_count_required")
	visitAll(t, partial)

	exec("UPDATE counts SET ended_at = now() - interval '25 hours'")
	refused("too old", "full_count_required")
	exec("UPDATE counts SET ended_at = now() - interval '23 hours'")

	later := insert(t, insertCount, "completed", false, "1 hour")
	visitAll(t, later)
	refused("the last count had no quantities", "full_count_required")
	exec("DELETE FROM count_locations WHERE count_id = $1", later)
	exec("DELETE FROM counts WHERE id = $1", later)

	open := insert(t, insertCount, "open", true, nil)
	if p := refused("open count", "count_in_progress"); p.CountId == nil || *p.CountId != open {
		t.Errorf("countId = %v, want %s", p.CountId, open)
	}
	exec("DELETE FROM counts WHERE id = $1", open)

	order := insert(t, insertOrder, "1001")
	exec(`INSERT INTO picking_sessions (order_id, picker_id, expires_at)
		SELECT $1, id, now() + interval '1 hour' FROM users LIMIT 1`, order)
	refused("order being picked", "orders_being_picked")
	exec("UPDATE picking_sessions SET expires_at = now()")

	if s := decode[api.StockSettings](t, toFixed(), 200); s.StockMode != api.Fixed || s.Schedule != nil {
		t.Errorf("after the change: %+v", s)
	}

	// Back to volatile: allowed with an order being picked, and the reservations end.
	hold(t, placement, 3)
	exec("UPDATE placements SET reported_missing_at = now()")
	toVolatile()
	if n := count(t, "SELECT (SELECT count(*) FROM reservations) + count(reported_missing_at) FROM placements"); n != 0 {
		t.Errorf("%d reservations and missing reports are left", n)
	}
}

// A new column has a location that no count visited, so a change to fixed mode must see it.
func TestModeChangeWaitsForALayoutChange(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	decode[api.StockSettings](t, patchSettings(t, admin, `"stockMode":"volatile"`), 200)
	column := newColumn(t, admin, "A01", 1)
	insert(t, insertPlacement, addSku(t, "SKU001"), column.Levels[0].Id, true, 5)
	visitAll(t, insert(t, insertCount, "completed", true, "1 hour"))

	// Holding the code back keeps the new column uncommitted while the mode change starts.
	tx, err := ownerDB.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	_, err = tx.Exec(t.Context(), `INSERT INTO columns (warehouse_id, code, x_mm, y_mm, width_mm, depth_mm, height_mm, rotation_deg, room_id)
		SELECT warehouse_id, 'A02', 0, 0, 1, 1, 1, 0, id FROM rooms`)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var created, changed *httptest.ResponseRecorder
	version := getSettings(t, admin).Version
	wg.Go(func() { created = createColumn(admin, uuid.NewString(), columnBody("A02", 1)) })
	waitForBlocked(t, 1)
	wg.Go(func() {
		changed = call("PATCH", "/stock-settings", admin, fmt.Sprintf(`{"version":%d,"stockMode":"fixed"}`, version))
	})
	waitForBlocked(t, 2)
	if err := tx.Rollback(t.Context()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	decode[api.Column](t, created, 201)
	wantProblem(t, changed, 409, "full_count_required")
}
