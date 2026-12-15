// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	tfe "github.com/hashicorp/go-tfe/v2"
	"github.com/hashicorp/go-tfe/v2/api/models"

	"github.com/hashicorp/tfctl-cli/internal/pkg/logging"
)

// maxLogBytes is the largest log that FetchLog reads into memory.
const maxLogBytes = 32 << 20

// ErrLogNotReady reports that a run phase has no readable log yet. A caller that
// follows a log can retry on this error. Other errors are not retryable.
var ErrLogNotReady = errors.New("run log is not ready yet")

// LogPhase selects which run phase log to fetch.
type LogPhase string

const (
	// LogPhaseAuto selects the apply log if apply has started and has a log URL,
	// otherwise falls back to the plan log.
	LogPhaseAuto LogPhase = "auto"
	// LogPhasePlan fetches the plan phase log.
	LogPhasePlan LogPhase = "plan"
	// LogPhaseApply fetches the apply phase log.
	LogPhaseApply LogPhase = "apply"
)

// RunLog holds the fetched log content and metadata for a run phase.
type RunLog struct {
	RunID     string `json:"run_id"`
	Phase     string `json:"phase"`
	Status    string `json:"status"`
	Raw       string `json:"raw_log"`
	Formatted string `json:"log"`
	Complete  bool   `json:"complete"`
}

// FetchLog downloads raw log content from an archivist log-read-url using the
// client's HTTP transport without injecting an Authorization header (archivist
// URLs are self-authenticating). Returned errors never contain logURL, because
// the URL is itself a credential. A missing log object returns ErrLogNotReady.
func (c *Client) FetchLog(ctx context.Context, logURL string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, logURL, nil)
	if err != nil {
		return "", fmt.Errorf("creating log request: %w", unwrapURLError(err))
	}

	httpClient := http.DefaultClient
	if c != nil && c.Adapter != nil && c.Adapter.Client != nil {
		httpClient = c.Adapter.Client
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		err = unwrapURLError(err)
		if errors.Is(err, tfe.ErrNotFound) {
			return "", fmt.Errorf("fetching log: %w: %w", ErrLogNotReady, err)
		}
		return "", fmt.Errorf("fetching log: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		return "", fmt.Errorf("fetching log: %w: HTTP %d", ErrLogNotReady, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetching log: HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxLogBytes+1))
	if err != nil {
		return "", fmt.Errorf("reading log body: %w", err)
	}
	if len(body) > maxLogBytes {
		return "", fmt.Errorf("log exceeds %d MiB limit", maxLogBytes>>20)
	}

	return string(body), nil
}

// unwrapURLError removes every url.Error layer, because url.Error includes the
// full request URL in its message.
func unwrapURLError(err error) error {
	var urlErr *url.Error
	for errors.As(err, &urlErr) {
		err = urlErr.Err
	}
	return err
}

// FetchRunLog fetches the plan or apply log for a run. When phase is
// LogPhaseAuto, it returns the apply log if the run has an apply with a
// readable log URL that has started, and otherwise returns the plan log.
func (c *Client) FetchRunLog(ctx context.Context, runID string, phase LogPhase) (*RunLog, error) {
	if phase == "" {
		phase = LogPhaseAuto
	}

	switch phase {
	case LogPhasePlan:
		return c.fetchPlanLog(ctx, runID)
	case LogPhaseApply:
		runResp, err := c.TFE.API.Runs().ById(runID).Get(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("fetching run %s: %w", runID, err)
		}
		return c.fetchApplyLog(ctx, runID, runResp.GetData())
	case LogPhaseAuto:
		runResp, err := c.TFE.API.Runs().ById(runID).Get(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("fetching run %s: %w", runID, err)
		}
		runData := runResp.GetData()
		if applyID := extractApplyID(runData); applyID != "" {
			applyResp, aerr := c.TFE.API.Applies().ById(applyID).Get(ctx, nil)
			if aerr != nil {
				logging.FromContext(ctx).Debug("apply lookup failed, falling back to plan log", "run_id", runID, "apply_id", applyID, "error", aerr)
			}
			if aerr == nil && applyResp != nil && applyResp.GetData() != nil && applyResp.GetData().GetAttributes() != nil {
				attrs := applyResp.GetData().GetAttributes()
				if hasStartedApply(attrs.GetStatus()) && attrs.GetLogReadUrl() != nil && *attrs.GetLogReadUrl() != "" {
					raw, ferr := c.FetchLog(ctx, *attrs.GetLogReadUrl())
					if ferr != nil {
						return nil, ferr
					}
					status := ""
					if attrs.GetStatus() != nil {
						status = attrs.GetStatus().String()
					}
					return newRunLog(runID, "apply", status, raw), nil
				}
			}
		}
		return c.fetchPlanLog(ctx, runID)
	default:
		return nil, fmt.Errorf("unsupported log phase %q", phase)
	}
}

func (c *Client) fetchPlanLog(ctx context.Context, runID string) (*RunLog, error) {
	planResp, err := c.TFE.API.Runs().ById(runID).Plan().Get(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching plan for run %s: %w", runID, err)
	}
	if planResp == nil || planResp.GetData() == nil || planResp.GetData().GetAttributes() == nil {
		return nil, fmt.Errorf("plan for run %s has no attributes: %w", runID, ErrLogNotReady)
	}
	attrs := planResp.GetData().GetAttributes()
	logURL := attrs.GetLogReadUrl()
	if logURL == nil || *logURL == "" {
		return nil, fmt.Errorf("plan for run %s has no log URL: %w", runID, ErrLogNotReady)
	}

	raw, err := c.FetchLog(ctx, *logURL)
	if err != nil {
		return nil, err
	}

	status := ""
	if attrs.GetStatus() != nil {
		status = attrs.GetStatus().String()
	}
	return newRunLog(runID, "plan", status, raw), nil
}

func (c *Client) fetchApplyLog(ctx context.Context, runID string, runData models.Runsable) (*RunLog, error) {
	applyID := extractApplyID(runData)
	if applyID == "" {
		return nil, fmt.Errorf("run %s has no apply relationship: %w", runID, ErrLogNotReady)
	}

	applyResp, err := c.TFE.API.Applies().ById(applyID).Get(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching apply %s: %w", applyID, err)
	}
	if applyResp == nil || applyResp.GetData() == nil || applyResp.GetData().GetAttributes() == nil {
		return nil, fmt.Errorf("apply %s has no attributes: %w", applyID, ErrLogNotReady)
	}
	attrs := applyResp.GetData().GetAttributes()
	logURL := attrs.GetLogReadUrl()
	if logURL == nil || *logURL == "" {
		return nil, fmt.Errorf("apply %s has no log URL: %w", applyID, ErrLogNotReady)
	}

	raw, err := c.FetchLog(ctx, *logURL)
	if err != nil {
		return nil, err
	}

	status := ""
	if attrs.GetStatus() != nil {
		status = attrs.GetStatus().String()
	}
	return newRunLog(runID, "apply", status, raw), nil
}

func extractApplyID(runData models.Runsable) string {
	if runData == nil || runData.GetRelationships() == nil {
		return ""
	}
	applyRel := runData.GetRelationships().GetApply()
	if applyRel == nil || applyRel.GetData() == nil || applyRel.GetData().GetId() == nil {
		return ""
	}
	return *applyRel.GetData().GetId()
}

func hasStartedApply(status *models.Applies_attributes_status) bool {
	if status == nil {
		return false
	}
	switch status.String() {
	case "", "created", "pending", "queued", "agent_queued", "unreachable":
		return false
	default:
		return true
	}
}

func newRunLog(runID, phase, status, raw string) *RunLog {
	complete := strings.Contains(raw, "\x03") || isTerminalPhaseStatus(status)
	return &RunLog{
		RunID:     runID,
		Phase:     phase,
		Status:    status,
		Raw:       stripFraming(raw),
		Formatted: FormatLog(raw),
		Complete:  complete,
	}
}

func isTerminalPhaseStatus(status string) bool {
	switch status {
	case "finished", "errored", "canceled", "unreachable":
		return true
	default:
		return false
	}
}

// stripFraming removes archivist STX (\x02) and ETX (\x03) control bytes.
func stripFraming(s string) string {
	s = strings.ReplaceAll(s, "\x02", "")
	s = strings.ReplaceAll(s, "\x03", "")
	return s
}

// ParseDiagnostics extracts Terraform diagnostics from structured JSON-line log
// output. It tolerates arbitrary plain-text preamble or footer lines around the
// JSON lines and returns nil when the log contains no structured JSON lines.
func ParseDiagnostics(logContent string) []Diagnostic {
	cleaned := stripFraming(strings.TrimSpace(logContent))
	if cleaned == "" {
		return nil
	}

	lines := strings.Split(cleaned, "\n")
	var diags []Diagnostic
	sawStructured := false

	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if line == "" || !strings.HasPrefix(line, "{") {
			continue
		}

		var entry jsonLog
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		if entry.Type == "" && entry.Level == "" && entry.Message == "" && entry.Diagnostic == nil {
			continue
		}
		sawStructured = true

		if entry.Type == "diagnostic" && entry.Diagnostic != nil {
			diags = append(diags, *entry.Diagnostic)
		}
	}

	if !sawStructured {
		return nil
	}
	return diags
}

