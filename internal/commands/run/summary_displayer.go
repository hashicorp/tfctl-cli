// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/mitchellh/go-wordwrap"

	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/redact"
)

// summaryDisplayer implements format.Displayer and format.StringPayload.
type summaryDisplayer struct {
	summary *client.RunSummary
	io      iostreams.IOStreams
}

var (
	_ format.Displayer     = (*summaryDisplayer)(nil)
	_ format.StringPayload = (*summaryDisplayer)(nil)
	_ format.Redactable    = (*summaryDisplayer)(nil)
)

func (d *summaryDisplayer) DefaultFormat() format.Format { return format.Pretty }
func (d *summaryDisplayer) Payload() any                 { return d.summary }
func (d *summaryDisplayer) FieldTemplates() []format.Field {
	return nil
}

// Redacted returns a copy of the displayer whose run summary text fields have
// been masked for sensitive values.
func (d *summaryDisplayer) Redacted(r *redact.Redactor) format.Displayer {
	if !r.Enabled() || d.summary == nil {
		return d
	}

	copied := *d.summary
	copied.Message = r.MaskText(copied.Message)
	copied.RawLog = r.MaskText(copied.RawLog)
	copied.PolicyCheckLog = r.MaskText(copied.PolicyCheckLog)

	if len(copied.PolicyChecks) > 0 {
		checks := make([]client.PolicyCheckResult, len(copied.PolicyChecks))
		for i, check := range copied.PolicyChecks {
			check.Log = r.MaskText(check.Log)
			checks[i] = check
		}
		copied.PolicyChecks = checks
	}

	if len(copied.Diagnostics) > 0 {
		diags := make([]client.Diagnostic, len(copied.Diagnostics))
		for i, diag := range copied.Diagnostics {
			diag.Summary = r.MaskText(diag.Summary)
			diag.Detail = r.MaskText(diag.Detail)
			diag.Address = r.MaskText(diag.Address)
			if diag.Range != nil {
				rng := *diag.Range
				rng.Filename = r.MaskText(rng.Filename)
				diag.Range = &rng
			}
			if diag.Snippet != nil {
				snip := *diag.Snippet
				snip.Code = r.MaskText(snip.Code)
				if snip.Context != nil {
					snippetContext := r.MaskText(*snip.Context)
					snip.Context = &snippetContext
				}
				diag.Snippet = &snip
			}
			diags[i] = diag
		}
		copied.Diagnostics = diags
	}

	if len(copied.PolicyEvaluations) > 0 {
		evals := make([]client.PolicyEvalResult, len(copied.PolicyEvaluations))
		for i, eval := range copied.PolicyEvaluations {
			eval.PolicySetName = r.MaskText(eval.PolicySetName)
			eval.Error = r.MaskText(eval.Error)
			if len(eval.Outcomes) > 0 {
				outcomes := make([]client.PolicyOutcome, len(eval.Outcomes))
				for j, oc := range eval.Outcomes {
					oc.PolicyName = r.MaskText(oc.PolicyName)
					oc.Description = r.MaskText(oc.Description)
					if len(oc.Output) > 0 {
						// Mask the lines as one text, because a private key
						// block can span several elements.
						oc.Output = strings.Split(r.MaskText(strings.Join(oc.Output, "\n")), "\n")
					}
					outcomes[j] = oc
				}
				eval.Outcomes = outcomes
			}
			evals[i] = eval
		}
		copied.PolicyEvaluations = evals
	}

	if len(copied.TaskResults) > 0 {
		tasks := make([]client.TaskResult, len(copied.TaskResults))
		for i, tr := range copied.TaskResults {
			tr.TaskName = r.MaskText(tr.TaskName)
			tr.Message = r.MaskText(tr.Message)
			tr.URL = r.MaskText(tr.URL)
			tasks[i] = tr
		}
		copied.TaskResults = tasks
	}

	return &summaryDisplayer{summary: &copied, io: d.io}
}

