// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	tfe "github.com/hashicorp/go-tfe/v2"
)

// ErrPlanJSONUnavailable is returned when a plan's JSON output endpoint
// responds with 204 (plan not completed), 403 or 404 (not yet generated or
// insufficient permissions), or 422 (unsupported Terraform version).
var ErrPlanJSONUnavailable = errors.New("plan JSON output unavailable")

// PlanResourceChange summarizes a single planned resource action from plan JSON.
type PlanResourceChange struct {
	Address string   `json:"address"`
	Type    string   `json:"type,omitempty"`
	Actions []string `json:"actions"`
	// PreviousAddress is set only when the plan moves the resource.
	PreviousAddress string `json:"previous_address,omitempty"`
	Importing       bool   `json:"importing,omitempty"`
}

// PlanOutputChange summarizes a single planned root module output action.
type PlanOutputChange struct {
	Name    string   `json:"name"`
	Actions []string `json:"actions"`
}

// PlanSummaryCounts tallies the planned actions across a plan. An import or a
// move is counted in addition to the action on the same resource.
type PlanSummaryCounts struct {
	Add           int `json:"add"`
	Change        int `json:"change"`
	Destroy       int `json:"destroy"`
	Import        int `json:"import"`
	Forget        int `json:"forget"`
	Move          int `json:"move"`
	OutputChanges int `json:"output_changes"`
}

// RunPlan holds the parsed summary and raw JSON document for a run's plan.
type RunPlan struct {
	RunID            string               `json:"run_id"`
	PlanID           string               `json:"plan_id"`
	Status           string               `json:"status,omitempty"`
	Redacted         bool                 `json:"redacted"`
	TerraformVersion string               `json:"terraform_version,omitempty"`
	Counts           PlanSummaryCounts    `json:"counts"`
	Changes          []PlanResourceChange `json:"changes,omitempty"`
	OutputChanges    []PlanOutputChange   `json:"output_changes,omitempty"`
	Errored          bool                 `json:"errored,omitempty"`
	Raw              map[string]any       `json:"raw,omitempty"`
}

// FetchRunPlan retrieves the structured Terraform plan JSON for a run.
// By default it requests /plans/{id}/json-output-redacted; set unredacted=true
// to request /plans/{id}/json-output instead.
func (c *Client) FetchRunPlan(ctx context.Context, runID string, unredacted bool) (*RunPlan, error) {
	planResp, err := c.TFE.API.Runs().ById(runID).Plan().Get(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("fetching plan for run %s: %w", runID, err)
	}
	if planResp == nil || planResp.GetData() == nil || planResp.GetData().GetId() == nil {
		return nil, fmt.Errorf("run %s has no plan", runID)
	}

	planID := *planResp.GetData().GetId()
	planStatus := "unknown"
	if attrs := planResp.GetData().GetAttributes(); attrs != nil && attrs.GetStatus() != nil {
		planStatus = attrs.GetStatus().String()
	}

	suffix := "json-output-redacted"
	if unredacted {
		suffix = "json-output"
	}

	reqURL, err := ResolveURL(*c.BaseURL, fmt.Sprintf("/plans/%s/%s", planID, suffix))
	if err != nil {
		return nil, fmt.Errorf("building plan JSON URL: %w", err)
	}

	resp, err := c.Do(ctx, &Request{
		Method: http.MethodGet,
		URL:    reqURL,
		Headers: http.Header{
			"Accept": []string{"application/json, */*"},
		},
	})
	if resp != nil && resp.Body != nil {
		defer resp.Body.Close()
	}
	if err != nil {
		return nil, wrapPlanJSONError(planID, suffix, unredacted, err)
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil, fmt.Errorf("%w: plan %s has not completed (status: %s)", ErrPlanJSONUnavailable, planID, planStatus)
	}
	// The client middleware converts 4xx and 5xx responses into errors. This
	// covers any other response, such as a redirect without a location.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, wrapPlanJSONError(planID, suffix, unredacted, &tfe.APIError{
			StatusCode: resp.StatusCode,
			Message:    http.StatusText(resp.StatusCode),
		})
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading plan JSON output: %w", err)
	}

	raw, err := decodePlanJSON(body)
	if err != nil {
		return nil, fmt.Errorf("parsing plan JSON output: %w", err)
	}

	result := &RunPlan{
		RunID:    runID,
		PlanID:   planID,
		Status:   planStatus,
		Redacted: !unredacted,
		Raw:      raw,
	}

	if v, ok := raw["terraform_version"].(string); ok {
		result.TerraformVersion = v
	}

	errored, _ := raw["errored"].(bool)
	result.Errored = errored || planStatus == "errored"

	parsePlanChanges(raw, result)
	parsePlanOutputChanges(raw, result)
	return result, nil
}