// FormatLog renders a Terraform plan/apply log cleanly for human consumption.
// Archivist STX/ETX framing bytes are removed, and Terraform JSON-UI log lines
// are converted into readable message lines rather than raw JSON objects. Other
// JSON lines, such as provisioner output, are kept unchanged.
func FormatLog(logContent string) string {
	cleaned := stripFraming(logContent)
	if cleaned == "" {
		return ""
	}

	lines := strings.Split(cleaned, "\n")
	out := make([]string, 0, len(lines))

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)
		if strings.HasPrefix(trimmed, "{") {
			var entry jsonLog
			if err := json.Unmarshal([]byte(trimmed), &entry); err == nil &&
				(entry.Level != "" || entry.Message != "") {
				rendered := formatJSONLogEntry(entry)
				if rendered != "" {
					out = append(out, rendered)
				}
				// A Terraform JSON-UI entry always has a type. Without one, an
				// entry that renders to nothing is foreign output to keep.
				if rendered != "" || entry.Type != "" {
					continue
				}
			}
		}
		out = append(out, rawLine)
	}

	return strings.TrimRight(strings.Join(out, "\n"), "\n")
}

func formatJSONLogEntry(entry jsonLog) string {
	if entry.Type == "diagnostic" && entry.Diagnostic != nil {
		msg := entry.Message
		if msg == "" {
			label := "Error"
			if entry.Diagnostic.Severity == "warning" {
				label = "Warning"
			}
			msg = fmt.Sprintf("%s: %s", label, entry.Diagnostic.Summary)
		}
		if entry.Diagnostic.Detail != "" && !strings.Contains(msg, entry.Diagnostic.Detail) {
			return msg + "\n" + entry.Diagnostic.Detail
		}
		return msg
	}
	return entry.Message
}
