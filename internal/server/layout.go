package server

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

func (w warehouse) locationRef(id, columnID uuid.UUID, columnCode string, level int) api.LocationRef {
	mode, _ := w.stockRulesAt(columnID)
	return api.LocationRef{
		Id: id, ColumnId: columnID, Level: level, Code: fmt.Sprintf("%s-%d", columnCode, level), StockMode: mode,
	}
}

// readColumns returns one column, or all of them if columnID is nil.
func readColumns(ctx context.Context, q querier, w warehouse, columnID *uuid.UUID) ([]api.Column, error) {
	rows, _ := q.Query(ctx, `
		SELECT c.id, c.room_id, c.code, c.x_mm, c.y_mm, c.width_mm, c.depth_mm, c.height_mm, c.rotation_deg, c.version,
			array_agg(l.id ORDER BY l.level), array_agg(l.level ORDER BY l.level)
		FROM columns c JOIN locations l ON l.column_id = c.id AND l.removed_at IS NULL
		WHERE c.warehouse_id = $1 AND c.removed_at IS NULL AND ($2::uuid IS NULL OR c.id = $2)
		GROUP BY c.id ORDER BY c.code`, w.id, columnID)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (c api.Column, err error) {
		var ids []uuid.UUID
		var levels []int
		err = row.Scan(&c.Id, &c.RoomId, &c.Code, &c.XMm, &c.YMm, &c.WidthMm, &c.DepthMm, &c.HeightMm, &c.RotationDeg, &c.Version,
			&ids, &levels)
		for i, id := range ids {
			c.Levels = append(c.Levels, w.locationRef(id, c.Id, c.Code, levels[i]))
		}
		return c, err
	})
}

func (s *server) GetLayout(w http.ResponseWriter, r *http.Request, params api.GetLayoutParams) {
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	columns, err := readColumns(r.Context(), s.db, wh, nil)
	if err != nil {
		writeError(w, r, err)
		return
	}
	rooms, err := readRooms(r.Context(), s.db, wh.id, nil)
	if err != nil {
		writeError(w, r, err)
		return
	}
	body, err := json.Marshal(api.Layout{WarehouseId: wh.id, Floor: rooms[0].Floor, Rooms: rooms, Columns: columns})
	if err != nil {
		writeError(w, r, err)
		return
	}
	// The body holds the mode, every room and every column, so its hash changes exactly when they do.
	etag := fmt.Sprintf(`"%x"`, sha256.Sum256(body))
	w.Header().Set("ETag", etag)
	// The browser may keep the layout, but must ask whether it is current, and whether the user is signed in.
	w.Header().Set("Cache-Control", "private, no-cache")
	if params.IfNoneMatch != nil && etagMatches(*params.IfNoneMatch, etag) {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	writeJSON(w, http.StatusOK, json.RawMessage(body))
}

func etagMatches(ifNoneMatch, etag string) bool {
	for candidate := range strings.SplitSeq(ifNoneMatch, ",") {
		// A proxy that compresses the answer marks the tag as weak.
		candidate = strings.TrimPrefix(strings.TrimSpace(candidate), "W/")
		if candidate == etag || candidate == "*" {
			return true
		}
	}
	return false
}

// SetFloorSize is for clients that do not know rooms.
func (s *server) SetFloorSize(w http.ResponseWriter, r *http.Request) {
	var body api.FloorSize
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	_, err := s.db.Exec(r.Context(), `
		UPDATE rooms SET floor_width_mm = $2, floor_depth_mm = $3, version = version + 1 WHERE id = `+firstRoom,
		currentSession(r.Context()).user.Warehouse.Id, body.WidthMm, body.DepthMm)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, body)
}

