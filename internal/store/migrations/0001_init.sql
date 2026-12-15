CREATE TABLE users (
    email         TEXT PRIMARY KEY,
    refresh_token TEXT NOT NULL,
    created_at    TIMESTAMP NOT NULL,
    updated_at    TIMESTAMP NOT NULL
);

CREATE TABLE mappings (
    id            TEXT PRIMARY KEY,
    user_email    TEXT NOT NULL REFERENCES users(email) ON DELETE CASCADE,
    ics_url       TEXT NOT NULL,
    calendar_id   TEXT NOT NULL UNIQUE,
    calendar_name TEXT NOT NULL,
    etag          TEXT NOT NULL DEFAULT '',
    last_modified TEXT NOT NULL DEFAULT '',
    content_hash  TEXT NOT NULL DEFAULT '',
    last_sync     TIMESTAMP NULL,
    last_error    TEXT NOT NULL DEFAULT '',
    created_at    TIMESTAMP NOT NULL
);

CREATE INDEX mappings_user_email ON mappings(user_email);
