package server

import (
	"context"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// plainText is the SQL to compare text whatever its case and accents: it splits "Ç" into "c" and a
// mark, and drops the marks. The collation makes this work whatever the database's own locale is.
func plainText(value string) string {
	return `regexp_replace(normalize(lower(` + value + ` COLLATE "pg_c_utf8"), NFD), '[\u0300-\u036f]', '', 'g')`
}

// readSkus returns SKUs with their figures. $1 is the warehouse and $2 tells whether it is in fixed
// mode; condition can use f, the figures, and args from $3 on.
func readSkus(ctx context.Context, q querier, w warehouse, condition string, args ...any) ([]api.Sku, error) {
	rows, _ := q.Query(ctx, `
		WITH placed AS (
			SELECT sku_id, coalesce(sum(total_units), 0)::bigint AS units FROM placements
			WHERE warehouse_id = $1 AND present GROUP BY sku_id
		), figures AS (
			-- greatest ignores null, so without a figure from the ERP nothing is unplaced or overplaced.
			SELECT s.*, coalesce(p.units, 0) AS placed,
				greatest(s.erp_units - coalesce(p.units, 0), 0) AS unplaced,
				greatest(coalesce(p.units, 0) - s.erp_units, 0) AS overplaced,
				s.active AND coalesce(CASE WHEN $2 THEN s.erp_units > coalesce(p.units, 0) ELSE s.erp_units > 0 AND p.sku_id IS NULL END, false)
					AS needs_location
			FROM skus s LEFT JOIN placed p ON p.sku_id = s.id
			WHERE s.warehouse_id = $1
		)
		SELECT id, code, name, photo_url, barcode, active, erp_units, needs_location, placed, unplaced, overplaced
		FROM figures f WHERE `+condition, append([]any{w.id, w.mode == api.Fixed}, args...)...)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (s api.Sku, err error) {
		err = row.Scan(&s.Id, &s.Code, &s.Name, &s.PhotoUrl, &s.Barcode, &s.Active, &s.ErpUnits, &s.NeedsLocation,
			&s.PlacedUnits, &s.UnplacedUnits, &s.OverplacedUnits)
		if w.mode != api.Fixed {
			s.PlacedUnits, s.UnplacedUnits, s.OverplacedUnits = nil, nil, nil
		}
		return s, err
	})
}

func (s *server) ListSkus(w http.ResponseWriter, r *http.Request, params api.ListSkusParams) {
	limit := pageLimit(params.Limit)
	cursor, err := decodeCursor(params.Cursor)
	if err != nil {
		writeError(w, r, err)
		return
	}
	// Codes can repeat, so the cursor is the ID and then the code.
	var afterID uuid.UUID
	var afterCode string
	if cursor != "" {
		if len(cursor) < 36 {
			writeError(w, r, errInvalidCursor)
			return
		}
		if afterID, err = uuid.Parse(cursor[:36]); err != nil {
			writeError(w, r, errInvalidCursor)
			return
		}
		afterCode = cursor[36:]
	}
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	list, err := readSkus(r.Context(), s.db, wh, `(f.code, f.id) > ($3, $4)
		AND ($5::text IS NULL OR EXISTS (
			SELECT FROM unnest(ARRAY[f.code, f.name, f.barcode]) t
			WHERE strpos(`+plainText("t")+`, `+plainText("$5")+`) > 0))
		AND CASE $6::text WHEN 'needs_location' THEN f.needs_location WHEN 'overplaced' THEN $2 AND f.overplaced > 0 ELSE true END
		ORDER BY f.code, f.id LIMIT $7`, afterCode, afterID, params.Q, params.List, limit+1)
	if err != nil {
		writeError(w, r, err)
		return
	}
	items, next := cutPage(list, limit, func(s api.Sku) string { return s.Id.String() + s.Code })
	writeJSON(w, http.StatusOK, api.SkuPage{Items: items, NextCursor: next})
}

func (s *server) GetSku(w http.ResponseWriter, r *http.Request, skuID uuid.UUID) {
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	found, err := readSkus(r.Context(), s.db, wh, "f.id = $3", skuID)
	if err == nil && len(found) == 0 {
		err = errNotFound
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	placements, err := readPlacements(r.Context(), s.db, wh, "p.present AND p.sku_id = $2", skuID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, api.SkuDetail{Sku: found[0], Placements: placements})
}
