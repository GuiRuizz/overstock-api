package server

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/GuiRuizz/overstock-api/internal/api"
)

// firstRoom is where a column goes when the client does not know rooms. $1 is the warehouse.
const firstRoom = "(SELECT id FROM rooms WHERE warehouse_id = $1 AND removed_at IS NULL ORDER BY id LIMIT 1)"

// readRooms returns one room, or all of them if id is nil, oldest first.
func readRooms(ctx context.Context, q querier, warehouseID uuid.UUID, id *uuid.UUID) ([]api.Room, error) {
	rows, _ := q.Query(ctx, `
		SELECT id, name, floor_width_mm, floor_depth_mm, version FROM rooms
		WHERE warehouse_id = $1 AND removed_at IS NULL AND ($2::uuid IS NULL OR id = $2) ORDER BY id`, warehouseID, id)
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (room api.Room, err error) {
		var width, depth *int
		err = row.Scan(&room.Id, &room.Name, &width, &depth, &room.Version)
		if width != nil && depth != nil {
			room.Floor = &api.FloorSize{WidthMm: *width, DepthMm: *depth}
		}
		return room, err
	})
}

func readRoom(ctx context.Context, q querier, warehouseID, id uuid.UUID) (api.Room, error) {
	rooms, err := readRooms(ctx, q, warehouseID, &id)
	if err != nil {
		return api.Room{}, err
	}
	if len(rooms) == 0 {
		return api.Room{}, errNotFound
	}
	return rooms[0], nil
}

// checkRoom makes sure that a column can go to the room. The lock on the warehouse, which removing a
// room takes too, keeps it there.
func checkRoom(ctx context.Context, tx pgx.Tx, warehouseID uuid.UUID, id *uuid.UUID) error {
	if id == nil {
		return nil
	}
	_, err := readRoom(ctx, tx, warehouseID, *id)
	if errors.Is(err, errNotFound) {
		return conflict("room_removed")
	}
	return err
}

func roomName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", invalid(api.FieldError{Field: "name", Code: "blank"})
	}
	return name, nil
}

func (s *server) CreateRoom(w http.ResponseWriter, r *http.Request, params api.CreateRoomParams) {
	var body api.RoomInput
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	name, err := roomName(body.Name)
	if err != nil {
		writeError(w, r, err)
		return
	}
	requestHash, err := hashRequest(r, body)
	if err != nil {
		writeError(w, r, err)
		return
	}
	s.idempotent(w, r, params.IdempotencyKey, requestHash, http.StatusCreated, func(ctx context.Context, tx pgx.Tx) (any, error) {
		warehouseID := currentSession(ctx).user.Warehouse.Id
		var id uuid.UUID
		err := tx.QueryRow(ctx, `
			INSERT INTO rooms (warehouse_id, name, floor_width_mm, floor_depth_mm) VALUES ($1, $2, $3, $4) RETURNING id`,
			warehouseID, name, body.Floor.WidthMm, body.Floor.DepthMm).Scan(&id)
		if violates(err, "rooms_name_key") {
			return nil, conflict("room_name_taken")
		}
		if err != nil {
			return nil, err
		}
		return readRoom(ctx, tx, warehouseID, id)
	})
}

func (s *server) UpdateRoom(w http.ResponseWriter, r *http.Request, id uuid.UUID) {
	var body api.RoomUpdate
	if err := readJSON(r, &body); err != nil {
		writeError(w, r, err)
		return
	}
	if body.Name != nil {
		name, err := roomName(*body.Name)
		if err != nil {
			writeError(w, r, err)
			return
		}
		body.Name = &name
	}
	var width, depth *int
	if body.Floor != nil {
		width, depth = &body.Floor.WidthMm, &body.Floor.DepthMm
	}
	var room api.Room
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		warehouseID := currentSession(ctx).user.Warehouse.Id
		if err := lockRoom(ctx, tx, warehouseID, id, body.Version); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `
			UPDATE rooms SET name = coalesce($2, name), floor_width_mm = coalesce($3, floor_width_mm),
				floor_depth_mm = coalesce($4, floor_depth_mm), version = version + 1
			WHERE id = $1`, id, body.Name, width, depth)
		if violates(err, "rooms_name_key") {
			return conflict("room_name_taken")
		}
		if err != nil {
			return err
		}
		room, err = readRoom(ctx, tx, warehouseID, id)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, room)
}

func (s *server) DeleteRoom(w http.ResponseWriter, r *http.Request, id uuid.UUID, params api.DeleteRoomParams) {
	err := inTx(r.Context(), s.db, func(tx pgx.Tx) error {
		ctx := r.Context()
		// Not FOR SHARE: no column may arrive, and no other room may be removed, at the same time.
		wh, err := loadWarehouse(ctx, tx, currentSession(ctx).user.Warehouse.Id, "FOR UPDATE")
		if err != nil {
			return err
		}
		if err := lockRoom(ctx, tx, wh.id, id, params.Version); err != nil {
			return err
		}
		var hasColumns, hasOthers bool
		err = tx.QueryRow(ctx, `
			SELECT EXISTS (SELECT FROM columns WHERE room_id = $2 AND removed_at IS NULL),
				EXISTS (SELECT FROM rooms WHERE warehouse_id = $1 AND id <> $2 AND removed_at IS NULL)`, wh.id, id).
			Scan(&hasColumns, &hasOthers)
		switch {
		case err != nil:
			return err
		case hasColumns:
			return conflict("room_not_empty")
		case !hasOthers:
			return conflict("last_room")
		}
		_, err = tx.Exec(ctx, "UPDATE rooms SET removed_at = now(), version = version + 1 WHERE id = $1", id)
		return err
	})
	if err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func lockRoom(ctx context.Context, tx pgx.Tx, warehouseID, id uuid.UUID, version int) error {
	var current int
	err := tx.QueryRow(ctx, "SELECT version FROM rooms WHERE id = $1 AND warehouse_id = $2 AND removed_at IS NULL FOR UPDATE",
		id, warehouseID).Scan(&current)
	if errors.Is(err, pgx.ErrNoRows) {
		return errNotFound
	}
	if err == nil && current != version {
		return conflict("version_conflict")
	}
	return err
}
