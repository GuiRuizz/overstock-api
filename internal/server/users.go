package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

const userColumns = "id, username, display_name, role, active, version"

func scanUser(row pgx.CollectableRow) (u api.User, err error) {
	err = row.Scan(&u.Id, &u.Username, &u.DisplayName, &u.Role, &u.Active, &u.Version)
	return u, err
}

func (s *server) ListUsers(w http.ResponseWriter, r *http.Request, params api.ListUsersParams) {
	limit := 50
	if params.Limit != nil {
		limit = *params.Limit
	}
	var after []byte
	if params.Cursor != nil {
		var err error
		if after, err = base64.RawURLEncoding.DecodeString(*params.Cursor); err != nil {
			writeError(w, r, invalid(api.FieldError{Field: "cursor", Code: "invalid"}))
			return
		}
	}
	rows, _ := s.db.Query(r.Context(),
		"SELECT "+userColumns+" FROM users WHERE username > $1 ORDER BY username LIMIT $2", string(after), limit+1)
	users, err := pgx.CollectRows(rows, scanUser)
	if err != nil {
		writeError(w, r, err)
		return
	}
	page := api.UserPage{Items: users}
	if len(users) > limit {
		page.Items = users[:limit]
		next := base64.RawURLEncoding.EncodeToString([]byte(users[limit-1].Username))
		page.NextCursor = &next
	}
	writeJSON(w, http.StatusOK, page)
}

func (s *server) CreateUser(w http.ResponseWriter, r *http.Request, params api.CreateUserParams) {
	var body api.UserCreate
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	request, err := json.Marshal(body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	release, err := takeArgonSlot(r.Context())
	if err != nil {
		writeError(w, r, err)
		return
	}
	// The request holds a password, so its hash must be as hard to guess from as the password's own.
	requestHash := argon(append([]byte("createUser"), request...), params.IdempotencyKey[:], argonTime, argonMemory)
	passwordHash := hashPassword(body.Password)
	release()

	s.idempotent(w, r, params.IdempotencyKey, requestHash, http.StatusCreated, func(ctx context.Context, tx pgx.Tx) (any, error) {
		user, err := insertUser(ctx, tx, body, passwordHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, conflict("username_taken")
		}
		return user, err
	})
}

// insertUser returns pgx.ErrNoRows if the username is taken.
func insertUser(ctx context.Context, tx pgx.Tx, u api.UserCreate, passwordHash string) (api.User, error) {
	rows, _ := tx.Query(ctx, `
		INSERT INTO users (username, display_name, role, password_hash) VALUES ($1, $2, $3, $4)
		ON CONFLICT (username) DO NOTHING RETURNING `+userColumns,
		u.Username, u.DisplayName, u.Role, passwordHash)
	return pgx.CollectExactlyOneRow(rows, scanUser)
}

func (s *server) UpdateUser(w http.ResponseWriter, r *http.Request, userID uuid.UUID) {
	var body api.UserUpdate
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	var passwordHash *string
	if body.Password != nil {
		release, err := takeArgonSlot(r.Context())
		if err != nil {
			writeError(w, r, err)
			return
		}
		hash := hashPassword(*body.Password)
		release()
		passwordHash = &hash
	}

	var updated api.User
	err := pgx.BeginFunc(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		// Locking every active administrator stops two requests from removing the last two at once.
		rows, _ := tx.Query(ctx, "SELECT "+userColumns+` FROM users
			WHERE id = $1 OR (role = 'admin' AND active) ORDER BY id FOR UPDATE`, userID)
		locked, err := pgx.CollectRows(rows, scanUser)
		if err != nil {
			return err
		}
		var before *api.User
		otherAdmins := 0
		for _, u := range locked {
			if u.Id == userID {
				before = &u
			} else {
				otherAdmins++
			}
		}
		if before == nil {
			return problemError{Status: http.StatusNotFound, Code: "not_found"}
		}
		if before.Version != body.Version {
			return conflict("version_conflict")
		}

		rows, _ = tx.Query(ctx, `
			UPDATE users SET display_name = coalesce($2, display_name), role = coalesce($3, role),
				active = coalesce($4, active), password_hash = coalesce($5, password_hash), version = version + 1
			WHERE id = $1 RETURNING `+userColumns, userID, body.DisplayName, body.Role, body.Active, passwordHash)
		if updated, err = pgx.CollectExactlyOneRow(rows, scanUser); err != nil {
			return err
		}
		wasAdmin := before.Role == api.Admin && before.Active
		isAdmin := updated.Role == api.Admin && updated.Active
		if wasAdmin && !isAdmin && otherAdmins == 0 {
			return conflict("last_admin")
		}
		if passwordHash != nil || before.Role != updated.Role || before.Active != updated.Active {
			_, err = tx.Exec(ctx, "DELETE FROM sessions WHERE user_id = $1", userID)
		}
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, updated)
}

// CreateFirstAdmin adds an administrator, only while there is no active one.
func CreateFirstAdmin(ctx context.Context, db *pgxpool.Pool, username, displayName, password string) error {
	contract, err := loadContract()
	if err != nil {
		return err
	}
	user := api.UserCreate{Username: username, DisplayName: displayName, Role: api.Admin, Password: password}
	if fields := validateUser(contract, user); len(fields) > 0 {
		return fmt.Errorf("invalid user: %v", fields)
	}
	passwordHash := hashPassword(password)
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "LOCK TABLE users IN SHARE ROW EXCLUSIVE MODE"); err != nil {
			return err
		}
		var exists bool
		err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM users WHERE role = 'admin' AND active)").Scan(&exists)
		if err != nil {
			return err
		}
		if exists {
			return errors.New("there is already an active administrator, who can create users")
		}
		_, err = insertUser(ctx, tx, user, passwordHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("the username is taken")
		}
		return err
	})
}
