// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/hashicorp/go-tfe/v2/api/models"
	"github.com/microsoft/kiota-abstractions-go/serialization"

	"github.com/hashicorp/tfctl-cli/internal/pkg/logging"
)

// RunActors records the users who created, confirmed, canceled, or discarded a run.
type RunActors struct {
	CreatedBy   string `json:"created_by,omitempty"`
	ConfirmedBy string `json:"confirmed_by,omitempty"`
	CanceledBy  string `json:"canceled_by,omitempty"`
	DiscardedBy string `json:"discarded_by,omitempty"`
}

// SummaryOptions controls extra detail hydration on NewRunSummaryWithOptions.
type SummaryOptions struct {
	// IncludeDetails hydrates run actors (created/confirmed/canceled/discarded by)
	// and inspects policy checks and task stages even when the run did not fail.
	IncludeDetails bool
}

// RunSummary is the result of inspecting a Terraform Cloud run.
type RunSummary struct {
	RunID             string       `json:"run_id"`
	Status            string       `json:"status"`
	Message           string       `json:"message"`
	Phase             string       `json:"phase,omitempty"`
	Diagnostics       []Diagnostic `json:"diagnostics,omitempty"`
	RawLog            string       `json:"raw_log,omitempty"`
	PolicyCheckLog    string       `json:"policy_check_log,omitempty"`
	PolicyCheckScope  string       `json:"policy_check_scope,omitempty"`  // "organization" or "workspace"
	PolicyCheckStatus string       `json:"policy_check_status,omitempty"` // "hard_failed", "soft_failed", "errored"
	// PolicyChecks holds every legacy Sentinel policy check, including the
	// passing ones. It is set only when details are requested.
	PolicyChecks      []PolicyCheckResult `json:"policy_checks,omitempty"`
	PolicyEvaluations []PolicyEvalResult  `json:"policy_evaluations,omitempty"`
	TaskResults       []TaskResult        `json:"task_results,omitempty"`
	Actors            *RunActors          `json:"actors,omitempty"`
	// RunURL is the HCP Terraform UI URL for the run. Resolved by NewRunSummary
	// from the run's workspace relationship; empty if it cannot be determined.
	RunURL string `json:"run_url,omitempty"`
	// Elapsed is the time from run creation to terminal status, derived from
	// the run's status timestamps. Zero if timestamps are unavailable.
	Elapsed uint64 `json:"elapsed_seconds,omitempty"`
	// Details reports that the summary was built with
	// SummaryOptions.IncludeDetails.
	Details bool `json:"-"`
	// Incomplete reports that some policy checks, policy evaluations, or task
	// results could not be fetched. It is set only when Details is true.
	Incomplete bool `json:"incomplete,omitempty"`
}

// PolicyCheckResult holds the outcome of a legacy Sentinel policy check.
type PolicyCheckResult struct {
	Scope  string `json:"scope,omitempty"` // "organization" or "workspace"
	Status string `json:"status"`
	Log    string `json:"log,omitempty"`
}

// PolicyEvalResult holds the outcome of a policy evaluation (OPA/Sentinel via task stages).
type PolicyEvalResult struct {
	PolicyKind    string          `json:"policy_kind"` // "opa" or "sentinel"
	Status        string          `json:"status"`
	PolicySetName string          `json:"policy_set_name"`
	Outcomes      []PolicyOutcome `json:"outcomes,omitempty"`
	Error         string          `json:"error,omitempty"`
}

// PolicyOutcome represents a single policy's result within a policy set.
type PolicyOutcome struct {
	PolicyName       string   `json:"policy_name"`
	EnforcementLevel string   `json:"enforcement_level"` // "advisory", "mandatory", "hard-mandatory", "soft-mandatory"
	Status           string   `json:"status"`            // "passed", "failed"
	Description      string   `json:"description,omitempty"`
	Output           []string `json:"output,omitempty"` // denial reason strings
}

// TaskResult holds the outcome of a run task.
type TaskResult struct {
	TaskName         string `json:"task_name"`
	Status           string `json:"status"`
	Message          string `json:"message,omitempty"`
	URL              string `json:"url,omitempty"`
	EnforcementLevel string `json:"enforcement_level"` // "advisory" or "mandatory"
	Stage            string `json:"stage"`             // "pre_plan", "post_plan", "pre_apply", "post_apply"
}

