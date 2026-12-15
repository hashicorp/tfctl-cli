// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/profile"
	"github.com/hashicorp/tfctl-cli/internal/pkg/redact"
)

func TestRunLogs_PlanFormattedByDefault(t *testing.T) {
	t.Parallel()

	logURL := logHandler(t, "\x02Terraform v1.10.0\n"+
		"on linux_amd64\n"+
		`{"@level":"info","@message":"Plan: 1 to add, 0 to change, 0 to destroy.","type":"change_summary"}`+"\n\x03")

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-1": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "run-1", "type": "runs",
					"attributes": map[string]any{"status": "planned"},
				},
			})
		},
		"GET /api/v2/runs/run-1/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-1", "type": "plans",
					"attributes": map[string]any{
						"status":       "finished",
						"log-read-url": logURL,
					},
				},
			})
		},
	})

	io := iostreams.Test()
	out := format.New(io)
	err := runLogs(context.Background(), &LogsOpts{
		IO:     io,
		Output: out,
		Client: c,
		ID:     "run-1",
	})
	require.NoError(t, err)
	assert.Contains(t, io.Output.String(), "Plan: 1 to add, 0 to change, 0 to destroy.")
	assert.NotContains(t, io.Output.String(), `"change_summary"`)
}

func TestRunLogs_RawFlagPreservesJSONLines(t *testing.T) {
	t.Parallel()

	logURL := logHandler(t, "\x02"+`{"@level":"info","@message":"Plan: 1 to add","type":"change_summary"}`+"\x03")

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-1/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-1", "type": "plans",
					"attributes": map[string]any{
						"status":       "finished",
						"log-read-url": logURL,
					},
				},
			})
		},
	})

	io := iostreams.Test()
	out := format.New(io)
	err := runLogs(context.Background(), &LogsOpts{
		IO:     io,
		Output: out,
		Client: c,
		ID:     "run-1",
		Plan:   true,
		Raw:    true,
	})
	require.NoError(t, err)
	assert.Contains(t, io.Output.String(), `"type":"change_summary"`)
	assert.NotContains(t, io.Output.String(), "\x02")
}

func TestRunLogs_ApplyPhaseAndRedaction(t *testing.T) {
	t.Parallel()

	awsKey := "AKIAIOSFODNN7EXAMPLE"
	logURL := logHandler(t, "\x02Apply complete! Key="+awsKey+"\x03")

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-2": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "run-2", "type": "runs",
					"attributes":    map[string]any{"status": "applied"},
					"relationships": map[string]any{"apply": map[string]any{"data": map[string]any{"id": "apply-2", "type": "applies"}}},
				},
			})
		},
		"GET /api/v2/applies/apply-2": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "apply-2", "type": "applies",
					"attributes": map[string]any{
						"status":       "finished",
						"log-read-url": logURL,
					},
				},
			})
		},
	})

	io := iostreams.Test()
	out := format.New(io)
	out.SetRedactor(redact.New(redact.ModeStrict))
	out.SetFormat(format.JSON)

	err := runLogs(context.Background(), &LogsOpts{
		IO:     io,
		Output: out,
		Client: c,
		ID:     "run-2",
		Apply:  true,
	})
	require.NoError(t, err)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(io.Output.Bytes(), &payload))
	assert.Equal(t, "apply", payload["phase"])
	assert.NotContains(t, io.Output.String(), awsKey)
	assert.Contains(t, io.Output.String(), redact.Placeholder)
}

func TestRunLogs_RejectsBothPlanAndApply(t *testing.T) {
	t.Parallel()

	io := iostreams.Test()
	err := runLogs(context.Background(), &LogsOpts{
		IO:     io,
		Output: format.New(io),
		ID:     "run-1",
		Plan:   true,
		Apply:  true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot specify both --plan and --apply")
}

func TestRunLogs_FollowStreamsUntilComplete(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprint(w, "\x02Line 1\n")
			return
		}
		fmt.Fprint(w, "\x02Line 1\nLine 2\n\x03")
	}))
	t.Cleanup(logSrv.Close)

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-follow/plan": func(w http.ResponseWriter, _ *http.Request) {
			status := "running"
			if calls.Load() >= 1 {
				status = "finished"
			}
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-f", "type": "plans",
					"attributes": map[string]any{
						"status":       status,
						"log-read-url": logSrv.URL,
					},
				},
			})
		},
	})

	io := iostreams.Test()
	err := runLogs(context.Background(), &LogsOpts{
		IO:           io,
		Output:       format.New(io),
		Client:       c,
		ID:           "run-follow",
		Plan:         true,
		Follow:       true,
		PollInterval: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	assert.Equal(t, "Line 1\nLine 2\n", io.Output.String())
}

func TestNewCmdRunLogs_CommandWiring(t *testing.T) {
	t.Parallel()

	logURL := logHandler(t, "\x02hello workspace log\x03")

	srv := httptest.NewServer(routeMap{
		"GET /api/v2/organizations/my-org/workspaces/my-ws": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "ws-1", "type": "workspaces",
					"relationships": map[string]any{
						"current-run": map[string]any{
							"data": map[string]any{"id": "run-latest", "type": "runs"},
						},
					},
				},
			})
		},
		"GET /api/v2/runs/run-latest/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-latest", "type": "plans",
					"attributes": map[string]any{"status": "finished", "log-read-url": logURL},
				},
			})
		},
	})
	t.Cleanup(srv.Close)

	io := iostreams.Test()
	p := profile.TestProfile(t)
	p.Hostname = srv.URL
	p.DefaultOrganization = "my-org"
	inv := &cmd.Invocation{
		IO:          io,
		Output:      format.New(io),
		ShutdownCtx: context.Background(),
		Profile:     p,
	}

	c := NewCmdRunLogs(inv)
	root := &cmd.Command{Name: "tfctl"}
	cmd.ConfigureRootCommand(inv, root)
	root.AddChild(c)

	code := c.Run([]string{"my-ws", "--plan"}, inv)
	require.Equal(t, 0, code, "stderr: %s", io.Error.String())
	assert.Contains(t, io.Output.String(), "hello workspace log")
}
