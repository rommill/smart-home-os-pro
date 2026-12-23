-- +goose Up
ALTER TABLE rooms ENABLE ROW LEVEL SECURITY;
ALTER TABLE rooms FORCE ROW LEVEL SECURITY;

ALTER TABLE devices ENABLE ROW LEVEL SECURITY;
ALTER TABLE devices FORCE ROW LEVEL SECURITY;

DROP POLICY IF EXISTS rooms_owner_policy ON rooms;
CREATE POLICY rooms_owner_policy ON rooms
    USING (user_id = NULLIF(current_setting('app.current_user_id', true), '')::bigint)
    WITH CHECK (user_id = NULLIF(current_setting('app.current_user_id', true), '')::bigint);

DROP POLICY IF EXISTS devices_owner_policy ON devices;
CREATE POLICY devices_owner_policy ON devices
    USING (user_id = NULLIF(current_setting('app.current_user_id', true), '')::bigint)
    WITH CHECK (user_id = NULLIF(current_setting('app.current_user_id', true), '')::bigint);

-- +goose Down
DROP POLICY IF EXISTS devices_owner_policy ON devices;
DROP POLICY IF EXISTS rooms_owner_policy ON rooms;
ALTER TABLE devices DISABLE ROW LEVEL SECURITY;
ALTER TABLE rooms DISABLE ROW LEVEL SECURITY;