// decodePlanJSON decodes a plan document. Numbers keep their original text,
// because a float64 cannot hold every 64-bit integer.
func decodePlanJSON(body []byte) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()

	var raw map[string]any
	if err := dec.Decode(&raw); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("unexpected data after the JSON document")
	}
	return raw, nil
}

// wrapPlanJSONError adds a hint to a plan JSON request error. It wraps
// ErrPlanJSONUnavailable rather than the API error when it has a specific hint,
// because the CLI error handler prints generic text for an API error.
func wrapPlanJSONError(planID, suffix string, unredacted bool, err error) error {
	var apiErr *tfe.APIError
	if !errors.As(err, &apiErr) {
		return fmt.Errorf("could not fetch /plans/%s/%s: %w", planID, suffix, err)
	}

	var hint string
	switch apiErr.StatusCode {
	case http.StatusNotFound, http.StatusForbidden:
		hint = "the plan may not have generated JSON output yet or your token may lack read-plan permissions"
		if unredacted {
			hint += "; retry without --unredacted to use json-output-redacted"
		}
	case http.StatusUnprocessableEntity:
		if unredacted {
			hint = "plan JSON output requires Terraform >= 0.12"
		} else {
			hint = "redacted plan JSON output requires Terraform >= 0.15.2; retry with --unredacted if the run uses Terraform >= 0.12"
		}
	default:
		return fmt.Errorf("could not fetch /plans/%s/%s: %w", planID, suffix, err)
	}

	cause := err.Error()
	if len(apiErr.Details) > 0 {
		cause += ": " + strings.Join(apiErr.Details, "; ")
	}
	return fmt.Errorf("%w: could not fetch /plans/%s/%s (%s): %s", ErrPlanJSONUnavailable, planID, suffix, hint, cause)
}

func parsePlanChanges(raw map[string]any, out *RunPlan) {
	items, _ := raw["resource_changes"].([]any)
	for _, item := range items {
		rc, ok := item.(map[string]any)
		if !ok {
			continue
		}
		changeObj, ok := rc["change"].(map[string]any)
		if !ok {
			continue
		}

		change := PlanResourceChange{
			Actions:   parseActions(changeObj),
			Importing: isImporting(changeObj["importing"]),
		}
		change.Address, _ = rc["address"].(string)
		change.Type, _ = rc["type"].(string)
		if prev, _ := rc["previous_address"].(string); prev != change.Address {
			change.PreviousAddress = prev
		}

		// Terraform plans an import or a move of an unchanged resource as a no-op.
		if isNoOpActions(change.Actions) && !change.Importing && change.PreviousAddress == "" {
			continue
		}
		out.Changes = append(out.Changes, change)

		if change.Importing {
			out.Counts.Import++
		}
		if change.PreviousAddress != "" {
			out.Counts.Move++
		}
		for _, act := range change.Actions {
			switch act {
			case "create":
				out.Counts.Add++
			case "update":
				out.Counts.Change++
			case "delete":
				out.Counts.Destroy++
			case "forget":
				out.Counts.Forget++
			}
		}
	}
}

func parsePlanOutputChanges(raw map[string]any, out *RunPlan) {
	outputs, _ := raw["output_changes"].(map[string]any)
	for name, item := range outputs {
		changeObj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		actions := parseActions(changeObj)
		if isNoOpActions(actions) {
			continue
		}
		out.OutputChanges = append(out.OutputChanges, PlanOutputChange{Name: name, Actions: actions})
	}
	sort.Slice(out.OutputChanges, func(i, j int) bool {
		return out.OutputChanges[i].Name < out.OutputChanges[j].Name
	})
	out.Counts.OutputChanges = len(out.OutputChanges)
}

func parseActions(change map[string]any) []string {
	items, _ := change["actions"].([]any)
	actions := make([]string, 0, len(items))
	for _, item := range items {
		if s, ok := item.(string); ok {
			actions = append(actions, s)
		}
	}
	return actions
}

// isImporting reports whether a change imports the resource. Terraform writes
// an object, which can be empty when the import ID is not known.
func isImporting(value any) bool {
	if flag, ok := value.(bool); ok {
		return flag
	}
	return value != nil
}

func isNoOpActions(actions []string) bool {
	if len(actions) == 0 {
		return true
	}
	for _, a := range actions {
		if a != "no-op" && a != "read" {
			return false
		}
	}
	return true
}
