package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// readCompanies returns the companies that match a condition on w, the warehouse that holds each one.
func readCompanies(ctx context.Context, q querier, condition string, args ...any) ([]api.Company, error) {
	rows, _ := q.Query(ctx, `
		SELECT w.id, w.name, w.active, w.version, w.disabled_features, coalesce(m.author_company IS NOT NULL, false), m.sent_at,
			(SELECT count(*) FROM support_messages n JOIN users u ON u.id = n.author_id
				WHERE n.warehouse_id = w.id AND u.role <> 'superadmin' AND n.id > coalesce((
					SELECT r.last_read_id FROM support_reads r JOIN users reader ON reader.id = r.user_id
					WHERE r.warehouse_id = w.id AND reader.role = 'superadmin'), '00000000-0000-0000-0000-000000000000'))
		FROM warehouses w LEFT JOIN LATERAL (
			SELECT m.sent_at, u.warehouse_id AS author_company FROM support_messages m JOIN users u ON u.id = m.author_id
			WHERE m.warehouse_id = w.id ORDER BY m.id DESC LIMIT 1
		) m ON true
		WHERE `+condition, args...)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c api.Company, err error) {
		var disabled []string
		err = row.Scan(&c.Id, &c.Name, &c.Active, &c.Version, &disabled, &c.AwaitingReply, &c.LastMessageAt, &c.UnreadMessages)
		c.Features = companyFeatures(disabled)
		return c, err
	})
}

func readCompany(ctx context.Context, q querier, id uuid.UUID) (api.Company, error) {
	found, err := readCompanies(ctx, q, "w.id = $1", id)
	if err == nil && len(found) == 0 {
		err = errNotFound
	}
	if err != nil {
		return api.Company{}, err
	}
	return found[0], nil
}

func companyName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", invalid(api.FieldError{Field: "name", Code: "blank"})
	}
	return name, nil
}

func (s *server) ListCompanies(w http.ResponseWriter, r *http.Request, params api.ListCompaniesParams) {
	limit := pageLimit(params.Limit)
	before, err := decodeIDCursor(params.Cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	list, err := readCompanies(r.Context(), s.db, "($1::uuid IS NULL OR w.id < $1) ORDER BY w.id DESC LIMIT $2", before, limit+1)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items, next := cutPage(list, limit, func(c api.Company) string { return c.Id.String() })
	writeJSON(w, http.StatusOK, api.CompanyPage{Items: items, NextCursor: next})
}

func (s *server) CreateCompany(w http.ResponseWriter, r *http.Request, params api.CreateCompanyParams) {
	var body api.CompanyCreate
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	name, err := companyName(body.Name)
	if err != nil {
		writeError(w, r, err)
		return
	}
	requestHash, passwordHash, err := hashNewUser(r.Context(), "createCompany", body, params.IdempotencyKey, body.Admin.Password)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, params.IdempotencyKey, requestHash, http.StatusCreated, func(ctx context.Context, tx pgx.Tx) (any, error) {
		var id uuid.UUID
		err := tx.QueryRow(ctx, "INSERT INTO warehouses (name) VALUES ($1) RETURNING id", name).Scan(&id)
		if violates(err, "warehouses_name_key") {
			return nil, conflict("company_name_taken")
		}
		if err != nil {
			return nil, err
		}
		// The layout always has a room, which the administrator can rename.
		if _, err := tx.Exec(ctx, "INSERT INTO rooms (warehouse_id, name) VALUES ($1, 'Sala principal')", id); err != nil {
			return nil, err
		}
		admin := api.UserCreate{Username: body.Admin.Username, DisplayName: body.Admin.DisplayName, Role: api.Admin}
		_, err = insertUser(ctx, tx, id, admin, passwordHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, conflict("username_taken")
		}
		if err != nil {
			return nil, err
		}
		return readCompany(ctx, tx, id)
	})
}

// lockCompany locks the row alone, so nothing of the company changes until the commit.
func lockCompany(ctx context.Context, tx pgx.Tx, id uuid.UUID, version int) error {
	wh, err := loadWarehouse(ctx, tx, id, "FOR UPDATE")
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err == nil && wh.version != version {
		return conflict("version_conflict")
	}
	return err
}

func (s *server) UpdateCompany(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	var body api.CompanyUpdate
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if body.Name != nil {
		name, err := companyName(*body.Name)
		if err != nil {
			writeError(w, r, err)
			return
		}
		body.Name = &name
	}
	var disabled []string // nil keeps what is saved
	if body.Features != nil {
		var err error
		if disabled, err = disabledFeatures(*body.Features); err != nil {
			writeError(w, r, err)
			return
		}
	}
	var company api.Company
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		if err := lockCompany(ctx, tx, id, body.Version); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE warehouses SET name = coalesce($2, name), active = coalesce($3, active),
				disabled_features = coalesce($4, disabled_features), version = version + 1
			WHERE id = $1`, id, body.Name, body.Active, disabled)
		if violates(err, "warehouses_name_key") {
			return conflict("company_name_taken")
		}
		if err != nil {
			return err
		}
		if body.Active != nil && !*body.Active {
			// Otherwise they would work again when the company does.
			_, err := tx.Exec(ctx, "DELETE FROM sessions s USING users u WHERE u.id = s.user_id AND u.warehouse_id = $1", id)
			if err != nil {
				return err
			}
		}
		company, err = readCompany(ctx, tx, id)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, company)
}

func (s *server) DeleteCompany(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.DeleteCompanyParams) {
	var photoID *uuid.UUID
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		if err := lockCompany(r.Context(), tx, id, params.Version); err != nil {
			return err
		}
		if err := tx.QueryRow(r.Context(), "SELECT photo_id FROM warehouses WHERE id = $1", id).Scan(&photoID); err != nil {
			return err
		}
		_, err := tx.Exec(r.Context(), "SELECT delete_company($1)", id)
		if e := (*pgconn.PgError)(nil); errors.As(err, &e) && e.Code == "23503" {
			return conflict("company_in_use") // something that must be kept refers to it
		}
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.dropPhoto(r.Context(), photoID)
	w.WriteHeader(http.StatusNoContent)
}
