// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"errors"
	"fmt"
	"strings"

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

// PlanOpts holds options and dependencies for the `run plan` command.
type PlanOpts struct {
	IO           iostreams.IOStreams
	Output       *format.Outputter
	Client       *client.Client
	Organization string
	ID           string
	Unredacted   bool
}

// NewCmdRunPlan creates the `run plan` command.
func NewCmdRunPlan(inv *cmd.Invocation) *cmd.Command {
	opts := &PlanOpts{
		IO: inv.IO,
	}
	var organization string

	return &cmd.Command{
		Name:      "plan",
		ShortHelp: "Inspect structured plan changes and JSON output for a run.",
		LongHelp: heredoc.New(inv.IO, heredoc.WithPreserveNewlines()).Mustf(`
		The {{ template "mdCodeOrBold" "%s run plan" }} command fetches structured Terraform plan JSON for a run and renders a summary of planned resource changes (or the full plan JSON with {{ template "mdCodeOrBold" "--json" }} / {{ template "mdCodeOrBold" "--jq" }}).

		By default it reads the redacted plan endpoint ({{ template "mdCodeOrBold" "/plans/{id}/json-output-redacted" }}). Pass {{ template "mdCodeOrBold" "--unredacted" }} to request {{ template "mdCodeOrBold" "/plans/{id}/json-output" }} instead.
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
					Name:          "unredacted",
					Description:   "Fetch /plans/{id}/json-output instead of /plans/{id}/json-output-redacted (requires higher token permissions).",
					Value:         flagvalue.Simple(false, &opts.Unredacted),
					IsBooleanFlag: true,
				},
			},
		},
		Examples: []cmd.Example{
			{
				Preamble: "Show planned resource changes for a run",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s run plan run-abc123`, version.Name),
			},
			{
				Preamble: "Query planned resource addresses with jq",
				Command:  heredoc.New(inv.IO, heredoc.WithNoWrap(), heredoc.WithPreserveNewlines()).Mustf(`$ %s run plan my-workspace --jq '.resource_changes[].address'`, version.Name),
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

			return runPlan(inv.ShutdownCtx, opts)
		},
	}
}

func runPlan(ctx context.Context, opts *PlanOpts) error {
	runID, err := resolveRunID(ctx, opts.Client, opts.Organization, opts.ID)
	if err != nil {
		return err
	}

	plan, err := opts.Client.FetchRunPlan(ctx, runID, opts.Unredacted)
	if err != nil {
		if errors.Is(err, client.ErrPlanJSONUnavailable) {
			return cmd.NewExitError(2, err)
		}
		return err
	}

	return opts.Output.Display(&planDisplayer{
		plan: plan,
		io:   opts.IO,
	})
}

type planDisplayer struct {
	plan *client.RunPlan
	io   iostreams.IOStreams
}

var (
	_ format.Displayer     = (*planDisplayer)(nil)
	_ format.StringPayload = (*planDisplayer)(nil)
	_ format.Redactable    = (*planDisplayer)(nil)
)

func (d *planDisplayer) DefaultFormat() format.Format { return format.Pretty }
func (d *planDisplayer) Payload() any {
	if d.plan != nil && d.plan.Raw != nil {
		return d.plan.Raw
	}
	return d.plan
}
func (d *planDisplayer) FieldTemplates() []format.Field { return nil }

func (d *planDisplayer) Redacted(r *redact.Redactor) format.Displayer {
	if !r.Enabled() || d.plan == nil {
		return d
	}
	copied := *d.plan
	if copied.Raw != nil {
		if masked, ok := r.Apply(copied.Raw).(map[string]any); ok {
			copied.Raw = masked
		}
	}
	return &planDisplayer{plan: &copied, io: d.io}
}

func (d *planDisplayer) StringPayload(f format.Format) string {
	if d.plan == nil {
		return ""
	}
	var out strings.Builder

	if len(d.plan.Changes) == 0 {
		out.WriteString("No changes.")
		return out.String()
	}

	cs := d.io.ColorScheme()
	for _, ch := range d.plan.Changes {
		sym := actionSymbol(ch.Actions)
		if f == format.Markdown {
			fmt.Fprintf(&out, "- `%s` %s\n", sym, ch.Address)
		} else {
			styledSym := styleActionSymbol(cs, sym)
			fmt.Fprintf(&out, "  %s %s\n", styledSym, ch.Address)
		}
	}

	summary := fmt.Sprintf("Plan: %d to add, %d to change, %d to destroy.",
		d.plan.Counts.Add, d.plan.Counts.Change, d.plan.Counts.Destroy)
	if f == format.Markdown {
		fmt.Fprintf(&out, "\n**%s**", summary)
	} else {
		fmt.Fprintf(&out, "\n%s", cs.String(summary).Bold())
	}

	return out.String()
}

func actionSymbol(actions []string) string {
	if len(actions) == 2 {
		if (actions[0] == "delete" && actions[1] == "create") || (actions[0] == "create" && actions[1] == "delete") {
			return "-/+"
		}
	}
	if len(actions) == 1 {
		switch actions[0] {
		case "create":
			return "+"
		case "update":
			return "~"
		case "delete":
			return "-"
		}
	}
	return strings.Join(actions, "/")
}

func styleActionSymbol(cs *iostreams.ColorScheme, sym string) string {
	switch sym {
	case "+":
		return cs.String(sym).Color(cs.Green()).Bold().String()
	case "~":
		return cs.String(sym).Color(cs.Orange()).Bold().String()
	case "-", "-/+":
		return cs.String(sym).Color(cs.Red()).Bold().String()
	default:
		return sym
	}
}
