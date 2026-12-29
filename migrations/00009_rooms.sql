-- +goose Up
CREATE TABLE rooms (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    name text NOT NULL CHECK (name <> ''),
    -- Null together until the administrator enters the size. Only the first room can be without one.
    floor_width_mm integer CHECK (floor_width_mm > 0),
    floor_depth_mm integer CHECK (floor_depth_mm > 0),
    version integer NOT NULL DEFAULT 1,
    removed_at timestamptz,
    CHECK (num_nulls(floor_width_mm, floor_depth_mm) IN (0, 2))
);
-- This collation knows accented letters, whatever the locale of the database.
CREATE UNIQUE INDEX rooms_name_key ON rooms (warehouse_id, lower(name COLLATE "pg_c_utf8")) WHERE removed_at IS NULL;
GRANT SELECT, INSERT, UPDATE ON rooms TO overstock_api;

-- What exists so far becomes the first room.
INSERT INTO rooms (warehouse_id, name, floor_width_mm, floor_depth_mm)
SELECT id, 'Sala principal', floor_width_mm, floor_depth_mm FROM warehouses;
ALTER TABLE warehouses DROP floor_width_mm, DROP floor_depth_mm;

ALTER TABLE columns ADD room_id uuid REFERENCES rooms;
UPDATE columns c SET room_id = r.id FROM rooms r WHERE r.warehouse_id = c.warehouse_id;
ALTER TABLE columns ALTER room_id SET NOT NULL;
CREATE INDEX ON columns (room_id) WHERE removed_at IS NULL;

-- +goose Down
ALTER TABLE warehouses
    ADD floor_width_mm integer CHECK (floor_width_mm > 0),
    ADD floor_depth_mm integer CHECK (floor_depth_mm > 0),
    ADD CHECK (num_nulls(floor_width_mm, floor_depth_mm) IN (0, 2));
UPDATE warehouses w SET floor_width_mm = r.floor_width_mm, floor_depth_mm = r.floor_depth_mm
FROM (SELECT DISTINCT ON (warehouse_id) * FROM rooms WHERE removed_at IS NULL ORDER BY warehouse_id, id) r
WHERE r.warehouse_id = w.id;
ALTER TABLE columns DROP room_id;
DROP TABLE rooms;
