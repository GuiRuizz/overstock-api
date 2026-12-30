package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/internal/api"
	"github.com/GuiRuizz/overstock-api/internal/devdb"
	"github.com/GuiRuizz/overstock-api/migrations"
)

var (
	testDB  *pgxpool.Pool
	ownerDB *pgxpool.Pool // adds rows that the API cannot write yet
	testAPI http.Handler
	// testCompany is the only one, except while a test of companies runs.
	testCompany uuid.UUID
)

func TestMain(m *testing.M) {
	code, err := runTests(m)
	if err != nil {
		log.Fatal(err)
	}
	os.Exit(code)
}

func runTests(m *testing.M) (code int, err error) {
	ctx := context.Background()
	dir, err := os.MkdirTemp("", "overstock-test-")
	if err != nil {
		return 0, err
	}
	defer os.RemoveAll(dir)
	stop, err := devdb.Start(ctx, dir)
	if err != nil {
		return 0, err
	}
	defer func() {
		if stopErr := stop(); err == nil {
			err = stopErr
		}
	}()
	if _, err := migrations.Up(ctx, devdb.OwnerURL); err != nil {
		return 0, err
	}
	if testDB, err = OpenDB(ctx, devdb.APIURL); err != nil {
		return 0, err
	}
	defer testDB.Close()
	if ownerDB, err = OpenDB(ctx, devdb.OwnerURL); err != nil {
		return 0, err
	}
	defer ownerDB.Close()
	if err := ownerDB.QueryRow(ctx, "INSERT INTO warehouses (name) VALUES ('Armazém') RETURNING id").Scan(&testCompany); err != nil {
		return 0, err
	}
	if testAPI, err = New(testDB, NewSyncer(testDB, nil, time.Hour), testPhotos, "1.2.3"); err != nil {
		return 0, err
	}
	return m.Run(), nil
}

func serveTest(handler http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, r)
	if got := w.Header().Get("Cache-Control"); got != "no-store" && !(r.URL.Path == basePath+"/layout" && got == "private, no-cache") {
		panic(fmt.Sprintf("%s %s: Cache-Control = %q", r.Method, r.URL.Path, got))
	}
	return w
}

func wantProblem(t *testing.T, w *httptest.ResponseRecorder, status int, code string) api.Problem {
	t.Helper()
	var p api.Problem
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatalf("status %d, body is not a problem: %q", w.Code, w.Body)
	}
	if w.Code != status || p.Status != status || p.Code != code {
		t.Fatalf("got status %d, body %s; want %d %s", w.Code, w.Body, status, code)
	}
	if got := w.Header().Get("Content-Type"); got != "application/problem+json" {
		t.Errorf("Content-Type = %q", got)
	}
	if p.RequestId == "" || p.RequestId != w.Header().Get("X-Request-Id") || p.Type == "" || p.Title == "" {
		t.Errorf("incomplete problem: %+v", p)
	}
	return p
}

func testContract(t *testing.T) *openapi3.T {
	t.Helper()
	contract, err := loadContract()
	if err != nil {
		t.Fatal(err)
	}
	return contract
}

func TestMeta(t *testing.T) {
	w := serveTest(testAPI, httptest.NewRequest("GET", "/api/v1/meta", nil))
	want := fmt.Sprintf(`{"contractVersion":%q,"minimumAppVersion":"1.2.3"}`, testContract(t).Info.Version)
	if w.Code != http.StatusOK || strings.TrimSpace(w.Body.String()) != want {
		t.Fatalf("got %d %s, want %s", w.Code, w.Body, want)
	}
}

func TestHealthAndReadiness(t *testing.T) {
	closed, err := pgxpool.New(t.Context(), devdb.APIURL)
	if err != nil {
		t.Fatal(err)
	}
	closed.Close()
	withoutDB, err := New(closed, NewSyncer(closed, nil, time.Hour), nil, "1.0.0")
	if err != nil {
		t.Fatal(err)
	}

	for _, path := range []string{"/healthz", "/readyz"} {
		if w := serveTest(testAPI, httptest.NewRequest("GET", path, nil)); w.Code != http.StatusNoContent {
			t.Errorf("%s = %d", path, w.Code)
		}
	}
	if w := serveTest(withoutDB, httptest.NewRequest("GET", "/healthz", nil)); w.Code != http.StatusNoContent {
		t.Errorf("/healthz without database = %d", w.Code)
	}
	wantProblem(t, serveTest(withoutDB, httptest.NewRequest("GET", "/readyz", nil)), 503, "not_ready")
}

func TestUnknownPath(t *testing.T) {
	wantProblem(t, serveTest(testAPI, httptest.NewRequest("GET", "/api/v1/nothing", nil)), 404, "not_found")
}

func TestServerEnforcesTheRolesOfTheContract(t *testing.T) {
	tokens := map[string]string{}
	for path, item := range testContract(t).Paths.Map() {
		for method, op := range item.Operations() {
			t.Run(method+" "+path, func(t *testing.T) {
				call := func(token string) *httptest.ResponseRecorder {
					return serveTest(testAPI, newRequest(method, basePath+path, token, ""))
				}
				listed, _ := op.Extensions["x-roles"].([]any)
				if op.Security != nil && len(*op.Security) == 0 {
					if len(listed) > 0 {
						t.Fatal("the contract says both public and x-roles")
					}
					if w := call(""); w.Code == http.StatusUnauthorized {
						t.Fatal("a public operation asks for a session")
					}
					return
				}
				if len(listed) == 0 {
					t.Fatal("the contract gives neither x-roles nor `security: []`")
				}
				wantProblem(t, call(""), 401, "unauthenticated")
				wantProblem(t, call("not-a-token"), 401, "unauthenticated")
				for _, role := range []string{"admin", "staff", "superadmin"} {
					// Signing out ends the session, so that operation cannot share it.
					if tokens[role] == "" || path == "/auth/logout" {
						if role == "superadmin" {
							tokens[role] = superadminToken(t)
						} else {
							tokens[role] = signIn(t, addUser(t, api.Role(role)).Username)
						}
					}
					w := call(tokens[role])
					switch {
					case !slices.Contains(listed, any(role)):
						wantProblem(t, w, 403, "role_not_allowed")
					case !built[method+" "+path]:
						wantProblem(t, w, 501, "not_implemented")
					case w.Code == 401 || w.Code == 403 || w.Code >= 500:
						t.Errorf("%s got %d %s", role, w.Code, w.Body)
					}
					if path == "/auth/logout" {
						tokens[role] = ""
					}
				}
			})
		}
	}
}

func TestPanicAnswers500WithoutTheCause(t *testing.T) {
	h := logRequests(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic("secret cause") }))
	w := serveTest(h, httptest.NewRequest("GET", "/", nil))
	wantProblem(t, w, 500, "internal")
	if strings.Contains(w.Body.String(), "secret") {
		t.Errorf("the cause reached the client: %s", w.Body)
	}
}

func TestAPIUserCannotChangeTheSchema(t *testing.T) {
	if _, err := testDB.Exec(t.Context(), "CREATE TABLE x (id int)"); err == nil {
		t.Fatal("the API's database user created a table")
	}
}
