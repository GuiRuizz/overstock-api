-- +goose Up
-- Orders come only from the ERP, so the table is still empty in every real database.
ALTER TABLE orders
    ADD erp_id text NOT NULL,
    ADD number text NOT NULL,
    ADD imported_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    ADD UNIQUE (warehouse_id, erp_id),
    -- An order is being picked while it has a session that has not expired, so that is not stored twice.
    DROP CONSTRAINT orders_status_check,
    ADD CHECK (status IN ('open', 'picked', 'cancelled'));
CREATE INDEX ON orders (warehouse_id, status, id);
GRANT INSERT, UPDATE ON orders TO overstock_api;

CREATE TABLE order_lines (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    order_id uuid NOT NULL REFERENCES orders,
    -- As received. The SKU is null while no product, or more than one, has this code.
    sku_code text COLLATE "C" NOT NULL,
    sku_id uuid REFERENCES skus,
    ordered_units bigint NOT NULL CHECK (ordered_units >= 0),
    -- Taken and not undone or returned. It can be above ordered_units after a change in the ERP.
    picked_units bigint NOT NULL DEFAULT 0 CHECK (picked_units >= 0),
    UNIQUE (order_id, sku_code)
);
GRANT SELECT, INSERT, UPDATE ON order_lines TO overstock_api;

CREATE TABLE picking_sessions (
    order_id uuid PRIMARY KEY REFERENCES orders,
    picker_id uuid NOT NULL UNIQUE REFERENCES users,
    started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    expires_at timestamptz NOT NULL
);
GRANT SELECT, INSERT, UPDATE, DELETE ON picking_sessions TO overstock_api;

CREATE TABLE picks (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    line_id uuid NOT NULL REFERENCES order_lines,
    -- Null when the picker did not say where the item was.
    location_id uuid REFERENCES locations,
    units bigint NOT NULL CHECK (units > 0),
    confirmed_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    undone_at timestamptz,
    -- What an undo puts back, unless the SKU was seen there again after seen_after.
    present_before boolean,
    seen_before timestamptz,
    seen_after timestamptz,
    CHECK (num_nulls(location_id, present_before, seen_before, seen_after) IN (0, 4))
);
CREATE INDEX ON picks (line_id);
CREATE INDEX ON picks (location_id) WHERE undone_at IS NULL;
GRANT SELECT, INSERT, UPDATE ON picks TO overstock_api;

-- Units taken since the quantity was recorded, less those put back. Volatile mode does not take them
-- off the quantity until it is needed: for a move, or for the change to fixed mode.
ALTER TABLE placements ADD picked_units bigint NOT NULL DEFAULT 0;

-- +goose Down
ALTER TABLE placements DROP picked_units;
DROP TABLE picks, picking_sessions, order_lines;
REVOKE INSERT, UPDATE ON orders FROM overstock_api;
DROP INDEX orders_warehouse_id_status_id_idx;
ALTER TABLE orders
    DROP CONSTRAINT orders_status_check,
    ADD CHECK (status IN ('open', 'picking', 'picked', 'cancelled')),
    DROP erp_id, DROP number, DROP imported_at;
