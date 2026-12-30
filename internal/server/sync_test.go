package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
	"github.com/GuiRuizz/overstock-api/internal/erp"
)

type syncTest struct {
	t      *testing.T
	api    http.Handler
	syncer *Syncer
	fake   *erp.Fake
	admin  string
}

func newSyncTest(t *testing.T, source erp.Source) syncTest {
	t.Helper()
	resetWarehouse(t)
	fake := &erp.Fake{Path: filepath.Join(t.TempDir(), "erp.json")}
	if source == nil {
		source = fake
	}
	syncer := mustSyncer(testDB, source)
	handler, err := New(testDB, syncer, testPhotos, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}
	return syncTest{t, handler, syncer, fake, adminToken(t)}
}

func (s syncTest) write(content string) {
	s.t.Helper()
	if err := os.WriteFile(s.fake.Path, []byte(content), 0o600); err != nil {
		s.t.Fatal(err)
	}
}

func (s syncTest) call(method, path, key string) *httptest.ResponseRecorder {
	r := newRequest(method, basePath+path, s.admin, "")
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	return serveTest(s.api, r)
}

// sync asks for a sync, does it, and returns the finished run.
func (s syncTest) sync() api.SyncRun {
	s.t.Helper()
	run := decode[api.SyncRun](s.t, s.call("POST", "/integrations/erp/sync-runs", uuid.NewString()), 202)
	if run.Status != api.Running || run.FinishedAt != nil {
		s.t.Errorf("started run = %+v", run)
	}
	s.syncer.runOpen(s.t.Context())
	run = decode[api.SyncRun](s.t, s.call("GET", "/integrations/erp/sync-runs/"+run.Id.String(), ""), 200)
	if run.FinishedAt == nil {
		s.t.Errorf("finished run = %+v", run)
	}
	return run
}

func (s syncTest) wantRun(what string, run api.SyncRun, created, updated int) {
	s.t.Helper()
	if run.Status != api.Succeeded || run.Created != created || run.Updated != updated || run.Error != nil {
		s.t.Errorf("%s: %+v, want %d created and %d updated", what, run, created, updated)
	}
}

func (s syncTest) connection() api.ErpConnection {
	s.t.Helper()
	return decode[api.ErpConnection](s.t, s.call("GET", "/integrations/erp", ""), 200)
}

func (s syncTest) status() api.SyncStatus {
	s.t.Helper()
	return decode[api.SyncStatus](s.t, s.call("GET", "/sync/status", ""), 200)
}