// StringPayload returns pre-formatted output tailored to the given format.
func (d *summaryDisplayer) StringPayload(f format.Format) string {
	sections := make([]string, 0, 1)

	// With details, passing checks are also sections, so the status message and
	// the raw log must not depend on the absence of other sections.
	if d.summary.Details && d.summary.Message != "" {
		sections = append(sections, d.summary.Message)
	}
	if len(d.summary.Diagnostics) > 0 {
		sections = append(sections, d.formatDiagnostics(f))
	}
	// A raw log next to diagnostics means that none of them is an error, so the
	// cause of the failure is only in the log.
	if d.summary.RawLog != "" && (d.summary.Details || len(d.summary.Diagnostics) > 0) {
		sections = append(sections, d.formatRawLog(f))
	}
	if len(d.summary.PolicyChecks) > 0 {
		for _, check := range d.summary.PolicyChecks {
			sections = append(sections, d.formatPolicyCheck(f, check))
		}
	} else if d.summary.PolicyCheckLog != "" {
		sections = append(sections, d.formatPolicyCheck(f, client.PolicyCheckResult{
			Scope:  d.summary.PolicyCheckScope,
			Status: d.summary.PolicyCheckStatus,
			Log:    d.summary.PolicyCheckLog,
		}))
	}
	if len(d.summary.PolicyEvaluations) > 0 {
		sections = append(sections, d.formatPolicyEvaluations(f))
	}
	if len(d.summary.TaskResults) > 0 {
		sections = append(sections, d.formatTaskResults(f))
	}

	var body string
	if len(sections) == 0 {
		if d.summary.RawLog != "" {
			body = d.formatRawLog(f)
		} else {
			body = d.summary.Message
		}
	} else if f == format.Markdown {
		body = strings.Join(sections, "\n\n---\n\n")
	} else {
		cs := d.io.ColorScheme()
		body = strings.Join(sections, cs.String("\n――――――――――――\n\n").Color(cs.Gray()).Faint().String())
	}

	if actors := d.formatActors(f); actors != "" {
		body = body + "\n" + actors
	}

	footer := d.formatFooter(f)
	if footer == "" {
		return body
	}
	return body + "\n" + footer
}

// formatRawLog returns the run log, without ANSI codes when the format is Markdown.
func (d *summaryDisplayer) formatRawLog(f format.Format) string {
	if f == format.Markdown {
		return stripANSI(d.summary.RawLog)
	}
	return d.summary.RawLog
}

func (d *summaryDisplayer) formatActors(f format.Format) string {
	a := d.summary.Actors
	if a == nil {
		return ""
	}
	var lines []string
	add := func(label, val string) {
		if val == "" {
			return
		}
		if f == format.Markdown {
			lines = append(lines, fmt.Sprintf("**%s:** %s", label, val))
		} else {
			lines = append(lines, fmt.Sprintf("%s: %s", label, val))
		}
	}
	add("Created by", a.CreatedBy)
	add("Confirmed by", a.ConfirmedBy)
	add("Canceled by", a.CanceledBy)
	add("Discarded by", a.DiscardedBy)
	return strings.Join(lines, "\n")
}

// formatFooter renders the elapsed time, call-to-action, and run URL when present.
func (d *summaryDisplayer) formatFooter(f format.Format) string {
	s := d.summary
	if s.Elapsed == 0 && s.RunURL == "" {
		return ""
	}

	cs := d.io.ColorScheme()

	switch f {
	case format.Markdown:
		var out strings.Builder
		if s.Elapsed > 0 {
			fmt.Fprintf(&out, "**Duration:** %d\n", s.Elapsed)
		}
		return strings.TrimRight(out.String(), "\n")

	default:
		var parts []string
		if s.RunURL != "" {
			parts = append(parts, cs.String(fmt.Sprintf("View run: %s", s.RunURL)).Faint().String())
		}
		return strings.Join(parts, "\n")
	}
}

var ansiEscapeRe = regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)

