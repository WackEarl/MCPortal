-- A time-window grant is bound to bot + server + tool. Windows written by an
-- older version have no tool and covered every locked tool of their server;
-- they are ended now instead of being kept or silently narrowed: the bot asks
-- again, and the operator sees which tool it is for. Open requests for a window
-- without a tool cannot be granted any more and end too (their run at the
-- approval service is cancelled like that of any request MCPortal ends).
INSERT INTO audit (at, actor, event, bot, server, tool, request_id, detail)
    SELECT CAST(unixepoch('subsec') * 1000 AS INTEGER), 'mcportal', 'grant_ended', bot, server, '', request_id,
           'kind=window; a time window is bound to one tool now, the window had none'
    FROM grants
    WHERE kind = 'window' AND tool = '' AND expires_at > CAST(unixepoch('subsec') * 1000 AS INTEGER);
DELETE FROM grants WHERE kind = 'window' AND tool = '';

INSERT INTO audit (at, actor, event, bot, server, tool, request_id, detail)
    SELECT CAST(unixepoch('subsec') * 1000 AS INTEGER), 'mcportal', 'expired', bot, server, '', id,
           'a time window is bound to one tool now, the request named none'
    FROM unlock_requests
    WHERE state = 'pending' AND minutes > 0 AND tool = '';
UPDATE unlock_requests
    SET state = 'expired', decided_at = CAST(unixepoch('subsec') * 1000 AS INTEGER), decided_via = 'mcportal'
    WHERE state = 'pending' AND minutes > 0 AND tool = '';
