package server

import (
	"context"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// superadminToken replaces the superadmin, so only the last token works. They sign in only from the web.
func superadminToken(t *testing.T) string {
	t.Helper()
	name := newUsername()
	if err := SetSuperadmin(t.Context(), testDB, name, "Gui", testPassword); err != nil {
		t.Fatal(err)
	}
	return login(name, testPassword, "web").Result().Cookies()[0].Value
}

func companyBody(name, username string) string {
	return fmt.Sprintf(`{"name":%q,"admin":{"username":%q,"displayName":"Bia","password":%q}}`, name, username, testPassword)
}

// newCompany registers a company that is gone after the test, and returns the name of its administrator.
func newCompany(t *testing.T, superadmin, name string) (c api.Company, admin string) {
	t.Helper()
	admin = newUsername()
	c = decode[api.Company](t, post(superadmin, "/companies", uuid.NewString(), companyBody(name, admin)), 201)
	t.Cleanup(func() {
		resetWarehouse(t)
		exec := func(sql string) {
			if _, err := ownerDB.Exec(context.Background(), sql, c.Id); err != nil {
				t.Error(err)
			}
		}
		exec("DELETE FROM support_messages WHERE warehouse_id = $1")
		exec("SELECT delete_company($1)")
	})
	return c, admin
}

func patchCompany(token string, c api.Company, change string) *httptest.ResponseRecorder {
	return call("PATCH", "/companies/"+c.Id.String(), token, fmt.Sprintf(`{"version":%d,%s}`, c.Version, change))
}

func deleteCompany(token string, c api.Company) *httptest.ResponseRecorder {
	return call("DELETE", fmt.Sprintf("/companies/%s?version=%d", c.Id, c.Version), token, "")
}

func TestRegisterCompany(t *testing.T) {
	resetWarehouse(t)
	super := superadminToken(t)
	company, admin := newCompany(t, super, "  Loja Ágil ")
	if company.Name != "Loja Ágil" || !company.Active || company.Version != 1 || company.AwaitingReply || company.LastMessageAt != nil {
		t.Errorf("company = %+v", company)
	}
	token := signIn(t, admin)
	me := decode[api.CurrentUser](t, call("GET", "/me", token, ""), 200)
	if me.Role != api.AccountAdmin || me.Warehouse.Id != company.Id || me.Warehouse.Name != "Loja Ágil" {
		t.Errorf("me = %+v", me)
	}
	if layout := decode[api.Layout](t, call("GET", "/layout", token, ""), 200); layout.WarehouseId != company.Id || len(layout.Rooms) != 1 {
		t.Errorf("layout = %+v", layout)
	}

	before := count(t, "SELECT count(*) FROM warehouses")
	wantProblem(t, post(super, "/companies", uuid.NewString(), companyBody("LOJA ÁGIL", newUsername())), 409, "company_name_taken")
	wantProblem(t, post(super, "/companies", uuid.NewString(), companyBody("Another", admin)), 409, "username_taken")
	wantProblem(t, post(super, "/companies", uuid.NewString(), companyBody(" ", newUsername())), 400, "validation_failed")
	if n := count(t, "SELECT count(*) FROM warehouses"); n != before {
		t.Errorf("a refused company left %d rows", n-before)
	}

	page := decode[api.CompanyPage](t, call("GET", "/companies?limit=1", super, ""), 200)
	if page.Items[0].Id != company.Id || page.NextCursor == nil {
		t.Fatalf("first page = %+v", page)
	}
	page = decode[api.CompanyPage](t, call("GET", "/companies?limit=1&cursor="+*page.NextCursor, super, ""), 200)
	if page.Items[0].Id != testCompany || page.NextCursor != nil {
		t.Errorf("second page = %+v", page)
	}
}

func TestCompaniesDoNotReachEachOther(t *testing.T) {
	s := newSyncTest(t, nil)
	_, name := newCompany(t, superadminToken(t), "Another")
	other := signIn(t, name)
	const order = `"orders": [{"erpId": "o1", "number": "%s", "lines": [{"sku": "SKU001", "units": %d}]}]`
	s.write(strings.Replace(twoProducts, "{", "{"+fmt.Sprintf(order, "100", 2)+",", 1))
	s.sync() // of the first company only
	if got := listSkus(t, other, ""); got != "" {
		t.Fatalf("the other company sees %s", got)
	}
	request := newRequest("POST", basePath+"/integrations/erp/sync-runs", other, "")
	request.Header.Set("Idempotency-Key", uuid.NewString())
	decode[api.SyncRun](t, serveTest(s.api, request), 202)
	s.syncer.runOpen(t.Context())

	// The same products and orders exist in both, each with its own rows.
	mine := decode[api.OrderPage](t, volatileOrders(t, s.admin), 200).Items
	theirs := decode[api.OrderPage](t, volatileOrders(t, other), 200).Items
	if len(mine) != 1 || len(theirs) != 1 || mine[0].Id == theirs[0].Id {
		t.Fatalf("orders = %+v and %+v", mine, theirs)
	}
	line := decode[api.OrderDetail](t, call("GET", "/orders/"+theirs[0].Id.String(), other, ""), 200).Lines[0]
	theirSku := decode[api.SkuPage](t, call("GET", "/skus?q=SKU001", other, ""), 200).Items[0]
	if line.SkuId == nil || *line.SkuId != theirSku.Id {
		t.Errorf("the line %+v is not linked to the product of its company, %s", line, theirSku.Id)
	}

	sku := decode[api.SkuPage](t, call("GET", "/skus?q=SKU001", s.admin, ""), 200).Items[0]
	column := newColumn(t, s.admin, "A01", 1)
	room := decode[api.Layout](t, call("GET", "/layout", s.admin, ""), 200).Rooms[0]
	level := column.Levels[0].Id
	placement := decode[api.Placement](t, post(s.admin, "/placements", uuid.NewString(), fmt.Sprintf(`{"skuId":%q,"locationId":%q}`, sku.Id, level)), 201)
	counting := decode[api.Count](t, post(s.admin, "/counts", uuid.NewString(), `{"withQuantities":false}`), 201)
	staff := addUser(t, api.Staff)

	execOwner(t, "UPDATE placements SET reported_missing_at = now()")
	theirColumn := newColumn(t, other, "A01", 1)
	for path, body := range map[string]string{
		"PATCH /users/" + staff.Id.String():                           `{"version":1,"active":false}`,
		"PATCH /rooms/" + room.Id.String():                            fmt.Sprintf(`{"version":%d,"name":"x"}`, room.Version),
		"DELETE /rooms/" + room.Id.String() + "?version=1":            "",
		"PATCH /columns/" + column.Id.String():                        `{"version":1,"code":"B01"}`,
		"DELETE /columns/" + column.Id.String() + "?version=1":        "",
		"GET /locations/" + level.String():                            "",
		"GET /skus/" + sku.Id.String():                                "",
		"GET /orders/" + mine[0].Id.String():                          "",
		"POST /orders/" + mine[0].Id.String() + "/picking/start":      "",
		"POST /orders/" + mine[0].Id.String() + "/picking/reallocate": "",
		"GET /counts/" + counting.Id.String():                         "",
		"GET /counts/" + counting.Id.String() + "/locations":          "",
		"GET /counts/" + counting.Id.String() + "/not-found-skus":     "",
		"POST /counts/" + counting.Id.String() + "/cancel":            "",
		"POST /placements/" + placement.Id.String() + "/corrections":  fmt.Sprintf(`{"version":%d,"quantity":null,"reason":"wrong"}`, placement.Version),
		"POST /placements/" + placement.Id.String() + "/moves":        fmt.Sprintf(`{"toLocationId":%q}`, theirColumn.Levels[0].Id),
		"POST /placements": fmt.Sprintf(`{"skuId":%q,"locationId":%q}`, sku.Id, theirColumn.Levels[0].Id),
	} {
		t.Run(path, func(t *testing.T) {
			method, address, _ := strings.Cut(path, " ")
			r := newRequest(method, basePath+address, other, body)
			r.Header.Set("Idempotency-Key", uuid.NewString())
			wantProblem(t, serveTest(testAPI, r), 404, "not_found")
		})
	}
	if w := post(other, "/placements", uuid.NewString(), fmt.Sprintf(`{"skuId":%q,"locationId":%q}`, theirSku.Id, level)); w.Code != 404 {
		t.Errorf("their product went to a rack of the first company: %d %s", w.Code, w.Body)
	}
	for _, path := range []string{"/stock-movements", "/counts", "/placements/reported-missing"} {
		if w := call("GET", path, other, ""); w.Code == 200 && !strings.Contains(w.Body.String(), `"items":[]`) {
			t.Errorf("%s = %s", path, w.Body)
		}
	}
	users := decode[api.UserPage](t, call("GET", "/users", other, ""), 200).Items
	if len(users) != 1 || users[0].Username != name {
		t.Errorf("users = %+v", users)
	}
	if columns := decode[api.Layout](t, call("GET", "/layout", other, ""), 200).Columns; len(columns) != 1 || columns[0].Id != theirColumn.Id {
		t.Errorf("columns = %+v", columns)
	}
	// Their only administrator cannot leave, however many the first company has.
	wantProblem(t, updateUser(other, users[0].Id, `{"version":1,"active":false}`), 409, "last_admin")
}

// volatileOrders chooses volatile mode, because orders need it, and lists the orders.
func volatileOrders(t *testing.T, token string) *httptest.ResponseRecorder {
	t.Helper()
	if w := patchSettings(t, token, `"stockMode":"volatile"`); w.Code != 200 {
		t.Fatalf("settings: %d %s", w.Code, w.Body)
	}
	return call("GET", "/orders", token, "")
}

func TestDeactivateCompany(t *testing.T) {
	s := newSyncTest(t, nil)
	super := superadminToken(t)
	company, admin := newCompany(t, super, "Another")
	token := signIn(t, admin)

	company = decode[api.Company](t, patchCompany(super, company, `"active":false`), 200)
	wantProblem(t, call("GET", "/me", token, ""), 401, "unauthenticated")
	wantProblem(t, login(admin, testPassword, "app"), 403, "company_inactive")
	// The state of the company is only for who knows the password.
	wantProblem(t, login(admin, "not the password", "app"), 401, "unauthenticated")
	decode[api.CurrentUser](t, call("GET", "/me", s.admin, ""), 200)

	company = decode[api.Company](t, patchCompany(super, company, `"active":true,"name":"Renamed"`), 200)
	if company.Name != "Renamed" || company.Version != 3 {
		t.Errorf("company = %+v", company)
	}
	wantProblem(t, call("GET", "/me", token, ""), 401, "unauthenticated")
	signIn(t, admin)

	wantProblem(t, patchCompany(super, company, `"name":"ARMAZÉM"`), 409, "company_name_taken")
	company.Version--
	wantProblem(t, patchCompany(super, company, `"name":"x"`), 409, "version_conflict")
	company.Id = uuid.New()
	wantProblem(t, patchCompany(super, company, `"name":"x"`), 404, "not_found")
}

func TestDeleteCompany(t *testing.T) {
	s := newSyncTest(t, nil)
	super := superadminToken(t)
	s.write(strings.Replace(twoProducts, "{", `{"orders": [{"erpId": "o1", "number": "1", "lines": [{"sku": "SKU001", "units": 2}]}],`, 1))

	unused, admin := newCompany(t, super, "Unused")
	signIn(t, admin)
	insert(t, "INSERT INTO sync_runs (warehouse_id) VALUES ($1)", unused.Id)
	s.syncer.runOpen(t.Context())
	stale := unused
	stale.Version = 7
	wantProblem(t, deleteCompany(super, stale), 409, "version_conflict")
	if w := deleteCompany(super, unused); w.Code != 204 {
		t.Fatalf("delete = %d %s", w.Code, w.Body)
	}
	wantProblem(t, deleteCompany(super, unused), 404, "not_found")
	wantProblem(t, login(admin, testPassword, "app"), 401, "unauthenticated")

	used, admin := newCompany(t, super, "Used")
	newColumn(t, signIn(t, admin), "A01", 1)
	wantProblem(t, deleteCompany(super, used), 409, "company_in_use")
	signIn(t, admin) // the refusal deleted nothing

	if _, err := testDB.Exec(t.Context(), "DELETE FROM users WHERE username = $1", admin); err == nil {
		t.Error("the API's database user can delete users by itself")
	}
}

func TestOnlyOneSuperadmin(t *testing.T) {
	first := superadminToken(t)
	me := decode[api.CurrentUser](t, call("GET", "/me", first, ""), 200)
	if me.Role != api.AccountSuperadmin || me.Warehouse.Id != uuid.Nil {
		t.Errorf("me = %+v", me)
	}
	wantProblem(t, login(me.Username, testPassword, "app"), 403, "role_not_allowed")

	superadminToken(t)
	wantProblem(t, call("GET", "/me", first, ""), 401, "unauthenticated")
	if n := count(t, "SELECT count(*) FROM users WHERE role = 'superadmin'"); n != 1 {
		t.Errorf("%d superadmins", n)
	}
	_, err := testDB.Exec(t.Context(), "INSERT INTO users (username, display_name, role, password_hash) VALUES ($1, 'x', 'superadmin', 'x')", newUsername())
	if !violates(err, "users_one_superadmin") {
		t.Errorf("a second superadmin: %v", err)
	}

	admin := addUser(t, api.Admin)
	token := signIn(t, admin.Username)
	wantProblem(t, post(token, "/users", uuid.NewString(),
		fmt.Sprintf(`{"username":%q,"displayName":"x","role":"superadmin","password":%q}`, newUsername(), testPassword)), 400, "validation_failed")
	wantProblem(t, updateUser(token, admin.Id, `{"version":1,"role":"superadmin"}`), 400, "validation_failed")
	if err := SetSuperadmin(t.Context(), testDB, admin.Username, "Gui", testPassword); err == nil {
		t.Error("the superadmin took the name of another user")
	}
}

func TestSupportMessages(t *testing.T) {
	resetWarehouse(t)
	super := superadminToken(t)
	company, name := newCompany(t, super, "Another")
	admin := signIn(t, name)
	path := "/companies/" + company.Id.String() + "/support-messages"
	state := func() api.Company {
		return decode[api.CompanyPage](t, call("GET", "/companies", super, ""), 200).Items[0]
	}

	key := uuid.NewString()
	sent := decode[api.SupportMessage](t, post(admin, "/support-messages", key, `{"body":" Não consigo importar. "}`), 201)
	if sent.Body != "Não consigo importar." || sent.FromSupport || sent.AuthorName != "Bia" {
		t.Errorf("sent = %+v", sent)
	}
	decode[api.SupportMessage](t, post(admin, "/support-messages", key, `{"body":" Não consigo importar. "}`), 201)
	if c := state(); !c.AwaitingReply || c.LastMessageAt == nil || !c.LastMessageAt.Equal(sent.SentAt) {
		t.Errorf("after the question: %+v", c)
	}
	answer := decode[api.SupportMessage](t, post(super, path, uuid.NewString(), `{"body":"Vou ver."}`), 201)
	if !answer.FromSupport || answer.AuthorName != "Gui" {
		t.Errorf("answer = %+v", answer)
	}
	if c := state(); c.AwaitingReply {
		t.Errorf("after the answer: %+v", c)
	}

	// Both read the same conversation, once each message, newest first.
	for _, w := range []*httptest.ResponseRecorder{call("GET", "/support-messages", admin, ""), call("GET", path, super, "")} {
		if items := decode[api.SupportMessagePage](t, w, 200).Items; len(items) != 2 || items[0].Id != answer.Id || items[1].Id != sent.Id {
			t.Errorf("messages = %+v", items)
		}
	}
	if items := decode[api.SupportMessagePage](t, call("GET", "/support-messages", adminToken(t), ""), 200).Items; len(items) != 0 {
		t.Errorf("another company reads %+v", items)
	}
	wantProblem(t, post(admin, "/support-messages", uuid.NewString(), `{"body":"  "}`), 400, "validation_failed")
	nobody := "/companies/" + uuid.NewString() + "/support-messages"
	wantProblem(t, call("GET", nobody, super, ""), 404, "not_found")
	wantProblem(t, post(super, nobody, uuid.NewString(), `{"body":"x"}`), 404, "not_found")
	wantProblem(t, deleteCompany(super, company), 409, "company_in_use")
}