// Diagnostic represents a Terraform diagnostic message.
type Diagnostic struct {
	Severity string             `json:"severity"`
	Summary  string             `json:"summary"`
	Detail   string             `json:"detail"`
	Address  string             `json:"address,omitempty"`
	Range    *DiagnosticRange   `json:"range,omitempty"`
	Snippet  *DiagnosticSnippet `json:"snippet,omitempty"`
}

// DiagnosticRange represents the source location of a diagnostic.
type DiagnosticRange struct {
	Filename string         `json:"filename"`
	Start    SourceLocation `json:"start"`
	End      SourceLocation `json:"end"`
}

// SourceLocation represents a position in a source file.
type SourceLocation struct {
	Line   int `json:"line"`
	Column int `json:"column"`
	Byte   int `json:"byte"`
}

// DiagnosticSnippet contains the source code context for a diagnostic.
type DiagnosticSnippet struct {
	Context              *string `json:"context"`
	Code                 string  `json:"code"`
	StartLine            int     `json:"start_line"`
	HighlightStartOffset int     `json:"highlight_start_offset"`
	HighlightEndOffset   int     `json:"highlight_end_offset"`
}

type jsonLog struct {
	Level      string      `json:"@level"`
	Message    string      `json:"@message"`
	Type       string      `json:"type"`
	Diagnostic *Diagnostic `json:"diagnostic,omitempty"`
}

var statusesThatMayRequireConfirmation = []models.Runs_attributes_status{
	models.PLANNED_RUNS_ATTRIBUTES_STATUS,
	models.COST_ESTIMATED_RUNS_ATTRIBUTES_STATUS,
	models.POLICY_CHECKED_RUNS_ATTRIBUTES_STATUS,
	models.POLICY_OVERRIDE_RUNS_ATTRIBUTES_STATUS,
	models.POST_PLAN_COMPLETED_RUNS_ATTRIBUTES_STATUS,
	models.PRE_APPLY_COMPLETED_RUNS_ATTRIBUTES_STATUS,
}

// NewRunSummary fetches a run and returns a summary of its status. If the run
// has errored, it fetches the relevant log and extracts diagnostics. Additionally,
// it probes policy checks and run task stages for failures. All failures are surfaced
// in the RunSummary result.
func NewRunSummary(ctx context.Context, c *Client, runID string) (*RunSummary, error) {
	return NewRunSummaryWithOptions(ctx, c, runID, SummaryOptions{})
}

// NewRunSummaryWithOptions fetches a run summary with optional extra detail
// hydration (run actors plus policy checks and run tasks across all statuses).
func NewRunSummaryWithOptions(ctx context.Context, c *Client, runID string, opts SummaryOptions) (*RunSummary, error) {
	run, err := c.TFE.API.Runs().ById(runID).Get(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching run %s: %w", runID, err)
	}

	attrs := run.GetData().GetAttributes()
	status := attrs.GetStatus()
	if status == nil {
		return nil, fmt.Errorf("run %s has no status", runID)
	}

	confirmable := false
	if actions := run.GetData().GetAttributes().GetActions(); actions != nil {
		if confirmablePtr := actions.GetIsConfirmable(); confirmablePtr != nil {
			confirmable = *confirmablePtr
		}
	}

	result, err := buildRunSummary(ctx, c, runID, run.GetData(), *status, confirmable, opts.IncludeDetails)
	if err != nil {
		return nil, err
	}

	result.Elapsed = uint64(elapsedFromTimestamps(attrs.GetCreatedAt(), attrs.GetStatusTimestamps(), *status).Seconds())
	result.RunURL = c.resolveRunURL(ctx, run.GetData().GetRelationships(), runID)

	if opts.IncludeDetails {
		result.Actors = c.fetchRunActors(ctx, runID)
		c.hydrateChecks(ctx, runID, result)
	}

	return result, nil
}

