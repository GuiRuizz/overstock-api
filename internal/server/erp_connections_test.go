package server

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/internal/api"
	"github.com/GuiRuizz/overstock-api/internal/erp"
)

var testKey = bytes.Repeat([]byte("k"), 32)

func mustSyncer(db *pgxpool.Pool, source erp.Source) *Syncer {
	y, err := NewSyncer(db, source, testKey, time.Hour)
	if err != nil {
		panic(err)
	}
	return y
}

// testProtheus answers genericQuery with the rows of each table.
type testProtheus struct {
	rows   map[string]string
	status int
	before func() // runs during each request
}

func (p *testProtheus) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if p.before != nil {
		p.before()
	}
	if _, password, _ := r.BasicAuth(); password != "secret-password" {
		p.status = 401
	}
	if p.status != 0 {
		w.WriteHeader(p.status)
		return
	}
	rows := p.rows[r.FormValue("tables")]
	if strings.Contains(r.FormValue("where"), " > ") { // the page after the last row
		rows = ""
	}
	io.WriteString(w, `{"items": [`+rows+`]}`)
}

func newERPTest(t *testing.T) (syncTest, *testProtheus, func(change map[string]any) *httptest.ResponseRecorder) {
	t.Helper()
	s := newSyncTest(t, nil)
	p := &testProtheus{rows: map[string]string{
		"SB1": `{"b1_cod": "SKU001", "b1_desc": "Calça nova"}, {"b1_cod": "SKU009", "b1_desc": "Boné"}`,
		"SB2": `{"b2_cod": "SKU001", "b2_qatu": 7}`,
		"SC9": `{"c9_pedido": "000001", "c9_item": "01", "c9_sequen": "01", "c9_produto": "SKU001", "c9_qtdlib": 2}`,
	}}
	server := httptest.NewTLSServer(p)
	t.Cleanup(server.Close)
	s.syncer.client = server.Client()
	return s, p, func(change map[string]any) *httptest.ResponseRecorder {
		body := map[string]any{
			"provider": "protheus", "baseUrl": server.URL + "/rest/", "company": "01,0101", "site": "01", "username": "u", "password": "secret-password",
		}
		for field, value := range change {
			body[field] = value
		}
		content, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		return serveTest(s.api, newRequest("PUT", basePath+"/integrations/erp", s.admin, string(content)))
	}
}

func TestConnectAnERP(t *testing.T) {
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(previous)

	s, p, connect := newERPTest(t)
	s.write(`{"products": [
		{"erpId": "1", "sku": "SKU001", "name": "Calça", "active": true}, {"erpId": "SKU009", "sku": "SKU002", "name": "Camisa", "active": true}
	], "stock": [{"erpId": "1", "units": 50}], "orders": [{"erpId": "000001", "number": "A", "lines": [{"sku": "SKU001", "units": 1}]}]}`)
	s.sync()
	before := decode[api.SkuPage](t, s.call("GET", "/skus?q=SKU001", ""), 200).Items[0]

	w := connect(nil)
	c := decode[api.ErpConnection](t, w, 200)
	if c.State != api.Connected || *c.Provider != "protheus" || *c.Company != "01,0101" || *c.Site != "01" || c.HasWebhook || c.LastSuccessfulSyncAt != nil || c.RunningSyncId == nil ||
		!strings.HasSuffix(*c.BaseUrl, "/rest") {
		t.Errorf("connection = %+v", c)
	}
	var stored string
	if err := ownerDB.QueryRow(t.Context(), "SELECT c::text || encode(credentials, 'escape') FROM erp_connections c").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	s.syncer.runOpen(t.Context())
	if c := s.connection(); c.LastSuccessfulSyncAt == nil || c.LastError != nil {
		t.Errorf("after the first sync: %+v", c)
	}
	for where, text := range map[string]string{"answer": w.Body.String(), "database": stored, "log": log.String()} {
		if strings.Contains(text, "secret-password") {
			t.Errorf("the password is in the %s", where)
		}
	}

	// The same code is the same product. An equal ID from another ERP is not.
	sku := decode[api.SkuPage](t, s.call("GET", "/skus?q=SKU001", ""), 200).Items[0]
	if sku.Id != before.Id || sku.Name != "Calça nova" || !sku.Active || *sku.ErpUnits != 7 {
		t.Errorf("SKU001 = %+v", sku)
	}
	old := decode[api.SkuPage](t, s.call("GET", "/skus?q=SKU002", ""), 200).Items[0]
	if old.Name != "Camisa" || old.Active || old.ErpUnits != nil {
		t.Errorf("SKU002 = %+v", old)
	}
	orders := func() string {
		t.Helper()
		var list string
		err := testDB.QueryRow(t.Context(), `SELECT string_agg(number || ' ' || status || ' ' || ordered_units, ', ' ORDER BY o.id)
			FROM orders o JOIN order_lines n ON n.order_id = o.id`).Scan(&list)
		if err != nil {
			t.Fatal(err)
		}
		return list
	}
	if got := orders(); got != "A cancelled 0, 000001 open 2" {
		t.Errorf("orders = %s", got)
	}
	s.wantRun("repeated", s.sync(), 0, 0)

	// An order that is held in the ERP goes away, and comes back as a new one.
	released := p.rows["SC9"]
	p.rows["SC9"] = ""
	s.wantRun("held", s.sync(), 0, 1)
	p.rows["SC9"] = released
	s.sync()
	if got := orders(); got != "A cancelled 0, 000001 cancelled 0, 000001 open 2" {
		t.Errorf("orders = %s", got)
	}

	// The password stops working, and a new connection starts clean.
	p.status = 401
	if run := s.sync(); run.Error == nil || run.Error.Code != "needs_administrator" || s.connection().State != api.ActionRequired {
		t.Errorf("run = %+v", run)
	}
	p.status = 0
	if c := decode[api.ErpConnection](t, connect(nil), 200); c.State != api.Connected || c.LastError != nil {
		t.Errorf("connected again: %+v", c)
	}

	if w := s.call("DELETE", "/integrations/erp", ""); w.Code != 204 {
		t.Errorf("disconnect = %d %s", w.Code, w.Body)
	}
	if c := s.connection(); *c.Provider != "fake" || c.BaseUrl != nil {
		t.Errorf("after disconnecting: %+v", c)
	}
}

