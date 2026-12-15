// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package get

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/commands/cmdtest"
	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/resource"
)

func TestRunGet(t *testing.T) {
	t.Parallel()

	t.Run("list workspaces with org", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/organizations/my-org/workspaces": func(w http.ResponseWriter, _ *http.Request) {
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": []any{
						map[string]any{
							"id":   "ws-1",
							"type": "workspaces",
							"attributes": map[string]any{
								"name": "alpha",
							},
						},
					},
				})
			},
		}))

		client, err := inv.NewAPIClient()
		require.NoError(t, err)

		opts := &Opts{Args: []string{"workspaces"}, ProfileOrganization: "my-org", client: client}
		opts.IO = inv.IO
		opts.Output = inv.Output

		err = runGet(inv.ShutdownCtx, opts)
		require.NoError(t, err)
		assert.Contains(t, io.Output.String(), "alpha")
	})

	t.Run("list workspaces without org errors", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		err := runGet(inv.ShutdownCtx, &Opts{Args: []string{"workspaces"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "organization is required but not set")
	})

	t.Run("list plans not supported at top level", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		err := runGet(inv.ShutdownCtx, &Opts{Args: []string{"plans"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "listing is not supported for plans")
	})

	t.Run("list runs with org and filter", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		var gotQuery string
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/organizations/my-org/runs": func(w http.ResponseWriter, r *http.Request) {
				gotQuery = r.URL.Query().Get("filter[status_group]")
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": []any{
						map[string]any{
							"id":   "run-1",
							"type": "runs",
							"attributes": map[string]any{
								"status":  "planned",
								"message": "queued plan",
							},
						},
					},
				})
			},
		}))

		c := NewCmdGet(inv)
		root := &cmd.Command{Name: "tfctl"}
		cmd.ConfigureRootCommand(inv, root)
		root.AddChild(c)

		exitCode := c.Run([]string{"runs", "-o", "my-org", "-f", "filter[status_group]=non_final"}, inv)
		require.Equal(t, 0, exitCode, "stderr: %s", io.Error.String())
		assert.Equal(t, "non_final", gotQuery)
		assert.Contains(t, io.Output.String(), "run-1")
		assert.Contains(t, io.Output.String(), "planned")
	})

	t.Run("list with --all --limit passes limit through", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		var serverURL string
		srv := cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/organizations/my-org/runs": func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("page[number]") == "2" {
					cmdtest.WriteJSONAPI(w, map[string]any{
						"data": []any{
							map[string]any{"id": "run-2", "type": "runs", "attributes": map[string]any{"status": "planning"}},
							map[string]any{"id": "run-3", "type": "runs", "attributes": map[string]any{"status": "applying"}},
						},
						"links": map[string]any{"next": serverURL + "/api/v2/organizations/my-org/runs?page%5Bnumber%5D=3"},
					})
					return
				}
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": []any{
						map[string]any{"id": "run-1", "type": "runs", "attributes": map[string]any{"status": "planned"}},
					},
					"links": map[string]any{"next": serverURL + "/api/v2/organizations/my-org/runs?page%5Bnumber%5D=2"},
				})
			},
		})
		serverURL = srv.URL
		inv := cmdtest.NewInvocation(t, io, srv)

		c := NewCmdGet(inv)
		root := &cmd.Command{Name: "tfctl"}
		cmd.ConfigureRootCommand(inv, root)
		root.AddChild(c)

		exitCode := c.Run([]string{"runs", "-o", "my-org", "--all", "--limit", "2"}, inv)
		require.Equal(t, 0, exitCode, "stderr: %s", io.Error.String())
		assert.Contains(t, io.Output.String(), "run-1")
		assert.Contains(t, io.Output.String(), "run-2")
		assert.NotContains(t, io.Output.String(), "run-3")
		assert.Contains(t, io.Error.String(), "output truncated to the first 2 record(s); increase --limit or narrow the results with filters")
	})

	t.Run("list with --limit without --all errors", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		c := NewCmdGet(inv)
		root := &cmd.Command{Name: "tfctl"}
		cmd.ConfigureRootCommand(inv, root)
		root.AddChild(c)

		exitCode := c.Run([]string{"runs", "-o", "my-org", "--limit", "5"}, inv)
		assert.NotEqual(t, 0, exitCode)
		assert.Contains(t, io.Error.String(), "--limit requires --all")
	})

	t.Run("list runs with repeated -f and comma-separated values", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		var gotStatus, gotTimeframe string
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/organizations/my-org/runs": func(w http.ResponseWriter, r *http.Request) {
				gotStatus = r.URL.Query().Get("filter[status]")
				gotTimeframe = r.URL.Query().Get("filter[timeframe]")
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": []any{
						map[string]any{
							"id":         "run-1",
							"type":       "runs",
							"attributes": map[string]any{"status": "planned"},
						},
					},
				})
			},
		}))

		c := NewCmdGet(inv)
		root := &cmd.Command{Name: "tfctl"}
		cmd.ConfigureRootCommand(inv, root)
		root.AddChild(c)

		exitCode := c.Run([]string{"runs", "-o", "my-org", "-f", "filter[status]=planned,applying", "-f", "filter[timeframe]=last_week"}, inv)
		require.Equal(t, 0, exitCode, "stderr: %s", io.Error.String())
		assert.Equal(t, "planned,applying", gotStatus)
		assert.Equal(t, "last_week", gotTimeframe)
	})

	t.Run("unknown resource type", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		err := runGet(inv.ShutdownCtx, &Opts{Args: []string{"unknown"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown resource type")
		assert.Contains(t, err.Error(), "Available resources:")
	})

	t.Run("get workspace by ID", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/workspaces/ws-abc123": func(w http.ResponseWriter, _ *http.Request) {
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": map[string]any{
						"id":   "ws-abc123",
						"type": "workspaces",
						"attributes": map[string]any{
							"name": "my-workspace",
						},
					},
				})
			},
		}))

		client, err := inv.NewAPIClient()
		require.NoError(t, err)

		opts := &Opts{Args: []string{"ws-abc123"}, client: client}
		opts.IO = io
		opts.Output = inv.Output

		err = runGet(inv.ShutdownCtx, opts)
		require.NoError(t, err)
		assert.Contains(t, io.Output.String(), "my-workspace")
	})

	t.Run("get run by ID", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/runs/run-xyz": func(w http.ResponseWriter, _ *http.Request) {
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": map[string]any{
						"id":   "run-xyz",
						"type": "runs",
						"attributes": map[string]any{
							"status": "applied",
						},
					},
				})
			},
		}))

		client, err := inv.NewAPIClient()
		require.NoError(t, err)

		opts := &Opts{Args: []string{"run-xyz"}, client: client}
		opts.IO = io
		opts.Output = inv.Output

		err = runGet(inv.ShutdownCtx, opts)
		require.NoError(t, err)
		assert.Contains(t, io.Output.String(), "applied")
	})

	t.Run("unknown ID prefix", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		err := runGet(inv.ShutdownCtx, &Opts{Args: []string{"xyz-abcdef123456"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unrecognized ID prefix")
	})

	t.Run("two args type and ID", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/workspaces/ws-abc": func(w http.ResponseWriter, _ *http.Request) {
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": map[string]any{
						"id":   "ws-abc",
						"type": "workspaces",
						"attributes": map[string]any{
							"name": "fetched-ws",
						},
					},
				})
			},
		}))

		client, err := inv.NewAPIClient()
		require.NoError(t, err)

		opts := &Opts{Args: []string{"workspace", "ws-abc"}, client: client}
		opts.IO = io
		opts.Output = inv.Output

		err = runGet(inv.ShutdownCtx, opts)
		require.NoError(t, err)
		assert.Contains(t, io.Output.String(), "fetched-ws")
	})

	t.Run("two args unknown type", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		err := runGet(inv.ShutdownCtx, &Opts{Args: []string{"blah", "ws-123"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "unknown resource type")
	})

	t.Run("two args mismatched ID prefix", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		err := runGet(inv.ShutdownCtx, &Opts{Args: []string{"workspace", "run-xyz"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), `does not look like a workspace resource`)
		assert.Contains(t, err.Error(), `expected prefix "ws-"`)
	})

	t.Run("no args returns usage", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		err := runGet(inv.ShutdownCtx, &Opts{Args: []string{}})
		require.ErrorIs(t, err, cmd.ErrDisplayUsage)
	})

	t.Run("list workspaces with --all paginates", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		var serverURL string
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/organizations/my-org/workspaces": func(w http.ResponseWriter, r *http.Request) {
				// Only serve page 1 when no page param is set.
				if r.URL.Query().Get("page[number]") == "2" {
					cmdtest.WriteJSONAPI(w, map[string]any{
						"data": []any{
							map[string]any{
								"id":   "ws-2",
								"type": "workspaces",
								"attributes": map[string]any{
									"name": "workspace-two",
								},
							},
						},
						"links": map[string]any{"next": nil},
						"meta": map[string]any{
							"pagination": map[string]any{"total-count": 2},
						},
					})
					return
				}
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": []any{
						map[string]any{
							"id":   "ws-1",
							"type": "workspaces",
							"attributes": map[string]any{
								"name": "workspace-one",
							},
						},
					},
					"links": map[string]any{"next": serverURL + "/api/v2/organizations/my-org/workspaces?page%5Bnumber%5D=2"},
					"meta": map[string]any{
						"pagination": map[string]any{"total-count": 2},
					},
				})
			},
		}))

		serverURL = inv.Profile.Hostname

		client, err := inv.NewAPIClient()
		require.NoError(t, err)

		opts := &Opts{
			Organization: "my-org",
			client:       client,
		}
		opts.IO = inv.IO
		opts.Output = inv.Output
		opts.All = true
		opts.Args = []string{"workspaces"}

		err = runGet(inv.ShutdownCtx, opts)
		require.NoError(t, err)

		assert.Contains(t, io.Output.String(), "workspace-one")
		assert.Contains(t, io.Output.String(), "workspace-two")
	})

	t.Run("explicit organization flag overrides profile", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/organizations/flag-org/workspaces": func(w http.ResponseWriter, _ *http.Request) {
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": []any{
						map[string]any{
							"id":   "ws-2",
							"type": "workspaces",
							"attributes": map[string]any{
								"name": "from-flag-org",
							},
						},
					},
				})
			},
		}))

		client, err := inv.NewAPIClient()
		require.NoError(t, err)

		opts := &Opts{Organization: "flag-org", Args: []string{"workspaces"}, client: client}
		opts.IO = io
		opts.Output = inv.Output

		err = runGet(inv.ShutdownCtx, opts)
		require.NoError(t, err)
		assert.Contains(t, io.Output.String(), "from-flag-org")
	})
}

