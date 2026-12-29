-- +goose Up
-- Fixed until an administrator chooses: it never loses information, and volatile can be chosen at any time.
ALTER TABLE warehouses
    ADD stock_mode text NOT NULL DEFAULT 'fixed' CHECK (stock_mode IN ('fixed', 'volatile')),
    ADD count_interval_days integer NOT NULL DEFAULT 7 CHECK (count_interval_days BETWEEN 1 AND 90),
    -- Null until the settings are first saved.
    ADD stock_mode_chosen_at timestamptz,
    ADD time_zone text NOT NULL DEFAULT 'America/Sao_Paulo',
    ADD version integer NOT NULL DEFAULT 1;
GRANT UPDATE ON warehouses TO overstock_api;

CREATE TABLE columns (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    code text COLLATE "C" NOT NULL,
    x_mm integer NOT NULL,
    y_mm integer NOT NULL,
    width_mm integer NOT NULL CHECK (width_mm > 0),
    depth_mm integer NOT NULL CHECK (depth_mm > 0),
    height_mm integer NOT NULL CHECK (height_mm > 0),
    rotation_deg integer NOT NULL CHECK (rotation_deg BETWEEN 0 AND 359),
    version integer NOT NULL DEFAULT 1,
    removed_at timestamptz
);
CREATE UNIQUE INDEX columns_code_key ON columns (warehouse_id, code) WHERE removed_at IS NULL;
GRANT SELECT, INSERT, UPDATE ON columns TO overstock_api;

CREATE TABLE locations (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    column_id uuid NOT NULL REFERENCES columns,
    level integer NOT NULL CHECK (level > 0),
    -- Changes with the SKUs and quantities stored there, not with the layout.
    version integer NOT NULL DEFAULT 1,
    removed_at timestamptz,
    UNIQUE (column_id, level)
);
GRANT SELECT, INSERT, UPDATE ON locations TO overstock_api;

-- The tables below are only read for now. The pull requests that write to them add what they need.
CREATE TABLE skus (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    code text COLLATE "C" NOT NULL,
    name text NOT NULL,
    photo_url text
);
GRANT SELECT ON skus TO overstock_api;

CREATE TABLE placements (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    sku_id uuid NOT NULL REFERENCES skus,
    location_id uuid NOT NULL REFERENCES locations,
    -- False once the SKU has left. The row stays as a place where it was seen.
    present boolean NOT NULL,
    -- These three are null together when the quantity is unknown.
    loose_units bigint CHECK (loose_units >= 0),
    total_units bigint CHECK (total_units >= loose_units),
    quantity_recorded_at timestamptz,
    reserved_units bigint NOT NULL DEFAULT 0,
    last_seen_at timestamptz NOT NULL,
    reported_missing_at timestamptz,
    version integer NOT NULL DEFAULT 1,
    UNIQUE (sku_id, location_id),
    CHECK (num_nulls(loose_units, total_units, quantity_recorded_at) IN (0, 3)),
    CHECK (reserved_units BETWEEN 0 AND coalesce(total_units, 0))
);
CREATE INDEX ON placements (location_id);
GRANT SELECT, UPDATE ON placements TO overstock_api;

CREATE TABLE placement_boxes (
    placement_id uuid NOT NULL REFERENCES placements,
    units_per_box integer NOT NULL CHECK (units_per_box > 0),
    boxes bigint NOT NULL CHECK (boxes > 0),
    PRIMARY KEY (placement_id, units_per_box)
);
GRANT SELECT ON placement_boxes TO overstock_api;

CREATE TABLE counts (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    status text NOT NULL CHECK (status IN ('open', 'completed', 'cancelled')),
    with_quantities boolean NOT NULL,
    started_at timestamptz NOT NULL DEFAULT now(),
    started_by uuid NOT NULL REFERENCES users,
    ended_at timestamptz,
    CHECK ((status = 'open') = (ended_at IS NULL))
);
CREATE UNIQUE INDEX counts_one_open ON counts (warehouse_id) WHERE status = 'open';
GRANT SELECT ON counts TO overstock_api;

CREATE TABLE count_locations (
    count_id uuid NOT NULL REFERENCES counts,
    location_id uuid NOT NULL REFERENCES locations,
    finished_at timestamptz NOT NULL,
    finished_by uuid NOT NULL REFERENCES users,
    PRIMARY KEY (count_id, location_id)
);
GRANT SELECT ON count_locations TO overstock_api;

CREATE TABLE orders (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    status text NOT NULL CHECK (status IN ('open', 'picking', 'picked', 'cancelled'))
);
GRANT SELECT ON orders TO overstock_api;

-- +goose Down
DROP TABLE orders, count_locations, counts, placement_boxes, placements, skus, locations, columns;
REVOKE UPDATE ON warehouses FROM overstock_api;
ALTER TABLE warehouses
    DROP stock_mode, DROP count_interval_days, DROP stock_mode_chosen_at, DROP time_zone, DROP version;
