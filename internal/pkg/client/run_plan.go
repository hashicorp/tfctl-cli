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

	tfe "github.com/hashicorp/go-tfe/v2"
)

// ErrPlanJSONUnavailable is returned when a plan's JSON output endpoint
// responds with 403 or 404 (not yet generated or insufficient permissions).
var ErrPlanJSONUnavailable = errors.New("plan JSON output unavailable")

// PlanResourceChange summarizes a single planned resource action from plan JSON.
type PlanResourceChange struct {
	Address string   `json:"address"`
	Type    string   `json:"type,omitempty"`
	Actions []string `json:"actions"`
}

// PlanSummaryCounts tallies adds, changes, and destroys across a plan.
type PlanSummaryCounts struct {
	Add     int `json:"add"`
	Change  int `json:"change"`
	Destroy int `json:"destroy"`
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
	planStatus := ""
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
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
		return nil, wrapPlanJSONError(planID, suffix, unredacted, fmt.Errorf("HTTP %d", resp.StatusCode))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("fetching /plans/%s/%s: HTTP %d", planID, suffix, resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("reading plan JSON output: %w", err)
	}

	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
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

	parsePlanChanges(raw, result)
	return result, nil
}

func wrapPlanJSONError(planID, suffix string, unredacted bool, err error) error {
	var apiErr *tfe.APIError
	isNotFoundOrDenied := errors.Is(err, tfe.ErrNotFound) ||
		(errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusForbidden))

	if isNotFoundOrDenied {
		hint := "the plan may not have generated JSON output yet or your token may lack read-plan permissions"
		if unredacted {
			hint += "; retry without --unredacted to use json-output-redacted"
		}
		// Wrap ErrPlanJSONUnavailable rather than tfe.ErrNotFound so the CLI
		// error handler prints this specific hint instead of the generic 404 text.
		return fmt.Errorf("%w: could not fetch /plans/%s/%s (%s): %v", ErrPlanJSONUnavailable, planID, suffix, hint, err)
	}
	return fmt.Errorf("could not fetch /plans/%s/%s: %w", planID, suffix, err)
}

func parsePlanChanges(raw map[string]any, out *RunPlan) {
	items, ok := raw["resource_changes"].([]any)
	if !ok {
		return
	}

	for _, item := range items {
		rc, ok := item.(map[string]any)
		if !ok {
			continue
		}
		addr, _ := rc["address"].(string)
		typ, _ := rc["type"].(string)
		changeObj, ok := rc["change"].(map[string]any)
		if !ok {
			continue
		}
		rawActions, ok := changeObj["actions"].([]any)
		if !ok {
			continue
		}

		actions := make([]string, 0, len(rawActions))
		for _, a := range rawActions {
			if s, ok := a.(string); ok {
				actions = append(actions, s)
			}
		}

		if isNoOpActions(actions) {
			continue
		}

		out.Changes = append(out.Changes, PlanResourceChange{
			Address: addr,
			Type:    typ,
			Actions: actions,
		})

		for _, act := range actions {
			switch act {
			case "create":
				out.Counts.Add++
			case "update":
				out.Counts.Change++
			case "delete":
				out.Counts.Destroy++
			}
		}
	}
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
