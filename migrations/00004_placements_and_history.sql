-- +goose Up
ALTER TABLE skus
    ADD barcode text,
    ADD active boolean NOT NULL DEFAULT true,
    -- Null until the stock figure is imported.
    ADD lexos_units bigint;
GRANT INSERT ON placements TO overstock_api;
GRANT INSERT, DELETE ON placement_boxes TO overstock_api;

-- +goose StatementBegin
CREATE FUNCTION check_placement_total() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    checked uuid;
BEGIN
    IF TG_TABLE_NAME = 'placements' THEN
        checked := NEW.id;
    ELSE
        checked := coalesce(NEW.placement_id, OLD.placement_id);
    END IF;
    -- An unknown quantity counts as zero here, so it cannot have boxes.
    IF EXISTS (
        SELECT FROM placements p WHERE p.id = checked AND coalesce(p.total_units, 0) <> coalesce(p.loose_units, 0)
            + (SELECT coalesce(sum(b.units_per_box * b.boxes), 0) FROM placement_boxes b WHERE b.placement_id = p.id)
    ) THEN
        RAISE EXCEPTION 'placement % has a total that differs from its boxes and loose units', checked
            USING ERRCODE = 'check_violation';
    END IF;
    RETURN NULL;
END $$;
-- +goose StatementEnd

-- Checked at commit, because boxes and placements change in separate statements.
CREATE CONSTRAINT TRIGGER placement_total AFTER INSERT OR UPDATE ON placements
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_placement_total();
CREATE CONSTRAINT TRIGGER placement_boxes_total AFTER INSERT OR UPDATE OR DELETE ON placement_boxes
    DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION check_placement_total();

CREATE TABLE stock_movements (
    -- In time order, which the history is listed by.
    id uuid PRIMARY KEY DEFAULT uuidv7(),
    warehouse_id uuid NOT NULL REFERENCES warehouses,
    -- Not now(): a transaction that waited for a lock would look earlier than the one it waited for.
    occurred_at timestamptz NOT NULL DEFAULT clock_timestamp(),
    user_id uuid NOT NULL REFERENCES users,
    sku_id uuid NOT NULL REFERENCES skus,
    location_id uuid NOT NULL REFERENCES locations,
    -- As it was then. Renaming a column does not change the past.
    location_code text NOT NULL,
    before json NOT NULL,
    after json NOT NULL,
    units bigint,
    reason text NOT NULL CHECK (reason IN ('placed', 'moved_out', 'moved_in', 'corrected', 'picked', 'pick_undone',
        'returned', 'count_added', 'count_removed', 'count_changed', 'not_found', 'found', 'mode_changed')),
    note text,
    order_id uuid REFERENCES orders
);
CREATE INDEX ON stock_movements (sku_id, id);
CREATE INDEX ON stock_movements (location_id, id);
GRANT SELECT, INSERT ON stock_movements TO overstock_api;

-- +goose StatementBegin
CREATE FUNCTION refuse_history_change() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'stock history cannot be changed';
END $$;
-- +goose StatementEnd
CREATE TRIGGER stock_movements_insert_only BEFORE UPDATE OR DELETE OR TRUNCATE ON stock_movements
    FOR EACH STATEMENT EXECUTE FUNCTION refuse_history_change();

-- +goose Down
DROP TABLE stock_movements;
DROP FUNCTION refuse_history_change;
DROP TRIGGER placement_total ON placements;
DROP TRIGGER placement_boxes_total ON placement_boxes;
DROP FUNCTION check_placement_total;
REVOKE INSERT ON placements FROM overstock_api;
REVOKE INSERT, DELETE ON placement_boxes FROM overstock_api;
ALTER TABLE skus DROP barcode, DROP active, DROP lexos_units;
