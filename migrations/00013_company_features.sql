-- +goose Up
-- What the superadmin turned off for the company, as platform:feature. A new feature starts turned on.
ALTER TABLE warehouses ADD disabled_features text[] NOT NULL DEFAULT '{}';

ALTER TABLE sessions ADD client text CHECK (client IN ('web', 'app'));
-- Until now only the idle time told them apart: 12 hours on the web and 30 days in the app.
UPDATE sessions SET client = CASE WHEN idle_timeout > interval '1 day' THEN 'app' ELSE 'web' END;
ALTER TABLE sessions ALTER client SET NOT NULL;

-- +goose Down
ALTER TABLE sessions DROP client;
ALTER TABLE warehouses DROP disabled_features;
