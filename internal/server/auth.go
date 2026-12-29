package server

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

const (
	sessionCookie = "__Host-overstock_session"
	webIdle       = 12 * time.Hour
	appIdle       = 30 * 24 * time.Hour
)

var errUnauthenticated = problemError{Status: http.StatusUnauthorized, Code: "unauthenticated"}

type session struct {
	tokenHash []byte
	user      api.CurrentUser
}

type sessionKey struct{}

// currentSession is only for operations that need a role, because authorize puts the session there.
func currentSession(ctx context.Context) session {
	return ctx.Value(sessionKey{}).(session)
}

func hashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// authorize lets the request pass only for a signed-in user with one of the roles.
func (s *server) authorize(roles []api.Role, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		current, err := s.authenticate(r)
		if err != nil {
			writeError(w, r, err)
			return
		}
		if !slices.Contains(roles, current.user.Role) {
			writeProblem(w, r, api.Problem{Status: http.StatusForbidden, Code: "role_not_allowed"})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, current)))
	}
}

// authenticate finds the session of the request and moves its expiry forward.
func (s *server) authenticate(r *http.Request) (session, error) {
	var token string
	if header := r.Header.Get("Authorization"); header != "" {
		scheme, value, _ := strings.Cut(header, " ")
		if strings.EqualFold(scheme, "Bearer") {
			token = value
		}
	} else if cookie, err := r.Cookie(sessionCookie); err == nil {
		token = cookie.Value
	}
	if token == "" {
		return session{}, errUnauthenticated
	}

	current := session{tokenHash: hashToken(token)}
	u := &current.user
	err := s.db.QueryRow(r.Context(), `
		UPDATE sessions s SET expires_at = now() + s.idle_timeout
		FROM users u, warehouses w
		WHERE s.token_hash = $1 AND s.expires_at > now() AND u.id = s.user_id AND u.active
		RETURNING u.id, u.username, u.display_name, u.role, w.id, w.name`, current.tokenHash).
		Scan(&u.Id, &u.Username, &u.DisplayName, &u.Role, &u.Warehouse.Id, &u.Warehouse.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		return session{}, errUnauthenticated
	}
	return current, err
}

// checkPassword returns the stored hash if the user is active and the password is right.
func (s *server) checkPassword(w http.ResponseWriter, r *http.Request, username, password string) (string, error) {
	// The slot comes first, so attempts are recorded, and kept in memory, no faster than hashes run.
	release, err := takeArgonSlot(r.Context())
	if err != nil {
		return "", err
	}
	defer release()
	var passwordHash string
	err = s.db.QueryRow(r.Context(), "SELECT password_hash FROM users WHERE username = $1 AND active", username).
		Scan(&passwordHash)
	known := !errors.Is(err, pgx.ErrNoRows)
	if known && err != nil {
		return "", err
	}
	// After the lookup, because PostgreSQL refuses some names, and those would be recorded without a hash.
	if wait := s.attempts.add(username, time.Now()); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		return "", problemError{Status: http.StatusTooManyRequests, Code: "rate_limited"}
	}
	if !known {
		// Take as long as for a real user, so the time does not tell which usernames exist.
		passwordHash = s.dummyHash
	}
	correct, err := verifyPassword(passwordHash, password)
	if err != nil {
		return "", err
	}
	if !known || !correct {
		return "", errUnauthenticated
	}
	s.attempts.clear(username)
	return passwordHash, nil
}

func (s *server) Login(w http.ResponseWriter, r *http.Request) {
	var body api.LoginRequest
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	passwordHash, err := s.checkPassword(w, r, body.Username, body.Password)
	if err != nil {
		writeError(w, r, err)
		return
	}

	idle := webIdle
	if body.Client == api.App {
		idle = appIdle
	}
	token := rand.Text()
	resp := api.LoginResponse{}
	u := &resp.User
	// The row lock and the repeated conditions stop a session from starting with a password or an
	// account that was changed while the password was being checked.
	err = s.db.QueryRow(r.Context(), `
		WITH u AS (
			SELECT * FROM users WHERE username = $1 AND active AND password_hash = $2 FOR SHARE
		), s AS (
			INSERT INTO sessions (token_hash, user_id, idle_timeout, expires_at)
			SELECT $3, id, $4::interval, now() + $4::interval FROM u
			RETURNING expires_at
		)
		SELECT s.expires_at, u.id, u.username, u.display_name, u.role, w.id, w.name FROM s, u, warehouses w`,
		body.Username, passwordHash, hashToken(token), idle).
		Scan(&resp.ExpiresAt, &u.Id, &u.Username, &u.DisplayName, &u.Role, &u.Warehouse.Id, &u.Warehouse.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errUnauthenticated
	}
	if err != nil {
		writeError(w, r, err)
		return
	}

	if body.Client == api.App {
		resp.Token = &token
	} else {
		// No Max-Age: the server decides when the session ends, and its expiry moves with use.
		setSessionCookie(w, token, 0)
	}
	writeJSON(w, http.StatusOK, resp)
}

func setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{
		Name: sessionCookie, Value: value, Path: "/", MaxAge: maxAge,
		HttpOnly: true, Secure: true, SameSite: http.SameSiteStrictMode,
	})
}

func (s *server) Logout(w http.ResponseWriter, r *http.Request) {
	_, err := s.db.Exec(r.Context(), "DELETE FROM sessions WHERE token_hash = $1", currentSession(r.Context()).tokenHash)
	if err != nil {
		writeError(w, r, err)
		return
	}
	setSessionCookie(w, "", -1)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) GetCurrentUser(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, currentSession(r.Context()).user)
}
