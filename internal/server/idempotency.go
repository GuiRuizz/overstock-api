package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// hashRequest identifies a request, for idempotent. Do not use it for a body that holds a password,
// because this hash is fast to guess from.
func hashRequest(r *http.Request, body any) ([]byte, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(append([]byte(r.Method+" "+r.URL.Path+"\n"), b...))
	return sum[:], nil
}

// idempotent runs change once for each key of the current user and answers with its result.
// The key, the change and the response are saved in one transaction, so a retry finds all or nothing.
func (s *server) idempotent(w http.ResponseWriter, r *http.Request, key uuid.UUID, requestHash []byte, status int,
	change func(context.Context, pgx.Tx) (any, error),
) {
	userID := currentSession(r.Context()).user.Id
	var response []byte
	err := pgx.BeginFunc(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		// If another request holds the same key, this waits until that one commits or rolls back.
		tag, err := tx.Exec(ctx, `
			INSERT INTO idempotency_keys (user_id, key, request_hash) VALUES ($1, $2, $3)
			ON CONFLICT DO NOTHING`, userID, key, requestHash)
		if err != nil {
			return err
		}
		if tag.RowsAffected() == 0 {
			var savedHash []byte
			err := tx.QueryRow(ctx, "SELECT request_hash, response FROM idempotency_keys WHERE user_id = $1 AND key = $2",
				userID, key).Scan(&savedHash, &response)
			if err == nil && !bytes.Equal(savedHash, requestHash) {
				err = problemError{Status: http.StatusUnprocessableEntity, Code: "idempotency_key_reused"}
			}
			return err
		}

		result, err := change(ctx, tx)
		if err != nil {
			return err
		}
		if response, err = json.Marshal(result); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE idempotency_keys SET response = $3 WHERE user_id = $1 AND key = $2",
			userID, key, response)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, status, json.RawMessage(response))
}
