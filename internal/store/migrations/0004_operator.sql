-- The operator of the password page: one row, created by "mcportal passwd".
CREATE TABLE operator (
    id             INTEGER NOT NULL PRIMARY KEY CHECK (id = 1),
    password_hash  TEXT    NOT NULL,
    totp_secret    TEXT    NOT NULL DEFAULT '', -- secretbox-encrypted, empty = TOTP off
    totp_last_step INTEGER NOT NULL DEFAULT 0,  -- last used time step, against reuse
    changed_at     INTEGER NOT NULL
) STRICT;

-- Login sessions of the password page; only the SHA-256 of the token.
CREATE TABLE sessions (
    token_hash   TEXT    NOT NULL PRIMARY KEY,
    csrf         TEXT    NOT NULL,
    created_at   INTEGER NOT NULL,
    last_seen_at INTEGER NOT NULL,
    auth_at      INTEGER NOT NULL -- last password (and TOTP) check, for fresh-login rules
) STRICT;

-- The arguments of a single-call request, shown on the password page while
-- the request is pending (at most 8 KiB; args_size is the full size).
ALTER TABLE unlock_requests ADD COLUMN arguments TEXT NOT NULL DEFAULT '';
ALTER TABLE unlock_requests ADD COLUMN args_size INTEGER NOT NULL DEFAULT 0;

-- Arguments live only as long as the request is pending.
CREATE TRIGGER unlock_requests_drop_arguments AFTER UPDATE OF state ON unlock_requests
WHEN NEW.state != 'pending' AND NEW.arguments != ''
BEGIN
    UPDATE unlock_requests SET arguments = '' WHERE id = NEW.id;
END;