func TestRefusedERPConnections(t *testing.T) {
	s, p, connect := newERPTest(t)
	for name, test := range map[string]struct {
		change map[string]any
		field  string
	}{
		"plain HTTP":       {map[string]any{"baseUrl": "http://erp.example.com"}, "baseUrl"},
		"user in address":  {map[string]any{"baseUrl": "https://u:p@erp.example.com"}, "baseUrl"},
		"no site":          {map[string]any{"site": " "}, "site"},
		"no password":      {map[string]any{"password": ""}, "password"},
		"line break":       {map[string]any{"company": "01\r\nX: y"}, "company"},
		"no key, no user":  {map[string]any{"provider": "sap_s4hana", "username": ""}, "username"},
		"unknown provider": {map[string]any{"provider": "lexos_hub"}, "provider"},
	} {
		problem := wantProblem(t, connect(test.change), 400, "validation_failed")
		if problem.Errors == nil || (*problem.Errors)[0].Field != test.field {
			t.Errorf("%s: %+v", name, problem.Errors)
		}
	}
	wantProblem(t, connect(map[string]any{"password": "wrong"}), 422, "erp_refused")
	p.status = 500
	wantProblem(t, connect(nil), 422, "erp_unreachable")
	p.status = 404
	wantProblem(t, connect(nil), 422, "erp_unexpected_answer")
	p.status = 0
	p.rows["SB2"] = ""
	wantProblem(t, connect(nil), 422, "erp_no_data")
	if n := count(t, "SELECT count(*) FROM erp_connections"); n != 0 {
		t.Error("a refused connection was saved")
	}
	s.syncer.secrets = nil
	wantProblem(t, connect(nil), 503, "erp_connections_unavailable")
}

func TestERPWebhook(t *testing.T) {
	s, _, connect := newERPTest(t)
	wantProblem(t, s.call("PUT", "/integrations/erp/webhook", ""), 409, "not_connected")
	connect(nil)
	first := decode[api.ErpWebhook](t, s.call("PUT", "/integrations/erp/webhook", ""), 200).Secret
	secret := decode[api.ErpWebhook](t, s.call("PUT", "/integrations/erp/webhook", ""), 200).Secret
	if !s.connection().HasWebhook {
		t.Error("the connection shows no webhook")
	}

	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&log, nil)))
	defer slog.SetDefault(previous)
	hook := func(method, secret string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, webhookPath+secret, strings.NewReader("anything"))
		r.Header.Set("X-B1-Webhook-Token", "abc")
		return serveTest(s.api, r)
	}
	wantProblem(t, hook("POST", first), 404, "not_found")
	if w := hook("GET", secret); w.Code != 200 || strings.TrimSpace(w.Body.String()) != `{"Challenge":"abc"}` {
		t.Errorf("handshake = %d %s", w.Code, w.Body)
	}
	runs := func() int { return count(t, "SELECT count(*) FROM sync_runs") }
	s.syncer.runOpen(t.Context())
	if w := hook("POST", secret); w.Code != 204 || runs() != 1 {
		t.Errorf("a call right after a sync: %d, %d runs", w.Code, runs())
	}
	if _, err := ownerDB.Exec(t.Context(), "UPDATE sync_runs SET started_at = started_at - interval '1 minute'"); err != nil {
		t.Fatal(err)
	}
	if w := hook("POST", secret); w.Code != 204 || runs() != 2 {
		t.Errorf("a call a minute later: %d, %d runs", w.Code, runs())
	}
	if strings.Contains(log.String(), secret) {
		t.Error("the secret is in the log")
	}
}

func TestERPChangedDuringASync(t *testing.T) {
	s, p, connect := newERPTest(t)
	connect(nil)
	requests := 0
	p.before = func() {
		if requests++; requests == 1 {
			if _, err := testDB.Exec(t.Context(), "UPDATE erp_connections SET site = '02', connected_at = clock_timestamp()"); err != nil {
				t.Error(err)
			}
		}
	}
	s.syncer.runOpen(t.Context())
	if n := count(t, "SELECT count(*) FROM sync_runs WHERE status = 'succeeded'"); n != 1 || requests != 12 {
		t.Errorf("%d runs succeeded after %d requests", n, requests)
	}
}

func TestCredentialsOfAnotherCompanyOrKey(t *testing.T) {
	s, _, connect := newERPTest(t)
	connect(nil)
	other, err := NewSyncer(testDB, nil, bytes.Repeat([]byte("x"), 32), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := other.sourceOf(t.Context(), testCompany); err == nil {
		t.Error("another key opened the credentials")
	}
	c, err := readConnection(t.Context(), testDB, testCompany)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	if _, err := s.syncer.secrets.Open(nil, nil, c.Credentials, id[:]); err == nil {
		t.Error("another company opened the credentials")
	}
}