func (d *summaryDisplayer) formatDiagnostics(f format.Format) string {
	switch f {
	case format.Markdown:
		return d.formatDiagnosticsMarkdown()
	default:
		return d.formatDiagnosticsPretty()
	}
}

func (d *summaryDisplayer) formatPolicyCheck(f format.Format, check client.PolicyCheckResult) string {
	switch f {
	case format.Markdown:
		return formatPolicyCheckMarkdown(check)
	default:
		return d.formatPolicyCheckPretty(check)
	}
}

func (d *summaryDisplayer) formatDiagnosticsPretty() string {
	cs := d.io.ColorScheme()
	const leftRuleWidth = 2
	wrapWidth := d.io.TerminalWidth() - leftRuleWidth

	var out strings.Builder
	for i, diag := range d.summary.Diagnostics {
		if i > 0 {
			out.WriteString("\n")
		}

		color := cs.Red()
		label := "Error"
		if diag.Severity == "warning" {
			color = cs.Orange()
			label = "Warning"
		}

		var body strings.Builder
		body.WriteString(cs.String(fmt.Sprintf("%s: ", label)).Color(color).Bold().String())
		body.WriteString(cs.String(diag.Summary).Bold().String())
		body.WriteString("\n")

		if diag.Range != nil {
			body.WriteString("\n")
			loc := fmt.Sprintf("  on %s line %d", diag.Range.Filename, diag.Range.Start.Line)
			if diag.Snippet != nil && diag.Snippet.Context != nil {
				loc += fmt.Sprintf(", in %s", *diag.Snippet.Context)
			}
			loc += ":"
			body.WriteString(loc)
			body.WriteString("\n")
		}

		if diag.Snippet != nil {
			body.WriteString(formatSnippet(cs, diag.Snippet))
		}

		if diag.Detail != "" {
			body.WriteString("\n")
			for _, line := range strings.Split(diag.Detail, "\n") {
				if wrapWidth > 0 && line != "" && line[0] != ' ' {
					line = wordwrap.WrapString(line, uint(wrapWidth))
				}
				body.WriteString(line)
				body.WriteString("\n")
			}
		}

		rule := cs.String("│").Color(color).String()
		out.WriteString(cs.String("╷").Color(color).String())
		out.WriteString("\n")
		for _, line := range strings.Split(strings.TrimRight(body.String(), "\n"), "\n") {
			out.WriteString(rule)
			if line != "" {
				out.WriteString(" ")
				out.WriteString(line)
			}
			out.WriteString("\n")
		}
		out.WriteString(cs.String("╵").Color(color).String())
	}
	out.WriteString("\n")
	return out.String()
}

func (d *summaryDisplayer) formatDiagnosticsMarkdown() string {
	var out strings.Builder
	for i, diag := range d.summary.Diagnostics {
		if i > 0 {
			out.WriteString("\n\n---\n\n")
		}
		label := "Error"
		if diag.Severity == "warning" {
			label = "Warning"
		}
		fmt.Fprintf(&out, "**%s: %s**\n", label, diag.Summary)
		if diag.Range != nil {
			loc := fmt.Sprintf("on %s line %d", diag.Range.Filename, diag.Range.Start.Line)
			if diag.Snippet != nil && diag.Snippet.Context != nil {
				loc += fmt.Sprintf(", in %s", *diag.Snippet.Context)
			}
			fmt.Fprintf(&out, "\n%s:\n", loc)
		}
		if diag.Snippet != nil {
			fmt.Fprintf(&out, "\n```hcl\n%s\n```\n", diag.Snippet.Code)
		}
		if diag.Detail != "" {
			fmt.Fprintf(&out, "\n%s\n", diag.Detail)
		}
	}
	return out.String()
}

// --- Policy check log (legacy Sentinel) ---

func policyScopeLabel(scope string) string {
	switch scope {
	case "organization":
		return "Organization Policy Check"
	case "workspace":
		return "Workspace Policy Check"
	default:
		if scope != "" {
			return fmt.Sprintf("Policy Check (%s)", scope)
		}
		return "Policy Check"
	}
}

