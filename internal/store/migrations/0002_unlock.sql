-- Unlock requests: one per bot request; at most one pending per bot+server.
CREATE TABLE unlock_requests (
    id            TEXT    NOT NULL PRIMARY KEY,
    code          TEXT    NOT NULL,
    bot           TEXT    NOT NULL,
    server        TEXT    NOT NULL,
    tool          TEXT    NOT NULL DEFAULT '',
    arg_hash      TEXT    NOT NULL DEFAULT '',
    minutes       INTEGER NOT NULL,
    state         TEXT    NOT NULL CHECK (state IN ('pending', 'granted', 'denied', 'expired')),
    created_at    INTEGER NOT NULL,
    expires_at    INTEGER NOT NULL,
    decided_at    INTEGER NOT NULL DEFAULT 0,
    decided_via   TEXT    NOT NULL DEFAULT '',
    approk_run_id TEXT    UNIQUE,
    approval_url  TEXT    NOT NULL DEFAULT ''
) STRICT;
CREATE UNIQUE INDEX unlock_requests_one_pending ON unlock_requests (bot, server) WHERE state = 'pending';
CREATE INDEX unlock_requests_state ON unlock_requests (state, expires_at);
CREATE INDEX unlock_requests_denied ON unlock_requests (bot, server, decided_at) WHERE state = 'denied';

-- Grants: time windows (bot+server) and single calls (bot+server+tool+hash).
CREATE TABLE grants (
    id         TEXT    NOT NULL PRIMARY KEY,
    kind       TEXT    NOT NULL CHECK (kind IN ('window', 'once')),
    bot        TEXT    NOT NULL,
    server     TEXT    NOT NULL,
    tool       TEXT    NOT NULL DEFAULT '',
    arg_hash   TEXT    NOT NULL DEFAULT '',
    created_at INTEGER NOT NULL,
    expires_at INTEGER NOT NULL,
    request_id TEXT    NOT NULL DEFAULT '',
    via        TEXT    NOT NULL
) STRICT;
CREATE INDEX grants_lookup ON grants (bot, server, kind, expires_at);
CREATE INDEX grants_expiry ON grants (expires_at);

-- Delivery IDs of approk callbacks, kept 24 h against replays.
CREATE TABLE approk_deliveries (
    id          TEXT    NOT NULL PRIMARY KEY,
    received_at INTEGER NOT NULL
) STRICT;
CREATE INDEX approk_deliveries_received ON approk_deliveries (received_at);

-- Audit log. Tool arguments are never stored, only their hash on the request.
CREATE TABLE audit (
    id         INTEGER NOT NULL PRIMARY KEY AUTOINCREMENT,
    at         INTEGER NOT NULL,
    actor      TEXT    NOT NULL,
    event      TEXT    NOT NULL,
    bot        TEXT    NOT NULL DEFAULT '',
    server     TEXT    NOT NULL DEFAULT '',
    tool       TEXT    NOT NULL DEFAULT '',
    request_id TEXT    NOT NULL DEFAULT '',
    detail     TEXT    NOT NULL DEFAULT ''
) STRICT;
CREATE INDEX audit_at ON audit (at);
