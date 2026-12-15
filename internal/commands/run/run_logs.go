// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/posener/complete"

	"github.com/hashicorp/tfctl-cli/internal/commands/cmdutil"
	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/flagvalue"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/heredoc"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/redact"
	"github.com/hashicorp/tfctl-cli/version"
)

const defaultLogPollInterval = 2 * time.Second

// LogsOpts stores the options parsed from flags for the `run logs` command.
type LogsOpts struct {
	IO           iostreams.IOStreams
	Output       *format.Outputter
	Client       *client.Client
	Organization string
	ID           string
	Plan         bool
	Apply        bool
	Raw          bool
	Follow       bool
	Timeout      time.Duration
	PollInterval time.Duration
}

// NewCmdRunLogs creates the `run logs` command.
func NewCmdRunLogs(inv *cmd.Invocation) *cmd.Command {
	opts := &LogsOpts{
		IO: inv.IO,
	}
	var organization string

	return &cmd.Command{
		Name:      "logs",
		ShortHelp: "Fetch plan or apply logs for a run.",
		LongHelp: heredoc.New(inv.IO, heredoc.WithPreserveNewlines()).Mustf(`
		The {{ template "mdCodeOrBold" "%s run logs" }} command downloads and displays plan or apply logs for an HCP Terraform or Terraform Enterprise run.

		By default, it shows the apply log if apply has started, or the plan log otherwise, and formats structured Terraform JSON log lines into readable text. Use {{ template "mdCodeOrBold" "--plan" }} or {{ template "mdCodeOrBold" "--apply" }} to select a specific phase, {{ template "mdCodeOrBold" "--raw" }} to keep raw log lines, and {{ template "mdCodeOrBold" "--follow" }} to stream logs while a phase is running.

		The ID argument can be:
		- A run ID ({{ template "mdCodeOrBold" "run-..." }})
		- A workspace ID ({{ template "mdCodeOrBold" "ws-..." }}) to inspect its latest run
		- A workspace name (may require {{ template "mdCodeOrBold" "--organization" }})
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
					Name:          "plan",
					Description:   "Show plan logs explicitly.",
					Value:         flagvalue.Simple(false, &opts.Plan),
					IsBooleanFlag: true,
				},
				{
					Name:          "apply",
					Description:   "Show apply logs explicitly.",
					Value:         flagvalue.Simple(false, &opts.Apply),
					IsBooleanFlag: true,
				},
				{
					Name:          "raw",
					Description:   "Print raw log lines without formatting Terraform JSON log entries.",
					Value:         flagvalue.Simple(false, &opts.Raw),
					IsBooleanFlag: true,
				},
				{
					Name:          "follow",
					Shorthand:     "f",
					Description:   "Follow log output until the phase finishes.",
					Value:         flagvalue.Simple(false, &opts.Follow),
					IsBooleanFlag: true,
				},
				{
					Name:         "timeout",
					Description:  "With --follow, maximum time to wait for the phase to finish (e.g. \"10m\", \"1h\").",
					Value:        flagvalue.Duration(0, &opts.Timeout),
					Autocomplete: complete.PredictSet("5m", "10m", "30m", "1h"),
				},
			},
		},
		Examples: []cmd.Example{
			{
				Preamble: "Show logs for the latest run in a workspace",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s run logs my-workspace`, version.Name),
			},
			{
				Preamble: "Show plan logs for a specific run",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s run logs run-abc123 --plan`, version.Name),
			},
			{
				Preamble: "Follow apply logs until completion",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s run logs run-abc123 --apply --follow`, version.Name),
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

			return runLogs(inv.ShutdownCtx, opts)
		},
	}
}

func runLogs(ctx context.Context, opts *LogsOpts) error {
	if opts.Plan && opts.Apply {
		return errors.New("cannot specify both --plan and --apply")
	}

	phase := client.LogPhaseAuto
	if opts.Plan {
		phase = client.LogPhasePlan
	} else if opts.Apply {
		phase = client.LogPhaseApply
	}

	runID, err := resolveRunID(ctx, opts.Client, opts.Organization, opts.ID)
	if err != nil {
		return err
	}

	if opts.Follow {
		return followRunLogs(ctx, opts, runID, phase)
	}

	runLog, err := opts.Client.FetchRunLog(ctx, runID, phase)
	if err != nil {
		return err
	}

	return opts.Output.Display(&logsDisplayer{
		runLog: runLog,
		raw:    opts.Raw,
	})
}

func followRunLogs(ctx context.Context, opts *LogsOpts, runID string, phase client.LogPhase) error {
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, opts.Timeout, errors.New("--follow timeout exceeded"))
		defer cancel()
	}

	interval := opts.PollInterval
	if interval <= 0 {
		interval = defaultLogPollInterval
	}

	// Structured output formats (--json, --jq, --markdown) require the complete
	// payload to remain valid, so wait until completion and render once.
	streamText := !opts.Output.GetFormat().IsJSONOrAgent() && opts.Output.GetFormat() != format.Markdown
	printedLines := 0

	for {
		runLog, err := opts.Client.FetchRunLog(ctx, runID, phase)
		if err != nil {
			return err
		}

		if streamText {
			content := strings.TrimRight(selectLogText(runLog, opts.Raw), "\n")
			if r := opts.Output.Redactor(); r.Enabled() {
				content = r.MaskText(content)
			}
			if content != "" {
				lines := strings.Split(content, "\n")
				for ; printedLines < len(lines); printedLines++ {
					fmt.Fprintln(opts.IO.Out(), lines[printedLines])
				}
			}
		}

		if runLog.Complete {
			if streamText {
				opts.Output.ReportRedactions()
				return nil
			}
			return opts.Output.Display(&logsDisplayer{
				runLog: runLog,
				raw:    opts.Raw,
			})
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

func selectLogText(runLog *client.RunLog, raw bool) string {
	if runLog == nil {
		return ""
	}
	if raw {
		return runLog.Raw
	}
	return runLog.Formatted
}

type logsDisplayer struct {
	runLog *client.RunLog
	raw    bool
}

var (
	_ format.Displayer     = (*logsDisplayer)(nil)
	_ format.StringPayload = (*logsDisplayer)(nil)
	_ format.Redactable    = (*logsDisplayer)(nil)
)

func (d *logsDisplayer) DefaultFormat() format.Format { return format.Pretty }
func (d *logsDisplayer) Payload() any                 { return d.runLog }
func (d *logsDisplayer) FieldTemplates() []format.Field {
	return nil
}

func (d *logsDisplayer) Redacted(r *redact.Redactor) format.Displayer {
	if !r.Enabled() || d.runLog == nil {
		return d
	}
	copied := *d.runLog
	copied.Raw = r.MaskText(copied.Raw)
	copied.Formatted = r.MaskText(copied.Formatted)
	return &logsDisplayer{runLog: &copied, raw: d.raw}
}

func (d *logsDisplayer) StringPayload(f format.Format) string {
	content := selectLogText(d.runLog, d.raw)
	if f == format.Markdown {
		return fmt.Sprintf("```text\n%s\n```", stripANSI(content))
	}
	return content
}
