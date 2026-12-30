-- A request for a time window can name several tools of the server. "tools" is
-- the JSON list of their names; it is empty for a request for one tool, which
-- keeps its name in "tool". For a list "tool" stays empty, so that code that
-- does not know the list has no tool to show or grant instead of the first one.
ALTER TABLE unlock_requests ADD COLUMN tools TEXT NOT NULL DEFAULT '';
