// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/profile"
	"github.com/hashicorp/tfctl-cli/internal/pkg/redact"
)

func TestRunPlan_RedactedDefaultSummaryAndJSON(t *testing.T) {
	t.Parallel()

	var hitPath string
	planJSON := map[string]any{
		"format_version":    "1.2",
		"terraform_version": "1.10.0",
		"resource_changes": []any{
			map[string]any{
				"address": "aws_s3_bucket.logs",
				"type":    "aws_s3_bucket",
				"change":  map[string]any{"actions": []any{"create"}},
			},
			map[string]any{
				"address": "aws_iam_role.app",
				"type":    "aws_iam_role",
				"change":  map[string]any{"actions": []any{"update"}},
			},
			map[string]any{
				"address": "aws_instance.old",
				"type":    "aws_instance",
				"change":  map[string]any{"actions": []any{"delete", "create"}},
			},
			map[string]any{
				"address": "aws_vpc.main",
				"type":    "aws_vpc",
				"change":  map[string]any{"actions": []any{"no-op"}},
			},
		},
		"variables": map[string]any{
			"db_password": map[string]any{"value": "hunter2"},
		},
	}

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-p1/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-p1", "type": "plans",
					"attributes": map[string]any{"status": "finished", "has-changes": true},
				},
			})
		},
		"GET /api/v2/plans/plan-p1/json-output-redacted": func(w http.ResponseWriter, r *http.Request) {
			hitPath = r.URL.Path
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(planJSON)
		},
	})

	t.Run("pretty summary", func(t *testing.T) {
		ios := iostreams.Test()
		err := runPlan(context.Background(), &PlanOpts{
			IO:     ios,
			Output: format.New(ios),
			Client: c,
			ID:     "run-p1",
		})
		require.NoError(t, err)
		assert.Equal(t, "/api/v2/plans/plan-p1/json-output-redacted", hitPath)
		out := ios.Output.String()
		assert.Contains(t, out, "+ aws_s3_bucket.logs")
		assert.Contains(t, out, "~ aws_iam_role.app")
		assert.Contains(t, out, "-/+ aws_instance.old")
		assert.NotContains(t, out, "aws_vpc.main")
		assert.Contains(t, out, "Plan: 2 to add, 1 to change, 1 to destroy.")
	})

	t.Run("json output is redacted by default", func(t *testing.T) {
		ios := iostreams.Test()
		out := format.New(ios)
		out.SetFormat(format.JSON)
		out.SetRedactor(redact.New(redact.ModeStrict))

		err := runPlan(context.Background(), &PlanOpts{
			IO:     ios,
			Output: out,
			Client: c,
			ID:     "run-p1",
		})
		require.NoError(t, err)
		assert.NotContains(t, ios.Output.String(), "hunter2")
		assert.Contains(t, ios.Output.String(), redact.Placeholder)
	})
}

func TestRunPlan_UnredactedFlagAndPermissionHint(t *testing.T) {
	t.Parallel()

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-404/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-404", "type": "plans",
					"attributes": map[string]any{"status": "finished"},
				},
			})
		},
		"GET /api/v2/plans/plan-404/json-output": func(w http.ResponseWriter, _ *http.Request) {
			http.NotFound(w, nil)
		},
	})

	ios := iostreams.Test()
	err := runPlan(context.Background(), &PlanOpts{
		IO:         ios,
		Output:     format.New(ios),
		Client:     c,
		ID:         "run-404",
		Unredacted: true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "json-output")
	assert.Contains(t, err.Error(), "without --unredacted")

	// Also verify through Command.Run that exit code is 2 and the hint is not
	// swallowed by the generic notFoundErrorHelp handler.
	srv := httptest.NewServer(routeMap{
		"GET /api/v2/runs/run-404/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-404", "type": "plans",
					"attributes": map[string]any{"status": "finished"},
				},
			})
		},
		"GET /api/v2/plans/plan-404/json-output": func(w http.ResponseWriter, _ *http.Request) {
			http.NotFound(w, nil)
		},
	})
	t.Cleanup(srv.Close)

	cmdIO := iostreams.Test()
	p := profile.TestProfile(t)
	p.Hostname = srv.URL
	inv := &cmd.Invocation{
		IO:          cmdIO,
		Output:      format.New(cmdIO),
		ShutdownCtx: context.Background(),
		Profile:     p,
	}
	planCmd := NewCmdRunPlan(inv)
	root := &cmd.Command{Name: "tfctl"}
	cmd.ConfigureRootCommand(inv, root)
	root.AddChild(planCmd)

	code := planCmd.Run([]string{"run-404", "--unredacted"}, inv)
	assert.Equal(t, 2, code)
	assert.Contains(t, cmdIO.Error.String(), "without --unredacted")
}

func TestRunStatus_DetailsIncludesActorsAndPassingChecks(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/runs/run-det":
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "run-det", "type": "runs",
					"attributes": map[string]any{"status": "applied"},
					"relationships": map[string]any{
						"created-by":   map[string]any{"data": map[string]any{"id": "user-1", "type": "users"}},
						"confirmed-by": map[string]any{"data": map[string]any{"id": "user-2", "type": "users"}},
					},
				},
				"included": []any{
					map[string]any{"id": "user-1", "type": "users", "attributes": map[string]any{"username": "alice"}},
					map[string]any{"id": "user-2", "type": "users", "attributes": map[string]any{"username": "bob"}},
				},
			})
		case "/api/v2/runs/run-det/policy-checks":
			jsonapi(w, map[string]any{"data": []any{}})
		case "/api/v2/runs/run-det/task-stages":
			jsonapi(w, map[string]any{
				"data": []any{
					map[string]any{
						"id": "ts-1", "type": "task-stages",
						"attributes": map[string]any{"stage": "post_plan", "status": "passed"},
						"relationships": map[string]any{
							"policy-evaluations": map[string]any{"data": []any{}},
							"task-results": map[string]any{
								"data": []any{map[string]any{"id": "taskrs-1", "type": "task-results"}},
							},
						},
					},
				},
			})
		case "/api/v2/task-results/taskrs-1":
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "taskrs-1", "type": "task-results",
					"attributes": map[string]any{
						"task-name":                        "cost-check",
						"status":                           "passed",
						"message":                          "Within budget",
						"workspace-task-enforcement-level": "advisory",
						"stage":                            "post_plan",
					},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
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

	c := NewCmdRunStatus(inv)
	root := &cmd.Command{Name: "tfctl"}
	cmd.ConfigureRootCommand(inv, root)
	root.AddChild(c)

	code := c.Run([]string{"run-det", "--details"}, inv)
	require.Equal(t, 0, code, "stderr: %s", ios.Error.String())
	out := ios.Output.String()
	assert.Contains(t, out, "Created by: alice")
	assert.Contains(t, out, "Confirmed by: bob")
	assert.Contains(t, out, "cost-check")
}
