package server

import (
	"fmt"
	"testing"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

func TestSuperadminManagesTheUsersOfACompany(t *testing.T) {
	super := superadminToken(t)
	company, admin := newCompany(t, super, "Another")
	adminSession := signIn(t, admin)
	outsider := addUser(t, api.Staff)
	path := "/companies/" + company.Id.String() + "/users"
	users := func() []api.User { return decode[api.UserPage](t, call("GET", path, super, ""), 200).Items }

	first := users()
	if len(first) != 1 || first[0].Username != admin || first[0].CreatedAt.IsZero() {
		t.Fatalf("users = %+v", first)
	}
	key, name := uuid.NewString(), newUsername()
	created := decode[api.User](t, post(super, path, key, userBody(name, testPassword)), 201)
	if again := decode[api.User](t, post(super, path, key, userBody(name, testPassword)), 201); again.Id != created.Id {
		t.Error("the retry created another user")
	}
	if n := len(users()); n != 2 {
		t.Errorf("%d users", n)
	}
	if n := count(t, "SELECT count(*) FROM users WHERE id = $1 AND warehouse_id = $2", created.Id, company.Id); n != 1 {
		t.Error("the user is not in the company")
	}
	second, _ := newCompany(t, super, "Second")
	wantProblem(t, post(super, "/companies/"+second.Id.String()+"/users", key, userBody(name, testPassword)), 422, "idempotency_key_reused")
	wantProblem(t, post(super, path, uuid.NewString(), userBody(outsider.Username, testPassword)), 409, "username_taken")

	// A forgotten password.
	const newPassword = "another long password"
	decode[api.User](t, call("PATCH", path+"/"+first[0].Id.String(), super, fmt.Sprintf(`{"version":1,"password":%q}`, newPassword)), 200)
	wantProblem(t, call("GET", "/me", adminSession, ""), 401, "unauthenticated")
	wantProblem(t, login(admin, testPassword, "app"), 401, "unauthenticated")
	if w := login(admin, newPassword, "app"); w.Code != 200 {
		t.Errorf("the new password = %d %s", w.Code, w.Body)
	}

	wantProblem(t, call("PATCH", path+"/"+first[0].Id.String(), super, `{"version":2,"active":false}`), 409, "last_admin")
	wantProblem(t, call("PATCH", path+"/"+outsider.Id.String(), super, `{"version":1,"active":false}`), 404, "not_found")
	var self uuid.UUID
	if err := testDB.QueryRow(t.Context(), "SELECT id FROM users WHERE role = 'superadmin'").Scan(&self); err != nil {
		t.Fatal(err)
	}
	wantProblem(t, call("PATCH", path+"/"+self.String(), super, `{"version":1,"active":false}`), 404, "not_found")
	nobody := "/companies/" + uuid.NewString() + "/users"
	wantProblem(t, call("GET", nobody, super, ""), 404, "not_found")
	wantProblem(t, post(super, nobody, uuid.NewString(), userBody(newUsername(), testPassword)), 404, "not_found")
}

func TestUnreadSupportMessages(t *testing.T) {
	super := superadminToken(t)
	company, name := newCompany(t, super, "Another")
	admin := signIn(t, name)
	path := "/companies/" + company.Id.String() + "/support-messages"
	unread := func(token string) int {
		return decode[api.SupportUnread](t, call("GET", "/support-messages/unread", token, ""), 200).Count
	}
	send := func(token, to string) api.SupportMessage {
		return decode[api.SupportMessage](t, post(token, to, uuid.NewString(), `{"body":"x"}`), 201)
	}
	read := func(token, conversation string, m api.SupportMessage) int {
		return call("PUT", conversation+"/read", token, fmt.Sprintf(`{"lastMessageId":%q}`, m.Id)).Code
	}
	ofCompany := func() int {
		return decode[api.CompanyPage](t, call("GET", "/companies", super, ""), 200).Items[0].UnreadMessages
	}
	want := func(when string, forSuper, forAdmin int) {
		t.Helper()
		if s, c, a := unread(super), ofCompany(), unread(admin); s != forSuper || c != forSuper || a != forAdmin {
			t.Errorf("%s: superadmin %d and %d in the list, administrator %d; want %d and %d", when, s, c, a, forSuper, forAdmin)
		}
	}

	want("at first", 0, 0)
	question := send(admin, "/support-messages")
	latest := send(admin, "/support-messages")
	want("after two questions", 2, 0)
	if code := read(super, path, latest); code != 204 {
		t.Fatalf("read = %d", code)
	}
	want("once read", 0, 0)
	if code := read(super, path, question); code != 204 {
		t.Fatalf("read again = %d", code)
	}
	want("an older mark changes nothing", 0, 0)
	answer := send(super, path)
	want("after the answer", 0, 1)

	// Someone who joins later starts without the history, and each administrator has their own mark.
	other := newUsername()
	decode[api.User](t, post(admin, "/users", uuid.NewString(),
		fmt.Sprintf(`{"username":%q,"displayName":"x","role":"admin","password":%q}`, other, testPassword)), 201)
	otherToken := signIn(t, other)
	if n := unread(otherToken); n != 0 {
		t.Errorf("a new administrator has %d", n)
	}
	send(super, path)
	if code := read(admin, "/support-messages", answer); code != 204 {
		t.Fatalf("read = %d", code)
	}
	if a, b := unread(admin), unread(otherToken); a != 1 || b != 1 {
		t.Errorf("unread = %d and %d", a, b)
	}

	outsider := adminToken(t)
	if n := unread(outsider); n != 0 {
		t.Errorf("another company has %d", n)
	}
	if code := read(outsider, "/support-messages", answer); code != 404 {
		t.Errorf("another company marked it: %d", code)
	}
}

func TestAskingForUnreadMessagesDoesNotKeepTheSession(t *testing.T) {
	user := addUser(t, api.Admin)
	token := signIn(t, user.Username)
	expiresSoon := func() bool {
		return count(t, "SELECT count(*) FROM sessions WHERE user_id = $1 AND expires_at < now() + interval '2 minutes'", user.Id) == 1
	}
	exec(t, "UPDATE sessions SET expires_at = now() + interval '1 minute' WHERE user_id = $1", user.Id)
	if w := call("GET", "/support-messages/unread", token, ""); w.Code != 200 || !expiresSoon() {
		t.Errorf("status %d, expires soon: %t", w.Code, expiresSoon())
	}
	call("GET", "/me", token, "")
	if expiresSoon() {
		t.Error("using the API did not keep the session")
	}
}