func (s *server) CreateColumn(w http.ResponseWriter, r *http.Request, params api.CreateColumnParams) {
	var body api.ColumnInput
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	requestHash, err := hashRequest(r, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, params.IdempotencyKey, requestHash, http.StatusCreated, func(ctx context.Context, tx pgx.Tx) (any, error) {
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR SHARE")
		if err != nil {
			return nil, err
		}
		if err := checkRoom(ctx, tx, wh.id, body.RoomId); err != nil {
			return nil, err
		}
		var id uuid.UUID
		err = tx.QueryRow(ctx, `
			INSERT INTO columns (warehouse_id, code, x_mm, y_mm, width_mm, depth_mm, height_mm, rotation_deg, room_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, coalesce($9, `+firstRoom+`)) RETURNING id`,
			wh.id, body.Code, body.XMm, body.YMm, body.WidthMm, body.DepthMm, body.HeightMm, body.RotationDeg, body.RoomId).Scan(&id)
		if violates(err, "columns_code_key") {
			return nil, conflict("column_code_taken")
		}
		if err != nil {
			return nil, err
		}
		if err := addLevels(ctx, tx, wh.id, id, body.LevelCount); err != nil {
			return nil, err
		}
		return readColumn(ctx, tx, wh, id)
	})
}

func readColumn(ctx context.Context, tx pgx.Tx, w warehouse, id uuid.UUID) (api.Column, error) {
	columns, err := readColumns(ctx, tx, w, &id)
	if err != nil {
		return api.Column{}, err
	}
	return columns[0], nil
}

// addLevels makes levels 1 to count exist. A level that was removed before comes back with its ID and history.
func addLevels(ctx context.Context, tx pgx.Tx, warehouseID, columnID uuid.UUID, count int) error {
	_, err := tx.Exec(ctx, `
		INSERT INTO locations (warehouse_id, column_id, level) SELECT $1, $2, generate_series(1, $3::integer)
		ON CONFLICT (column_id, level) DO UPDATE SET removed_at = NULL WHERE locations.removed_at IS NOT NULL`,
		warehouseID, columnID, count)
	return err
}

