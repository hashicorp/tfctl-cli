// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"errors"
	"fmt"
	"slices"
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
		marked := maskSensitiveMarkers(r, copied.Raw)
		maskSensitiveVariables(r, marked)
		if masked, ok := r.Apply(marked).(map[string]any); ok {
			copied.Raw = masked
		}
	}
	return &planDisplayer{plan: &copied, io: d.io}
}

// sensitiveMarkers maps a plan JSON attribute to the sibling attribute that
// marks which of its values are sensitive. Terraform uses these pairs in
// resource changes, output changes, planned values, prior state, and actions.
var sensitiveMarkers = map[string]string{
	"before":        "before_sensitive",
	"after":         "after_sensitive",
	"values":        "sensitive_values",
	"config_values": "config_sensitive",
}

// maskSensitiveMarkers returns a deep copy of a plan JSON object in which every
// value that Terraform marks as sensitive is masked. The redactor cannot do
// this, because the marker is not in the object that holds the value.
func maskSensitiveMarkers(r *redact.Redactor, object map[string]any) map[string]any {
	out := make(map[string]any, len(object))
	for key, child := range object {
		child = copyMasked(r, child)
		if markerKey, ok := sensitiveMarkers[key]; ok {
			child = maskMarked(r, child, object[markerKey])
		}
		out[key] = child
	}
	// A sensitive input variable can also have a default value.
	if sensitive, _ := object["sensitive"].(bool); sensitive && object["default"] != nil {
		out["default"] = maskValue(r, object["default"])
	}
	return out
}

func copyMasked(r *redact.Redactor, value any) any {
	switch typed := value.(type) {
	case map[string]any:
		return maskSensitiveMarkers(r, typed)
	case []any:
		out := make([]any, len(typed))
		for i, item := range typed {
			out[i] = copyMasked(r, item)
		}
		return out
	default:
		return value
	}
}

// maskMarked masks the parts of value that marker marks with true. It changes
// value in place, so value must be a copy. If the shapes of value and marker
// differ, it masks all of value.
func maskMarked(r *redact.Redactor, value, marker any) any {
	switch m := marker.(type) {
	case bool:
		if m {
			return maskValue(r, value)
		}
		return value
	case map[string]any:
		if object, ok := value.(map[string]any); ok {
			for key, childMarker := range m {
				if child, exists := object[key]; exists {
					object[key] = maskMarked(r, child, childMarker)
				}
			}
			return object
		}
	case []any:
		if list, ok := value.([]any); ok && len(m) <= len(list) {
			for i, childMarker := range m {
				list[i] = maskMarked(r, list[i], childMarker)
			}
			return list
		}
	}
	if hasSensitiveMarker(marker) {
		return maskValue(r, value)
	}
	return value
}

func hasSensitiveMarker(marker any) bool {
	switch m := marker.(type) {
	case bool:
		return m
	case map[string]any:
		for _, child := range m {
			if hasSensitiveMarker(child) {
				return true
			}
		}
	case []any:
		return slices.ContainsFunc(m, hasSensitiveMarker)
	}
	return false
}

// maskSensitiveVariables masks the values of root module variables that the
// configuration declares sensitive. The variables object has no marker itself.
// It changes raw in place.
func maskSensitiveVariables(r *redact.Redactor, raw map[string]any) {
	variables, _ := raw["variables"].(map[string]any)
	configuration, _ := raw["configuration"].(map[string]any)
	rootModule, _ := configuration["root_module"].(map[string]any)
	declarations, _ := rootModule["variables"].(map[string]any)
	for name, item := range declarations {
		declaration, _ := item.(map[string]any)
		variable, _ := variables[name].(map[string]any)
		if sensitive, _ := declaration["sensitive"].(bool); sensitive && variable != nil {
			variable["value"] = maskValue(r, variable["value"])
		}
	}
}

// maskValue masks one value through the declared-sensitive rule of the
// redactor, so that the redactor also reports the masked value to the user.
func maskValue(r *redact.Redactor, value any) any {
	masked, ok := r.Apply(map[string]any{"sensitive": true, "value": value}).(map[string]any)
	if !ok {
		return redact.Placeholder
	}
	return masked["value"]
}

