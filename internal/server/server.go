// Package server implements the HTTP API described in docs/openapi.yaml.
package server

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/getkin/kin-openapi/openapi3"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/docs"
	"github.com/GuiRuizz/overstock-api/internal/api"
)

const basePath = "/api/v1"

// built lists the operations that work. All the others answer 501.
var built = map[string]bool{
	"GET /meta": true,
}

type server struct {
	// Nil. It only provides the methods of operations that are not built, which are never called.
	api.ServerInterface
	db   *pgxpool.Pool
	meta api.Meta
}

// New returns the handler of the whole API.
func New(db *pgxpool.Pool, minimumAppVersion string) (http.Handler, error) {
	contract, err := openapi3.NewLoader().LoadFromData(docs.OpenAPI)
	if err != nil {
		return nil, fmt.Errorf("read the contract: %w", err)
	}
	s := &server{
		db:   db,
		meta: api.Meta{ContractVersion: contract.Info.Version, MinimumAppVersion: minimumAppVersion},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("GET /readyz", s.ready)
	mux.HandleFunc("/", notFound)
	api.HandlerWithOptions(s, api.StdHTTPServerOptions{BaseRouter: router{mux}})
	return logRequests(mux), nil
}

// router receives the routes from the generated code.
type router struct{ *http.ServeMux }

func (m router) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	method, path, _ := strings.Cut(pattern, " ")
	if !built[pattern] {
		handler = notBuilt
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
