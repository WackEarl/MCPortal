-- The access of each bot (role, servers, tool filters, labels) as last seen by
-- MCPortal, to write an audit entry when the config changes it. The summary
-- holds names only (never label values, URLs, headers or paths); the fingerprint
-- also covers the patterns and label values, so a change of those is noticed.
-- Empty on upgrade: the first start only records the starting point.
CREATE TABLE access_state (
    bot         TEXT    PRIMARY KEY,
    fingerprint TEXT    NOT NULL,
    summary     TEXT    NOT NULL,
    updated_at  INTEGER NOT NULL
) STRICT;