// hydrateChecks replaces the checks that the base summary loaded, which are only
// the first failure, with the checks of the whole run.
func (c *Client) hydrateChecks(ctx context.Context, runID string, result *RunSummary) {
	logger := logging.FromContext(ctx)

	// The calls below repeat every lookup that can have failed for the base
	// summary, so only their result matters.
	result.Incomplete = false

	if err := populateAllTaskStages(ctx, c, runID, result); err != nil {
		logger.Debug("failed to hydrate task stages for run details", "run_id", runID, "error", err)
		result.Incomplete = true
	}
	if err := populateAllPolicyChecks(ctx, c, runID, result); err != nil {
		logger.Debug("failed to hydrate policy checks for run details", "run_id", runID, "error", err)
		result.Incomplete = true
	}
}

// RunAppURL returns the HCP Terraform UI URL for a run. It is the single source
// of the URL format shared by `run status` and `run start --wait`. It returns ""
// when the client has no base URL.
func (c *Client) RunAppURL(org, workspaceName, runID string) string {
	if c == nil || c.BaseURL == nil {
		return ""
	}
	scheme := "https"
	if c.BaseURL.Scheme != "" {
		scheme = c.BaseURL.Scheme
	}
	return fmt.Sprintf("%s://%s/app/%s/workspaces/%s/runs/%s", scheme, c.BaseURL.Host, org, workspaceName, runID)
}

// resolveRunURL best-effort builds the run's UI URL by resolving its workspace
// name and organization. It returns "" if any required piece is unavailable: the
// URL is supplementary and must never fail summary construction.
func (c *Client) resolveRunURL(ctx context.Context, rel models.Runs_relationshipsable, runID string) string {
	if rel == nil {
		return ""
	}
	wsRel := rel.GetWorkspace()
	if wsRel == nil || wsRel.GetData() == nil || wsRel.GetData().GetId() == nil {
		return ""
	}
	wsID := *wsRel.GetData().GetId()

	resp, err := c.TFE.API.Workspaces().ByWorkspace_id(wsID).Get(ctx, nil)
	if err != nil {
		logging.FromContext(ctx).Debug("failed to resolve workspace for run URL", "workspace_id", wsID, "run_id", runID, "error", err)
		return ""
	}
	ws, ok := resp.GetData().(*models.Workspaces)
	if !ok || ws == nil {
		return ""
	}
	attrs := ws.GetAttributes()
	if attrs == nil || attrs.GetName() == nil {
		return ""
	}
	rels := ws.GetRelationships()
	if rels == nil {
		return ""
	}
	orgRel := rels.GetOrganization()
	if orgRel == nil || orgRel.GetData() == nil || orgRel.GetData().GetId() == nil {
		return ""
	}
	return c.RunAppURL(*orgRel.GetData().GetId(), *attrs.GetName(), runID)
}

// elapsedFromTimestamps derives the run duration from the terminal status timestamp
// minus the run's created-at time. Returns zero if either value is unavailable.
func elapsedFromTimestamps(createdAt *time.Time, ts models.Runs_attributes_statusTimestampsable, status models.Runs_attributes_status) time.Duration {
	if createdAt == nil || ts == nil {
		return 0
	}

	var endTime *time.Time
	switch status {
	case models.APPLIED_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetAppliedAt()
	case models.PLANNED_AND_FINISHED_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetPlannedAndFinishedAt()
	case models.PLANNED_AND_SAVED_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetPlannedAndSavedAt()
	case models.PLANNED_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetPlannedAt()
	case models.ERRORED_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetErroredAt()
	case models.CANCELED_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetCanceledAt()
	case models.DISCARDED_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetDiscardedAt()
	case models.POLICY_SOFT_FAILED_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetPolicySoftFailedAt()
	case models.POLICY_OVERRIDE_RUNS_ATTRIBUTES_STATUS:
		endTime = ts.GetPolicyCheckedAt()
	}

	if endTime == nil || endTime.IsZero() {
		return 0
	}
	d := endTime.Sub(*createdAt)
	if d < 0 {
		return 0
	}
	return d.Round(time.Second)
}

