// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
)

func jsonapi(w http.ResponseWriter, payload any) {
	w.Header().Set("Content-Type", "application/vnd.api+json")
	_ = json.NewEncoder(w).Encode(payload)
}

func testAPI(t *testing.T, handler http.Handler) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := New(context.Background(), server.URL, "test-token", nil)
	require.NoError(t, err)
	return c
}

func noopStatus(status string) {}

func TestClassifyRunStatus(t *testing.T) {
	t.Parallel()

	cases := []struct {
		status      string
		confirmable bool
		want        RunOutcome
	}{
		{"applied", false, RunSucceeded},
		{"planned_and_finished", false, RunSucceeded},
		{"planned_and_saved", false, RunSucceeded},
		{"errored", false, RunFailed},
		{"canceled", false, RunFailed},
		{"discarded", false, RunFailed},
		{"policy_soft_failed", false, RunFailed},
		{"policy_override", false, RunFailed},
		{"planning", false, RunInProgress},
		{"applying", false, RunInProgress},
		{"pending", false, RunInProgress},
		// A confirmable plan is done but needs a manual apply; not in-progress.
		{"planned", true, RunAwaitingConfirm},
		// Confirmable must not override a terminal failure state.
		{"errored", true, RunFailed},
	}
	for _, tc := range cases {
		assert.Equalf(t, tc.want, ClassifyRunStatus(tc.status, tc.confirmable),
			"status=%q confirmable=%v", tc.status, tc.confirmable)
	}
}

// runGetResponder returns a handler for GET /api/v2/runs/{id} that emits the
// given statuses in order, repeating the last one for any further calls.
func runGetResponder(runID string, statuses ...string) http.HandlerFunc {
	var n int32
	return func(w http.ResponseWriter, _ *http.Request) {
		i := int(atomic.AddInt32(&n, 1)) - 1
		if i >= len(statuses) {
			i = len(statuses) - 1
		}
		jsonapi(w, map[string]any{
			"data": map[string]any{
				"id": runID, "type": "runs",
				"attributes": map[string]any{"status": statuses[i]},
			},
		})
	}
}

func TestPollRunUntilTerminated_Errored(t *testing.T) {
	t.Parallel()
	io := iostreams.Test()

	c := testAPI(t, runGetResponder("run-x", "planning", "errored"))

	status, outcome, err := PollRunUntilTerminated(context.Background(), c, "run-x", io, time.Millisecond, noopStatus)
	require.NoError(t, err)
	assert.Equal(t, "errored", status)
	assert.Equal(t, RunFailed, outcome)
}

func TestPollRunUntilTerminated_Status(t *testing.T) {
	t.Parallel()
	io := iostreams.Test()

	c := testAPI(t, runGetResponder("run-x", "planning", "errored"))

	sawPlanning := false
	sawErrored := false

	status, outcome, err := PollRunUntilTerminated(context.Background(), c, "run-x", io, time.Millisecond, func(s string) {
		if s == "planning" {
			sawPlanning = true
		}
		if s == "errored" {
			sawErrored = true
		}
	})
	require.NoError(t, err)
	assert.Equal(t, "errored", status)
	assert.Equal(t, RunFailed, outcome)
	assert.True(t, sawPlanning, "expected to see planning status")
	assert.True(t, sawErrored, "expected to see errored status")
}

func TestPollRunUntilTerminated_AwaitingConfirm(t *testing.T) {
	t.Parallel()
	io := iostreams.Test()

	c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		jsonapi(w, map[string]any{
			"data": map[string]any{
				"id": "run-x", "type": "runs",
				"attributes": map[string]any{
					"status":  "planned",
					"actions": map[string]any{"is-confirmable": true},
				},
			},
		})
	}))

	status, outcome, err := PollRunUntilTerminated(context.Background(), c, "run-x", io, time.Millisecond, noopStatus)
	require.NoError(t, err)
	assert.Equal(t, "planned", status)
	assert.Equal(t, RunAwaitingConfirm, outcome)
}

func TestPollRunUntilTerminated_Timeout(t *testing.T) {

	t.Parallel()
	io := iostreams.Test()

	// Never settles.
	c := testAPI(t, runGetResponder("run-x", "planning"))

	ctx, cancel := context.WithTimeoutCause(context.Background(), 10*time.Millisecond, errors.New("timed out!"))
	defer cancel()

	_, outcome, err := PollRunUntilTerminated(ctx, c, "run-x", io, time.Millisecond, noopStatus)
	require.Error(t, err)
	assert.Equal(t, "timed out!", context.Cause(ctx).Error())
	assert.Equal(t, RunInProgress, outcome)
}

// runState is one polled run state.
type runState struct {
	status      string
	confirmable bool
}

func runStateResponder(runID string, polls *atomic.Int32, states ...runState) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		state := states[min(int(polls.Add(1)), len(states))-1]
		jsonapi(w, map[string]any{
			"data": map[string]any{
				"id": runID, "type": "runs",
				"attributes": map[string]any{
					"status":  state.status,
					"actions": map[string]any{"is-confirmable": state.confirmable},
				},
			},
		})
	}
}

func TestWaitForRunWithOptions_IgnoreAwaitingConfirm(t *testing.T) {
	t.Parallel()

	for _, stale := range []runState{
		{"planned", true},
		{"policy_checked", true},
		{"policy_override", false},
		{"planned_and_saved", true},
	} {
		t.Run(stale.status, func(t *testing.T) {
			t.Parallel()
			var polls atomic.Int32
			c := testAPI(t, runStateResponder("run-x", &polls, stale, stale, runState{"applying", false}, runState{"applied", false}))

			status, outcome, err := WaitForRunWithOptions(context.Background(), c, "run-x", WaitOptions{
				PollInterval:          time.Millisecond,
				IgnoreAwaitingConfirm: true,
			})
			require.NoError(t, err)
			assert.Equal(t, "applied", status)
			assert.Equal(t, RunSucceeded, outcome)
			assert.EqualValues(t, 4, polls.Load())
		})
	}
}

func TestWaitForRunWithOptions_ConfirmGraceExpires(t *testing.T) {
	t.Parallel()

	for _, stale := range []runState{{"planned", true}, {"policy_override", false}} {
		t.Run(stale.status, func(t *testing.T) {
			t.Parallel()
			var polls atomic.Int32
			c := testAPI(t, runStateResponder("run-x", &polls, stale))

			status, _, err := WaitForRunWithOptions(context.Background(), c, "run-x", WaitOptions{
				PollInterval:          time.Millisecond,
				IgnoreAwaitingConfirm: true,
				ConfirmGraceTimeout:   20 * time.Millisecond,
			})
			require.ErrorContains(t, err, "still")
			require.ErrorContains(t, err, stale.status)
			assert.Equal(t, stale.status, status)
			assert.Greater(t, polls.Load(), int32(1))
		})
	}
}

func TestWaitForRunWithOptions_GraceDoesNotLimitProgress(t *testing.T) {
	t.Parallel()

	start := time.Now()
	c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status := "applying"
		if time.Since(start) > 60*time.Millisecond {
			status = "applied"
		}
		jsonapi(w, map[string]any{"data": map[string]any{
			"id": "run-x", "type": "runs", "attributes": map[string]any{"status": status},
		}})
	}))

	status, _, err := WaitForRunWithOptions(context.Background(), c, "run-x", WaitOptions{
		PollInterval:          time.Millisecond,
		IgnoreAwaitingConfirm: true,
		ConfirmGraceTimeout:   5 * time.Millisecond,
	})
	require.NoError(t, err)
	assert.Equal(t, "applied", status)
}