// cleanPolicyCheckLog cleans up the Sentinel runner's policy set header line
// when the policy set name is empty (non-VCS policy sets produce
// "<empty policy set name>" as the name).
var policySetHeaderRe = regexp.MustCompile(`(?m)^=+ Results for policy set: <empty policy set name> =+\n`)

func cleanPolicyCheckLog(log string) string {
	return policySetHeaderRe.ReplaceAllString(log, "")
}

func (d *summaryDisplayer) formatPolicyCheckPretty(check client.PolicyCheckResult) string {
	cs := d.io.ColorScheme()
	var out strings.Builder

	header := policyScopeLabel(check.Scope)
	out.WriteString(cs.String(header + ":").Bold().String())
	out.WriteString("\n\n")
	if check.Log != "" {
		out.WriteString(cleanPolicyCheckLog(check.Log))
		if check.Status != "" {
			out.WriteString("\n")
		}
	}

	// Add status footer.
	if check.Status != "" {
		status := cs.String(policyCheckStatusLine(header, check.Status))
		switch check.Status {
		case "passed":
			status = status.Color(cs.Green())
		case "hard_failed", "errored":
			status = status.Color(cs.Red())
		case "soft_failed":
			status = status.Color(cs.Orange())
		}
		out.WriteString(status.String())
		out.WriteString("\n")
	}

	return out.String()
}

func formatPolicyCheckMarkdown(check client.PolicyCheckResult) string {
	var out strings.Builder

	header := policyScopeLabel(check.Scope)
	fmt.Fprintf(&out, "## %s\n\n", header)
	if check.Log != "" {
		fmt.Fprintf(&out, "```\n%s\n```\n", stripANSI(cleanPolicyCheckLog(check.Log)))
		if check.Status != "" {
			out.WriteString("\n")
		}
	}
	if check.Status != "" {
		fmt.Fprintf(&out, "**%s**\n", policyCheckStatusLine(header, check.Status))
	}

	return out.String()
}

func policyCheckStatusLine(header, status string) string {
	return header + " " + strings.ReplaceAll(status, "_", " ") + "."
}

func policyKindLabel(kind string) string {
	if kind == "sentinel" {
		return "Sentinel"
	}
	return "OPA"
}

// Unicode symbols matching Terraform CLI output.
const (
	symbolTick      = "\u2713" // ✓
	symbolCross     = "\u00d7" // ×
	symbolInfo      = "\u24be" // Ⓘ
	symbolArrow     = "\u2192" // →
	symbolDownArrow = "\u21b3" // ↳
	symbolDash      = "\u2e3a" // ⸺
)

// policyIcon returns a colored icon for a policy outcome, matching TF CLI.
func policyIcon(cs *iostreams.ColorScheme, status, enforcementLevel string) iostreams.String {
	switch status {
	case "passed":
		return cs.String(symbolTick).Color(cs.Green()).Bold()
	case "failed":
		if enforcementLevel == "advisory" {
			return cs.String(symbolInfo).Color(cs.Orange()).Bold()
		}
		return cs.String(symbolCross).Color(cs.Red()).Bold()
	default:
		return cs.String("-")
	}
}

// policyStatusLabel returns the display label for a policy status, matching TF CLI.
func policyStatusLabel(status, enforcementLevel string) string {
	switch status {
	case "passed":
		return "Passed"
	case "failed":
		if enforcementLevel == "advisory" {
			return "Advisory"
		}
		return "Failed"
	default:
		return status
	}
}

// taskStatusLabel returns a colored status string for a run task, matching TF CLI.
func taskStatusLabel(cs *iostreams.ColorScheme, status, enforcementLevel string) iostreams.String {
	switch status {
	case "passed":
		return cs.String("Passed").Color(cs.Green())
	case "failed":
		label := "Failed"
		if enforcementLevel != "" {
			label += " (" + strings.ToUpper(enforcementLevel[:1]) + enforcementLevel[1:] + ")"
		}
		return cs.String(label).Color(cs.Red())
	default:
		return cs.String(status)
	}
}

