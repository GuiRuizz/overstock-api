// Package server implements the HTTP API described in docs/openapi.yaml.
package server

import (
	"context"
	"crypto/rand"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

const basePath = "/api/v1"

var (
	public []api.AccountRole
	admins = []api.AccountRole{api.AccountAdmin}
	// everyone in a company. The superadmin is in none.
	everyone   = []api.AccountRole{api.AccountAdmin, api.AccountStaff}
	superadmin = []api.AccountRole{api.AccountSuperadmin}
	signedIn   = []api.AccountRole{api.AccountAdmin, api.AccountStaff, api.AccountSuperadmin}
)

// allowedRoles is what the server enforces. A test compares it with `x-roles` in the contract.
var allowedRoles = map[string][]api.AccountRole{
	"GET /meta":                     public,
	"POST /auth/login":              public,
	"POST /auth/logout":             signedIn,
	"GET /me":                       signedIn,
	"GET /users":                    admins,
	"POST /users":                   admins,
	"PATCH /users/{userId}":         admins,
	"GET /companies":                superadmin,
	"POST /companies":               superadmin,
	"PATCH /companies/{companyId}":  superadmin,
	"DELETE /companies/{companyId}": superadmin,
	"GET /companies/{companyId}/support-messages":          superadmin,
	"POST /companies/{companyId}/support-messages":         superadmin,
	"GET /support-messages":                                admins,
	"GET /companies/{companyId}/users":                     superadmin,
	"POST /companies/{companyId}/users":                    superadmin,
	"PATCH /companies/{companyId}/users/{userId}":          superadmin,
	"PUT /companies/{companyId}/support-messages/read":     superadmin,
	"PUT /support-messages/read":                           admins,
	"GET /support-messages/unread":                         {api.AccountAdmin, api.AccountSuperadmin},
	"PUT /company/photo":                                   admins,
	"DELETE /company/photo":                                admins,
	"GET /photos/{photoId}":                                signedIn,
	"POST /support-messages":                               admins,
	"GET /layout":                                          everyone,
	"PUT /layout/floor":                                    admins,
	"POST /rooms":                                          admins,
	"PATCH /rooms/{roomId}":                                admins,
	"DELETE /rooms/{roomId}":                               admins,
	"POST /columns":                                        admins,
	"PATCH /columns/{columnId}":                            admins,
	"DELETE /columns/{columnId}":                           admins,
	"GET /locations/{locationId}":                          everyone,
	"GET /skus":                                            everyone,
	"GET /skus/{skuId}":                                    everyone,
	"POST /placements":                                     admins,
	"GET /placements/reported-missing":                     admins,
	"POST /placements/{placementId}/corrections":           admins,
	"POST /placements/{placementId}/moves":                 everyone,
	"GET /stock-movements":                                 admins,
	"GET /orders":                                          everyone,
	"GET /orders/{orderId}":                                everyone,
	"POST /orders/{orderId}/picking/start":                 everyone,
	"POST /orders/{orderId}/picking/reallocate":            everyone,
	"POST /orders/{orderId}/picking/release":               everyone,
	"POST /orders/{orderId}/picking/complete":              everyone,
	"POST /orders/{orderId}/picks":                         everyone,
	"POST /orders/{orderId}/picks/{pickId}/undo":           everyone,
	"POST /orders/{orderId}/not-found-reports":             everyone,
	"POST /orders/{orderId}/returns":                       everyone,
	"GET /stock-settings":                                  everyone,
	"PATCH /stock-settings":                                admins,
	"GET /counts":                                          everyone,
	"POST /counts":                                         everyone,
	"GET /counts/{countId}":                                everyone,
	"GET /counts/{countId}/locations":                      everyone,
	"POST /counts/{countId}/locations/{locationId}/finish": everyone,
	"GET /counts/{countId}/not-found-skus":                 everyone,
	"POST /counts/{countId}/complete":                      everyone,
	"POST /counts/{countId}/cancel":                        admins,
	"GET /counts/{countId}/result":                         admins,
	"GET /sync/status":                                     everyone,
	"GET /integrations/erp":                                admins,
	"PUT /integrations/erp":                                admins,
	"DELETE /integrations/erp":                             admins,
	"PUT /integrations/erp/webhook":                        admins,
	"GET /webhooks/erp/{secret}":                           public,
	"POST /webhooks/erp/{secret}":                          public,
	"POST /integrations/erp/sync-runs":                     admins,
	"GET /integrations/erp/sync-runs/{syncRunId}":          admins,
	"GET /events":                                          everyone,
}

// built lists the operations that work. All the others answer 501.
var built = map[string]bool{
	"GET /companies":                                       true,
	"POST /companies":                                      true,
	"PATCH /companies/{companyId}":                         true,
	"DELETE /companies/{companyId}":                        true,
	"GET /companies/{companyId}/support-messages":          true,
	"POST /companies/{companyId}/support-messages":         true,
	"GET /support-messages":                                true,
	"GET /companies/{companyId}/users":                     true,
	"POST /companies/{companyId}/users":                    true,
	"PATCH /companies/{companyId}/users/{userId}":          true,
	"PUT /companies/{companyId}/support-messages/read":     true,
	"PUT /support-messages/read":                           true,
	"GET /support-messages/unread":                         true,
	"PUT /company/photo":                                   true,
	"DELETE /company/photo":                                true,
	"GET /photos/{photoId}":                                true,
	"POST /support-messages":                               true,
	"GET /orders":                                          true,
	"GET /orders/{orderId}":                                true,
	"POST /orders/{orderId}/picking/start":                 true,
	"POST /orders/{orderId}/picking/reallocate":            true,
	"POST /orders/{orderId}/picking/release":               true,
	"POST /orders/{orderId}/picking/complete":              true,
	"POST /orders/{orderId}/picks":                         true,
	"POST /orders/{orderId}/picks/{pickId}/undo":           true,
	"POST /orders/{orderId}/not-found-reports":             true,
	"POST /orders/{orderId}/returns":                       true,
	"GET /counts":                                          true,
	"POST /counts":                                         true,
	"GET /counts/{countId}":                                true,
	"GET /counts/{countId}/locations":                      true,
	"POST /counts/{countId}/locations/{locationId}/finish": true,
	"GET /counts/{countId}/not-found-skus":                 true,
	"POST /counts/{countId}/complete":                      true,
	"POST /counts/{countId}/cancel":                        true,
	"GET /counts/{countId}/result":                         true,
	"GET /sync/status":                                     true,
	"GET /integrations/erp":                                true,
	"PUT /integrations/erp":                                true,
	"DELETE /integrations/erp":                             true,
	"PUT /integrations/erp/webhook":                        true,
	"GET /webhooks/erp/{secret}":                           true,
	"POST /webhooks/erp/{secret}":                          true,
	"POST /integrations/erp/sync-runs":                     true,
	"GET /integrations/erp/sync-runs/{syncRunId}":          true,
	"GET /skus":                                  true,
	"GET /skus/{skuId}":                          true,
	"POST /placements":                           true,
	"GET /placements/reported-missing":           true,
	"POST /placements/{placementId}/corrections": true,
	"POST /placements/{placementId}/moves":       true,
	"GET /stock-movements":                       true,
	"GET /meta":                                  true,
	"POST /auth/login":                           true,
	"POST /auth/logout":                          true,
	"GET /me":                                    true,
	"GET /users":                                 true,
	"POST /users":                                true,
	"PATCH /users/{userId}":                      true,
	"GET /layout":                                true,
	"PUT /layout/floor":                          true,
	"POST /rooms":                                true,
	"PATCH /rooms/{roomId}":                      true,
	"DELETE /rooms/{roomId}":                     true,
	"POST /columns":                              true,
	"PATCH /columns/{columnId}":                  true,
	"DELETE /columns/{columnId}":                 true,
	"GET /locations/{locationId}":                true,
	"GET /stock-settings":                        true,
	"PATCH /stock-settings":                      true,
}

type server struct {
	// Nil. It only provides the methods of operations that are not built, which are never called.
	api.ServerInterface
	db        *pgxpool.Pool
	syncer    *Syncer
	photos    PhotoStore // nil without a storage
	meta      api.Meta
	attempts  attempts
	dummyHash string
}

// New returns the handler of the whole API. Without a store for photos, everything else still works.
func New(db *pgxpool.Pool, syncer *Syncer, photos PhotoStore, minimumAppVersion string) (http.Handler, error) {
	contract, err := loadContract()
	if err != nil {
		return nil, fmt.Errorf("read the contract: %w", err)
	}
	s := &server{
		db:        db,
		syncer:    syncer,
		photos:    photos,
		meta:      api.Meta{ContractVersion: contract.Info.Version, MinimumAppVersion: minimumAppVersion},
		attempts:  attempts{byID: map[string]attemptCount{}},
		dummyHash: hashPassword(rand.Text()),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("/", notFound)
	api.HandlerWithOptions(s, api.StdHTTPServerOptions{
		BaseRouter:       router{ServeMux: mux, server: s, contract: contract},
		ErrorHandlerFunc: badParameter,
	})

	// The browser sends the session cookie by itself, so changes from other sites are refused.
	sameOrigin := http.NewCrossOriginProtection()
	sameOrigin.SetDenyHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeProblem(w, r, api.Problem{Status: http.StatusForbidden, Code: "cross_origin_refused"})
	}))
	return logRequests(sameOrigin.Handler(mux)), nil
}