func (d *planDisplayer) StringPayload(f format.Format) string {
	if d.plan == nil {
		return ""
	}

	md := f == format.Markdown
	cs := d.io.ColorScheme()
	bold := func(text string) string {
		if md {
			return "**" + text + "**"
		}
		return cs.String(text).Bold().String()
	}
	item := func(actions []string, text string) string {
		sym := actionSymbol(actions)
		switch {
		case md && sym == "":
			return "- " + text
		case md:
			return fmt.Sprintf("- `%s` %s", sym, text)
		case sym == "":
			return "    " + text
		default:
			return fmt.Sprintf("  %s %s", styleActionSymbol(cs, sym), text)
		}
	}

	var sections []string
	if d.plan.Errored {
		sections = append(sections, bold("Plan errored."))
	}

	if len(d.plan.Changes) > 0 {
		lines := make([]string, 0, len(d.plan.Changes))
		for _, ch := range d.plan.Changes {
			lines = append(lines, item(ch.Actions, describeChange(ch)))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}

	if len(d.plan.OutputChanges) > 0 {
		lines := make([]string, 0, len(d.plan.OutputChanges)+1)
		heading := bold("Changes to Outputs:")
		if md {
			// A Markdown list needs a blank line before it.
			heading += "\n"
		}
		lines = append(lines, heading)
		for _, ch := range d.plan.OutputChanges {
			lines = append(lines, item(ch.Actions, ch.Name))
		}
		sections = append(sections, strings.Join(lines, "\n"))
	}

	if len(d.plan.Changes) > 0 || len(d.plan.OutputChanges) > 0 {
		sections = append(sections, bold(planSummaryLine(d.plan.Counts)))
	} else if !d.plan.Errored {
		sections = append(sections, "No changes.")
	}

	return strings.Join(sections, "\n\n")
}

// planSummaryLine uses the Terraform wording. Counts that most plans do not
// have are included only when they are not zero.
func planSummaryLine(c client.PlanSummaryCounts) string {
	var parts []string
	if c.Import > 0 {
		parts = append(parts, fmt.Sprintf("%d to import", c.Import))
	}
	parts = append(parts,
		fmt.Sprintf("%d to add", c.Add),
		fmt.Sprintf("%d to change", c.Change),
		fmt.Sprintf("%d to destroy", c.Destroy),
	)
	if c.Move > 0 {
		parts = append(parts, fmt.Sprintf("%d to move", c.Move))
	}
	if c.Forget > 0 {
		parts = append(parts, fmt.Sprintf("%d to forget", c.Forget))
	}
	return "Plan: " + strings.Join(parts, ", ") + "."
}

// describeChange returns the resource address and the actions that the action
// symbol does not make clear.
func describeChange(ch client.PlanResourceChange) string {
	var notes []string
	if ch.Importing {
		notes = append(notes, "import")
	}
	if ch.PreviousAddress != "" {
		notes = append(notes, "moved from "+ch.PreviousAddress)
	}
	if slices.Contains(ch.Actions, "forget") {
		notes = append(notes, "forget")
	}
	if len(notes) == 0 {
		return ch.Address
	}
	return fmt.Sprintf("%s (%s)", ch.Address, strings.Join(notes, ", "))
}

// actionSymbol returns the Terraform symbol for planned actions. The order of a
// replacement is significant. A no-op has no symbol.
func actionSymbol(actions []string) string {
	switch joined := strings.Join(actions, "/"); joined {
	case "create":
		return "+"
	case "update":
		return "~"
	case "delete":
		return "-"
	case "forget":
		return "."
	case "delete/create":
		return "-/+"
	case "create/delete":
		return "+/-"
	case "create/forget":
		return "+/."
	case "no-op":
		return ""
	default:
		return joined
	}
}

func styleActionSymbol(cs *iostreams.ColorScheme, sym string) string {
	switch sym {
	case "+":
		return cs.String(sym).Color(cs.Green()).Bold().String()
	case "~":
		return cs.String(sym).Color(cs.Orange()).Bold().String()
	case "-", "-/+", "+/-":
		return cs.String(sym).Color(cs.Red()).Bold().String()
	default:
		return sym
	}
}
