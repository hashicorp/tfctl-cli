// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	tfe "github.com/hashicorp/go-tfe/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/logging"
	"github.com/hashicorp/tfctl-cli/internal/pkg/profile"
	"github.com/hashicorp/tfctl-cli/internal/pkg/redact"
)

func TestRunAction_ApplyWithCommentAndJSON(t *testing.T) {
	t.Parallel()

	var gotBody map[string]any
	c := testAPI(t, routeMap{
		"POST /api/v2/runs/run-1/actions/apply": func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &gotBody)
			w.Header().Set("Content-Type", "application/vnd.api+json")
			w.WriteHeader(http.StatusAccepted)
		},
	})

	ios := iostreams.Test()
	out := format.New(ios)
	out.SetFormat(format.JSON)

	err := runAction(context.Background(), &ActionOpts{
		IO:      ios,
		Output:  out,
		Client:  c,
		ID:      "run-1",
		Action:  client.RunActionApply,
		Comment: "looks good",
	})
	require.NoError(t, err)
	assert.Equal(t, "looks good", gotBody["comment"])

	var resp map[string]any
	require.NoError(t, json.Unmarshal(ios.Output.Bytes(), &resp))
	assert.Equal(t, "run-1", resp["run_id"])
	assert.Equal(t, "apply", resp["action"])
	assert.Equal(t, "accepted", resp["status"])
}

func TestRunAction_DryRunSkipsMutation(t *testing.T) {
	t.Parallel()

	called := false
	c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		called = true
		w.WriteHeader(http.StatusAccepted)
	}))

	ios := iostreams.Test()
	err := runAction(context.Background(), &ActionOpts{
		IO:      ios,
		Output:  format.New(ios),
		Client:  c,
		ID:      "run-dry",
		Action:  client.RunActionDiscard,
		Comment: "no longer needed",
		DryRun:  true,
	})
	require.NoError(t, err)
	assert.False(t, called, "dry-run must not send mutation request")
	assert.Contains(t, ios.Error.String(), "would discard run run-dry")
}

func TestRunAction_CancelAndForceCancel(t *testing.T) {
	t.Parallel()

	var paths []string
	c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusAccepted)
	}))

	ios := iostreams.Test()
	require.NoError(t, runAction(context.Background(), &ActionOpts{
		IO:     ios,
		Output: format.New(ios),
		Client: c,
		ID:     "run-c1",
		Action: client.RunActionCancel,
	}))
	require.NoError(t, runAction(context.Background(), &ActionOpts{
		IO:     ios,
		Output: format.New(ios),
		Client: c,
		ID:     "run-c2",
		Action: client.RunActionForceCancel,
	}))

	assert.Equal(t, []string{
		"POST /api/v2/runs/run-c1/actions/cancel",
		"POST /api/v2/runs/run-c2/actions/force-cancel",
	}, paths)
}

