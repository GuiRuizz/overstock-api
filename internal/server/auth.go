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
	client    api.LoginRequestClient
	disabled  []string // what the superadmin turned off for the company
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

// authorize lets the request pass only for a signed-in user with one of the roles, unless the
// feature was turned off for the company on this platform.
func (s *server) authorize(roles []api.AccountRole, feature api.Feature, next http.HandlerFunc) http.HandlerFunc {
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
		if slices.Contains(current.disabled, featureKey(current.client, feature)) {
			writeProblem(w, r, api.Problem{Status: http.StatusForbidden, Code: "feature_disabled"})
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), sessionKey{}, current)))
	}
}

// unreadPath is asked for again and again by an open page. If that moved the expiry, a session that
// nobody uses would never end.
const unreadPath = basePath + "/support-messages/unread"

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
		UPDATE sessions s SET expires_at = CASE WHEN $2 THEN now() + s.idle_timeout ELSE s.expires_at END
		FROM users u LEFT JOIN warehouses w ON w.id = u.warehouse_id
		WHERE s.token_hash = $1 AND s.expires_at > now() AND u.id = s.user_id AND u.active AND w.active IS NOT FALSE
		RETURNING s.client, u.id, u.username, u.display_name, u.role, `+companyOfUser, current.tokenHash, r.URL.Path != unreadPath).
		Scan(&current.client, &u.Id, &u.Username, &u.DisplayName, &u.Role, &u.Warehouse.Id, &u.Warehouse.Name, &u.Warehouse.PhotoId, &current.disabled)
	if errors.Is(err, pgx.ErrNoRows) {
		return session{}, errUnauthenticated
	}
	u.Features = featuresOf(u.Role, current.client, current.disabled)
	return current, err
}

// companyOfUser selects the company w of a user. The superadmin has none, and gets an ID that matches no row.
const companyOfUser = "coalesce(w.id, '00000000-0000-0000-0000-000000000000'), coalesce(w.name, 'Overstock'), w.photo_id, w.disabled_features"

func featuresOf(role api.AccountRole, client api.LoginRequestClient, disabled []string) []api.Feature {
	if role == api.AccountSuperadmin {
		return []api.Feature{}
	}
	return enabledFeatures(client, disabled)
}

type account struct {
	passwordHash  string
	role          api.AccountRole
	companyActive bool
}

// checkPassword returns the account if the user is active and the password is right.
func (s *server) checkPassword(w http.ResponseWriter, r *http.Request, username, password string) (found account, err error) {
	// The slot comes first, so attempts are recorded, and kept in memory, no faster than hashes run.
	release, err := takeArgonSlot(r.Context())
	if err != nil {
		return account{}, err
	}
	defer release()
	err = s.db.QueryRow(r.Context(), `
		SELECT u.password_hash, u.role, w.active IS NOT FALSE
		FROM users u LEFT JOIN warehouses w ON w.id = u.warehouse_id WHERE u.username = $1 AND u.active`, username).
		Scan(&found.passwordHash, &found.role, &found.companyActive)
	known := !errors.Is(err, pgx.ErrNoRows)
	if known && err != nil {
		return account{}, err
	}
	// After the lookup, because PostgreSQL refuses some names, and those would be recorded without a hash.
	if wait := s.attempts.add(username, time.Now()); wait > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(int(math.Ceil(wait.Seconds()))))
		return account{}, problemError{Status: http.StatusTooManyRequests, Code: "rate_limited"}
	}
	if !known {
		// Take as long as for a real user, so the time does not tell which usernames exist.
		found.passwordHash = s.dummyHash
	}
	correct, err := verifyPassword(found.passwordHash, password)
	if err != nil {
		return account{}, err
	}
	if !known || !correct {
		return account{}, errUnauthenticated
	}
	s.attempts.clear(username)
	return found, nil
}

func (s *server) Login(w http.ResponseWriter, r *http.Request) {
	var body api.LoginRequest
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	found, err := s.checkPassword(w, r, body.Username, body.Password)
	switch {
	case err != nil:
	case !found.companyActive:
		err = problemError{Status: http.StatusForbidden, Code: "company_inactive"}
	case found.role == api.AccountSuperadmin && body.Client == api.App:
		err = problemError{Status: http.StatusForbidden, Code: "role_not_allowed"}
	}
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
	var disabled []string
	// The row lock and the repeated conditions stop a session from starting with a password or an
	// account that was changed while the password was being checked.
	err = s.db.QueryRow(r.Context(), `
		WITH u AS (
			SELECT * FROM users WHERE username = $1 AND active AND password_hash = $2 FOR SHARE
		), s AS (
			INSERT INTO sessions (token_hash, user_id, client, idle_timeout, expires_at)
			SELECT $3, id, $5, $4::interval, now() + $4::interval FROM u
			RETURNING expires_at
		)
		SELECT s.expires_at, u.id, u.username, u.display_name, u.role, `+companyOfUser+`
		FROM s, u LEFT JOIN warehouses w ON w.id = u.warehouse_id`,
		body.Username, found.passwordHash, hashToken(token), idle, body.Client).
		Scan(&resp.ExpiresAt, &u.Id, &u.Username, &u.DisplayName, &u.Role, &u.Warehouse.Id, &u.Warehouse.Name, &u.Warehouse.PhotoId, &disabled)
	if errors.Is(err, pgx.ErrNoRows) {
		err = errUnauthenticated
	}
	if err != nil {
		writeError(w, r, err)
		return
	}

	u.Features = featuresOf(u.Role, body.Client, disabled)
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
