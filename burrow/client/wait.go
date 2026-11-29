package client

import (
	"context"
	"fmt"
)

// Terminal reports whether status ends a job: verified, unconfirmed or failed.
func Terminal(status string) bool {
	return status == "verified" || status == "unconfirmed" || status == "failed"
}

// Wait polls BuildStatus for id until its status is verified, unconfirmed or failed and returns that status.
// It polls at once, then every poll interval (default 10 s), for at most the wait cap (default 185 minutes,
// docs/api.md). A failed job is returned with a nil error: read Status and Error.Class. At the cap it returns the
// last status seen and ErrWaitCapped: the outcome is unknown, not a failure. A 404 or a non-retryable error ends the
// wait with that error. Each poll gets the normal retry rule for BuildStatus.
//
// On any error the returned status is the last one seen, or nil when no poll succeeded.
//
// Wait does not treat unconfirmed specially: a generated job whose vectors Burrow proposed ends there until the
// caller reads the suite with Vectors, decides, and calls ConfirmVectors (docs/api.md, "Trust model for generated
// code").
func (c *Client) Wait(ctx context.Context, id string) (*BuildStatus, error) {
	start := c.now()
	var last *BuildStatus
	for {
		st, err := c.BuildStatus(ctx, id)
		if err != nil {
			return last, err
		}
		last = st
		if Terminal(st.Status) {
			return st, nil
		}
		remaining := c.waitCap - c.now().Sub(start)
		if remaining <= 0 {
			return last, ErrWaitCapped
		}
		if serr := c.sleep(ctx, min(c.pollInterval, remaining)); serr != nil {
			return last, fmt.Errorf("burrow: wait: %w", ctxErr(ctx, serr))
		}
	}
}
