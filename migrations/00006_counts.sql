-- +goose Up
GRANT INSERT, UPDATE ON counts TO overstock_api;
GRANT INSERT, UPDATE ON count_locations TO overstock_api;

CREATE TABLE count_entries (
    count_id uuid NOT NULL,
    location_id uuid NOT NULL,
    sku_id uuid NOT NULL REFERENCES skus,
    -- Both are set when the location is first finished, and give the result of the count (FR-43).
    recorded boolean NOT NULL,
    found boolean NOT NULL,
    -- Whether the SKU was in the list sent last, because a location can be finished again.
    listed boolean NOT NULL,
    PRIMARY KEY (count_id, location_id, sku_id),
    FOREIGN KEY (count_id, location_id) REFERENCES count_locations
);
GRANT SELECT, INSERT, UPDATE ON count_entries TO overstock_api;

-- +goose Down
DROP TABLE count_entries;
REVOKE INSERT, UPDATE ON count_locations FROM overstock_api;
REVOKE INSERT, UPDATE ON counts FROM overstock_api;
