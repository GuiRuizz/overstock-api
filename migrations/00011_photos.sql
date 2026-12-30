-- +goose Up
-- The photos themselves are in the object storage, each one under its ID.
ALTER TABLE warehouses ADD photo_id uuid;
ALTER TABLE support_messages
    ADD photo_id uuid UNIQUE,
    DROP CONSTRAINT support_messages_body_check,
    ADD CONSTRAINT support_messages_content_check CHECK (body <> '' OR photo_id IS NOT NULL);

-- +goose Down
UPDATE support_messages SET body = '(foto)' WHERE body = '';
ALTER TABLE support_messages
    DROP CONSTRAINT support_messages_content_check,
    ADD CONSTRAINT support_messages_body_check CHECK (body <> ''),
    DROP photo_id;
ALTER TABLE warehouses DROP photo_id;
