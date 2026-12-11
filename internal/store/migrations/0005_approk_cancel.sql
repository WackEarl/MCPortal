-- A request that MCPortal ends itself (expired, denied or granted on the
-- password page or CLI, bot token revoked) leaves its run at the approval
-- service open. approk_cancel_done is 0 until MCPortal has told the service
-- (or given up). Requests that exist now are history and count as done.
ALTER TABLE unlock_requests ADD COLUMN approk_cancel_done INTEGER NOT NULL DEFAULT 0;
UPDATE unlock_requests SET approk_cancel_done = 1;
CREATE INDEX unlock_requests_cancel ON unlock_requests (decided_at) WHERE approk_cancel_done = 0;
