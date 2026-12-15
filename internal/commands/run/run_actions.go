// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/posener/complete"

	"github.com/hashicorp/tfctl-cli/internal/commands/cmdutil"
	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/flagvalue"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/heredoc"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/version"
)

// ActionOpts holds dependencies and inputs for `run apply`, `run cancel`, and `run discard`.
type ActionOpts struct {
	IO           iostreams.IOStreams
	Output       *format.Outputter
	Client       *client.Client
	Organization string
	ID           string
	Action       client.RunAction
	Comment      string
	DryRun       bool
	Quiet        bool
	Wait         bool
	Timeout      time.Duration
	PollInterval time.Duration
}

// WaitOpts holds dependencies and inputs for `run wait`.
type WaitOpts struct {
	IO           iostreams.IOStreams
	Output       *format.Outputter
	Client       *client.Client
	Organization string
	ID           string
	Timeout      time.Duration
	PollInterval time.Duration
}

// ActionResult is the structured output payload for run lifecycle actions.
type ActionResult struct {
	RunID   string `json:"run_id"`
	Action  string `json:"action"`
	Comment string `json:"comment,omitempty"`
	Status  string `json:"status"`
}

// NewCmdRunApply creates the `run apply` command.
func NewCmdRunApply(inv *cmd.Invocation) *cmd.Command {
	return newCmdRunAction(inv, runActionSpec{
		name:         "apply",
		action:       client.RunActionApply,
		shortHelp:    "Confirm and apply a planned run.",
		longHelp:     "confirms and applies a run that is awaiting manual confirmation.",
		allowWait:    true,
		exampleLabel: "Confirm and apply a planned run",
		exampleFlags: `--comment "Approved for release" --wait`,
	})
}

// NewCmdRunCancel creates the `run cancel` command.
func NewCmdRunCancel(inv *cmd.Invocation) *cmd.Command {
	return newCmdRunAction(inv, runActionSpec{
		name:         "cancel",
		action:       client.RunActionCancel,
		shortHelp:    "Cancel an active or queued run.",
		longHelp:     "cancels a currently running or queued run. Use --force to force-cancel a run that cannot be gracefully canceled.",
		allowForce:   true,
		allowWait:    true,
		exampleLabel: "Cancel a run with a comment",
		exampleFlags: `--comment "Superseded by newer commit"`,
	})
}

// NewCmdRunDiscard creates the `run discard` command.
func NewCmdRunDiscard(inv *cmd.Invocation) *cmd.Command {
	return newCmdRunAction(inv, runActionSpec{
		name:         "discard",
		action:       client.RunActionDiscard,
		shortHelp:    "Discard a planned run awaiting confirmation.",
		longHelp:     "discards a run that is waiting for manual confirmation or policy override.",
		exampleLabel: "Discard a planned run",
		exampleFlags: `--comment "Plan changes not desired"`,
	})
}

type runActionSpec struct {
	name         string
	action       client.RunAction
	shortHelp    string
	longHelp     string
	allowForce   bool
	allowWait    bool
	exampleLabel string
	exampleFlags string
}

