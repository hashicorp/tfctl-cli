// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

// Package run implements the `run` command group.
package run

import (
	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/heredoc"
	"github.com/hashicorp/tfctl-cli/version"
)

// NewCmdRun creates the `run` command.
func NewCmdRun(inv *cmd.Invocation) *cmd.Command {
	cmd := &cmd.Command{
		Name:      "run",
		ShortHelp: "Inspect, start, and manage Terraform runs.",
		LongHelp: heredoc.New(inv.IO).Mustf(`
		The {{ template "mdCodeOrBold" "%s run" }} command group lets you inspect, start, and manage
		Terraform runs in HCP Terraform and Terraform Enterprise. Use it to show run status and logs, and to
		apply, cancel, discard, or wait for a run.
		`, version.Name),
	}

	cmd.AddChild(NewCmdRunStatus(inv))
	cmd.AddChild(NewCmdRunStart(inv))
	cmd.AddChild(NewCmdRunLogs(inv))
	cmd.AddChild(NewCmdRunPlan(inv))
	cmd.AddChild(NewCmdRunApply(inv))
	cmd.AddChild(NewCmdRunCancel(inv))
	cmd.AddChild(NewCmdRunDiscard(inv))
	cmd.AddChild(NewCmdRunWait(inv))

	// Hidden commands:
	cmd.AddChild(NewCmdRunStatusSample(inv))

	return cmd
}
