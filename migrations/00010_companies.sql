-- +goose Up
-- A company is a row of warehouses: each one has a single warehouse, and all its data already refers to it.
ALTER TABLE warehouses ADD active boolean NOT NULL DEFAULT true;
CREATE UNIQUE INDEX warehouses_name_key ON warehouses (lower(name COLLATE "pg_c_utf8"));
GRANT INSERT ON warehouses TO overstock_api;

ALTER TABLE users
    ADD warehouse_id uuid REFERENCES warehouses,
    DROP CONSTRAINT users_role_check;
-- Until now there was exactly one warehouse.
UPDATE users SET warehouse_id = (SELECT id FROM warehouses);
ALTER TABLE users
    ADD CONSTRAINT users_role_check CHECK (role IN ('admin', 'staff', 'superadmin')),
    ADD CONSTRAINT users_company_check CHECK ((role = 'superadmin') = (warehouse_id IS NULL));
CREATE INDEX ON users (warehouse_id);
CREATE UNIQUE INDEX users_one_superadmin ON users (role) WHERE role = 'superadmin';

CREATE TABLE support_messages (
    -- In time order, which the conversation is listed by.
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    -- The company that the conversation is with, whoever wrote the message.
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    author_id uuid NOT NULL REFERENCES users,
    body text NOT NULL CHECK (body <> ''),
    sent_at timestamptz NOT NULL DEFAULT clock_timestamp()
);
CREATE INDEX ON support_messages (warehouse_id, id);
GRANT SELECT, INSERT ON support_messages TO overstock_api;

-- Runs as the owner of the tables, so the API still cannot delete users or orders by itself. The foreign
-- keys refuse a company that has racks, counts, stock history, picks or messages.
-- +goose StatementBegin
CREATE FUNCTION delete_company(company uuid) RETURNS void LANGUAGE plpgsql
    SECURITY DEFINER SET search_path = public, pg_temp AS $$
BEGIN
    PERFORM FROM warehouses WHERE id = company FOR UPDATE;
    DELETE FROM sessions s USING users u WHERE u.id = s.user_id AND u.warehouse_id = company;
    DELETE FROM idempotency_keys k USING users u WHERE u.id = k.user_id AND u.warehouse_id = company;
    DELETE FROM sync_runs WHERE warehouse_id = company;
    DELETE FROM order_lines n USING orders o WHERE o.id = n.order_id AND o.warehouse_id = company;
    DELETE FROM orders WHERE warehouse_id = company;
    DELETE FROM skus WHERE warehouse_id = company;
    DELETE FROM rooms WHERE warehouse_id = company;
    DELETE FROM users WHERE warehouse_id = company;
    DELETE FROM warehouses WHERE id = company;
END $$;
-- +goose StatementEnd
REVOKE EXECUTE ON FUNCTION delete_company FROM PUBLIC;
GRANT EXECUTE ON FUNCTION delete_company TO overstock_api;

-- In a new database, the superadmin registers every company.
SELECT delete_company(id) FROM warehouses WHERE NOT EXISTS (SELECT FROM users);

-- +goose Down
-- Only for a database with one company, because the version before cannot keep them apart.
DROP FUNCTION delete_company;
DROP TABLE support_messages;
DELETE FROM sessions WHERE user_id IN (SELECT id FROM users WHERE role = 'superadmin');
DELETE FROM idempotency_keys WHERE user_id IN (SELECT id FROM users WHERE role = 'superadmin');
DELETE FROM users WHERE role = 'superadmin';
ALTER TABLE users
    DROP CONSTRAINT users_company_check,
    DROP CONSTRAINT users_role_check,
    DROP warehouse_id,
    ADD CONSTRAINT users_role_check CHECK (role IN ('admin', 'staff'));
DROP INDEX warehouses_name_key;
REVOKE INSERT ON warehouses FROM overstock_api;
ALTER TABLE warehouses DROP active;
