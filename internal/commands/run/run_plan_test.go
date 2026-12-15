// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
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

	var runQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/runs/run-det":
			if r.URL.RawQuery != "" {
				runQuery = r.URL.RawQuery
			}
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
	assert.Contains(t, out, "Run succeeded")
	assert.Equal(t, "include=created_by", runQuery)
	assert.Contains(t, out, "Created by: alice")
	assert.Contains(t, out, "Confirmed by: bob")
	assert.Contains(t, out, "cost-check")
}

// planRoutes serves the plan of run-x and delegates both plan JSON endpoints.
func planRoutes(status string, output http.HandlerFunc) routeMap {
	return routeMap{
		"GET /api/v2/runs/run-x/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{"data": map[string]any{
				"id": "plan-x", "type": "plans",
				"attributes": map[string]any{"status": status},
			}})
		},
		"GET /api/v2/plans/plan-x/json-output-redacted": output,
		"GET /api/v2/plans/plan-x/json-output":          output,
	}
}

func servePlan(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, body)
	}
}

// runPlanCommand runs `run plan run-x` through Command.Run.
func runPlanCommand(t *testing.T, handler http.Handler, args ...string) (int, *iostreams.Testing) {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	ios := iostreams.Test()
	p := profile.TestProfile(t)
	p.Hostname = srv.URL
	inv := &cmd.Invocation{IO: ios, Output: format.New(ios), ShutdownCtx: context.Background(), Profile: p}
	c := NewCmdRunPlan(inv)
	root := &cmd.Command{Name: "tfctl"}
	cmd.ConfigureRootCommand(inv, root)
	root.AddChild(c)
	return c.Run(append([]string{"run-x"}, args...), inv), ios
}

func TestRunPlan_ErrorResponses(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		status   int
		args     []string
		wantCode int
		wantErr  []string
	}{
		{"204 redacted", http.StatusNoContent, nil, 2, []string{"plan plan-x has not completed (status: running)"}},
		{"204 unredacted", http.StatusNoContent, []string{"--unredacted"}, 2, []string{"plan plan-x has not completed (status: running)"}},
		{"422 redacted", http.StatusUnprocessableEntity, nil, 2, []string{">= 0.15.2", "--unredacted"}},
		{"422 unredacted", http.StatusUnprocessableEntity, []string{"--unredacted"}, 2, []string{">= 0.12"}},
		{"403 redacted", http.StatusForbidden, nil, 2, []string{"read-plan permissions"}},
		{"403 unredacted", http.StatusForbidden, []string{"--unredacted"}, 2, []string{"without --unredacted"}},
		{"401", http.StatusUnauthorized, nil, 3, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			code, ios := runPlanCommand(t, planRoutes("running", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tt.status)
			}), tt.args...)
			assert.Equal(t, tt.wantCode, code, ios.Error.String())
			// The CLI wraps long errors, so compare without line breaks.
			stderr := strings.Join(strings.Fields(ios.Error.String()), " ")
			for _, want := range tt.wantErr {
				assert.Contains(t, stderr, want)
			}
		})
	}
}

func TestRunPlan_ServerError(t *testing.T) {
	t.Parallel()

	// A 500 response is retried with a long backoff. The canceled context stops
	// the command during the first backoff.
	ctx, cancel := context.WithCancel(context.Background())
	c := testAPI(t, planRoutes("finished", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		cancel()
	}))
	ios := iostreams.Test()
	err := runPlan(ctx, &PlanOpts{IO: ios, Output: format.New(ios), Client: c, ID: "run-x"})
	require.Error(t, err)
	assert.NotErrorIs(t, err, client.ErrPlanJSONUnavailable)
	assert.Empty(t, ios.Output.String())
}

func TestRunPlan_CrossOriginRedirectOmitsToken(t *testing.T) {
	t.Parallel()

	var gotAuth string
	storage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		servePlan(`{"resource_changes":[{"address":"null_resource.a","change":{"actions":["create"]}}]}`)(w, r)
	}))
	t.Cleanup(storage.Close)

	code, ios := runPlanCommand(t, planRoutes("finished", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, storage.URL+"/plan.json", http.StatusTemporaryRedirect)
	}))
	require.Equal(t, 0, code, ios.Error.String())
	assert.Contains(t, ios.Output.String(), "+ null_resource.a")
	assert.Empty(t, gotAuth)
}