func newCmdRunAction(inv *cmd.Invocation, spec runActionSpec) *cmd.Command {
	opts := &ActionOpts{
		IO:     inv.IO,
		Action: spec.action,
	}
	var organization string
	var force bool

	flags := []*cmd.Flag{
		{
			Name:         "organization",
			Shorthand:    "o",
			Description:  "Organization name (defaults to profile or terraform cloud config context)",
			Value:        flagvalue.Simple("", &organization),
			Autocomplete: complete.PredictAnything,
		},
		{
			Name:         "comment",
			Shorthand:    "m",
			Description:  "Optional explanation recorded on the run action.",
			Value:        flagvalue.Simple("", &opts.Comment),
			Autocomplete: complete.PredictAnything,
		},
	}

	if spec.allowForce {
		flags = append(flags, &cmd.Flag{
			Name:          "force",
			Description:   "Force-cancel the run instead of gracefully canceling.",
			Value:         flagvalue.Simple(false, &force),
			IsBooleanFlag: true,
		})
	}

	if spec.allowWait {
		flags = append(flags,
			&cmd.Flag{
				Name:          "wait",
				Description:   "Wait for the run to reach a terminal state after triggering the action.",
				Value:         flagvalue.Simple(false, &opts.Wait),
				IsBooleanFlag: true,
			},
			&cmd.Flag{
				Name:         "timeout",
				Description:  "With --wait, maximum time to wait for the run to finish (e.g. \"30m\", \"1h\").",
				Value:        flagvalue.Duration(0, &opts.Timeout),
				Autocomplete: complete.PredictSet("5m", "10m", "30m", "1h"),
			},
		)
	}

	return &cmd.Command{
		Name:      spec.name,
		ShortHelp: spec.shortHelp,
		LongHelp: heredoc.New(inv.IO, heredoc.WithPreserveNewlines()).Mustf(`
		The {{ template "mdCodeOrBold" "%s run %s" }} command %s

		The ID argument can be:
		- A run ID ({{ template "mdCodeOrBold" "run-..." }})
		- A workspace ID ({{ template "mdCodeOrBold" "ws-..." }}) to target its latest run
		- A workspace name (may require {{ template "mdCodeOrBold" "--organization" }})
		`, version.Name, spec.name, spec.longHelp),
		// Autocomplete is omitted on positional Args because run/workspace IDs are remote dynamic values.
		Args: cmd.PositionalArguments{
			Args: []cmd.PositionalArgument{
				{
					Name:          "ID",
					Documentation: "Run ID, workspace ID, or workspace name",
				},
			},
		},
		Flags: cmd.Flags{Local: flags},
		Examples: []cmd.Example{
			{
				Preamble: spec.exampleLabel,
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s run %s run-abc123 %s`, version.Name, spec.name, spec.exampleFlags),
			},
		},
		RunF: func(_ *cmd.Command, args []string) error {
			if len(args) != 1 {
				return cmd.ErrDisplayUsage
			}

			apiClient, err := inv.NewAPIClient()
			if err != nil {
				return fmt.Errorf("unable to create API client: %w", err)
			}

			opts.Output = inv.Output
			opts.Client = apiClient
			opts.Organization = cmdutil.ResolveOrganization(inv.Profile.DefaultOrganization, organization)
			opts.ID = args[0]
			opts.DryRun = inv.IsDryRun()
			opts.Quiet = inv.IsQuiet()
			if spec.allowForce && force {
				opts.Action = client.RunActionForceCancel
			}

			return runAction(inv.ShutdownCtx, opts)
		},
	}
}

func runAction(ctx context.Context, opts *ActionOpts) error {
	runID, err := resolveRunID(ctx, opts.Client, opts.Organization, opts.ID)
	if err != nil {
		return err
	}

	cs := opts.IO.ColorScheme()
	if opts.DryRun {
		if opts.Comment != "" {
			fmt.Fprintf(opts.IO.Err(), "%s would %s run %s (comment: %q)\n",
				cs.DryRunLabel(), opts.Action, runID, opts.Comment)
		} else {
			fmt.Fprintf(opts.IO.Err(), "%s would %s run %s\n",
				cs.DryRunLabel(), opts.Action, runID)
		}
		return nil
	}

	if err := opts.Client.ExecuteRunAction(ctx, runID, opts.Action, opts.Comment); err != nil {
		return err
	}

	if opts.Wait {
		return pollAndDisplayRun(ctx, opts.IO, opts.Output, opts.Client, runID, opts.Timeout, opts.PollInterval)
	}

	if opts.Quiet {
		return nil
	}

	return opts.Output.Display(&actionResultDisplayer{
		result: &ActionResult{
			RunID:   runID,
			Action:  string(opts.Action),
			Comment: opts.Comment,
			Status:  "accepted",
		},
		io: opts.IO,
	})
}

// NewCmdRunWait creates the `run wait` command.
func NewCmdRunWait(inv *cmd.Invocation) *cmd.Command {
	opts := &WaitOpts{
		IO: inv.IO,
	}
	var organization string

	return &cmd.Command{
		Name:      "wait",
		ShortHelp: "Wait for an existing run to reach a terminal state.",
		LongHelp: heredoc.New(inv.IO, heredoc.WithPreserveNewlines()).Mustf(`
		The {{ template "mdCodeOrBold" "%s run wait" }} command polls an existing run until it finishes, fails, or stops waiting for manual confirmation, printing each status transition and the final run summary.

		Exits non-zero if the run fails, is canceled, is discarded, or fails a policy check.
		`, version.Name),
		// Autocomplete is omitted on positional Args because run/workspace IDs are remote dynamic values.
		Args: cmd.PositionalArguments{
			Args: []cmd.PositionalArgument{
				{
					Name:          "ID",
					Documentation: "Run ID, workspace ID, or workspace name",
				},
			},
		},
		Flags: cmd.Flags{
			Local: []*cmd.Flag{
				{
					Name:         "organization",
					Shorthand:    "o",
					Description:  "Organization name (defaults to profile or terraform cloud config context)",
					Value:        flagvalue.Simple("", &organization),
					Autocomplete: complete.PredictAnything,
				},
				{
					Name:         "timeout",
					Description:  "Maximum time to wait for the run to finish (e.g. \"30m\", \"1.5h\"). Defaults to waiting indefinitely.",
					Value:        flagvalue.Duration(0, &opts.Timeout),
					Autocomplete: complete.PredictSet("5m", "10m", "30m", "1h"),
				},
			},
		},
		Examples: []cmd.Example{
			{
				Preamble: "Wait for a run by ID",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s run wait run-abc123`, version.Name),
			},
			{
				Preamble: "Wait for the latest run in a workspace with a timeout",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s run wait my-workspace --timeout 30m`, version.Name),
			},
		},
		RunF: func(_ *cmd.Command, args []string) error {
			if len(args) != 1 {
				return cmd.ErrDisplayUsage
			}

			apiClient, err := inv.NewAPIClient()
			if err != nil {
				return fmt.Errorf("unable to create API client: %w", err)
			}

			opts.Output = inv.Output
			opts.Client = apiClient
			opts.Organization = cmdutil.ResolveOrganization(inv.Profile.DefaultOrganization, organization)
			opts.ID = args[0]

			return runWait(inv.ShutdownCtx, opts)
		},
	}
}

func runWait(ctx context.Context, opts *WaitOpts) error {
	runID, err := resolveRunID(ctx, opts.Client, opts.Organization, opts.ID)
	if err != nil {
		return err
	}

	return pollAndDisplayRun(ctx, opts.IO, opts.Output, opts.Client, runID, opts.Timeout, opts.PollInterval)
}

func pollAndDisplayRun(ctx context.Context, ios iostreams.IOStreams, output *format.Outputter, apiClient *client.Client, runID string, timeout, pollInterval time.Duration) error {
	cs := ios.ColorScheme()

	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, timeout, errors.New("--wait timeout exceeded"))
		defer cancel()
	}

	_, outcome, err := client.PollRunUntilTerminated(ctx, apiClient, runID, ios, pollInterval, func(status string) {
		fmt.Fprintln(ios.ErrUnessential(), cs.String("  ⋯ "+status).Faint().String())
	})
	if err != nil {
		fmt.Fprintf(ios.ErrUnessential(), "%s Stopped waiting for %s; the run may still be running.\n",
			cs.FailureIcon(), runID)
		return err
	}

	summary, err := client.NewRunSummary(ctx, apiClient, runID)
	if err != nil {
		return err
	}

	if err := output.Display(&summaryDisplayer{summary: summary, io: ios}); err != nil {
		return err
	}

	if outcome == client.RunFailed {
		return cmd.ErrUnderlyingError
	}
	return nil
}

type actionResultDisplayer struct {
	result *ActionResult
	io     iostreams.IOStreams
}

var (
	_ format.Displayer     = (*actionResultDisplayer)(nil)
	_ format.StringPayload = (*actionResultDisplayer)(nil)
)

func (d *actionResultDisplayer) DefaultFormat() format.Format { return format.Pretty }
func (d *actionResultDisplayer) Payload() any                 { return d.result }
func (d *actionResultDisplayer) FieldTemplates() []format.Field {
	return []format.Field{
		format.NewField("Run ID", "{{ .RunID }}"),
		format.NewField("Action", "{{ .Action }}"),
		format.NewField("Status", "{{ .Status }}"),
	}
}

func (d *actionResultDisplayer) StringPayload(f format.Format) string {
	if f == format.Markdown {
		return fmt.Sprintf("**%s** requested for `%s` (%s).", d.result.Action, d.result.RunID, d.result.Status)
	}
	cs := d.io.ColorScheme()
	return fmt.Sprintf("%s %s requested for %s.", cs.SuccessIcon(), d.result.Action, cs.String(d.result.RunID).Bold())
}
