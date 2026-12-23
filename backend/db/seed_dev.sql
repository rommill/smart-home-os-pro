-- Dev/demo seed only. For production, provision admin via secret/env and rotate credentials.
INSERT INTO users (username, password_hash, role)
VALUES ('admin', '$2a$10$B.FCQS.sUd9kkysHq/6iiurDyeHbOoazSUfKgG6zzkjUJD9SYpXlO', 'admin')
ON CONFLICT (username) DO NOTHING;

INSERT INTO rooms (id, name, target_temperature, user_id)
SELECT 1, 'Living Room', 22.5, id FROM users WHERE username = 'admin'
UNION ALL
SELECT 2, 'Bedroom', 21.0, id FROM users WHERE username = 'admin'
ON CONFLICT (id) DO UPDATE SET user_id = COALESCE(rooms.user_id, EXCLUDED.user_id);

INSERT INTO devices (device_id, room_id, user_id)
SELECT 'dev-living-1', 1, id FROM users WHERE username = 'admin'
UNION ALL
SELECT 'dev-bedroom-1', 2, id FROM users WHERE username = 'admin'
ON CONFLICT (device_id) DO NOTHING;

SELECT setval(pg_get_serial_sequence('users', 'id'), COALESCE((SELECT MAX(id) FROM users), 1), true);
SELECT setval(pg_get_serial_sequence('rooms', 'id'), COALESCE((SELECT MAX(id) FROM rooms), 1), true);
SELECT setval(pg_get_serial_sequence('devices', 'id'), COALESCE((SELECT MAX(id) FROM devices), 1), true);