func TestRunPlan_Summary(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  string
		body    string
		want    []string
		notWant []string
	}{
		{
			name: "no changes",
			body: `{"resource_changes":[{"address":"a.b","previous_address":"a.b","change":{"actions":["no-op"],"importing":null}},
				{"address":"data.x.y","change":{"actions":["read"]}}],
				"output_changes":{"same":{"actions":["no-op"]}}}`,
			want:    []string{"No changes."},
			notWant: []string{"Plan:", "a.b", "data.x.y", "same"},
		},
		{
			name:    "output only",
			body:    `{"output_changes":{"zone":{"actions":["delete"]},"addr":{"actions":["create"]},"same":{"actions":["no-op"]}}}`,
			want:    []string{"Changes to Outputs:\n  + addr\n  - zone\n"},
			notWant: []string{"No changes.", "same"},
		},
		{
			name:    "errored without changes",
			body:    `{"errored":true}`,
			want:    []string{"Plan errored."},
			notWant: []string{"No changes."},
		},
		{
			name:    "errored with partial changes",
			body:    `{"errored":true,"resource_changes":[{"address":"a.b","change":{"actions":["create"]}}]}`,
			want:    []string{"Plan errored.", "+ a.b", "Plan: 1 to add, 0 to change, 0 to destroy."},
			notWant: []string{"No changes."},
		},
		{
			name:    "errored plan status",
			status:  "errored",
			body:    `{}`,
			want:    []string{"Plan errored."},
			notWant: []string{"No changes."},
		},
		{
			name: "import, move, and forget",
			body: `{"resource_changes":[
				{"address":"a.imported","change":{"actions":["no-op"],"importing":{"id":"i-1"}}},
				{"address":"a.new","previous_address":"a.old","change":{"actions":["no-op"]}},
				{"address":"a.both","previous_address":"a.before","change":{"actions":["update"],"importing":{}}},
				{"address":"a.gone","change":{"actions":["forget"]}}]}`,
			want: []string{
				"a.imported (import)",
				"a.new (moved from a.old)",
				"~ a.both (import, moved from a.before)",
				". a.gone (forget)",
				"Plan: 2 to import, 0 to add, 1 to change, 0 to destroy, 2 to move, 1 to forget.",
			},
			notWant: []string{"No changes."},
		},
		{
			name: "replacement order",
			body: `{"resource_changes":[
				{"address":"a.cbd","change":{"actions":["create","delete"]}},
				{"address":"a.dbc","change":{"actions":["delete","create"]}}]}`,
			want: []string{"+/- a.cbd", "-/+ a.dbc", "Plan: 2 to add, 0 to change, 2 to destroy."},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			status := tt.status
			if status == "" {
				status = "finished"
			}
			c := testAPI(t, planRoutes(status, servePlan(tt.body)))
			ios := iostreams.Test()
			require.NoError(t, runPlan(context.Background(), &PlanOpts{IO: ios, Output: format.New(ios), Client: c, ID: "run-x"}))
			for _, want := range tt.want {
				assert.Contains(t, ios.Output.String(), want)
			}
			for _, notWant := range tt.notWant {
				assert.NotContains(t, ios.Output.String(), notWant)
			}
		})
	}
}

func TestRunPlan_Markdown(t *testing.T) {
	t.Parallel()

	c := testAPI(t, planRoutes("finished", servePlan(`{"errored":true,
		"resource_changes":[{"address":"a.b","change":{"actions":["create","delete"]}},
			{"address":"a.new","previous_address":"a.old","change":{"actions":["no-op"]}}],
		"output_changes":{"addr":{"actions":["update"]}}}`)))
	ios := iostreams.Test()
	out := format.New(ios)
	out.SetFormat(format.Markdown)
	require.NoError(t, runPlan(context.Background(), &PlanOpts{IO: ios, Output: out, Client: c, ID: "run-x"}))
	assert.Equal(t, "**Plan errored.**\n\n"+
		"- `+/-` a.b\n- a.new (moved from a.old)\n\n"+
		"**Changes to Outputs:**\n\n- `~` addr\n\n"+
		"**Plan: 1 to add, 0 to change, 1 to destroy, 1 to move.**\n", ios.Output.String())
}