func TestRunAction_ApplyWithWaitPollsToApplied(t *testing.T) {
	t.Parallel()

	var polls atomic.Int32
	c := testAPI(t, routeMap{
		"POST /api/v2/runs/run-w1/actions/apply": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
		"GET /api/v2/runs/run-w1": func(w http.ResponseWriter, _ *http.Request) {
			n := polls.Add(1)
			status := "applying"
			if n >= 2 {
				status = "applied"
			}
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "run-w1", "type": "runs",
					"attributes": map[string]any{"status": status},
				},
			})
		},
	})

	ios := iostreams.Test()
	err := runAction(context.Background(), &ActionOpts{
		IO:           ios,
		Output:       format.New(ios),
		Client:       c,
		ID:           "run-w1",
		Action:       client.RunActionApply,
		Wait:         true,
		PollInterval: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	assert.Contains(t, ios.Output.String(), "Run succeeded")
}

func TestRunWait_SucceededAndFailed(t *testing.T) {
	t.Parallel()

	t.Run("waits until applied", func(t *testing.T) {
		t.Parallel()
		var polls atomic.Int32
		c := testAPI(t, routeMap{
			"GET /api/v2/runs/run-ok": func(w http.ResponseWriter, _ *http.Request) {
				status := "planning"
				if polls.Add(1) >= 2 {
					status = "applied"
				}
				jsonapi(w, map[string]any{
					"data": map[string]any{
						"id": "run-ok", "type": "runs",
						"attributes": map[string]any{"status": status},
					},
				})
			},
		})

		ios := iostreams.Test()
		err := runWait(context.Background(), &WaitOpts{
			IO:           ios,
			Output:       format.New(ios),
			Client:       c,
			ID:           "run-ok",
			PollInterval: 5 * time.Millisecond,
		})
		require.NoError(t, err)
		assert.Contains(t, ios.Output.String(), "Run succeeded")
	})

	t.Run("returns ErrUnderlyingError on canceled run", func(t *testing.T) {
		t.Parallel()
		c := testAPI(t, routeMap{
			"GET /api/v2/runs/run-bad": func(w http.ResponseWriter, _ *http.Request) {
				jsonapi(w, map[string]any{
					"data": map[string]any{
						"id": "run-bad", "type": "runs",
						"attributes": map[string]any{"status": "canceled"},
					},
				})
			},
		})

		ios := iostreams.Test()
		err := runWait(context.Background(), &WaitOpts{
			IO:           ios,
			Output:       format.New(ios),
			Client:       c,
			ID:           "run-bad",
			PollInterval: 5 * time.Millisecond,
		})
		require.ErrorIs(t, err, cmd.ErrUnderlyingError)
		assert.Contains(t, ios.Output.String(), "Run was canceled")
	})
}

func TestNewCmdRunLifecycle_Wiring(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(routeMap{
		"POST /api/v2/runs/run-abc/actions/force-cancel": func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusAccepted)
		},
	})
	t.Cleanup(srv.Close)

	ios := iostreams.Test()
	p := profile.TestProfile(t)
	p.Hostname = srv.URL
	inv := &cmd.Invocation{
		IO:          ios,
		Output:      format.New(ios),
		ShutdownCtx: context.Background(),
		Profile:     p,
	}

	c := NewCmdRunCancel(inv)
	root := &cmd.Command{Name: "tfctl"}
	cmd.ConfigureRootCommand(inv, root)
	root.AddChild(c)

	code := c.Run([]string{"run-abc", "--force", "--comment", "stuck"}, inv)
	require.Equal(t, 0, code, "stderr: %s", ios.Error.String())
	assert.Contains(t, ios.Output.String(), "run-abc")
}

// runState is one polled run state.
type runState struct {
	status      string
	confirmable bool
}

// lifecycleServer accepts every run action and reports the given run states in
// order, repeating the last one. It counts mutations and status polls.
type lifecycleServer struct {
	states []runState
	posts  atomic.Int32
	polls  atomic.Int32
}

func (s *lifecycleServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		s.posts.Add(1)
		w.WriteHeader(http.StatusAccepted)
		return
	}
	// The summary of an errored run also reads the plan and its log.
	switch {
	case strings.HasSuffix(r.URL.Path, "/plan"):
		jsonapi(w, map[string]any{
			"data": map[string]any{
				"id": "plan-1", "type": "plans",
				"attributes": map[string]any{"status": "errored", "log-read-url": "http://" + r.Host + "/plan-log"},
			},
		})
		return
	case r.URL.Path == "/plan-log":
		_, _ = io.WriteString(w, "Error: plan failed\n")
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/api/v2/runs/run-") || strings.Count(r.URL.Path, "/") != 4 {
		http.NotFound(w, r)
		return
	}
	state := s.states[min(int(s.polls.Add(1)), len(s.states))-1]
	jsonapi(w, map[string]any{
		"data": map[string]any{
			"id": "run-1", "type": "runs",
			"attributes": map[string]any{
				"status":  state.status,
				"actions": map[string]any{"is-confirmable": state.confirmable},
			},
		},
	})
}

func waitingActionOpts(ios *iostreams.Testing, c *client.Client, action client.RunAction) *ActionOpts {
	return &ActionOpts{
		IO:           ios,
		Output:       format.New(ios),
		Client:       c,
		ID:           "run-1",
		Action:       action,
		Wait:         true,
		PollInterval: time.Millisecond,
	}
}

func TestRunAction_ApplyWaitIgnoresStaleConfirmableState(t *testing.T) {
	t.Parallel()

	srv := &lifecycleServer{states: []runState{{"planned", true}, {"applying", false}, {"applied", false}}}
	ios := iostreams.Test()
	require.NoError(t, runAction(context.Background(), waitingActionOpts(ios, testAPI(t, srv), client.RunActionApply)))
	assert.Contains(t, ios.Output.String(), "Run succeeded")
	assert.GreaterOrEqual(t, srv.polls.Load(), int32(3))
}