// removeLevels removes the levels above keep, unless one of them holds stock or an unfinished order
// could still undo a pick from it.
func removeLevels(ctx context.Context, tx pgx.Tx, columnID uuid.UUID, keep int) error {
	// Whoever places stock locks the location first, so nothing can arrive after this. All levels are
	// locked, because addLevels touches the lower ones next and that would break the order of the locks.
	_, err := tx.Exec(ctx, "SELECT FROM locations WHERE column_id = $1 ORDER BY id FOR UPDATE", columnID)
	if err != nil {
		return err
	}
	rows, _ := tx.Query(ctx, `
		SELECT c.code || '-' || l.level, s.code, s.name, p.total_units
		FROM locations l JOIN columns c ON c.id = l.column_id
			JOIN placements p ON p.location_id = l.id AND p.present
			JOIN skus s ON s.id = p.sku_id
		WHERE l.column_id = $1 AND l.level > $2 ORDER BY l.level, s.code`, columnID, keep)
	contents, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (i api.StoredItem, err error) {
		err = row.Scan(&i.LocationCode, &i.SkuCode, &i.Name, &i.TotalUnits)
		return i, err
	})
	if err != nil {
		return err
	}
	if len(contents) > 0 {
		return problemError{Status: http.StatusConflict, Code: "location_not_empty", Contents: &contents}
	}
	var inUse bool
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT FROM locations l JOIN picks k ON k.location_id = l.id AND k.undone_at IS NULL
				JOIN order_lines n ON n.id = k.line_id JOIN orders o ON o.id = n.order_id AND o.status = 'open'
			WHERE l.column_id = $1 AND l.level > $2
		)`, columnID, keep).Scan(&inUse)
	if err != nil {
		return err
	}
	if inUse {
		return conflict("location_in_use")
	}
	_, err = tx.Exec(ctx, "UPDATE locations SET removed_at = now() WHERE column_id = $1 AND level > $2 AND removed_at IS NULL",
		columnID, keep)
	return err
}

func lockColumn(ctx context.Context, tx pgx.Tx, warehouseID, columnID uuid.UUID, version int) error {
	var current int
	err := tx.QueryRow(ctx, "SELECT version FROM columns WHERE id = $1 AND warehouse_id = $2 AND removed_at IS NULL FOR UPDATE",
		columnID, warehouseID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err == nil && current != version {
		return conflict("version_conflict")
	}
	return err
}

func (s *server) UpdateColumn(w http.ResponseWriter, r *http.Request, columnID uuid.UUID) {
	var body api.ColumnUpdate
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	var column api.Column
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR SHARE")
		if err != nil {
			return err
		}
		if err := checkRoom(ctx, tx, wh.id, body.RoomId); err != nil {
			return err
		}
		if err := lockColumn(ctx, tx, wh.id, columnID, body.Version); err != nil {
			return err
		}
		if body.LevelCount != nil {
			if err := removeLevels(ctx, tx, columnID, *body.LevelCount); err != nil {
				return err
			}
			if err := addLevels(ctx, tx, wh.id, columnID, *body.LevelCount); err != nil {
				return err
			}
		}
		_, err = tx.Exec(ctx, `
			UPDATE columns SET code = coalesce($2, code), x_mm = coalesce($3, x_mm), y_mm = coalesce($4, y_mm),
				width_mm = coalesce($5, width_mm), depth_mm = coalesce($6, depth_mm), height_mm = coalesce($7, height_mm),
				rotation_deg = coalesce($8, rotation_deg), room_id = coalesce($9, room_id), version = version + 1
			WHERE id = $1`,
			columnID, body.Code, body.XMm, body.YMm, body.WidthMm, body.DepthMm, body.HeightMm, body.RotationDeg, body.RoomId)
		if violates(err, "columns_code_key") {
			return conflict("column_code_taken")
		}
		if err != nil {
			return err
		}
		column, err = readColumn(ctx, tx, wh, columnID)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, column)
}

func (s *server) DeleteColumn(w http.ResponseWriter, r *http.Request, columnID uuid.UUID, params api.DeleteColumnParams) {
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR SHARE")
		if err != nil {
			return err
		}
		if err := lockColumn(ctx, tx, wh.id, columnID, params.Version); err != nil {
			return err
		}
		if err := removeLevels(ctx, tx, columnID, 0); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, "UPDATE columns SET removed_at = now(), version = version + 1 WHERE id = $1", columnID)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *server) GetLocation(w http.ResponseWriter, r *http.Request, locationID uuid.UUID) {
	wh, err := loadWarehouse(r.Context(), s.db, currentSession(r.Context()).user.Warehouse.Id, "")
	if err != nil {
		writeError(w, r, err)
		return
	}
	contents, err := readContents(r.Context(), s.db, wh, locationID)
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, contents)
}

func readContents(ctx context.Context, q querier, w warehouse, locationID uuid.UUID) (contents api.LocationContents, err error) {
	// The version comes first. If a change lands between the two queries, the version is the older
	// one, and a count that sends it back is refused instead of overwriting the change.
	var columnID uuid.UUID
	var columnCode string
	var level int
	err = q.QueryRow(ctx, `
		SELECT c.id, c.code, l.level, l.version FROM locations l JOIN columns c ON c.id = l.column_id
		WHERE l.id = $1 AND l.warehouse_id = $2 AND l.removed_at IS NULL`, locationID, w.id).
		Scan(&columnID, &columnCode, &level, &contents.Version)
	if errors.Is(err, pgx.ErrNoRows) {
		return contents, errNotFound
	}
	if err != nil {
		return contents, err
	}
	contents.Location = w.locationRef(locationID, columnID, columnCode, level)
	contents.Placements, err = readPlacements(ctx, q, w, "p.present AND p.location_id = $2", locationID)
	return contents, err
}