// --- Policy evaluations ---

func (d *summaryDisplayer) formatPolicyEvaluations(f format.Format) string {
	switch f {
	case format.Markdown:
		return d.formatPolicyEvaluationsMarkdown()
	default:
		return d.formatPolicyEvaluationsPretty()
	}
}

func (d *summaryDisplayer) formatPolicyEvaluationsPretty() string {
	cs := d.io.ColorScheme()
	var out strings.Builder

	out.WriteString(cs.String("Policy Evaluations:").Bold().String())
	out.WriteString("\n")

	for i, eval := range d.summary.PolicyEvaluations {
		out.WriteString("\n")
		kind := policyKindLabel(eval.PolicyKind)
		out.WriteString(cs.String(kind + " Policy Evaluation").Bold().String())
		out.WriteString("\n")

		if eval.Error != "" {
			fmt.Fprintf(&out, "%s %s %s\n",
				cs.String(symbolArrow+symbolArrow).Bold(),
				cs.String("Overall Result:").Bold(),
				cs.String("ERRORED").Color(cs.Red()).Bold())
			fmt.Fprintf(&out, "  %s\n", cs.String(eval.Error).Faint())
			if eval.PolicySetName != "" {
				fmt.Fprintf(&out, "\n%s Policy set 1: %s\n",
					cs.String(symbolArrow).Bold(),
					cs.String(eval.PolicySetName).Bold())
			}
			continue
		}

		// Compute overall result.
		overallResult := "PASSED"
		overallColor := cs.Green()
		hasAdvisoryFail := false
		hasMandatoryFail := false
		for _, oc := range eval.Outcomes {
			if oc.Status == "failed" {
				if oc.EnforcementLevel == "advisory" {
					hasAdvisoryFail = true
				} else {
					hasMandatoryFail = true
				}
			}
		}
		if hasMandatoryFail {
			overallResult = "FAILED"
			overallColor = cs.Red()
		} else if hasAdvisoryFail {
			overallResult = "PASSED (with advisory)"
			overallColor = cs.Green()
		}

		fmt.Fprintf(&out, "%s %s %s\n",
			cs.String(symbolArrow+symbolArrow).Bold(),
			cs.String("Overall Result:").Bold(),
			cs.String(overallResult).Color(overallColor).Bold())
		if hasMandatoryFail {
			fmt.Fprintf(&out, "  %s\n", cs.String("This result means that one or more OPA policies failed").Faint())
		} else if hasAdvisoryFail {
			fmt.Fprintf(&out, "  %s\n", cs.String("This result means that all OPA policies passed and the protected behavior is allowed").Faint())
		}
		fmt.Fprintf(&out, "%d policies evaluated\n", len(eval.Outcomes))

		if eval.PolicySetName != "" {
			fmt.Fprintf(&out, "\n%s Policy set %d: %s (%d)\n",
				cs.String(symbolArrow).Bold(),
				i+1,
				cs.String(eval.PolicySetName).Bold(),
				len(eval.Outcomes))
		}

		for _, oc := range eval.Outcomes {
			icon := policyIcon(cs, oc.Status, oc.EnforcementLevel)
			label := policyStatusLabel(oc.Status, oc.EnforcementLevel)
			fmt.Fprintf(&out, "  %s Policy name: %s\n", cs.String(symbolDownArrow).Bold(), cs.String(oc.PolicyName).Bold())
			fmt.Fprintf(&out, "     | %s %s\n", icon, label)
			if oc.Description != "" {
				fmt.Fprintf(&out, "     | %s\n", cs.String(oc.Description).Faint())
			}
			for _, line := range oc.Output {
				fmt.Fprintf(&out, "     | %s\n", line)
			}
		}
	}

	return out.String()
}

