package server

import (
	"encoding/base64"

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

// cutPage takes the items of a query with one row more than the limit, which tells whether there is a next page.
func cutPage[T any](items []T, limit int, key func(T) string) ([]T, *string) {
	if len(items) <= limit {
		return items, nil
	}
	next := base64.RawURLEncoding.EncodeToString([]byte(key(items[limit-1])))
	return items[:limit], &next
}
