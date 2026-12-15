-- Approved tool definitions (tool pinning, "pinTools" of a server): the
-- definition of a tool as the operator confirmed it, with its hash. What a
-- server lists beyond or instead of this stays unapproved until the operator
-- confirms it. The table holds only approvals; what is waiting for one is
-- computed from the last tool list of the server (tool_snapshots).
CREATE TABLE tool_pins (
    server      TEXT    NOT NULL,
    tool        TEXT    NOT NULL,
    hash        TEXT    NOT NULL,
    definition  BLOB    NOT NULL,
    approved_at INTEGER NOT NULL,
    approved_by TEXT    NOT NULL,
    PRIMARY KEY (server, tool)
) STRICT;