func (d *summaryDisplayer) formatPolicyEvaluationsMarkdown() string {
	var out strings.Builder

	out.WriteString("## Policy Evaluations:\n\n")

	for i, eval := range d.summary.PolicyEvaluations {
		kind := policyKindLabel(eval.PolicyKind)
		fmt.Fprintf(&out, "### %s Policy Evaluation\n\n", kind)

		if eval.Error != "" {
			fmt.Fprintf(&out, "**Overall Result: ERRORED**\n\n")
			fmt.Fprintf(&out, "%s\n\n", eval.Error)
			if eval.PolicySetName != "" {
				fmt.Fprintf(&out, "**Policy set:** %s\n\n", eval.PolicySetName)
			}
			continue
		}

		// Compute overall result.
		overallResult := "PASSED"
		hasAdvisoryFail := false
		hasMandatoryFail := false
		for _, oc := range eval.Outcomes {
			if oc.Status == "failed" {
				if oc.EnforcementLevel == "advisory" {
					hasAdvisoryFail = true
				} else {
					hasMandatoryFail = true
				}
			}
		}
		if hasMandatoryFail {
			overallResult = "FAILED"
		} else if hasAdvisoryFail {
			overallResult = "PASSED (with advisory)"
		}

		fmt.Fprintf(&out, "**Overall Result: %s**\n\n", overallResult)
		fmt.Fprintf(&out, "%d policies evaluated\n\n", len(eval.Outcomes))

		if eval.PolicySetName != "" {
			fmt.Fprintf(&out, "**Policy set %d:** %s (%d)\n\n", i+1, eval.PolicySetName, len(eval.Outcomes))
		}

		for _, oc := range eval.Outcomes {
			label := policyStatusLabel(oc.Status, oc.EnforcementLevel)
			fmt.Fprintf(&out, "- **%s** — %s\n", oc.PolicyName, label)
			if oc.Description != "" {
				fmt.Fprintf(&out, "  %s\n", oc.Description)
			}
			for _, line := range oc.Output {
				fmt.Fprintf(&out, "  - %s\n", line)
			}
		}
		out.WriteString("\n")
	}

	return out.String()
}

// --- Task results ---

func (d *summaryDisplayer) formatTaskResults(f format.Format) string {
	switch f {
	case format.Markdown:
		return d.formatTaskResultsMarkdown()
	default:
		return d.formatTaskResultsPretty()
	}
}

func (d *summaryDisplayer) formatTaskResultsPretty() string {
	cs := d.io.ColorScheme()
	var out strings.Builder

	// Count passed and failed.
	passed, failed := 0, 0
	var mandatoryFailed []string
	for _, tr := range d.summary.TaskResults {
		if tr.Status == "passed" {
			passed++
		} else {
			failed++
			if tr.EnforcementLevel != "advisory" {
				mandatoryFailed = append(mandatoryFailed, tr.TaskName)
			}
		}
	}

	// Summary line.
	fmt.Fprint(&out, cs.String("All tasks completed:").Color(cs.White()).Bold().String())
	if passed > 0 {
		fmt.Fprintf(&out, cs.String(" %d passed").Color(cs.Green()).Bold().String(), passed)
		fmt.Fprint(&out, cs.String(",").Color(cs.White()).Bold().String())
	}
	if failed > 0 {
		fmt.Fprintf(&out, cs.String(" %d failed").Color(cs.Red()).Blink().String(), failed)
	}

	out.WriteString("\n")

	// Per-task output.
	for _, tr := range d.summary.TaskResults {
		out.WriteString("\n")
		status := taskStatusLabel(cs, tr.Status, tr.EnforcementLevel)
		fmt.Fprintf(&out, "  %s %s   %s\n", cs.String(tr.TaskName).Bold(), symbolDash, status)
		if tr.Message != "" {
			fmt.Fprintf(&out, "  %s\n", cs.String(tr.Message).Faint())
		}
		if tr.URL != "" {
			fmt.Fprintf(&out, "  %s\n", cs.String("Details: "+tr.URL).Faint())
		}
	}

	// Error footer for mandatory failures.
	if len(mandatoryFailed) > 0 {
		out.WriteString("\n")
		if len(mandatoryFailed) == 1 {
			fmt.Fprintf(&out, "%s %s\n",
				cs.String("Error:").Color(cs.Red()),
				cs.String(fmt.Sprintf("the run failed because the run task, %s, is required to succeed", mandatoryFailed[0])).Bold())
		} else {
			fmt.Fprintf(&out, "%s %s\n",
				cs.String("Error:").Color(cs.Red()),
				cs.String(fmt.Sprintf("the run failed because %d mandatory tasks are required to succeed", len(mandatoryFailed))).Bold())
		}
	}

	// Overall result.
	out.WriteString("\n")
	overallLabel := "Passed"
	overallColor := cs.Green()
	if len(mandatoryFailed) > 0 {
		overallLabel = "Failed"
		overallColor = cs.Red()
	} else if failed > 0 {
		overallLabel = "Passed with advisory failures"
	}
	fmt.Fprintf(&out, "%s %s\n",
		cs.String("Overall Result:").Bold(),
		cs.String(overallLabel).Color(overallColor).Bold())

	return out.String()
}

