-- +goose Up
-- How far each person has read a support conversation. No row means that they never opened it.
CREATE TABLE support_reads (
    user_id uuid NOT NULL REFERENCES users ON DELETE CASCADE,
    warehouse_id uuid NOT NULL REFERENCES warehouses ON DELETE CASCADE,
    last_read_id uuid NOT NULL,
    PRIMARY KEY (user_id, warehouse_id)
);
GRANT SELECT, INSERT, UPDATE ON support_reads TO overstock_api;

-- +goose Down
DROP TABLE support_reads;