func buildRunSummary(ctx context.Context, c *Client, runID string, runData models.Runsable, status models.Runs_attributes_status, confirmable, details bool) (*RunSummary, error) {
	result := &RunSummary{
		RunID:   runID,
		Status:  status.String(),
		Details: details,
	}

	switch status {
	case models.PENDING_RUNS_ATTRIBUTES_STATUS,
		models.FETCHING_RUNS_ATTRIBUTES_STATUS,
		models.QUEUING_RUNS_ATTRIBUTES_STATUS,
		models.PLAN_QUEUED_RUNS_ATTRIBUTES_STATUS,
		models.PLANNING_RUNS_ATTRIBUTES_STATUS,
		models.PRE_PLAN_RUNNING_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Plan in progress"
	case models.PLANNED_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Plan finished"

	case models.PLANNED_AND_FINISHED_RUNS_ATTRIBUTES_STATUS,
		models.PLANNED_AND_SAVED_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Plan complete, no apply needed"

	case models.APPLIED_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Run succeeded"

	case models.CANCELED_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Run was canceled"
	case models.DISCARDED_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Run was discarded"

	case models.POLICY_OVERRIDE_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Run awaiting policy override"
		if err := populatePolicySummary(ctx, c, runID, result); err != nil {
			return nil, err
		}
	case models.POLICY_SOFT_FAILED_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Run has soft-failed policies"
		if err := populatePolicySummary(ctx, c, runID, result); err != nil {
			return nil, err
		}

	case models.ERRORED_RUNS_ATTRIBUTES_STATUS:
		result.Message = "Run errored"
		if err := populateErroredSummary(ctx, c, runID, runData, result); err != nil {
			return nil, err
		}

	default:
		result.Message = fmt.Sprintf("Run status: %s", status.String())
	}

	if confirmable && slices.Contains(statusesThatMayRequireConfirmation, status) {
		result.Message += "; a manual apply is required (auto-apply is off). Confirm the apply by visiting the run URL."
	}

	return result, nil
}

// populatePolicySummary fetches policy failure details for runs in
// policy_soft_failed or policy_override status. It tries legacy Sentinel
// policy checks first, then falls back to task stages (OPA evaluations).
func populatePolicySummary(ctx context.Context, c *Client, runID string, result *RunSummary) error {
	result.Phase = "policy_check"

	if err := populatePolicyCheckSummary(ctx, c, runID, result); err != nil {
		return err
	}
	if result.PolicyCheckLog != "" || result.Incomplete {
		return nil
	}

	return populateTaskStageSummary(ctx, c, runID, result)
}

func populateErroredSummary(ctx context.Context, c *Client, runID string, runData models.Runsable, result *RunSummary) error {
	plan, err := c.TFE.API.Runs().ById(runID).Plan().Get(ctx, nil)
	if err != nil {
		return fmt.Errorf("fetching plan for run %s: %w", runID, err)
	}

	planStatus := plan.GetData().GetAttributes().GetStatus()
	if planStatus != nil && *planStatus == models.ERRORED_PLANS_ATTRIBUTES_STATUS {
		result.Phase = "plan"
		logURL := plan.GetData().GetAttributes().GetLogReadUrl()
		if logURL == nil {
			return fmt.Errorf("plan for run %s has no log URL", runID)
		}
		return populateLogDiagnostics(ctx, c, result, *logURL)
	}

	// Check legacy policy checks.
	if err := populatePolicyCheckSummary(ctx, c, runID, result); err != nil {
		return err
	}
	if result.PolicyCheckLog != "" || result.Incomplete {
		return nil
	}

	// Check task stages (OPA policy evaluations + run tasks).
	if err := populateTaskStageSummary(ctx, c, runID, result); err != nil {
		return err
	}
	if len(result.PolicyEvaluations) > 0 || len(result.TaskResults) > 0 || result.Incomplete {
		return nil
	}

	result.Phase = "apply"
	if runData == nil {
		fetched, err := c.TFE.API.Runs().ById(runID).Get(ctx, nil)
		if err != nil {
			return fmt.Errorf("fetching run %s: %w", runID, err)
		}
		runData = fetched.GetData()
	}

	relationships := runData.GetRelationships()
	if relationships == nil {
		return fmt.Errorf("run %s has no relationships", runID)
	}

	applyRel := relationships.GetApply()
	if applyRel == nil || applyRel.GetData() == nil || applyRel.GetData().GetId() == nil {
		return fmt.Errorf("run %s has no apply relationship", runID)
	}
	applyID := *applyRel.GetData().GetId()

	apply, err := c.TFE.API.Applies().ById(applyID).Get(ctx, nil)
	if err != nil {
		return fmt.Errorf("fetching apply %s: %w", applyID, err)
	}

	logURL := apply.GetData().GetAttributes().GetLogReadUrl()
	if logURL == nil {
		return fmt.Errorf("apply %s has no log URL", applyID)
	}
	return populateLogDiagnostics(ctx, c, result, *logURL)
}