func TestRunAction_ApplyWaitStuckAwaitingConfirm(t *testing.T) {
	t.Parallel()

	t.Run("grace period expires", func(t *testing.T) {
		t.Parallel()
		ios := iostreams.Test()
		c := testAPI(t, &lifecycleServer{states: []runState{{"planned", true}}})
		opts := waitingActionOpts(ios, c, client.RunActionApply)
		opts.ConfirmGraceTimeout = 20 * time.Millisecond

		err := runAction(context.Background(), opts)
		require.ErrorContains(t, err, `still "planned"`)
		assert.Empty(t, ios.Output.String())
	})

	t.Run("timeout expires", func(t *testing.T) {
		t.Parallel()
		ios := iostreams.Test()
		c := testAPI(t, &lifecycleServer{states: []runState{{"planned", true}}})
		opts := waitingActionOpts(ios, c, client.RunActionApply)
		opts.Timeout = 50 * time.Millisecond

		err := runAction(context.Background(), opts)
		require.ErrorIs(t, err, errWaitTimeout)
		require.EqualError(t, err, "stopped waiting for run run-1: timed out after 50ms")
	})
}

func TestRunAction_ApplyWaitFailedRun(t *testing.T) {
	t.Parallel()

	ios := iostreams.Test()
	c := testAPI(t, &lifecycleServer{states: []runState{{"errored", false}}})
	require.ErrorIs(t, runAction(context.Background(), waitingActionOpts(ios, c, client.RunActionApply)), cmd.ErrUnderlyingError)
}

func TestRunAction_CancelWaitOutcome(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		final   string
		wantErr string
	}{
		{"canceled", "canceled", ""},
		{"applied", "applied", `run finished with status "applied" instead of canceled`},
		{"errored", "errored", `run finished with status "errored" instead of canceled`},
		{"discarded", "discarded", `run finished with status "discarded" instead of canceled`},
	}
	for _, action := range []client.RunAction{client.RunActionCancel, client.RunActionForceCancel} {
		for _, tc := range cases {
			t.Run(string(action)+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				ios := iostreams.Test()
				c := testAPI(t, &lifecycleServer{states: []runState{{"planned", true}, {"applying", false}, {tc.final, false}}})
				err := runAction(context.Background(), waitingActionOpts(ios, c, action))
				assert.NotEmpty(t, ios.Output.String(), "the run summary must be displayed")
				if tc.wantErr == "" {
					require.NoError(t, err)
					return
				}
				require.EqualError(t, err, tc.wantErr)
				assert.NotErrorIs(t, err, cmd.ErrUnderlyingError, "exit code 6 would hide the message")
			})
		}
	}
}

func TestRunAction_APIErrors(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			var polls atomic.Int32
			c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					polls.Add(1)
				}
				w.WriteHeader(status)
			}))
			ios := iostreams.Test()
			err := runAction(context.Background(), waitingActionOpts(ios, c, client.RunActionApply))
			var apiErr *tfe.APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, status, apiErr.StatusCode)
			assert.Zero(t, polls.Load(), "a rejected action must not be waited on")
			assert.Empty(t, ios.Output.String())
		})
	}
}

func TestRunWait_TimeoutAndCancellation(t *testing.T) {
	t.Parallel()

	// "in flight" blocks the status request, so the context ends during the
	// request. "between polls" ends it while waiting for the next poll.
	blocking := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	handlers := map[string]struct {
		handler  http.Handler
		interval time.Duration
	}{
		"in flight":     {http.HandlerFunc(blocking), time.Millisecond},
		"between polls": {&lifecycleServer{states: []runState{{"planning", false}}}, time.Hour},
	}
	for name, tc := range handlers {
		t.Run("timeout "+name, func(t *testing.T) {
			t.Parallel()
			ios := iostreams.Test()
			err := runWait(context.Background(), &WaitOpts{
				IO: ios, Output: format.New(ios), Client: testAPI(t, tc.handler), ID: "run-1",
				Timeout: 100 * time.Millisecond, PollInterval: tc.interval,
			})
			require.ErrorIs(t, err, errWaitTimeout)
			require.EqualError(t, err, "stopped waiting for run run-1: timed out after 100ms")
		})

		t.Run("interrupt "+name, func(t *testing.T) {
			t.Parallel()
			// Same shape as the signal handler in cmd/tfctl: the cause does not
			// wrap context.Canceled.
			ctx, cancel := context.WithCancelCause(context.Background())
			timer := time.AfterFunc(100*time.Millisecond, func() { cancel(io.ErrUnexpectedEOF) })
			defer timer.Stop()
			ios := iostreams.Test()
			err := runWait(ctx, &WaitOpts{
				IO: ios, Output: format.New(ios), Client: testAPI(t, tc.handler), ID: "run-1",
				Timeout: time.Minute, PollInterval: tc.interval,
			})
			require.ErrorIs(t, err, context.Canceled)
			assert.NotErrorIs(t, err, errWaitTimeout)
		})
	}
}