// skuRows shows every SKU with the transaction that last wrote it.
func skuRows(t *testing.T) string {
	t.Helper()
	var rows string
	err := testDB.QueryRow(t.Context(), "SELECT coalesce(string_agg(xmin::text || ' ' || s::text, E'\\n' ORDER BY code), '') FROM skus s").Scan(&rows)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

const twoProducts = `{
	"products": [
		{"erpId": "1", "sku": "SKU001", "name": "Calça", "barcode": "789", "photoUrl": "https://example.invalid/1.jpg", "active": true},
		{"erpId": "2", "sku": "SKU002", "name": "Camisa", "active": true}
	],
	"stock": [{"erpId": "1", "units": 50}, {"erpId": "2", "units": 20}, {"erpId": "unknown", "units": 9}]
}`

func TestImport(t *testing.T) {
	s := newSyncTest(t, nil)
	if status := s.status(); !status.Stale || status.LastSuccessfulSyncAt != nil {
		t.Errorf("before the first sync: %+v", status)
	}

	s.write(twoProducts)
	s.wantRun("first", s.sync(), 4, 0)
	sku := decode[api.SkuPage](t, s.call("GET", "/skus?q=SKU001", ""), 200).Items[0]
	if sku.Name != "Calça" || *sku.Barcode != "789" || *sku.PhotoUrl != "https://example.invalid/1.jpg" || !sku.Active || *sku.ErpUnits != 50 {
		t.Errorf("SKU001 = %+v", sku)
	}
	if status := s.status(); status.Stale || status.LastSuccessfulSyncAt == nil {
		t.Errorf("after a sync: %+v", status)
	}

	// AC-11.
	before := skuRows(t)
	s.wantRun("repeated", s.sync(), 0, 0)
	if after := skuRows(t); after != before {
		t.Errorf("a repeated sync wrote rows:\n%s\nbefore:\n%s", after, before)
	}

	// A sync never changes where the stock is (FR-8).
	place(t, s.admin, sku.Id, newColumn(t, s.admin, "A01", 1).Levels[0].Id, quantity("", 50))
	// SKU001 gets a new code and loses its barcode, and its stock falls. SKU002 is gone. SKU003 is new, without stock.
	s.write(`{"products": [
		{"erpId": "1", "sku": "SKU001-B", "name": "Calça", "photoUrl": "https://example.invalid/1.jpg", "active": false},
		{"erpId": "3", "sku": "SKU003", "name": "Tênis", "active": true}
	], "stock": [{"erpId": "1", "units": 30}]}`)
	s.wantRun("changed", s.sync(), 1, 2)
	detail := decode[api.SkuDetail](t, s.call("GET", "/skus/"+sku.Id.String(), ""), 200)
	if d := detail.Sku; d.Code != "SKU001-B" || d.Barcode != nil || d.Active || *d.ErpUnits != 30 || *d.OverplacedUnits != 20 {
		t.Errorf("changed SKU = %+v", d)
	}
	wantQuantity(t, detail.Placements[0], "+50 =50")
	if got := listSkus(t, s.admin, ""); got != "SKU001-B SKU002 SKU003" {
		t.Errorf("SKUs = %s", got)
	}

	s.write(`{"products": [], "stock": []}`)
	s.wantRun("empty", s.sync(), 0, 0)
}

// FR-28: a failed sync leaves the imported data as it was, and says so.
func TestFailedSyncs(t *testing.T) {
	s := newSyncTest(t, nil)
	s.write(twoProducts)
	s.sync()
	before := skuRows(t)
	succeeded := s.status().LastSuccessfulSyncAt

	valid := `{"erpId": "7", "sku": "SKU007", "name": "Cinto", "active": true}`
	for name, test := range map[string]struct{ content, code string }{
		"outage":            {`{"unavailable": true}`, "source_unavailable"},
		"not JSON":          {`{`, "invalid_data"},
		"no name":           {`{"products": [` + valid + `, {"erpId": "8", "sku": "SKU008"}]}`, "invalid_data"},
		"repeated product":  {`{"products": [` + valid + `,` + valid + `]}`, "invalid_data"},
		"repeated figure":   {`{"stock": [{"erpId": "1", "units": 1}, {"erpId": "1", "units": 2}]}`, "invalid_data"},
		"refused by the DB": {`{"products": [` + strings.Replace(valid, "Cinto", `Cin\u0000to`, 1) + `]}`, "internal"},
	} {
		t.Run(name, func(t *testing.T) {
			s.write(test.content)
			run := s.sync()
			if run.Status != api.Failed || run.Error == nil || run.Error.Code != test.code || run.Error.Message == "" {
				t.Errorf("run = %+v, error %+v", run, run.Error)
			}
			if after := skuRows(t); after != before {
				t.Error("a failed sync changed the products")
			}
		})
	}
	if status := s.status(); !status.Stale || !status.LastSuccessfulSyncAt.Equal(*succeeded) {
		t.Errorf("after several failures: %+v", status)
	}
	if c := s.connection(); c.State != api.Connected || c.Provider == nil || *c.Provider != "fake" || c.LastError == nil || c.RunningSyncId != nil {
		t.Errorf("connection = %+v", c)
	}

	s.write(twoProducts)
	s.sync()
	s.write(`{"unavailable": true}`)
	s.sync()
	if s.status().Stale {
		t.Error("one failure already makes the data stale")
	}

	// The last run succeeded, but nothing has run since. The interval in these tests is an hour.
	s.write(twoProducts)
	s.sync()
	for age, stale := range map[string]bool{"2 hours 59 minutes": false, "3 hours 1 minute": true} {
		if _, err := ownerDB.Exec(t.Context(), "UPDATE sync_runs SET finished_at = now() - $1::interval", age); err != nil {
			t.Fatal(err)
		}
		if s.status().Stale != stale {
			t.Errorf("a success %s ago: stale = %v", age, !stale)
		}
	}
}

type brokenSource struct{ err error }

func (b brokenSource) Products(context.Context) ([]erp.Product, error) { return nil, b.err }
func (b brokenSource) Stock(context.Context) ([]erp.Stock, error)      { return nil, b.err }
func (b brokenSource) Orders(context.Context) ([]erp.Order, error)     { return nil, b.err }

func TestConnectionThatNeedsAnAdministrator(t *testing.T) {
	s := newSyncTest(t, brokenSource{fmt.Errorf("%w: internal detail", erp.ErrNeedsAdministrator)})
	s.sync()
	w := s.call("GET", "/integrations/erp", "")
	c := decode[api.ErpConnection](t, w, 200)
	if c.State != api.ActionRequired || c.Provider != nil || c.LastError == nil || c.LastError.Code != "needs_administrator" {
		t.Errorf("connection = %+v", c)
	}
	if strings.Contains(w.Body.String(), "internal detail") {
		t.Errorf("the ERP's error reached the client: %s", w.Body)
	}
}

func TestSyncWithoutAConnection(t *testing.T) {
	resetWarehouse(t)
	admin := adminToken(t)
	wantProblem(t, post(admin, "/integrations/erp/sync-runs", uuid.NewString(), ""), 409, "not_connected")
	c := decode[api.ErpConnection](t, call("GET", "/integrations/erp", admin, ""), 200)
	if c.State != api.NotConnected || c.Provider != nil || c.LastError != nil {
		t.Errorf("connection = %+v", c)
	}
	wantProblem(t, call("GET", "/integrations/erp/sync-runs/"+uuid.NewString(), admin, ""), 404, "not_found")
}

func TestOneSyncAtATime(t *testing.T) {
	s := newSyncTest(t, nil)
	s.write(twoProducts)
	key := uuid.NewString()
	first := s.call("POST", "/integrations/erp/sync-runs", key)
	run := decode[api.SyncRun](t, first, 202)
	if other := decode[api.SyncRun](t, s.call("POST", "/integrations/erp/sync-runs", uuid.NewString()), 202); other.Id != run.Id {
		t.Error("a second run started")
	}
	if c := s.connection(); c.RunningSyncId == nil || *c.RunningSyncId != run.Id {
		t.Errorf("connection = %+v", c)
	}
	s.syncer.runOpen(t.Context())
	// A retry returns the first answer and starts nothing.
	if again := s.call("POST", "/integrations/erp/sync-runs", key); again.Body.String() != first.Body.String() {
		t.Errorf("retry = %s, first %s", again.Body, first.Body)
	}
	if n := count(t, "SELECT count(*) FROM sync_runs"); n != 1 {
		t.Errorf("%d runs, want 1", n)
	}
}

func TestSyncerRunsAtTheStartOnScheduleAndOnDemand(t *testing.T) {
	s := newSyncTest(t, nil)
	s.write(twoProducts)
	insert(t, "INSERT INTO sync_runs (warehouse_id) SELECT id FROM warehouses") // left by a process that stopped
	s.syncer.interval = 300 * time.Millisecond
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { s.syncer.Run(ctx); close(done) }()
	defer func() { cancel(); <-done }()

	waitFor := func(what, sql string, args ...any) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); count(t, sql, args...) == 0; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("no " + what)
			}
		}
	}
	waitFor("interrupted run", "SELECT count(*) FROM sync_runs WHERE error_code = 'interrupted'")
	waitFor("first run", "SELECT count(*) FROM sync_runs WHERE status = 'succeeded'")
	run := decode[api.SyncRun](t, s.call("POST", "/integrations/erp/sync-runs", uuid.NewString()), 202)
	waitFor("run on demand", "SELECT count(*) FROM sync_runs WHERE id = $1 AND status = 'succeeded'", run.Id)
	waitFor("scheduled runs", "SELECT count(*) / 4 FROM sync_runs WHERE status = 'succeeded'")
}