func (d *summaryDisplayer) formatTaskResultsMarkdown() string {
	var out strings.Builder

	// Count passed and failed.
	passed, failed := 0, 0
	var mandatoryFailed []string
	for _, tr := range d.summary.TaskResults {
		if tr.Status == "passed" {
			passed++
		} else {
			failed++
			if tr.EnforcementLevel != "advisory" {
				mandatoryFailed = append(mandatoryFailed, tr.TaskName)
			}
		}
	}

	fmt.Fprintf(&out, "## Run Tasks\n\n")
	fmt.Fprintf(&out, "All tasks completed: %d passed, %d failed\n\n", passed, failed)

	for _, tr := range d.summary.TaskResults {
		label := "Passed"
		if tr.Status == "failed" {
			label = fmt.Sprintf("Failed (%s)", tr.EnforcementLevel)
		}
		fmt.Fprintf(&out, "- **%s** — %s\n", tr.TaskName, label)
		if tr.Message != "" {
			fmt.Fprintf(&out, "  %s\n", tr.Message)
		}
		if tr.URL != "" {
			fmt.Fprintf(&out, "  Details: %s\n", tr.URL)
		}
	}

	if len(mandatoryFailed) > 0 {
		out.WriteString("\n")
		if len(mandatoryFailed) == 1 {
			fmt.Fprintf(&out, "**Error:** the run failed because the run task, %s, is required to succeed\n", mandatoryFailed[0])
		} else {
			fmt.Fprintf(&out, "**Error:** the run failed because %d mandatory tasks are required to succeed\n", len(mandatoryFailed))
		}
	}

	overallLabel := "Passed"
	if len(mandatoryFailed) > 0 {
		overallLabel = "Failed"
	} else if failed > 0 {
		overallLabel = "Passed with advisory failures"
	}
	fmt.Fprintf(&out, "\n**Overall Result: %s**\n", overallLabel)

	return out.String()
}

// formatSnippet renders a code snippet with ANSI underline highlighting,
// matching Terraform's diagnostic output style.
func formatSnippet(cs *iostreams.ColorScheme, snippet *client.DiagnosticSnippet) string {
	var out strings.Builder

	code := snippet.Code
	start := clamp(snippet.HighlightStartOffset, 0, len(code))
	end := clamp(snippet.HighlightEndOffset, start, len(code))

	// Apply underline to the highlighted range.
	var rendered string
	if end > start {
		before := code[:start]
		highlight := code[start:end]
		after := code[end:]
		rendered = before + cs.String(highlight).Underline().String() + after
	} else {
		rendered = code
	}

	lines := strings.Split(rendered, "\n")
	for i, line := range lines {
		fmt.Fprintf(&out, "  %4d: %s\n", snippet.StartLine+i, line)
	}

	return out.String()
}

func clamp(val, lo, hi int) int {
	if val < lo {
		return lo
	}
	if val > hi {
		return hi
	}
	return val
}

func stripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}
