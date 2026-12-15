// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"fmt"
	"strings"

	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
)

// resolveRunID resolves a run ID from a run ID (run-...), workspace ID
// (ws-...), or workspace name (requiring organization).
func resolveRunID(ctx context.Context, apiClient *client.Client, organization, id string) (string, error) {
	resolver := client.NewResolver(apiClient, false, false)

	resourceType := "workspaces"
	switch {
	case strings.HasPrefix(id, "run-"):
		resourceType = "runs"
	case strings.HasPrefix(id, "ws-"):
		resourceType = "workspaces"
	default:
		if organization == "" {
			return "", fmt.Errorf("--organization is required when specifying a workspace name")
		}
	}

	return resolver.RunOrCurrentRun(ctx, organization, resourceType, id)
}