func TestScheduleGivesTheERPAPause(t *testing.T) {
	s := newSyncTest(t, nil) // syncs every hour
	for _, c := range []struct {
		name, finished, code string
		want                 int
	}{
		{"a long sync just ended", "1 minute", "", 0},
		{"a quick sync at the last tick", "59 minutes", "", 1},
		{"a failure just now", "1 minute", "source_unavailable", 0},
		{"the server stopped during a sync", "1 minute", "interrupted", 1},
	} {
		execOwner(t, "DELETE FROM sync_runs")
		exec(t, `INSERT INTO sync_runs (warehouse_id, status, started_at, finished_at, error_code)
			SELECT id, CASE $2 WHEN '' THEN 'succeeded' ELSE 'failed' END, now() - interval '2 hours', now() - $1::interval, nullif($2, '')
			FROM warehouses`, c.finished, c.code)
		if err := s.syncer.openScheduled(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := count(t, "SELECT count(*) FROM sync_runs WHERE status = 'running'"); n != c.want {
			t.Errorf("%s: %d runs opened, want %d", c.name, n, c.want)
		}
	}
}

func TestSampleFileIsValid(t *testing.T) {
	fake := erp.Fake{Path: "../erp/sample.json"}
	products, err := fake.Products(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	stock, err := fake.Stock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := checkImport(products, stock, nil); err != nil || len(products) == 0 || len(stock) == 0 {
		t.Errorf("%d products, %d figures, %v", len(products), len(stock), err)
	}
}

func TestSyncErrorsNeverHoldTheCause(t *testing.T) {
	s := newSyncTest(t, brokenSource{fmt.Errorf("%w: token abc", erp.ErrUnavailable)})
	body, err := json.Marshal(s.sync())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(body), "abc") {
		t.Errorf("run = %s", body)
	}
}
