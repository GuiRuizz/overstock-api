-- +goose Up
ALTER TABLE warehouses
    -- Null together until the administrator enters the size of the floor.
    ADD floor_width_mm integer CHECK (floor_width_mm > 0),
    ADD floor_depth_mm integer CHECK (floor_depth_mm > 0),
    ADD CHECK (num_nulls(floor_width_mm, floor_depth_mm) IN (0, 2));

-- +goose Down
ALTER TABLE warehouses DROP floor_width_mm, DROP floor_depth_mm;
