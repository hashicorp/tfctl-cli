// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"fmt"
	"time"

	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
)

// RunOutcome classifies a run's status for the purpose of `run start --wait`.
type RunOutcome int

const (
	// RunInProgress means the run is still transitioning and should be polled again.
	RunInProgress RunOutcome = iota
	// RunSucceeded means the run reached a successful terminal state.
	RunSucceeded
	// RunAwaitingConfirm means the plan finished but a manual apply is required
	// (the workspace does not auto-apply). Nothing more happens without a human.
	RunAwaitingConfirm
	// RunFailed means the run reached a failed or aborted terminal state.
	RunFailed
)

// defaultPollInterval is how often run is polled when no interval is set.
const defaultPollInterval = 3 * time.Second

// defaultConfirmGraceTimeout is how long a run can stay in a confirmable state
// after an action was accepted when no grace timeout is set.
const defaultConfirmGraceTimeout = 30 * time.Second

// WaitOptions configures WaitForRunWithOptions.
type WaitOptions struct {
	// PollInterval is the time between polls (0 uses defaultPollInterval).
	PollInterval time.Duration
	// StatusUpdate is called on each status transition when it is not nil.
	StatusUpdate func(string)
	// IgnoreAwaitingConfirm continues to poll a run that awaits confirmation.
	// Run actions are asynchronous, so the first polls after an accepted action
	// can still return the state from before the action.
	IgnoreAwaitingConfirm bool
	// ConfirmGraceTimeout bounds how long IgnoreAwaitingConfirm tolerates a run
	// that continues to await confirmation (0 uses defaultConfirmGraceTimeout).
	ConfirmGraceTimeout time.Duration
}

// ClassifyRunStatus maps a run status string, plus whether the run is awaiting a
// manual apply confirmation, to a wait outcome. Statuses not listed are treated
// as in-progress so the poller keeps waiting; auto-apply runs transition through
// planned/confirmed/applying on their own. A run that is confirmable has finished
// planning but will not proceed without a human, so we stop there rather than
// block forever on a non-auto-apply workspace.
func ClassifyRunStatus(status string, confirmable bool) RunOutcome {
	switch status {
	case "applied", "planned_and_finished", "planned_and_saved":
		return RunSucceeded
	case "errored", "canceled", "discarded", "policy_soft_failed", "policy_override":
		return RunFailed
	}
	if confirmable {
		return RunAwaitingConfirm
	}
	return RunInProgress
}

// isAwaitingAction reports whether a run is in a state that a run action can
// move forward. ClassifyRunStatus reports some of these states as settled.
func isAwaitingAction(status string, confirmable bool) bool {
	switch status {
	case "policy_override":
		return true
	case "planned_and_saved":
		return confirmable
	}
	return ClassifyRunStatus(status, confirmable) == RunAwaitingConfirm
}

// PollRunUntilTerminated polls the run indefinitely until it reaches a settled state
// (finished, failed, or awaiting manual confirmation), notifying on each status transition.
// It returns the final status string and its classified outcome.
func PollRunUntilTerminated(ctx context.Context, c *Client, runID string, _ iostreams.IOStreams, interval time.Duration, statusUpdate func(string)) (string, RunOutcome, error) {
	return WaitForRunWithOptions(ctx, c, runID, WaitOptions{PollInterval: interval, StatusUpdate: statusUpdate})
}

// WaitForRunWithOptions polls the run until it reaches a settled state or ctx
// ends. It returns the final status string and its classified outcome. It returns
// an error if IgnoreAwaitingConfirm is set and the run continues to await
// confirmation after the grace timeout.
func WaitForRunWithOptions(ctx context.Context, c *Client, runID string, opts WaitOptions) (string, RunOutcome, error) {
	interval := opts.PollInterval
	if interval <= 0 {
		interval = defaultPollInterval
	}
	grace := opts.ConfirmGraceTimeout
	if grace <= 0 {
		grace = defaultConfirmGraceTimeout
	}

	var awaitingSince time.Time
	last := ""
	for {
		resp, err := c.TFE.API.Runs().ById(runID).Get(ctx, nil)
		if err != nil {
			return "", RunInProgress, fmt.Errorf("polling run %s: %w", runID, err)
		}
		attrs := resp.GetData().GetAttributes()
		if attrs == nil || attrs.GetStatus() == nil {
			return "", RunInProgress, fmt.Errorf("run %s has no status", runID)
		}
		status := attrs.GetStatus().String()

		confirmable := false
		if a := attrs.GetActions(); a != nil && a.GetIsConfirmable() != nil {
			confirmable = *a.GetIsConfirmable()
		}

		if status != last {
			if opts.StatusUpdate != nil {
				opts.StatusUpdate(status)
			}
			last = status
		}

		if opts.IgnoreAwaitingConfirm && isAwaitingAction(status, confirmable) {
			if awaitingSince.IsZero() {
				awaitingSince = time.Now()
			} else if time.Since(awaitingSince) >= grace {
				return status, RunAwaitingConfirm, fmt.Errorf("run %s is still %q %s after the action was accepted", runID, status, grace)
			}
		} else {
			awaitingSince = time.Time{}
			if outcome := ClassifyRunStatus(status, confirmable); outcome != RunInProgress {
				return status, outcome, nil
			}
		}

		select {
		case <-ctx.Done():
			return status, RunInProgress, ctx.Err()
		case <-time.After(interval):
		}
	}
}
