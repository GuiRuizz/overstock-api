package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

const testPassword = "correct horse battery"

var testPasswordHash = sync.OnceValue(func() string { return hashPassword(testPassword) })

func newRequest(method, path, token, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	return r
}

func call(method, path, token, body string) *httptest.ResponseRecorder {
	return serveTest(testAPI, newRequest(method, basePath+path, token, body))
}

func exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := testDB.Exec(t.Context(), sql, args...); err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, sql string, args ...any) (n int) {
	t.Helper()
	if err := testDB.QueryRow(t.Context(), sql, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func decode[T any](t *testing.T, w *httptest.ResponseRecorder, status int) (v T) {
	t.Helper()
	if w.Code != status {
		t.Fatalf("got %d %s, want %d", w.Code, w.Body, status)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	return v
}

// addUser gives each user a new name, so tests do not share sign-in limits.
func addUser(t *testing.T, role api.Role) (u api.User) {
	t.Helper()
	err := pgx.BeginFunc(t.Context(), testDB, func(tx pgx.Tx) (err error) {
		u, err = insertUser(t.Context(), tx, testCompany, api.UserCreate{Username: newUsername(), DisplayName: "Test", Role: role}, testPasswordHash())
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func newUsername() string { return "u-" + uuid.NewString() }

func userLogin(username, password, client string) string {
	return fmt.Sprintf(`{"username":%q,"password":%q,"client":%q}`, username, password, client)
}

func login(username, password, client string) *httptest.ResponseRecorder {
	return call("POST", "/auth/login", "", userLogin(username, password, client))
}

func signIn(t *testing.T, username string) string {
	t.Helper()
	return *decode[api.LoginResponse](t, login(username, testPassword, "app"), 200).Token
}

func TestSignInFromTheApp(t *testing.T) {
	user := addUser(t, api.Staff)
	w := login(user.Username, testPassword, "app")
	resp := decode[api.LoginResponse](t, w, 200)
	if resp.Token == nil || w.Header().Get("Set-Cookie") != "" {
		t.Fatalf("want a token and no cookie, got %s and %q", w.Body, w.Header().Get("Set-Cookie"))
	}
	if resp.ExpiresAt.Location() != time.UTC {
		t.Errorf("expiresAt is not in UTC: %s", w.Body)
	}
	if left := time.Until(resp.ExpiresAt); left < appIdle-time.Minute || left > appIdle+time.Minute {
		t.Errorf("session lasts %s", left)
	}
	if n := count(t, "SELECT count(*) FROM sessions WHERE token_hash = $1", []byte(*resp.Token)); n != 0 {
		t.Error("the token is stored as it is")
	}

	me := decode[api.CurrentUser](t, call("GET", "/me", *resp.Token, ""), 200)
	if !reflect.DeepEqual(me, resp.User) || me.Id != user.Id || me.Role != api.AccountStaff || me.Warehouse.Name == "" {
		t.Errorf("me = %+v, sign-in said %+v", me, resp.User)
	}

	if w := call("POST", "/auth/logout", *resp.Token, ""); w.Code != http.StatusNoContent {
		t.Fatalf("logout = %d %s", w.Code, w.Body)
	}
	wantProblem(t, call("GET", "/me", *resp.Token, ""), 401, "unauthenticated")
}

func TestSignInFromTheWeb(t *testing.T) {
	w := login(addUser(t, api.Admin).Username, testPassword, "web")
	resp := decode[api.LoginResponse](t, w, 200)
	if !strings.Contains(w.Body.String(), `"token":null`) {
		t.Errorf("the token is in the body: %s", w.Body)
	}
	if left := time.Until(resp.ExpiresAt); left < webIdle-time.Minute || left > webIdle+time.Minute {
		t.Errorf("session lasts %s", left)
	}
	cookie := w.Result().Cookies()[0]
	if cookie.Name != "__Host-overstock_session" || !cookie.HttpOnly || !cookie.Secure || cookie.Path != "/" ||
		cookie.Domain != "" || cookie.SameSite != http.SameSiteStrictMode {
		t.Errorf("cookie = %+v", cookie)
	}

	send := func(method, path, site string) *httptest.ResponseRecorder {
		r := newRequest(method, basePath+path, "", "")
		r.AddCookie(cookie)
		r.Header.Set("Sec-Fetch-Site", site)
		return serveTest(testAPI, r)
	}
	decode[api.CurrentUser](t, send("GET", "/me", "same-origin"), 200)
	wantProblem(t, send("POST", "/auth/logout", "cross-site"), 403, "cross_origin_refused")
	w = send("POST", "/auth/logout", "same-origin")
	if w.Code != http.StatusNoContent || w.Result().Cookies()[0].MaxAge != -1 {
		t.Errorf("logout = %d, cookies %v", w.Code, w.Result().Cookies())
	}
	wantProblem(t, send("GET", "/me", "same-origin"), 401, "unauthenticated")
}

func TestSignInRefused(t *testing.T) {
	user := addUser(t, api.Staff)
	inactive := addUser(t, api.Staff)
	exec(t, "UPDATE users SET active = false WHERE id = $1", inactive.Id)

	wantProblem(t, login(user.Username, "wrong", "app"), 401, "unauthenticated")
	wantProblem(t, login(newUsername(), testPassword, "app"), 401, "unauthenticated")
	wantProblem(t, login(inactive.Username, testPassword, "app"), 401, "unauthenticated")
	wantProblem(t, login(user.Username, testPassword, "tv"), 400, "validation_failed")
	wantProblem(t, call("POST", "/auth/login", "", "{"), 400, "validation_failed")
	wantProblem(t, login("a\x00b", testPassword, "app"), 400, "validation_failed")
	wantProblem(t, call("POST", "/auth/login", "", `{"username":"`+strings.Repeat("a", maxLoginBytes)+`"}`), 413, "request_too_large")
}

func TestSignInAttemptsAreLimited(t *testing.T) {
	user := addUser(t, api.Staff)
	for range maxAttempts {
		wantProblem(t, login(user.Username, "wrong", "app"), 401, "unauthenticated")
	}
	w := login(user.Username, testPassword, "app")
	wantProblem(t, w, 429, "rate_limited")
	if w.Header().Get("Retry-After") == "" {
		t.Error("no Retry-After")
	}
	signIn(t, addUser(t, api.Staff).Username)
}

func TestAttemptsWindow(t *testing.T) {
	a := attempts{byID: map[string]attemptCount{}}
	start := time.Now()
	for range maxAttempts {
		if wait := a.add("x", start); wait != 0 {
			t.Fatalf("wait %s", wait)
		}
	}
	if wait := a.add("x", start.Add(time.Minute)); wait != attemptsWindow-time.Minute {
		t.Errorf("wait %s", wait)
	}
	if wait := a.add("x", start.Add(attemptsWindow)); wait != 0 {
		t.Errorf("still waiting %s after the window", wait)
	}
	a.clear("x")
	if len(a.byID) != 0 {
		t.Error("not cleared")
	}
}

func TestSessionExpiresWithoutUse(t *testing.T) {
	token := signIn(t, addUser(t, api.Staff).Username)
	exec(t, "UPDATE sessions SET expires_at = now() + interval '1 minute' WHERE token_hash = $1", hashToken(token))
	decode[api.CurrentUser](t, call("GET", "/me", token, ""), 200)
	if n := count(t, "SELECT count(*) FROM sessions WHERE token_hash = $1 AND expires_at > now() + interval '29 days'", hashToken(token)); n != 1 {
		t.Error("use did not move the expiry")
	}

	exec(t, "UPDATE sessions SET expires_at = now() WHERE token_hash = $1", hashToken(token))
	wantProblem(t, call("GET", "/me", token, ""), 401, "unauthenticated")

	if err := Cleanup(t.Context(), testDB); err != nil {
		t.Fatal(err)
	}
	if n := count(t, "SELECT count(*) FROM sessions WHERE token_hash = $1", hashToken(token)); n != 0 {
		t.Error("cleanup kept an expired session")
	}
}

// waitForBlocked returns once n requests wait for a row lock that another transaction holds.
func waitForBlocked(t *testing.T, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); count(t, "SELECT count(*) FROM pg_locks WHERE NOT granted") < n; {
		if time.Now().After(deadline) {
			t.Fatalf("fewer than %d requests are waiting", n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// A sign-in that already checked the old password or account must not get a session after the change.
func TestUserChangedDuringSignIn(t *testing.T) {
	for _, change := range []string{"password_hash = 'changed'", "active = false"} {
		t.Run(change, func(t *testing.T) {
			user := addUser(t, api.Staff)
			tx, err := testDB.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(t.Context())
			if _, err := tx.Exec(t.Context(), "UPDATE users SET "+change+" WHERE id = $1", user.Id); err != nil {
				t.Fatal(err)
			}
			result := make(chan *httptest.ResponseRecorder, 1)
			go func() { result <- login(user.Username, testPassword, "app") }()
			waitForBlocked(t, 1)
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			wantProblem(t, <-result, 401, "unauthenticated")
			if n := count(t, "SELECT count(*) FROM sessions WHERE user_id = $1", user.Id); n != 0 {
				t.Errorf("%d sessions", n)
			}
		})
	}
}

func TestHashingSlotsAreLimited(t *testing.T) {
	for range cap(argonSlots) {
		argonSlots <- struct{}{}
	}
	free := sync.OnceFunc(func() {
		for range cap(argonSlots) {
			<-argonSlots
		}
	})
	defer free()

	username := addUser(t, api.Staff).Username
	start := time.Now()
	wantProblem(t, login(username, testPassword, "app"), 503, "server_busy")
	if waited := time.Since(start); waited < argonWait || waited > argonWait+time.Second {
		t.Errorf("answered after %s, want about %s", waited, argonWait)
	}

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	start = time.Now()
	for range maxAttempts {
		r := newRequest("POST", basePath+"/auth/login", "", userLogin(username, testPassword, "app"))
		serveTest(testAPI, r.WithContext(ctx))
	}
	if waited := time.Since(start); waited > argonWait/2 {
		t.Errorf("cancelled requests waited %s", waited)
	}

	// None of them took a slot, so none counts as an attempt.
	free()
	signIn(t, username)
}

func createUser(token, key, body string) *httptest.ResponseRecorder {
	r := newRequest("POST", basePath+"/users", token, body)
	if key != "" {
		r.Header.Set("Idempotency-Key", key)
	}
	return serveTest(testAPI, r)
}

func userBody(username, password string) string {
	return fmt.Sprintf(`{"username":%q,"displayName":"Ana","role":"staff","password":%q}`, username, password)
}

func TestCreateUser(t *testing.T) {
	admin := signIn(t, addUser(t, api.Admin).Username)
	name, key := newUsername(), uuid.NewString()

	first := createUser(admin, key, userBody(name, testPassword))
	user := decode[api.User](t, first, 201)
	if user.Username != name || user.DisplayName != "Ana" || user.Role != api.Staff || !user.Active || user.Version != 1 {
		t.Errorf("user = %+v", user)
	}
	signIn(t, name)

	again := createUser(admin, key, userBody(name, testPassword))
	if again.Code != 201 || again.Body.String() != first.Body.String() {
		t.Errorf("retry = %d %s, first %s", again.Code, again.Body, first.Body)
	}
	wantProblem(t, createUser(admin, key, userBody(name, "another password")), 422, "idempotency_key_reused")

	// A failed request is not stored, so the same key works afterwards.
	key = uuid.NewString()
	wantProblem(t, createUser(admin, key, userBody(name, testPassword)), 409, "username_taken")
	decode[api.User](t, createUser(admin, key, userBody(newUsername(), testPassword)), 201)

	// Keys belong to one user.
	other := signIn(t, addUser(t, api.Admin).Username)
	decode[api.User](t, createUser(other, key, userBody(newUsername(), testPassword)), 201)

	exec(t, "UPDATE idempotency_keys SET created_at = now() - interval '8 days' WHERE key = $1", key)
	if err := Cleanup(t.Context(), testDB); err != nil {
		t.Fatal(err)
	}
	if n := count(t, "SELECT count(*) FROM idempotency_keys WHERE key = $1", key); n != 0 {
		t.Error("cleanup kept an old key")
	}
	if n := count(t, "SELECT count(*) FROM idempotency_keys"); n == 0 {
		t.Error("cleanup deleted a recent key")
	}
}

func TestSimultaneousRetriesCreateOneUser(t *testing.T) {
	admin := signIn(t, addUser(t, api.Admin).Username)
	name, key := newUsername(), uuid.NewString()
	results := make([]*httptest.ResponseRecorder, 8)
	var wg sync.WaitGroup
	for i := range results {
		wg.Go(func() { results[i] = createUser(admin, key, userBody(name, testPassword)) })
	}
	wg.Wait()
	for _, w := range results {
		if w.Code != 201 || w.Body.String() != results[0].Body.String() {
			t.Errorf("got %d %s, want the same 201 for all", w.Code, w.Body)
		}
	}
	if n := count(t, "SELECT count(*) FROM users WHERE username = $1", name); n != 1 {
		t.Errorf("%d users", n)
	}
}

func TestInvalidUsersAreRefused(t *testing.T) {
	admin := signIn(t, addUser(t, api.Admin).Username)
	for name, test := range map[string]struct{ body, field string }{
		"short password":  {userBody("valid", "short-pw"), "password"},
		"username":        {userBody("Not Valid", testPassword), "username"},
		"role":            {`{"username":"valid","displayName":"A","role":"boss","password":"long enough pw"}`, "role"},
		"null name":       {`{"username":"valid","displayName":null,"role":"staff","password":"long enough pw"}`, "displayName"},
		"missing field":   {`{"username":"valid","displayName":"A","role":"staff"}`, "password"},
		"repeated fields": {`{"username":"valid","displayName":"A","role":"staff","password":"short-pw","password":"long enough pw"}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			w := createUser(admin, uuid.NewString(), test.body)
			p := wantProblem(t, w, 400, "validation_failed")
			if test.field != "" && (p.Errors == nil || (*p.Errors)[0].Field != test.field) {
				t.Errorf("errors = %s, want field %s", w.Body, test.field)
			}
			if strings.Contains(w.Body.String(), "short-pw") {
				t.Errorf("the password is in the answer: %s", w.Body)
			}
		})
	}
	valid := userBody(newUsername(), testPassword)
	for _, key := range []string{"", "not-a-uuid"} {
		w := createUser(admin, key, valid)
		if p := wantProblem(t, w, 400, "validation_failed"); p.Errors == nil || (*p.Errors)[0].Field != "Idempotency-Key" {
			t.Errorf("key %q: %s", key, w.Body)
		}
	}
	// A name in another case is an unknown field, not a way around the checks.
	extra := strings.TrimSuffix(valid, "}") + `,"PASSWORD":"x"}`
	decode[api.User](t, createUser(admin, uuid.NewString(), extra), 201)
	if n := count(t, "SELECT count(*) FROM users WHERE username = 'valid'"); n != 0 {
		t.Error("an invalid user was created")
	}
}

func updateUser(token string, id uuid.UUID, body string) *httptest.ResponseRecorder {
	return call("PATCH", "/users/"+id.String(), token, body)
}

func TestUpdateUserEndsSessions(t *testing.T) {
	admin := signIn(t, addUser(t, api.Admin).Username)
	for change, ends := range map[string]bool{
		`"displayName":"New"`:             false,
		`"role":"staff"`:                  false, // no change
		`"role":"admin"`:                  true,
		`"active":false`:                  true,
		`"password":"a brand new secret"`: true,
	} {
		t.Run(change, func(t *testing.T) {
			user := addUser(t, api.Staff)
			token := signIn(t, user.Username)
			updated := decode[api.User](t, updateUser(admin, user.Id, `{"version":1,`+change+`}`), 200)
			if updated.Version != 2 {
				t.Errorf("version = %d", updated.Version)
			}
			w := call("GET", "/me", token, "")
			if ends {
				wantProblem(t, w, 401, "unauthenticated")
			} else {
				decode[api.CurrentUser](t, w, 200)
			}
		})
	}
}

func TestAdministratorsChangingThemselvesAreSignedOut(t *testing.T) {
	addUser(t, api.Admin) // so that the others are never the last one
	for _, change := range []string{`"role":"staff"`, `"active":false`, `"password":"a brand new secret"`} {
		t.Run(change, func(t *testing.T) {
			admin := addUser(t, api.Admin)
			token, otherDevice := signIn(t, admin.Username), signIn(t, admin.Username)
			decode[api.User](t, updateUser(token, admin.Id, `{"version":1,`+change+`}`), 200)
			wantProblem(t, call("GET", "/me", token, ""), 401, "unauthenticated")
			wantProblem(t, call("GET", "/me", otherDevice, ""), 401, "unauthenticated")
		})
	}
}

func TestUpdateUserRefused(t *testing.T) {
	admin := signIn(t, addUser(t, api.Admin).Username)
	user := addUser(t, api.Staff)
	decode[api.User](t, updateUser(admin, user.Id, `{"version":1,"password":"a brand new secret"}`), 200)
	wantProblem(t, login(user.Username, testPassword, "app"), 401, "unauthenticated")
	decode[api.LoginResponse](t, login(user.Username, "a brand new secret", "app"), 200)

	wantProblem(t, updateUser(admin, user.Id, `{"version":1,"displayName":"Old"}`), 409, "version_conflict")
	wantProblem(t, updateUser(admin, uuid.New(), `{"version":1}`), 404, "not_found")
	wantProblem(t, updateUser(admin, user.Id, `{"displayName":"No version"}`), 400, "validation_failed")
	wantProblem(t, call("PATCH", "/users/not-a-uuid", admin, `{"version":1}`), 400, "validation_failed")
}

func TestLastAdministratorStays(t *testing.T) {
	exec(t, "UPDATE users SET active = false WHERE role = 'admin'")
	a, b := addUser(t, api.Admin), addUser(t, api.Admin)
	tokenA, tokenB := signIn(t, a.Username), signIn(t, b.Username)

	// Each removes the other. The lock holds both back until both have started. One must stay.
	tx, err := testDB.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(t.Context())
	if _, err := tx.Exec(t.Context(), "SELECT FROM users WHERE id IN ($1, $2) ORDER BY id FOR UPDATE", a.Id, b.Id); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	var byA, byB *httptest.ResponseRecorder
	wg.Go(func() { byA = updateUser(tokenA, b.Id, `{"version":1,"role":"staff"}`) })
	wg.Go(func() { byB = updateUser(tokenB, a.Id, `{"version":1,"active":false}`) })
	waitForBlocked(t, 2)
	if err := tx.Commit(t.Context()); err != nil {
		t.Fatal(err)
	}
	wg.Wait()
	if (byA.Code == 200) == (byB.Code == 200) {
		t.Errorf("got %d and %d, want exactly one 200", byA.Code, byB.Code)
	}
	if n := count(t, "SELECT count(*) FROM users WHERE role = 'admin' AND active"); n != 1 {
		t.Fatalf("%d administrators left", n)
	}

	last, token := a, tokenA
	if byB.Code == 200 {
		last, token = b, tokenB
	}
	for _, change := range []string{`"role":"staff"`, `"active":false`} {
		wantProblem(t, updateUser(token, last.Id, `{"version":1,`+change+`}`), 409, "last_admin")
	}
	// The refusal changed nothing, not even the session.
	decode[api.User](t, updateUser(token, last.Id, `{"version":1,"displayName":"Still here"}`), 200)
}

func TestListUsersInPages(t *testing.T) {
	admin := signIn(t, addUser(t, api.Admin).Username)
	addUser(t, api.Staff)
	addUser(t, api.Staff)
	var names []string
	cursor := ""
	for {
		page := decode[api.UserPage](t, call("GET", "/users?limit=2&cursor="+cursor, admin, ""), 200)
		for _, u := range page.Items {
			names = append(names, u.Username)
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if n := count(t, "SELECT count(DISTINCT u) FROM unnest($1::text[]) u", names); n != len(names) || n != count(t, "SELECT count(*) FROM users WHERE role <> 'superadmin'") {
		t.Errorf("listed %d names, %d different", len(names), n)
	}
	for _, query := range []string{"limit=0", "limit=201", "limit=x", "cursor=***"} {
		wantProblem(t, call("GET", "/users?"+query, admin, ""), 400, "validation_failed")
	}
}

func TestCreateAdmin(t *testing.T) {
	exec(t, "UPDATE users SET active = false WHERE role = 'admin'")
	name := newUsername()
	err := CreateAdmin(t.Context(), testDB, "Armazém", name, "Ana", "short-pw")
	if err == nil || strings.Contains(err.Error(), "short-pw") {
		t.Fatalf("short password: %v", err)
	}
	if err := CreateAdmin(t.Context(), testDB, "Another", name, "Ana", testPassword); err == nil {
		t.Fatal("created an administrator without a company")
	}
	if err := CreateAdmin(t.Context(), testDB, "Armazém", name, "Ana", testPassword); err != nil {
		t.Fatal(err)
	}
	decode[api.UserPage](t, call("GET", "/users", signIn(t, name), ""), 200)
	if err := CreateAdmin(t.Context(), testDB, "Armazém", newUsername(), "Eva", testPassword); err == nil {
		t.Fatal("created a second administrator")
	}
}
