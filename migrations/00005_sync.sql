-- +goose Up
-- SKUs come only from the ERP, so the table is still empty in every real database.
ALTER TABLE skus ADD lexos_id text NOT NULL, ADD UNIQUE (warehouse_id, lexos_id);
GRANT INSERT, UPDATE ON skus TO overstock_api;

CREATE TABLE sync_runs (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    status text NOT NULL DEFAULT 'running' CHECK (status IN ('running', 'succeeded', 'failed')),
    started_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    finished_at timestamptz,
    created integer NOT NULL DEFAULT 0,
    updated integer NOT NULL DEFAULT 0,
    error_code text,
    CHECK ((status = 'running') = (finished_at IS NULL)),
    CHECK ((status = 'failed') = (error_code IS NOT NULL))
);
CREATE UNIQUE INDEX sync_runs_one_running ON sync_runs (warehouse_id) WHERE status = 'running';
GRANT SELECT, INSERT, UPDATE ON sync_runs TO overstock_api;

-- +goose Down
DROP TABLE sync_runs;
REVOKE INSERT, UPDATE ON skus FROM overstock_api;
ALTER TABLE skus DROP lexos_id;
