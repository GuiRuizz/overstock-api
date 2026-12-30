-- +goose Up
-- Fixed mode: units held for an order while somebody picks it (FR-20). They count only while the session
-- has not expired, and go away with it.
CREATE TABLE reservations (
    order_id uuid NOT NULL REFERENCES picking_sessions ON DELETE CASCADE,
    line_id uuid NOT NULL REFERENCES order_lines,
    placement_id uuid NOT NULL REFERENCES placements,
    -- Zero once all of them were picked.
    units bigint NOT NULL CHECK (units >= 0),
    PRIMARY KEY (line_id, placement_id)
);
CREATE INDEX ON reservations (placement_id);
CREATE INDEX ON reservations (order_id);
GRANT SELECT, INSERT, UPDATE, DELETE ON reservations TO overstock_api;

-- The sum of the table above, which nothing wrote yet.
ALTER TABLE placements DROP reserved_units;
CREATE INDEX ON placements (warehouse_id, id) WHERE reported_missing_at IS NOT NULL;

-- What a pick took off the quantity in fixed mode, for an undo. Loose units are below zero when more
-- came out of opened boxes than was taken. Null in volatile mode.
ALTER TABLE picks ADD taken json;

-- +goose Down
ALTER TABLE picks DROP taken;
DROP INDEX placements_warehouse_id_id_idx;
ALTER TABLE placements ADD reserved_units bigint NOT NULL DEFAULT 0,
    ADD CHECK (reserved_units BETWEEN 0 AND coalesce(total_units, 0));
DROP TABLE reservations;
