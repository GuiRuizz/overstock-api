package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

const userColumns = "id, username, display_name, role, active, version, created_at"

func scanUser(row pgx.CollectableRow) (u api.User, err error) {
	err = row.Scan(&u.Id, &u.Username, &u.DisplayName, &u.Role, &u.Active, &u.Version, &u.CreatedAt)
	return u, err
}

func (s *server) listUsers(w http.ResponseWriter, r *http.Request, warehouseID uuid.UUID, limitParam *int, cursor *string) {
	limit := pageLimit(limitParam)
	after, err := decodeCursor(cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	rows, _ := s.db.Query(r.Context(),
		"SELECT "+userColumns+" FROM users WHERE warehouse_id = $1 AND username > $2 ORDER BY username LIMIT $3",
		warehouseID, after, limit+1)
	users, err := pgx.CollectRows(rows, scanUser)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items, next := cutPage(users, limit, func(u api.User) string { return u.Username })
	writeJSON(w, http.StatusOK, api.UserPage{Items: items, NextCursor: next})
}

// createUser takes the name of the operation to tell apart requests that reuse a key.
func (s *server) createUser(w http.ResponseWriter, r *http.Request, warehouseID, key uuid.UUID, operation string) {
	var body api.UserCreate
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	requestHash, passwordHash, err := hashNewUser(r.Context(), operation, body, key, body.Password)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, key, requestHash, http.StatusCreated, func(ctx context.Context, tx pgx.Tx) (any, error) {
		if _, err := readCompany(ctx, tx, warehouseID); err != nil {
			return nil, err
		}
		user, err := insertUser(ctx, tx, warehouseID, body, passwordHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, conflict("username_taken")
		}
		return user, err
	})
}

// hashNewUser returns the hash of the request, for idempotent, and that of the password in it.
func hashNewUser(ctx context.Context, operation string, body any, key uuid.UUID, password string) (requestHash []byte, passwordHash string, err error) {
	request, err := json.Marshal(body)
	if err != nil {
		return nil, "", err
	}
	release, err := takeArgonSlot(ctx)
	if err != nil {
		return nil, "", err
	}
	defer release()
	// The request holds a password, so its hash must be as hard to guess from as the password's own.
	return argon(append([]byte(operation), request...), key[:], argonTime, argonMemory), hashPassword(password), nil
}

// insertUser returns pgx.ErrNoRows if the username is taken, in this company or another.
func insertUser(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID, u api.UserCreate, passwordHash string) (api.User, error) {
	rows, _ := tx.Query(ctx, `
		INSERT INTO users (username, display_name, role, password_hash, warehouse_id) VALUES ($1, $2, $3, $4, $5)
		ON CONFLICT (username) DO NOTHING RETURNING `+userColumns,
		u.Username, u.DisplayName, u.Role, passwordHash, warehouseID)
	return pgx.CollectExactlyOneRow(rows, scanUser)
}

func (s *server) updateUser(w http.ResponseWriter, r *http.Request, warehouseID, userID uuid.UUID) {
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
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		// Locking every active administrator of the company stops two requests from removing the last two at once.
		rows, _ := tx.Query(ctx, "SELECT "+userColumns+` FROM users
			WHERE warehouse_id = $2 AND (id = $1 OR (role = 'admin' AND active)) ORDER BY id FOR UPDATE`,
			userID, warehouseID)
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
			return errNotFound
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

func (s *server) ListUsers(w http.ResponseWriter, r *http.Request, params api.ListUsersParams) {
	s.listUsers(w, r, currentSession(r.Context()).user.Warehouse.Id, params.Limit, params.Cursor)
}

func (s *server) CreateUser(w http.ResponseWriter, r *http.Request, params api.CreateUserParams) {
	s.createUser(w, r, currentSession(r.Context()).user.Warehouse.Id, params.IdempotencyKey, "createUser")
}

func (s *server) UpdateUser(w http.ResponseWriter, r *http.Request, userID uuid.UUID) {
	s.updateUser(w, r, currentSession(r.Context()).user.Warehouse.Id, userID)
}

func (s *server) ListCompanyUsers(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ListCompanyUsersParams) {
	if _, err := readCompany(r.Context(), s.db, id); err != nil {
		writeError(w, r, err)
		return
	}
	s.listUsers(w, r, id, params.Limit, params.Cursor)
}

func (s *server) CreateCompanyUser(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.CreateCompanyUserParams) {
	s.createUser(w, r, id, params.IdempotencyKey, "createUser in "+id.String())
}

func (s *server) UpdateCompanyUser(w http.ResponseWriter, r *http.Request, id, userID uuid.UUID) {
	s.updateUser(w, r, id, userID)
}

// CreateAdmin adds an administrator to a company, only while it has no active one.
func CreateAdmin(ctx context.Context, db *pgxpool.Pool, company, username, displayName, password string) error {
	user := api.UserCreate{Username: username, DisplayName: displayName, Role: api.Admin, Password: password}
	if err := checkNewUser(user); err != nil {
		return err
	}
	passwordHash := hashPassword(password)
	return pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		var id uuid.UUID
		err := tx.QueryRow(ctx, "SELECT id FROM warehouses WHERE name = $1 FOR UPDATE", company).Scan(&id)
		if errors.Is(err, pgx.ErrNoRows) {
			return fmt.Errorf("there is no company named %q", company)
		}
		if err != nil {
			return err
		}
		var exists bool
		err = tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM users WHERE warehouse_id = $1 AND role = 'admin' AND active)", id).Scan(&exists)
		if err != nil {
			return err
		}
		if exists {
			return errors.New("the company already has an active administrator, who can create users")
		}
		_, err = insertUser(ctx, tx, id, user, passwordHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return errors.New("the username is taken")
		}
		return err
	})
}

// SetSuperadmin creates the only superadmin, or replaces their username, name and password.
func SetSuperadmin(ctx context.Context, db *pgxpool.Pool, username, displayName, password string) error {
	// The role is not checked, because the contract has none for a superadmin that others could ask for.
	if err := checkNewUser(api.UserCreate{Username: username, DisplayName: displayName, Role: api.Admin, Password: password}); err != nil {
		return err
	}
	passwordHash := hashPassword(password)
	err := pgx.BeginFunc(ctx, db, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `
			INSERT INTO users (username, display_name, role, password_hash) VALUES ($1, $2, 'superadmin', $3)
			ON CONFLICT (role) WHERE role = 'superadmin' DO UPDATE SET username = excluded.username,
				display_name = excluded.display_name, password_hash = excluded.password_hash, version = users.version + 1`,
			username, displayName, passwordHash)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "DELETE FROM sessions s USING users u WHERE u.id = s.user_id AND u.role = 'superadmin'")
		return err
	})
	if violates(err, "users_username_key") {
		return errors.New("the username is taken")
	}
	return err
}

func checkNewUser(user api.UserCreate) error {
	contract, err := loadContract()
	if err != nil {
		return err
	}
	if fields := validateUser(contract, user); len(fields) > 0 {
		return fmt.Errorf("invalid user: %v", fields)
	}
	return nil
}
