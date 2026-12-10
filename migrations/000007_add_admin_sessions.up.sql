-- Admin web page sessions. token_hash is the SHA-256 of the cookie value, so a database leak does not expose live sessions.
CREATE TABLE admin_sessions (
    token_hash TEXT        PRIMARY KEY,
    user_id    TEXT        NOT NULL,
    username   TEXT        NOT NULL,
    csrf_token TEXT        NOT NULL,
    guilds     JSONB       NOT NULL DEFAULT '[]',
    expires_at TIMESTAMPTZ NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

CREATE INDEX admin_sessions_expires_at_idx ON admin_sessions (expires_at);