// TestRunGetByID_NoPathGet covers the defensive guard in runGetByID for a
// resource with no PathGet (currently unreachable from the registry, but
// protects against future additions).
func TestRunGetByID_NoPathGet(t *testing.T) {
	t.Parallel()
	io := iostreams.Test()
	inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

	synthetic := &resource.Resource{
		Type:     "widgets",
		IDPrefix: "wgt-",
	}

	err := runGetByID(inv.ShutdownCtx, &Opts{}, synthetic, "wgt-123")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "get is not supported for widgets")
}

// TestNewCmdGet_ArgValidation exercises the command through cmd.Command.Run to
// ensure the framework's arg-count validation (derived from PositionalArguments)
// allows 1 and 2 args but rejects 0 and 3.
func TestNewCmdGet_ArgValidation(t *testing.T) {
	t.Parallel()

	t.Run("two args accepted by framework", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/workspaces/ws-abc": func(w http.ResponseWriter, _ *http.Request) {
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": map[string]any{
						"id":   "ws-abc",
						"type": "workspaces",
						"attributes": map[string]any{
							"name": "fetched-ws",
						},
					},
				})
			},
		}))

		c := NewCmdGet(inv)
		root := &cmd.Command{Name: "tfctl"}
		cmd.ConfigureRootCommand(inv, root)
		root.AddChild(c)

		exitCode := c.Run([]string{"workspace", "ws-abc"}, inv)
		assert.Equal(t, 0, exitCode)
		assert.Contains(t, io.Output.String(), "fetched-ws")
	})

	t.Run("one arg accepted by framework", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{
			"GET /api/v2/workspaces/ws-one": func(w http.ResponseWriter, _ *http.Request) {
				cmdtest.WriteJSONAPI(w, map[string]any{
					"data": map[string]any{
						"id":   "ws-one",
						"type": "workspaces",
						"attributes": map[string]any{
							"name": "single-arg",
						},
					},
				})
			},
		}))

		c := NewCmdGet(inv)
		root := &cmd.Command{Name: "tfctl"}
		cmd.ConfigureRootCommand(inv, root)
		root.AddChild(c)

		exitCode := c.Run([]string{"ws-one"}, inv)
		assert.Equal(t, 0, exitCode)
		assert.Contains(t, io.Output.String(), "single-arg")
	})

	t.Run("three args rejected by framework", func(t *testing.T) {
		t.Parallel()
		io := iostreams.Test()
		inv := cmdtest.NewInvocation(t, io, cmdtest.NewServer(t, cmdtest.RouteMap{}))

		c := NewCmdGet(inv)
		root := &cmd.Command{Name: "tfctl"}
		cmd.ConfigureRootCommand(inv, root)
		root.AddChild(c)

		exitCode := c.Run([]string{"workspace", "ws-abc", "extra"}, inv)
		assert.NotEqual(t, 0, exitCode)
		assert.Contains(t, io.Error.String(), "accepts between 1 and 2 arg(s)")
	})
}
