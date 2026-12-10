-- Tool snapshots: the last successful tools/list per server, keyed by the
-- hash of the start parameters.
CREATE TABLE tool_snapshots (
    server     TEXT    NOT NULL PRIMARY KEY,
    start_hash TEXT    NOT NULL,
    tools      BLOB    NOT NULL,
    updated_at INTEGER NOT NULL
) STRICT;
