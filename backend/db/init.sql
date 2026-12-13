-- [EN] Initialize relational schema and default seed records for Smart Home OS Pro
-- [RU] Инициализация реляционной схемы и базовых данных для Smart Home OS Pro

CREATE TABLE IF NOT EXISTS users (
    id SERIAL PRIMARY KEY,
    username VARCHAR(50) UNIQUE NOT NULL,
    password_hash TEXT NOT NULL,
    role VARCHAR(20) DEFAULT 'admin'
);

ALTER TABLE users ADD COLUMN IF NOT EXISTS role VARCHAR(20) DEFAULT 'admin';

CREATE TABLE IF NOT EXISTS rooms (
    id SERIAL PRIMARY KEY,
    name VARCHAR(100) NOT NULL,
    target_temperature NUMERIC(4,2) DEFAULT 22.0,
    temperature VARCHAR(20),
    last_update TIMESTAMPTZ,
    user_id INTEGER REFERENCES users(id)
);

ALTER TABLE rooms ADD COLUMN IF NOT EXISTS temperature VARCHAR(20);
ALTER TABLE rooms ADD COLUMN IF NOT EXISTS last_update TIMESTAMPTZ;
ALTER TABLE rooms ADD COLUMN IF NOT EXISTS user_id INTEGER REFERENCES users(id);

INSERT INTO users (username, password_hash, role)
VALUES ('admin', '<$2a$10$B.FCQS.sUd9kkysHq/6iiurDyeHbOoazSUfKgG6zzkjUJD9SYpXlO>', 'admin')
ON CONFLICT (username) DO NOTHING;

INSERT INTO rooms (id, name, target_temperature, user_id)
SELECT 1, 'Living Room', 22.5, id FROM users WHERE username = 'admin'
UNION ALL
SELECT 2, 'Bedroom', 21.0, id FROM users WHERE username = 'admin'
ON CONFLICT (id) DO UPDATE SET user_id = COALESCE(rooms.user_id, EXCLUDED.user_id);

SELECT setval(pg_get_serial_sequence('users', 'id'), COALESCE((SELECT MAX(id) FROM users), 1), true);
SELECT setval(pg_get_serial_sequence('rooms', 'id'), COALESCE((SELECT MAX(id) FROM rooms), 1), true);
