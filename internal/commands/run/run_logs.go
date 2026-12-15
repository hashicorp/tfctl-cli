// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
	"github.com/hashicorp/tfctl-cli/internal/pkg/logging"
	"github.com/hashicorp/tfctl-cli/internal/pkg/redact"
	"github.com/hashicorp/tfctl-cli/version"
)

const defaultLogPollInterval = 2 * time.Second

// errFollowTimeout identifies the expiry of --timeout.
var errFollowTimeout = errors.New("--follow timeout exceeded")

var (
	// The private key markers must match the block pattern in redact.MaskText.
	rePrivateKeyBegin = regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)
	rePrivateKeyEnd   = regexp.MustCompile(`-----END [A-Z0-9 ]*PRIVATE KEY-----`)

	reBackticks = regexp.MustCompile("`+")
)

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
					Description:   "Print raw log lines without formatting Terraform JSON log entries. Preserves ANSI color codes, also with --no-color.",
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
					Description:  "Requires --follow. Maximum time to wait for the phase to finish (e.g. \"10m\", \"1h\").",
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
	if opts.Timeout < 0 {
		return errors.New("--timeout must not be negative")
	}
	if opts.Timeout > 0 && !opts.Follow {
		return errors.New("--timeout requires --follow")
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
	logging.FromContext(ctx).Debug("selected log phase", "run_id", runID, "phase", phase, "follow", opts.Follow)

	if opts.Follow {
		return followRunLogs(ctx, opts, runID, phase)
	}

	runLog, err := opts.Client.FetchRunLog(ctx, runID, phase)
	if err != nil {
		return err
	}

	return opts.Output.Display(newLogsDisplayer(runLog, opts.Raw, opts.IO.ColorEnabled()))
}

// followRunLogs polls the log of one phase until that phase finishes.
//
// Structured output formats (--json, --jq, --markdown) require the complete
// payload to remain valid, so they render once at the end.
func followRunLogs(ctx context.Context, opts *LogsOpts, runID string, phase client.LogPhase) error {
	logger := logging.FromContext(ctx)

	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeoutCause(ctx, opts.Timeout, fmt.Errorf("%w after %s", errFollowTimeout, opts.Timeout))
		defer cancel()
	}

	interval := opts.PollInterval
	if interval <= 0 {
		interval = defaultLogPollInterval
	}

	streamText := !opts.Output.GetFormat().IsJSONOrAgent() && opts.Output.GetFormat() != format.Markdown
	// offset is the number of bytes of RunLog.Raw that are already handled.
	offset := 0
	endedStatus := ""

	for {
		runLog, err := opts.Client.FetchRunLog(ctx, runID, phase)
		switch {
		case errors.Is(err, client.ErrLogNotReady) && ctx.Err() == nil:
			if endedStatus != "" {
				return fmt.Errorf("run %s ended with status %q: %w", runID, endedStatus, err)
			}
			logger.Debug("run log is not ready, retrying", "run_id", runID, "phase", phase, "error", err)

			// The log can appear between the fetch and this status check, so
			// fetch one more time after the run ends.
			endedStatus, err = terminalRunStatus(ctx, opts.Client, runID)
			if err != nil {
				return followError(ctx, err)
			}
		case err != nil:
			return followError(ctx, err)
		default:
			if phase == client.LogPhaseAuto {
				// An auto-apply run can start its apply before the plan log is
				// fully read. Stay on one phase, because offset applies to it.
				phase = client.LogPhase(runLog.Phase)
				logger.Debug("pinned log phase", "run_id", runID, "phase", phase)
			}
			logger.Debug("polled run log", "run_id", runID, "phase", phase, "status", runLog.Status,
				"bytes", len(runLog.Raw), "offset", offset, "complete", runLog.Complete)

			if streamText {
				n, err := writeLogChunk(opts, runLog, offset)
				if err != nil {
					return fmt.Errorf("writing log: %w", err)
				}
				offset += n
			}

			if runLog.Complete {
				logger.Debug("run log is complete", "run_id", runID, "phase", phase, "status", runLog.Status)
				if streamText {
					opts.Output.ReportRedactions()
					return nil
				}
				return opts.Output.Display(newLogsDisplayer(runLog, opts.Raw, opts.IO.ColorEnabled()))
			}
		}

		select {
		case <-ctx.Done():
			return followError(ctx, ctx.Err())
		case <-time.After(interval):
		}
	}
}

// followError returns the --follow timeout error if the timeout caused err.
// Otherwise it returns err, which keeps context.Canceled for the exit code.
func followError(ctx context.Context, err error) error {
	if cause := context.Cause(ctx); errors.Is(cause, errFollowTimeout) {
		return cause
	}
	return err
}

