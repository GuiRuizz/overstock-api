-- +goose Up
CREATE TABLE erp_connections (
    warehouse_id uuid PRIMARY KEY REFERENCES warehouses ON DELETE CASCADE,
    provider text NOT NULL,
    base_url text NOT NULL,
    company text NOT NULL,
    site text NOT NULL,
    -- Encrypted by the API. The key is not in the database.
    credentials bytea NOT NULL,
    connected_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    -- Hash of the secret in the address that the ERP calls. Null until an administrator asks for one.
    webhook_hash bytea UNIQUE
);
GRANT SELECT, INSERT, UPDATE, DELETE ON erp_connections TO overstock_api;

-- Which ERP the products and orders came from. Its IDs mean nothing in another one.
ALTER TABLE warehouses ADD erp_source text;
UPDATE warehouses w SET erp_source = 'fake' WHERE EXISTS (SELECT FROM skus WHERE warehouse_id = w.id);

-- +goose Down
ALTER TABLE warehouses DROP erp_source;
DROP TABLE erp_connections;
