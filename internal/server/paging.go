package server

import (
	"encoding/base64"

	"github.com/google/uuid"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

var errInvalidCursor = invalid(api.FieldError{Field: "cursor", Code: "invalid"})

func pageLimit(limit *int) int {
	if limit == nil {
		return 50
	}
	return *limit
}

// decodeCursor returns the key of the last item of the previous page, or "" for the first page.
func decodeCursor(cursor *string) (string, error) {
	if cursor == nil {
		return "", nil
	}
	key, err := base64.RawURLEncoding.DecodeString(*cursor)
	if err != nil {
		return "", errInvalidCursor
	}
	return string(key), nil
}

// decodeIDCursor is for lists ordered by ID. It returns nil for the first page.
func decodeIDCursor(cursor *string) (*uuid.UUID, error) {
	key, err := decodeCursor(cursor)
	if err != nil || key == "" {
		return nil, err
	}
	id, err := uuid.Parse(key)
	if err != nil {
		return nil, errInvalidCursor
	}
	return &id, nil
}

// cutPage takes the items of a query with one row more than the limit, which tells whether there is a next page.
func cutPage[T any](items []T, limit int, key func(T) string) ([]T, *string) {
	if len(items) <= limit {
		return items, nil
	}
	next := base64.RawURLEncoding.EncodeToString([]byte(key(items[limit-1])))
	return items[:limit], &next
}