const sensitivePlanJSON = `{
	"variables":{"license":{"value":"leak-var"},"region":{"value":"us-east-1"}},
	"configuration":{"root_module":{"variables":{"license":{"default":"leak-default","sensitive":true},"region":{"default":"eu-west-1"}}}},
	"resource_changes":[{"address":"a.b","change":{"actions":["update"],
		"before":{"plain":"shown-before","blob":"leak-before"},"before_sensitive":{"blob":true},
		"after":{"plain":"shown-after","size":4242,"pin":777123,"nested":[{"x":"leak-nested","y":"shown-nested"}],"tree":{"k":"leak-tree"},"odd":"leak-odd","absent":null},
		"after_sensitive":{"size":false,"pin":true,"nested":[{"x":true}],"tree":true,"odd":[true],"absent":true}}}],
	"resource_drift":[{"change":{"before":"leak-drift","before_sensitive":true}}],
	"output_changes":{"o":{"actions":["create"],"before":null,"before_sensitive":false,"after":"leak-output","after_sensitive":true}},
	"planned_values":{"root_module":{"child_modules":[{"resources":[{"values":{"blob":"leak-planned","plain":"shown-planned"},"sensitive_values":{"blob":true}}]}]}},
	"prior_state":{"values":{"root_module":{"resources":[{"values":{"blob":"leak-prior"},"sensitive_values":{"blob":true}}]}}}
}`

func TestRunPlan_UnredactedMasksSensitiveMarkers(t *testing.T) {
	t.Parallel()

	for _, mode := range []redact.Mode{redact.ModeStrict, redact.ModeKnown, redact.ModeOff} {
		t.Run(mode.String(), func(t *testing.T) {
			t.Parallel()

			c := testAPI(t, planRoutes("finished", servePlan(sensitivePlanJSON)))
			ios := iostreams.Test()
			out := format.New(ios)
			out.SetFormat(format.JSON)
			out.SetRedactor(redact.New(mode))
			require.NoError(t, runPlan(context.Background(), &PlanOpts{IO: ios, Output: out, Client: c, ID: "run-x", Unredacted: true}))

			if mode == redact.ModeOff {
				assert.JSONEq(t, sensitivePlanJSON, ios.Output.String())
				return
			}

			got := ios.Output.String()
			assert.NotContains(t, got, "leak-")
			assert.NotContains(t, got, "777123")
			for _, shown := range []string{"shown-before", "shown-after", "shown-nested", "shown-planned", "4242", "us-east-1", "eu-west-1", `"absent": null`} {
				assert.Contains(t, got, shown)
			}
			assert.Contains(t, ios.Error.String(), "--no-redact")
		})
	}
}

func TestPlanDisplayer_RedactedDoesNotChangeSource(t *testing.T) {
	t.Parallel()

	var raw map[string]any
	require.NoError(t, json.Unmarshal([]byte(sensitivePlanJSON), &raw))
	d := &planDisplayer{plan: &client.RunPlan{Raw: raw}, io: iostreams.Test()}
	masked, err := json.Marshal(d.Redacted(redact.New(redact.ModeStrict)).Payload())
	require.NoError(t, err)
	assert.NotContains(t, string(masked), "leak-")

	after, err := json.Marshal(raw)
	require.NoError(t, err)
	assert.JSONEq(t, sensitivePlanJSON, string(after))
}

func TestRunPlan_LargeIntegers(t *testing.T) {
	t.Parallel()

	c := testAPI(t, planRoutes("finished", servePlan(`{"variables":{"id":{"value":9007199254740993}}}`)))

	ios := iostreams.Test()
	out := format.New(ios)
	out.SetFormat(format.JSON)
	out.SetRedactor(redact.New(redact.ModeStrict))
	require.NoError(t, runPlan(context.Background(), &PlanOpts{IO: ios, Output: out, Client: c, ID: "run-x"}))
	assert.Contains(t, ios.Output.String(), "9007199254740993")

	// The shared outputter decodes the jq input into float64, so this checks only
	// that the filter accepts the value as a number, not its last digit.
	ios = iostreams.Test()
	out = format.New(ios)
	out.SetFormat(format.JSON)
	out.SetJQFilter(".variables.id.value | type, . > 9007199254740000")
	require.NoError(t, runPlan(context.Background(), &PlanOpts{IO: ios, Output: out, Client: c, ID: "run-x"}))
	assert.Equal(t, "number\ntrue\n", ios.Output.String())
}
