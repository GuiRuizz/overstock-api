package server

import (
	"context"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

const messageColumns = "m.id, m.body, u.display_name, u.role = 'superadmin', m.sent_at, m.photo_id"

func scanMessage(row pgx.CollectableRow) (m api.SupportMessage, err error) {
	err = row.Scan(&m.Id, &m.Body, &m.AuthorName, &m.FromSupport, &m.SentAt, &m.PhotoId)
	return m, err
}

func (s *server) listMessages(w http.ResponseWriter, r *http.Request, warehouseID uuid.UUID, limitParam *int, cursor *string) {
	limit := pageLimit(limitParam)
	before, err := decodeIDCursor(cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	rows, _ := s.db.Query(r.Context(), "SELECT "+messageColumns+` FROM support_messages m JOIN users u ON u.id = m.author_id
		WHERE m.warehouse_id = $1 AND ($2::uuid IS NULL OR m.id < $2) ORDER BY m.id DESC LIMIT $3`, warehouseID, before, limit+1)
	list, err := pgx.CollectRows(rows, scanMessage)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items, next := cutPage(list, limit, func(m api.SupportMessage) string { return m.Id.String() })
	writeJSON(w, http.StatusOK, api.SupportMessagePage{Items: items, NextCursor: next})
}

func (s *server) sendMessage(w http.ResponseWriter, r *http.Request, warehouseID, key uuid.UUID) {
	var body api.SupportMessageInput
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	text := strings.TrimSpace(body.Body)
	if body.Photo != nil {
		if err := checkPhoto(*body.Photo); err != nil {
			writeError(w, r, err)
			return
		}
	} else if text == "" {
		writeError(w, r, invalid(api.FieldError{Field: "body", Code: "blank"}))
		return
	}
	requestHash, err := hashRequest(r, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, key, requestHash, http.StatusCreated, func(ctx context.Context, tx pgx.Tx) (any, error) {
		if _, err := readCompany(ctx, tx, warehouseID); err != nil {
			return nil, err
		}
		var photoID *uuid.UUID
		if body.Photo != nil {
			id, err := s.savePhoto(ctx, *body.Photo)
			if err != nil {
				return nil, err
			}
			photoID = &id
		}
		rows, _ := tx.Query(ctx, `
			WITH m AS (INSERT INTO support_messages (warehouse_id, author_id, body, photo_id) VALUES ($1, $2, $3, $4) RETURNING *)
			SELECT `+messageColumns+" FROM m JOIN users u ON u.id = m.author_id", warehouseID, currentSession(ctx).user.Id, text, photoID)
		return pgx.CollectExactlyOneRow(rows, scanMessage)
	})
}

func (s *server) ListSupportMessages(w http.ResponseWriter, r *http.Request, params api.ListSupportMessagesParams) {
	s.listMessages(w, r, currentSession(r.Context()).user.Warehouse.Id, params.Limit, params.Cursor)
}

func (s *server) AskSupport(w http.ResponseWriter, r *http.Request, params api.AskSupportParams) {
	s.sendMessage(w, r, currentSession(r.Context()).user.Warehouse.Id, params.IdempotencyKey)
}

func (s *server) ListCompanySupportMessages(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.ListCompanySupportMessagesParams) {
	if _, err := readCompany(r.Context(), s.db, id); err != nil {
		writeError(w, r, err)
		return
	}
	s.listMessages(w, r, id, params.Limit, params.Cursor)
}

func (s *server) AnswerCompany(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.AnswerCompanyParams) {
	s.sendMessage(w, r, id, params.IdempotencyKey)
}

// markRead remembers how far the current user has read a conversation. It never moves back.
func (s *server) markRead(w http.ResponseWriter, r *http.Request, warehouseID uuid.UUID) {
	var body api.SupportRead
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	tag, err := s.db.Exec(r.Context(), `
		INSERT INTO support_reads (user_id, warehouse_id, last_read_id)
		SELECT $1, warehouse_id, id FROM support_messages WHERE warehouse_id = $2 AND id = $3
		ON CONFLICT (user_id, warehouse_id) DO UPDATE
			SET last_read_id = greatest(support_reads.last_read_id, excluded.last_read_id)`,
		currentSession(r.Context()).user.Id, warehouseID, body.LastMessageId)
	if err == nil && tag.RowsAffected() == 0 {
		err = errNotFound
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) MarkSupportRead(w http.ResponseWriter, r *http.Request) {
	s.markRead(w, r, currentSession(r.Context()).user.Warehouse.Id)
}

func (s *server) MarkCompanySupportRead(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	s.markRead(w, r, id)
}

// CountUnreadSupport counts what the other side wrote. An administrator starts with what came after
// their account, not with all the history of the company.
func (s *server) CountUnreadSupport(w http.ResponseWriter, r *http.Request) {
	var unread api.SupportUnread
	err := s.db.QueryRow(r.Context(), `
		SELECT count(*) FROM users me
			JOIN support_messages m ON me.role = 'superadmin' OR (m.warehouse_id = me.warehouse_id AND m.sent_at > me.created_at)
			JOIN users author ON author.id = m.author_id AND (author.role = 'superadmin') <> (me.role = 'superadmin')
			LEFT JOIN support_reads r ON r.user_id = me.id AND r.warehouse_id = m.warehouse_id
		WHERE me.id = $1 AND (r.last_read_id IS NULL OR m.id > r.last_read_id)`,
		currentSession(r.Context()).user.Id).Scan(&unread.Count)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, unread)
}