// router receives the routes from the generated code and puts the shared checks in front of them.
type router struct {
	*http.ServeMux
	server   *server
	contract *openapi3.T
}

func (m router) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	method, path, _ := strings.Cut(pattern, " ")
	roles, listed := allowedRoles[pattern]
	if !listed {
		panic("no roles for " + pattern)
	}
	if built[pattern] {
		handler = validate(m.contract, method, path, handler)
	} else {
		handler = notBuilt
	}
	if len(roles) > 0 {
		handler = m.server.authorize(roles, featureOf[pattern], handler)
	}
	m.ServeMux.HandleFunc(method+" "+basePath+path, handler)
}

func (s *server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		slog.WarnContext(ctx, "database not ready", "request_id", requestID(ctx), "error", err)
		writeProblem(w, r, api.Problem{Status: http.StatusServiceUnavailable, Code: "not_ready"})
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) GetMeta(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, s.meta)
}

// Cleanup deletes ended sessions, and idempotency keys after the 7 days the contract promises.
func Cleanup(ctx context.Context, db *pgxpool.Pool) error {
	if _, err := db.Exec(ctx, "DELETE FROM sessions WHERE expires_at <= now()"); err != nil {
		return err
	}
	_, err := db.Exec(ctx, "DELETE FROM idempotency_keys WHERE created_at < now() - interval '7 days'")
	return err
}