func TestRunAction_TimeoutValidation(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		wait    bool
		timeout time.Duration
		wantErr string
	}{
		{"timeout without wait", false, time.Minute, "--timeout requires --wait"},
		{"negative with wait", true, -time.Second, "--timeout must not be negative"},
		{"negative without wait", false, -time.Second, "--timeout must not be negative"},
	}
	for _, action := range []client.RunAction{client.RunActionApply, client.RunActionCancel, client.RunActionDiscard} {
		for _, tc := range cases {
			t.Run(string(action)+" "+tc.name, func(t *testing.T) {
				t.Parallel()
				srv := &lifecycleServer{states: []runState{{"applied", false}}}
				opts := waitingActionOpts(iostreams.Test(), testAPI(t, srv), action)
				opts.Wait = tc.wait
				opts.Timeout = tc.timeout
				require.EqualError(t, runAction(context.Background(), opts), tc.wantErr)
				assert.Zero(t, srv.posts.Load())
			})
		}
	}

	t.Run("run wait negative", func(t *testing.T) {
		t.Parallel()
		err := runWait(context.Background(), &WaitOpts{IO: iostreams.Test(), ID: "run-1", Timeout: -time.Second})
		require.EqualError(t, err, "--timeout must not be negative")
	})
}

func TestRunAction_QuietAndMarkdown(t *testing.T) {
	t.Parallel()

	newOpts := func(ios *iostreams.Testing) *ActionOpts {
		opts := waitingActionOpts(ios, testAPI(t, &lifecycleServer{}), client.RunActionApply)
		opts.Wait = false
		return opts
	}

	t.Run("quiet", func(t *testing.T) {
		t.Parallel()
		ios := iostreams.Test()
		ios.SetQuiet(true)
		opts := newOpts(ios)
		opts.Quiet = true
		require.NoError(t, runAction(context.Background(), opts))
		assert.Empty(t, ios.Output.String())
		assert.Empty(t, ios.Error.String())
	})

	t.Run("markdown", func(t *testing.T) {
		t.Parallel()
		ios := iostreams.Test()
		opts := newOpts(ios)
		opts.Output.SetFormat(format.Markdown)
		require.NoError(t, runAction(context.Background(), opts))
		assert.Equal(t, "**apply** requested for `run-1` (accepted).\n", ios.Output.String())
	})
}

func TestRunAction_DryRunWithWait(t *testing.T) {
	t.Parallel()

	srv := &lifecycleServer{states: []runState{{"planned", true}}}
	ios := iostreams.Test()
	opts := waitingActionOpts(ios, testAPI(t, srv), client.RunActionApply)
	opts.DryRun = true
	opts.Comment = "ship it"
	require.NoError(t, runAction(context.Background(), opts))
	assert.Contains(t, ios.Error.String(), `would apply run run-1 and wait for it to finish (comment: "ship it")`)
	assert.Zero(t, srv.posts.Load())
	assert.Zero(t, srv.polls.Load())
}

func TestRunAction_DryRunResolvesWorkspaceNameReadOnly(t *testing.T) {
	t.Parallel()

	var requests []string
	c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, route(r))
		jsonapi(w, map[string]any{
			"data": map[string]any{
				"id": "ws-1", "type": "workspaces",
				"relationships": map[string]any{
					"current-run": map[string]any{"data": map[string]any{"id": "run-current", "type": "runs"}},
				},
			},
		})
	}))

	ios := iostreams.Test()
	opts := waitingActionOpts(ios, c, client.RunActionCancel)
	opts.Wait = false
	opts.DryRun = true
	opts.Organization = "my-org"
	opts.ID = "my-workspace"
	require.NoError(t, runAction(context.Background(), opts))
	assert.Equal(t, []string{"GET /api/v2/organizations/my-org/workspaces/my-workspace"}, requests)
	assert.Contains(t, ios.Error.String(), "would cancel run run-current\n")
}

