-- The reason a bot gave with request_unlock (what it needs the unlock for).
-- The text is written by the bot and is not trusted: it is shown escaped and
-- marked as the bot's own words. Requests made before have none.
ALTER TABLE unlock_requests ADD COLUMN reason TEXT NOT NULL DEFAULT '';
