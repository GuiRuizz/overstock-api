-- +goose Up
CREATE TABLE users (
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    username text COLLATE "C" NOT NULL UNIQUE,
    display_name text NOT NULL,
    role text NOT NULL CHECK (role IN ('admin', 'staff')),
    active boolean NOT NULL DEFAULT true,
    password_hash text NOT NULL,
    version integer NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now()
);
-- No DELETE: history refers to users, so they are only deactivated.
GRANT SELECT, INSERT, UPDATE ON users TO overstock_api;

CREATE TABLE sessions (
    -- SHA-256 of the token. The token itself is never stored.
    token_hash bytea PRIMARY KEY,
    user_id uuid NOT NULL REFERENCES users,
    idle_timeout interval NOT NULL,
    expires_at timestamptz NOT NULL,
    created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX ON sessions (user_id);
GRANT SELECT, INSERT, UPDATE, DELETE ON sessions TO overstock_api;

CREATE TABLE idempotency_keys (
    user_id uuid NOT NULL REFERENCES users,
    key uuid NOT NULL,
    request_hash bytea NOT NULL,
    -- Null only inside the transaction that makes the change.
    response json,
    created_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (user_id, key)
);
GRANT SELECT, INSERT, UPDATE, DELETE ON idempotency_keys TO overstock_api;

-- +goose Down
DROP TABLE idempotency_keys, sessions, users;