// populatePolicyCheckSummary handles the legacy Sentinel policy check path.
// If a policy check has hard_failed, soft_failed, or errored, it fetches the
// Sentinel log output via the policy check output endpoint (which returns a
// 302 redirect to a presigned URL).
func populatePolicyCheckSummary(ctx context.Context, c *Client, runID string, result *RunSummary) error {
	resp, err := c.TFE.API.Runs().ById(runID).PolicyChecks().Get(ctx, nil)
	if err != nil {
		return fmt.Errorf("fetching policy checks for run %s: %w", runID, err)
	}

	for _, pc := range resp.GetData() {
		status := pc.GetAttributes().GetStatus()
		if status == nil {
			continue
		}

		switch *status {
		case models.HARD_FAILED_POLICYCHECKS_ATTRIBUTES_STATUS,
			models.SOFT_FAILED_POLICYCHECKS_ATTRIBUTES_STATUS,
			models.ERRORED_POLICYCHECKS_ATTRIBUTES_STATUS:
		default:
			continue
		}

		// Found a failed policy check — fetch its output log.
		result.Phase = "policy_check"
		result.PolicyCheckStatus = status.String()

		if scope := pc.GetAttributes().GetScope(); scope != nil {
			result.PolicyCheckScope = *scope
		}

		pcID := pc.GetId()
		if pcID == nil {
			return fmt.Errorf("policy check has no ID")
		}

		content, err := c.TFE.API.PolicyChecks().ById(*pcID).Output().Get(ctx, nil)
		if err != nil {
			err = fmt.Errorf("fetching policy check output for %s: %w", *pcID, err)
			return result.tolerateItemError(ctx, err)
		}

		result.PolicyCheckLog = string(content)
		return nil // Stop after the first failed policy check (they run sequentially).
	}

	return nil
}

// policyCheckStatusesWithOutput are the statuses of policy checks that ran and
// thus have an output log.
var policyCheckStatusesWithOutput = []models.PolicyChecks_attributes_status{
	models.PASSED_POLICYCHECKS_ATTRIBUTES_STATUS,
	models.SOFT_FAILED_POLICYCHECKS_ATTRIBUTES_STATUS,
	models.HARD_FAILED_POLICYCHECKS_ATTRIBUTES_STATUS,
	models.OVERRIDDEN_POLICYCHECKS_ATTRIBUTES_STATUS,
	models.ERRORED_POLICYCHECKS_ATTRIBUTES_STATUS,
}

// stageOrder defines the lifecycle order for task stages.
var stageOrder = map[string]int{
	"pre_plan":   0,
	"post_plan":  1,
	"pre_apply":  2,
	"post_apply": 3,
}

// populateTaskStageSummary handles OPA policy evaluations and run tasks via
// the task stages API. It finds the first failed/errored stage in lifecycle
// order and populates the result with policy evaluation outcomes and/or task
// result details.
func populateTaskStageSummary(ctx context.Context, c *Client, runID string, result *RunSummary) error {
	resp, err := c.TFE.API.Runs().ById(runID).TaskStages().Get(ctx, nil)
	if err != nil {
		return fmt.Errorf("fetching task stages for run %s: %w", runID, err)
	}

	stages := resp.GetData()
	if len(stages) == 0 {
		return nil
	}

	sortStages(stages)

	for _, ts := range stages {
		status := ts.GetAttributes().GetStatus()
		if status == nil {
			continue
		}

		switch *status {
		case models.FAILED_TASKSTAGES_ATTRIBUTES_STATUS,
			models.ERRORED_TASKSTAGES_ATTRIBUTES_STATUS:
		default:
			continue
		}

		// Found a failed/errored task stage.
		stage := ts.GetAttributes().GetStage()
		if stage != nil {
			result.Phase = *stage
		}

		if err := populateStage(ctx, c, ts, result); err != nil {
			return err
		}

		// Stop after the first failed stage in lifecycle order.
		return nil
	}

	return nil
}

