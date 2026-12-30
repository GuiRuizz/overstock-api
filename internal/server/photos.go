package server

import (
	"bytes"
	"context"
	"image/jpeg"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// PhotoStore keeps the photos, which never change once saved.
type PhotoStore interface {
	Put(ctx context.Context, id uuid.UUID, jpeg []byte) error
	Get(ctx context.Context, id uuid.UUID) ([]byte, error)
	Remove(ctx context.Context, id uuid.UUID) error
}

const (
	maxPhotoSide = 4096
	photoTimeout = 15 * time.Second
)

var errPhotosUnavailable = problemError{Status: http.StatusServiceUnavailable, Code: "photos_unavailable"}

func checkPhoto(photo []byte) error {
	size, err := jpeg.DecodeConfig(bytes.NewReader(photo))
	if err != nil {
		return invalid(api.FieldError{Field: "photo", Code: "not_jpeg"})
	}
	if size.Width > maxPhotoSide || size.Height > maxPhotoSide {
		return invalid(api.FieldError{Field: "photo", Code: "dimensions"})
	}
	return nil
}

// withPhotos runs f on the storage, and hides its failures from the client.
func (s *server) withPhotos(ctx context.Context, f func(context.Context, PhotoStore) error) error {
	if s.photos == nil {
		return errPhotosUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, photoTimeout)
	defer cancel()
	if err := f(ctx, s.photos); err != nil {
		slog.ErrorContext(ctx, "photo storage failed", "request_id", requestID(ctx), "error", err)
		return errPhotosUnavailable
	}
	return nil
}

// savePhoto must run before the row that refers to the photo is committed.
// shortcut: a commit that fails after this leaves an unused file, clean them up if they ever take real space.
func (s *server) savePhoto(ctx context.Context, photo []byte) (id uuid.UUID, err error) {
	id = uuid.New()
	return id, s.withPhotos(ctx, func(ctx context.Context, store PhotoStore) error { return store.Put(ctx, id, photo) })
}

// dropPhoto removes a photo that nothing refers to any more. A failure is only logged, because the change
// that the person asked for is already saved.
func (s *server) dropPhoto(ctx context.Context, id *uuid.UUID) {
	if id != nil {
		_ = s.withPhotos(ctx, func(ctx context.Context, store PhotoStore) error { return store.Remove(ctx, *id) })
	}
}

// replaceCompanyPhoto also takes nil, for no photo.
func (s *server) replaceCompanyPhoto(w http.ResponseWriter, r *http.Request, id *uuid.UUID) {
	var old *uuid.UUID
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		company := currentSession(r.Context()).user.Warehouse.Id
		err := tx.QueryRow(r.Context(), "SELECT photo_id FROM warehouses WHERE id = $1 FOR UPDATE", company).Scan(&old)
		if err != nil {
			return err
		}
		_, err = tx.Exec(r.Context(), "UPDATE warehouses SET photo_id = $2 WHERE id = $1", company, id)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.dropPhoto(r.Context(), old)
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) SetCompanyPhoto(w http.ResponseWriter, r *http.Request) {
	var body api.PhotoInput
	err := readJSON(r, &body)
	if err == nil {
		err = checkPhoto(body.Photo)
	}
	var id uuid.UUID
	if err == nil {
		id, err = s.savePhoto(r.Context(), body.Photo)
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.replaceCompanyPhoto(w, r, &id)
}

func (s *server) RemoveCompanyPhoto(w http.ResponseWriter, r *http.Request) {
	s.replaceCompanyPhoto(w, r, nil)
}

func (s *server) GetPhoto(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	user := currentSession(r.Context()).user
	var allowed bool
	// Everyone in a company sees its photo, but only its administrators and the superadmin see the conversation.
	err := s.db.QueryRow(r.Context(), `
		SELECT EXISTS (SELECT FROM warehouses WHERE photo_id = $1 AND id = $2)
			OR EXISTS (SELECT FROM support_messages WHERE photo_id = $1
				AND ($3 = 'superadmin' OR ($3 = 'admin' AND warehouse_id = $2)))`,
		id, user.Warehouse.Id, string(user.Role)).Scan(&allowed)
	if err == nil && !allowed {
		err = errNotFound
	}
	var photo []byte
	if err == nil {
		err = s.withPhotos(r.Context(), func(ctx context.Context, store PhotoStore) (err error) {
			photo, err = store.Get(ctx, id)
			return err
		})
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Content-Length", strconv.Itoa(len(photo)))
	// Someone else sent this file, so the browser must not take it for anything but an image.
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(photo)
}