func TestRunWait_SettledStates(t *testing.T) {
	t.Parallel()

	cases := []struct {
		state   runState
		wantErr error
	}{
		{runState{"planned", true}, nil},
		{runState{"discarded", false}, cmd.ErrUnderlyingError},
		{runState{"errored", false}, cmd.ErrUnderlyingError},
	}
	for _, tc := range cases {
		t.Run(tc.state.status, func(t *testing.T) {
			t.Parallel()
			ios := iostreams.Test()
			err := runWait(context.Background(), &WaitOpts{
				IO:           ios,
				Output:       format.New(ios),
				Client:       testAPI(t, &lifecycleServer{states: []runState{tc.state}}),
				ID:           "run-1",
				PollInterval: time.Millisecond,
			})
			require.ErrorIs(t, err, tc.wantErr)
			assert.NotEmpty(t, ios.Output.String())
		})
	}
}

func TestActionResultDisplayer_Redaction(t *testing.T) {
	t.Parallel()

	const token = "AKIAIOSFODNN7EXAMPLE"
	result := &ActionResult{RunID: "run-1", Action: "apply", Comment: "key " + token, Status: "accepted"}
	ios := iostreams.Test()
	out := format.New(ios)
	out.SetFormat(format.JSON)
	out.SetRedactor(redact.New(redact.ModeStrict))

	require.NoError(t, out.Display(&actionResultDisplayer{result: result, io: ios}))
	assert.NotContains(t, ios.Output.String(), token)
	assert.Contains(t, ios.Output.String(), "run-1")
	assert.Equal(t, "key "+token, result.Comment, "redaction must not change the original result")
}

func TestRunAction_DebugLogOmitsComment(t *testing.T) {
	t.Parallel()

	var logs strings.Builder
	logger := hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: &logs})
	ctx := logging.WithLogger(context.Background(), logger)
	c := testAPI(t, &lifecycleServer{states: []runState{{"applied", false}}})
	opts := waitingActionOpts(iostreams.Test(), c, client.RunActionApply)
	opts.Comment = "private-comment"

	require.NoError(t, runAction(ctx, opts))
	assert.Contains(t, logs.String(), "run_id=run-1")
	assert.Contains(t, logs.String(), "action=apply")
	assert.Contains(t, logs.String(), "status=applied")
	assert.NotContains(t, logs.String(), "private-comment")
}

func TestNewCmdRunLifecycle_CommandRun(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		newCmd   func(*cmd.Invocation) *cmd.Command
		args     []string
		final    string
		wantCode int
		wantPost int32
		wantOut  string
		wantErr  string
	}{
		{"apply", NewCmdRunApply, []string{"run-1", "--comment", "ok"}, "applied", 0, 1, "apply requested for run-1", ""},
		{"apply wait", NewCmdRunApply, []string{"run-1", "--wait", "--timeout", "1m"}, "applied", 0, 1, "Run succeeded", ""},
		{"apply timeout without wait", NewCmdRunApply, []string{"run-1", "--timeout", "1m"}, "applied", 1, 0, "", "--timeout requires --wait"},
		{"cancel wait", NewCmdRunCancel, []string{"run-1", "--wait"}, "canceled", 0, 1, "Run was canceled", ""},
		{"cancel wait applied", NewCmdRunCancel, []string{"run-1", "--wait"}, "applied", 1, 1, "Run succeeded", "instead of canceled"},
		{"discard", NewCmdRunDiscard, []string{"run-1"}, "discarded", 0, 1, "discard requested for run-1", ""},
		{"wait", NewCmdRunWait, []string{"run-1"}, "applied", 0, 0, "Run succeeded", ""},
		{"wait errored", NewCmdRunWait, []string{"run-1", "--timeout", "1m"}, "errored", 6, 0, "", ""},
		{"wait negative timeout", NewCmdRunWait, []string{"run-1", "--timeout=-1s"}, "applied", 1, 0, "", "must not be negative"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			handler := &lifecycleServer{states: []runState{{tc.final, false}}}
			srv := httptest.NewServer(handler)
			t.Cleanup(srv.Close)

			ios := iostreams.Test()
			p := profile.TestProfile(t)
			p.Hostname = srv.URL
			inv := &cmd.Invocation{IO: ios, Output: format.New(ios), ShutdownCtx: context.Background(), Profile: p}
			c := tc.newCmd(inv)
			root := &cmd.Command{Name: "tfctl"}
			cmd.ConfigureRootCommand(inv, root)
			root.AddChild(c)

			code := c.Run(tc.args, inv)
			assert.Equal(t, tc.wantCode, code, "stderr: %s", ios.Error.String())
			assert.Equal(t, tc.wantPost, handler.posts.Load())
			assert.Contains(t, ios.Output.String(), tc.wantOut)
			assert.Contains(t, ios.Error.String(), tc.wantErr)
		})
	}
}
