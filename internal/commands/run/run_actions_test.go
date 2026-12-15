// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/profile"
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
