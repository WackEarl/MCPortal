package main

import (
	"context"
	"log/slog"
	"time"
)

// approvalReader reads the approval setting of the unlock action in approk.
type approvalReader interface {
	Action() string
	ActionApproval(ctx context.Context) (string, error)
}

// checkApprokAction warns when the unlock action in approk needs no approval:
// approk would then run every request without anybody deciding, and MCPortal
// would refuse each of them. It is a hint at start; a failing read (approk
// not up yet, a token that may not read the action) is only logged at debug
// level.
func checkApprokAction(ctx context.Context, log *slog.Logger, c approvalReader) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	approval, err := c.ActionApproval(ctx)
	if err != nil {
		log.Debug("reading the approval setting of the approk unlock action failed", "action", c.Action(), "error", err.Error())
		return
	}
	if approval != "required" {
		log.Warn("the approk unlock action does not require an approval, so no unlock request can be granted; set `approval: required` in the action", "action", c.Action(), "approval", approval)
	}
}