// sortStages sorts task stages by lifecycle order.
func sortStages(stages []models.TaskStagesable) {
	order := func(ts models.TaskStagesable) int {
		if stage := ts.GetAttributes().GetStage(); stage != nil {
			if o, ok := stageOrder[*stage]; ok {
				return o
			}
		}
		return 99
	}
	sort.SliceStable(stages, func(i, j int) bool { return order(stages[i]) < order(stages[j]) })
}

// tolerateItemError handles a failed lookup of one check. Without details the
// error is fatal. With details, the other checks are still useful, so it logs
// the error and marks the summary as incomplete.
func (s *RunSummary) tolerateItemError(ctx context.Context, err error) error {
	if !s.Details || ctx.Err() != nil {
		return err
	}
	logging.FromContext(ctx).Debug("skipping a check that could not be fetched", "run_id", s.RunID, "error", err)
	s.Incomplete = true
	return nil
}

// populateStage appends the policy evaluations and the task results of one task
// stage to the result.
func populateStage(ctx context.Context, c *Client, ts models.TaskStagesable, result *RunSummary) error {
	rels := ts.GetRelationships()
	if rels == nil {
		return nil
	}

	if peRel := rels.GetPolicyEvaluations(); peRel != nil {
		for _, pe := range peRel.GetData() {
			peID := pe.GetId()
			if peID == nil || *peID == "" {
				continue
			}
			evals, err := fetchPolicySetOutcomes(ctx, c, *peID, fetchPolicyKind(ctx, c, *peID))
			if err != nil {
				if err := result.tolerateItemError(ctx, err); err != nil {
					return err
				}
				continue
			}
			result.PolicyEvaluations = append(result.PolicyEvaluations, evals...)
		}
	}

	if trRel := rels.GetTaskResults(); trRel != nil {
		for _, tr := range trRel.GetData() {
			trID := tr.GetId()
			if trID == nil || *trID == "" {
				continue
			}
			taskResult, err := fetchTaskResult(ctx, c, *trID)
			if err != nil {
				if err := result.tolerateItemError(ctx, err); err != nil {
					return err
				}
				continue
			}
			if taskResult != nil {
				result.TaskResults = append(result.TaskResults, *taskResult)
			}
		}
	}

	return nil
}

// fetchPolicyKind returns the kind of a policy evaluation, or "" if it cannot be
// determined. The kind is only a label, so a failed lookup is not an error.
func fetchPolicyKind(ctx context.Context, c *Client, peID string) string {
	resp, err := c.TFE.API.PolicyEvaluations().ByPolicy_evaluation_id(peID).Get(ctx, nil)
	if err != nil {
		logging.FromContext(ctx).Debug("failed to fetch policy evaluation kind", "policy_evaluation_id", peID, "error", err)
		return ""
	}
	if resp.GetData() == nil || resp.GetData().GetAttributes() == nil {
		return ""
	}
	if kind := resp.GetData().GetAttributes().GetPolicyKind(); kind != nil {
		return kind.String()
	}
	return ""
}

// fetchPolicySetOutcomes fetches policy set outcomes for a policy evaluation
// and converts them to PolicyEvalResult structs. policyKind is set on each
// result since the outcomes endpoint does not return it.
func fetchPolicySetOutcomes(ctx context.Context, c *Client, peID, policyKind string) ([]PolicyEvalResult, error) {
	resp, err := c.TFE.API.PolicyEvaluations().ByPolicy_evaluation_id(peID).PolicySetOutcomes().Get(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching policy set outcomes for %s: %w", peID, err)
	}

	var results []PolicyEvalResult
	for _, pso := range resp.GetData() {
		attrs := pso.GetAttributes()
		if attrs == nil {
			continue
		}

		eval := PolicyEvalResult{PolicyKind: policyKind}
		if name := attrs.GetPolicySetName(); name != nil {
			eval.PolicySetName = *name
		}
		if e := attrs.GetError(); e != nil {
			eval.Error = *e
		}

		for _, outcome := range attrs.GetOutcomes() {
			po := PolicyOutcome{}
			if name := outcome.GetPolicyName(); name != nil {
				po.PolicyName = *name
			}
			if level := outcome.GetEnforcementLevel(); level != nil {
				po.EnforcementLevel = *level
			}
			if s := outcome.GetStatus(); s != nil {
				po.Status = *s
			}
			if desc := outcome.GetDescription(); desc != nil {
				po.Description = *desc
			}
			po.Output = extractStringSlice(outcome.GetOutput())
			eval.Outcomes = append(eval.Outcomes, po)
		}

		results = append(results, eval)
	}

	return results, nil
}

