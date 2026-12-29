package server

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

func writeJSON(w http.ResponseWriter, status int, body any) {
	writeBody(w, status, "application/json", body)
}

func writeProblem(w http.ResponseWriter, r *http.Request, p api.Problem) {
	p.Type = "about:blank"
	p.Title = http.StatusText(p.Status)
	p.RequestId = requestID(r.Context())
	writeBody(w, p.Status, "application/problem+json", p)
}

func writeBody(w http.ResponseWriter, status int, contentType string, body any) {
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	// The status is already sent, so a failed write can only mean that the client has gone.
	_ = json.NewEncoder(w).Encode(body)
}

// writeInternal logs the cause and hides it from the client.
func writeInternal(w http.ResponseWriter, r *http.Request, err error) {
	slog.ErrorContext(r.Context(), "request failed", "request_id", requestID(r.Context()), "error", err)
	writeProblem(w, r, api.Problem{Status: http.StatusInternalServerError, Code: "internal"})
}

func notFound(w http.ResponseWriter, r *http.Request) {
	writeProblem(w, r, api.Problem{Status: http.StatusNotFound, Code: "not_found"})
}

func notBuilt(w http.ResponseWriter, r *http.Request) {
	writeProblem(w, r, api.Problem{Status: http.StatusNotImplemented, Code: "not_implemented"})
}
