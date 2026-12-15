// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// RunAction identifies a run lifecycle action endpoint under /runs/{id}/actions/{action}.
type RunAction string

const (
	// RunActionApply confirms and applies a planned run.
	RunActionApply RunAction = "apply"
	// RunActionCancel gracefully cancels an in-progress or queued run.
	RunActionCancel RunAction = "cancel"
	// RunActionForceCancel forcefully cancels a run that cannot be gracefully canceled.
	RunActionForceCancel RunAction = "force-cancel"
	// RunActionDiscard discards a planned run that is awaiting confirmation.
	RunActionDiscard RunAction = "discard"
)

// ExecuteRunAction invokes a run lifecycle action endpoint with an optional comment.
func (c *Client) ExecuteRunAction(ctx context.Context, runID string, action RunAction, comment string) error {
	switch action {
	case RunActionApply, RunActionCancel, RunActionForceCancel, RunActionDiscard:
	default:
		return fmt.Errorf("unsupported run action %q", action)
	}

	reqURL, err := ResolveURL(*c.BaseURL, fmt.Sprintf("/runs/%s/actions/%s", runID, action))
	if err != nil {
		return fmt.Errorf("building %s URL for run %s: %w", action, runID, err)
	}

	headers := make(http.Header)
	var body []byte
	if comment != "" {
		body, err = json.Marshal(map[string]string{"comment": comment})
		if err != nil {
			return fmt.Errorf("encoding %s comment: %w", action, err)
		}
		headers.Set("Content-Type", "application/vnd.api+json")
	}

	resp, err := c.Do(ctx, &Request{
		Method:  http.MethodPost,
		URL:     reqURL,
		Headers: headers,
		Body:    body,
	})
	if resp != nil && resp.Body != nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if err != nil {
		return fmt.Errorf("failed to %s run %s: %w", action, runID, err)
	}

	if resp != nil && resp.StatusCode >= http.StatusBadRequest {
		return fmt.Errorf("failed to %s run %s: HTTP %d", action, runID, resp.StatusCode)
	}

	return nil
}