// extractStringSlice extracts a []string from a Kiota UntypedNodeable that
// represents a JSON array of strings.
func extractStringSlice(node serialization.UntypedNodeable) []string {
	if node == nil {
		return nil
	}
	arr, ok := node.(*serialization.UntypedArray)
	if !ok {
		return nil
	}
	var result []string
	for _, elem := range arr.GetValue() {
		str, ok := elem.(*serialization.UntypedString)
		if !ok {
			continue
		}
		if v := str.GetValue(); v != nil {
			result = append(result, *v)
		}
	}
	return result
}

// fetchTaskResult fetches a single task result by ID and converts it to a
// TaskResult struct.
func fetchTaskResult(ctx context.Context, c *Client, trID string) (*TaskResult, error) {
	resp, err := c.TFE.API.TaskResults().ByTask_result_id(trID).Get(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching task result %s: %w", trID, err)
	}

	data := resp.GetData()
	if data == nil {
		return nil, nil
	}
	attrs := data.GetAttributes()
	if attrs == nil {
		return nil, nil
	}

	tr := &TaskResult{}
	if name := attrs.GetTaskName(); name != nil {
		tr.TaskName = *name
	}
	if s := attrs.GetStatus(); s != nil {
		tr.Status = s.String()
	}
	if msg := attrs.GetMessage(); msg != nil {
		tr.Message = *msg
	}
	if u := attrs.GetUrl(); u != nil {
		tr.URL = *u
	}
	if level := attrs.GetWorkspaceTaskEnforcementLevel(); level != nil {
		tr.EnforcementLevel = *level
	}
	if stage := attrs.GetStage(); stage != nil {
		tr.Stage = *stage
	}

	return tr, nil
}

func populateLogDiagnostics(ctx context.Context, c *Client, result *RunSummary, logURL string) error {
	logContent, err := c.FetchLog(ctx, logURL)
	if err != nil {
		return err
	}

	result.Diagnostics = ParseDiagnostics(logContent)
	// A warning does not explain a failure. Keep the log unless a structured
	// error diagnostic does.
	if !slices.ContainsFunc(result.Diagnostics, func(d Diagnostic) bool { return d.Severity == "error" }) {
		result.RawLog = FormatLog(logContent)
	}
	return nil
}