// terminalRunStatus returns the run status if the run cannot proceed, and an
// empty string if a phase log can still appear.
func terminalRunStatus(ctx context.Context, c *client.Client, runID string) (string, error) {
	resp, err := c.TFE.API.Runs().ById(runID).Get(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("fetching run %s: %w", runID, err)
	}
	if resp == nil || resp.GetData() == nil || resp.GetData().GetAttributes() == nil ||
		resp.GetData().GetAttributes().GetStatus() == nil {
		return "", nil
	}

	// client.ClassifyRunStatus is not used, because it also settles on statuses
	// that a person can still move forward, such as policy_override and
	// planned_and_saved.
	switch status := resp.GetData().GetAttributes().GetStatus().String(); status {
	case "applied", "planned_and_finished", "errored", "canceled", "force_canceled", "discarded", "policy_soft_failed":
		return status, nil
	default:
		return "", nil
	}
}

// writeLogChunk writes the part of the log after offset that is safe to show,
// and returns the number of bytes of RunLog.Raw that it handled.
//
// While the log is incomplete, it holds back a partial last line and a private
// key block that has no END marker, because redaction can only mask a block
// that it sees as a whole.
func writeLogChunk(opts *LogsOpts, runLog *client.RunLog, offset int) (int, error) {
	// A response can be shorter than an earlier one. Wait for the log to grow
	// past offset again rather than repeat output.
	pending := runLog.Raw[min(offset, len(runLog.Raw)):]
	if !runLog.Complete {
		pending = pending[:strings.LastIndexByte(pending, '\n')+1]
	}

	var out strings.Builder
	consumed := 0
	keyOpen := false
	// Position in pending and in out of the line that opened the key block.
	keyPending, keyOut := 0, 0

	for line := range strings.Lines(pending) {
		rendered := renderLogLine(strings.TrimSuffix(line, "\n"), opts)

		// Look for the markers in the rendered text, which is what the redactor
		// sees.
		for rest := rendered; ; {
			marker := rePrivateKeyBegin
			if keyOpen {
				marker = rePrivateKeyEnd
			}
			loc := marker.FindStringIndex(rest)
			if loc == nil {
				break
			}
			if !keyOpen {
				keyPending, keyOut = consumed, out.Len()
			}
			keyOpen = !keyOpen
			rest = rest[loc[1]:]
		}

		out.WriteString(rendered)
		consumed += len(line)
	}

	text := out.String()
	if keyOpen && !runLog.Complete {
		text, consumed = text[:keyOut], keyPending
	}
	if text == "" {
		return consumed, nil
	}

	// Mask without the last newline, because an unterminated private key block
	// is masked to the end of the text.
	text = opts.Output.Redactor().MaskText(strings.TrimSuffix(text, "\n"))
	_, err := fmt.Fprintln(opts.IO.Out(), text)
	return consumed, err
}

// renderLogLine renders one log line with its newline. It returns an empty
// string for a Terraform JSON entry that has nothing to show, and keeps a line
// that is blank in the log.
func renderLogLine(line string, opts *LogsOpts) string {
	if opts.Raw || line == "" {
		return line + "\n"
	}
	rendered := client.FormatLog(line)
	if rendered == "" {
		return ""
	}
	if !opts.IO.ColorEnabled() {
		rendered = stripANSI(rendered)
	}
	return rendered + "\n"
}

type logsDisplayer struct {
	runLog *client.RunLog
	// text is the content for the formats that do not show the full payload.
	text string
}

var (
	_ format.Displayer     = (*logsDisplayer)(nil)
	_ format.StringPayload = (*logsDisplayer)(nil)
	_ format.Redactable    = (*logsDisplayer)(nil)
)

func newLogsDisplayer(runLog *client.RunLog, raw, color bool) *logsDisplayer {
	text := runLog.Raw
	if !raw {
		text = runLog.Formatted
		if !color {
			text = stripANSI(text)
		}
	}
	return &logsDisplayer{runLog: runLog, text: text}
}

func (d *logsDisplayer) DefaultFormat() format.Format { return format.Pretty }
func (d *logsDisplayer) Payload() any                 { return d.runLog }
func (d *logsDisplayer) FieldTemplates() []format.Field {
	return nil
}

func (d *logsDisplayer) Redacted(r *redact.Redactor) format.Displayer {
	if !r.Enabled() {
		return d
	}
	copied := *d.runLog
	copied.Raw = r.MaskText(copied.Raw)
	copied.Formatted = r.MaskText(copied.Formatted)
	return &logsDisplayer{runLog: &copied, text: r.MaskText(d.text)}
}

// StringPayload returns the log without its last newline, because the outputter
// adds one.
func (d *logsDisplayer) StringPayload(f format.Format) string {
	content := strings.TrimSuffix(d.text, "\n")
	if f == format.Markdown {
		content = stripANSI(content)
		fence := markdownFence(content)
		return fmt.Sprintf("%stext\n%s\n%s", fence, content, fence)
	}
	return content
}

// markdownFence returns a code fence that is longer than every backtick run in
// content, so that the content cannot close it.
func markdownFence(content string) string {
	length := 3
	for _, run := range reBackticks.FindAllString(content, -1) {
		length = max(length, len(run)+1)
	}
	return strings.Repeat("`", length)
}
