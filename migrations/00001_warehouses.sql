-- +goose Up
-- The API signs in as overstock_api. Each migration grants only what the API needs.
CREATE TABLE warehouses (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    name text NOT NULL CHECK (name <> '')
);
INSERT INTO warehouses (name) VALUES ('Armazém');
GRANT SELECT ON warehouses TO overstock_api;

-- +goose Down
DROP TABLE warehouses;