// fetchRunActors best-effort resolves the users associated with run lifecycle
// actions. Only created_by can be side-loaded, so the other users are looked up
// by the ID in the run relationships.
func (c *Client) fetchRunActors(ctx context.Context, runID string) *RunActors {
	reqURL, err := ResolveURL(*c.BaseURL, fmt.Sprintf("/runs/%s?include=created_by", runID))
	if err != nil {
		logging.FromContext(ctx).Debug("failed to build run actors URL", "run_id", runID, "error", err)
		return nil
	}

	resp, err := c.Do(ctx, &Request{
		Method: http.MethodGet,
		URL:    reqURL,
	})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		logging.FromContext(ctx).Debug("failed to fetch run actors", "run_id", runID, "error", err)
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		logging.FromContext(ctx).Debug("failed to fetch run actors", "run_id", runID, "status", resp.StatusCode)
		return nil
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		logging.FromContext(ctx).Debug("failed to read run actors", "run_id", runID, "error", err)
		return nil
	}

	var doc struct {
		Data struct {
			Relationships map[string]struct {
				Data *struct {
					ID   string `json:"id"`
					Type string `json:"type"`
				} `json:"data"`
			} `json:"relationships"`
		} `json:"data"`
		Included []struct {
			ID         string `json:"id"`
			Type       string `json:"type"`
			Attributes struct {
				Username string `json:"username"`
			} `json:"attributes"`
		} `json:"included"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		logging.FromContext(ctx).Debug("failed to parse run actors", "run_id", runID, "error", err)
		return nil
	}

	users := make(map[string]string, len(doc.Included))
	for _, inc := range doc.Included {
		if inc.ID != "" && inc.Attributes.Username != "" {
			users[inc.ID] = inc.Attributes.Username
		}
	}

	resolveRel := func(name string) string {
		rel, ok := doc.Data.Relationships[name]
		if !ok || rel.Data == nil || rel.Data.ID == "" {
			return ""
		}
		username, ok := users[rel.Data.ID]
		if !ok {
			username = c.fetchUsername(ctx, rel.Data.ID)
			users[rel.Data.ID] = username
		}
		return username
	}

	actors := &RunActors{
		CreatedBy:   resolveRel("created-by"),
		ConfirmedBy: resolveRel("confirmed-by"),
		CanceledBy:  resolveRel("canceled-by"),
		DiscardedBy: resolveRel("discarded-by"),
	}
	if actors.CreatedBy == "" && actors.ConfirmedBy == "" && actors.CanceledBy == "" && actors.DiscardedBy == "" {
		return nil
	}
	return actors
}

// fetchUsername returns the username of a user, or the user ID if the lookup
// fails.
func (c *Client) fetchUsername(ctx context.Context, userID string) string {
	resp, err := c.TFE.API.Users().ByUser_id(userID).Get(ctx, nil)
	if err != nil {
		logging.FromContext(ctx).Debug("failed to look up run actor", "user_id", userID, "error", err)
		return userID
	}
	if resp.GetData() == nil || resp.GetData().GetAttributes() == nil {
		return userID
	}
	if username := resp.GetData().GetAttributes().GetUsername(); username != nil && *username != "" {
		return *username
	}
	return userID
}

// populateAllTaskStages replaces the policy evaluations and the task results with
// those of all task stages, regardless of whether a stage failed. The result is
// not changed if the stages cannot be listed.
func populateAllTaskStages(ctx context.Context, c *Client, runID string, result *RunSummary) error {
	resp, err := c.TFE.API.Runs().ById(runID).TaskStages().Get(ctx, nil)
	if err != nil {
		return fmt.Errorf("fetching task stages for run %s: %w", runID, err)
	}

	stages := resp.GetData()
	sortStages(stages)

	result.PolicyEvaluations, result.TaskResults = nil, nil
	for _, ts := range stages {
		if err := populateStage(ctx, c, ts, result); err != nil {
			return err
		}
	}

	return nil
}

// populateAllPolicyChecks loads every legacy Sentinel policy check, regardless
// of its status.
func populateAllPolicyChecks(ctx context.Context, c *Client, runID string, result *RunSummary) error {
	resp, err := c.TFE.API.Runs().ById(runID).PolicyChecks().Get(ctx, nil)
	if err != nil {
		return fmt.Errorf("fetching policy checks for run %s: %w", runID, err)
	}

	for _, pc := range resp.GetData() {
		attrs := pc.GetAttributes()
		if attrs == nil || attrs.GetStatus() == nil {
			continue
		}

		check := PolicyCheckResult{Status: attrs.GetStatus().String()}
		if scope := attrs.GetScope(); scope != nil {
			check.Scope = *scope
		}

		switch {
		case result.PolicyCheckLog != "" && check.Status == result.PolicyCheckStatus && check.Scope == result.PolicyCheckScope:
			// The base summary already has the log of the failed check.
			check.Log = result.PolicyCheckLog
		case pc.GetId() != nil && slices.Contains(policyCheckStatusesWithOutput, *attrs.GetStatus()):
			content, err := c.TFE.API.PolicyChecks().ById(*pc.GetId()).Output().Get(ctx, nil)
			if err != nil {
				err = fmt.Errorf("fetching policy check output for %s: %w", *pc.GetId(), err)
				if err := result.tolerateItemError(ctx, err); err != nil {
					return err
				}
			}
			check.Log = string(content)
		}

		result.PolicyChecks = append(result.PolicyChecks, check)
	}

	return nil
}
