// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

// Package main implements an isolated, stateful local HTTPS fake TFE/HCP
// Terraform API server for end-to-end verification of the compiled tfctl
// binary without touching real workspaces or credentials.
package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultToken = "sandbox-fake-tfe-token"

type fakeRun struct {
	ID          string
	WorkspaceID string
	Status      string
	Message     string
	Confirmable bool
	PlanID      string
	PlanStatus  string
	ApplyID     string
	ApplyStatus string
	CreatedBy   string
	ConfirmedBy string
	CanceledBy  string
	DiscardedBy string
	PollCount   int
	AutoAdvance bool
}

// FakeTFE is a thread-safe, stateful HTTPS mock of the HCP Terraform / TFE v2 API.
type FakeTFE struct {
	mu               sync.Mutex
	token            string
	org              string
	baseURL          string
	archivistBaseURL string
	runs             map[string]*fakeRun
	runOrder         []string
	logs             map[string]string
	actionCounts     map[string]int
	nextSeq          int
}

// NewFakeTFE creates a seeded stateful fake TFE handler.
func NewFakeTFE(token, org string) *FakeTFE {
	if token == "" {
		token = defaultToken
	}
	if org == "" {
		org = "sandbox-org"
	}

	f := &FakeTFE{
		token:        token,
		org:          org,
		runs:         map[string]*fakeRun{},
		logs:         map[string]string{},
		actionCounts: map[string]int{},
	}
	f.seed()
	return f
}

// RunStatus returns the current status of the given run ID, or empty string if unknown.
func (f *FakeTFE) RunStatus(id string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	run, ok := f.runs[id]
	if !ok {
		return ""
	}
	return run.Status
}

// ActionCount returns the number of accepted lifecycle actions performed on the given run ID.
func (f *FakeTFE) ActionCount(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.actionCounts[id]
}

func (f *FakeTFE) archivistBase() string {
	if f.archivistBaseURL != "" {
		return f.archivistBaseURL
	}
	if u, err := url.Parse(f.baseURL); err == nil && u.Host != "" {
		scheme := u.Scheme
		if scheme == "" {
			scheme = "https"
		}
		if port := u.Port(); port != "" {
			return scheme + "://localhost:" + port
		}
		return scheme + "://localhost"
	}
	return "https://localhost"
}

func (f *FakeTFE) seed() {
	seeded := []*fakeRun{
		{
			ID:          "run-planned",
			WorkspaceID: "ws-app",
			Status:      "planned",
			Message:     "Awaiting confirmation",
			Confirmable: true,
			PlanID:      "plan-planned",
			PlanStatus:  "finished",
			ApplyID:     "apply-planned",
			ApplyStatus: "pending",
			CreatedBy:   "user-alice",
		},
		{
			ID:          "run-discardable",
			WorkspaceID: "ws-app",
			Status:      "planned",
			Message:     "Discard candidate",
			Confirmable: true,
			PlanID:      "plan-discard",
			PlanStatus:  "finished",
			CreatedBy:   "user-alice",
		},
		{
			ID:          "run-running",
			WorkspaceID: "ws-app",
			Status:      "planning",
			Message:     "In progress",
			PlanID:      "plan-running",
			PlanStatus:  "running",
			CreatedBy:   "user-alice",
		},
		{
			ID:          "run-applied",
			WorkspaceID: "ws-app",
			Status:      "applied",
			Message:     "Production release",
			PlanID:      "plan-applied",
			PlanStatus:  "finished",
			ApplyID:     "apply-applied",
			ApplyStatus: "finished",
			CreatedBy:   "user-alice",
			ConfirmedBy: "user-bob",
		},
		{
			ID:          "run-errored",
			WorkspaceID: "ws-broken",
			Status:      "errored",
			Message:     "Broken plan",
			PlanID:      "plan-errored",
			PlanStatus:  "errored",
			CreatedBy:   "user-alice",
		},
	}

	for _, r := range seeded {
		f.runs[r.ID] = r
		f.runOrder = append(f.runOrder, r.ID)
	}

	f.logs["plan-planned"] = "\x02Running plan in Sandbox TFE...\n" +
		"Preparing the remote backend...\n" +
		"Terraform v1.10.0\n" +
		"on linux_amd64\n" +
		"Initializing plugins and modules...\n" +
		`{"@level":"info","@message":"Terraform 1.10.0","type":"version","ui":"1.2"}` + "\n" +
		`{"@level":"info","@message":"aws_s3_bucket.logs: Plan to create (key AKIAIOSFODNN7EXAMPLE)","type":"planned_change"}` + "\n" +
		`{"@level":"info","@message":"Plan: 1 to add, 0 to change, 0 to destroy.","type":"change_summary"}` + "\n\x03"

	f.logs["apply-applied"] = "\x02Terraform v1.10.0\n" +
		`{"@level":"info","@message":"Apply complete! Resources: 1 added, 0 changed, 0 destroyed.","type":"change_summary"}` + "\n\x03"

	f.logs["plan-errored"] = "\x02Running plan in Sandbox TFE...\n" +
		"Preparing the remote backend...\n" +
		"Terraform v1.10.0\n" +
		"on linux_amd64\n" +
		"Initializing plugins and modules...\n" +
		`{"@level":"error","@message":"Error: Missing required argument","type":"diagnostic","diagnostic":{"severity":"error","summary":"Missing required argument","detail":"The argument \"bucket\" is required. Exposed token AKIAIOSFODNN7EXAMPLE"}}` + "\n" +
		"Operation failed: failed running terraform plan (exit 1)\x03"

	f.logs["plan-running"] = "\x02Terraform v1.10.0\n" +
		`{"@level":"info","@message":"Refreshing state...","type":"refresh_start"}` + "\n" +
		`{"@level":"info","@message":"Plan: 0 to add, 1 to change, 0 to destroy.","type":"change_summary"}` + "\n\x03"
}

// ServeHTTP dispatches fake HCP Terraform / TFE API and archivist requests.
func (f *FakeTFE) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/archivist/logs/") {
		f.handleArchivistLog(w, r)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/archivist/plans/") {
		f.handleArchivistPlan(w, r)
		return
	}

	if r.Header.Get("Authorization") != "Bearer "+f.token {
		w.Header().Set("Content-Type", "application/vnd.api+json")
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"errors": []any{map[string]any{"status": "401", "title": "unauthorized"}},
		})
		return
	}

	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/api/v2/account/details":
		f.handleAccountDetails(w)
	case r.Method == http.MethodGet && path == "/api/v2/organizations/"+f.org+"/workspaces":
		f.handleListWorkspaces(w)
	case r.Method == http.MethodGet && path == "/api/v2/organizations/"+f.org+"/workspaces/ws-app-name":
		f.handleGetWorkspace(w, "ws-app", "ws-app-name", "run-planned")
	case r.Method == http.MethodGet && path == "/api/v2/organizations/"+f.org+"/workspaces/ws-broken-name":
		f.handleGetWorkspace(w, "ws-broken", "ws-broken-name", "run-errored")
	case r.Method == http.MethodGet && path == "/api/v2/workspaces/ws-app":
		f.handleGetWorkspace(w, "ws-app", "ws-app-name", "run-planned")
	case r.Method == http.MethodGet && path == "/api/v2/workspaces/ws-broken":
		f.handleGetWorkspace(w, "ws-broken", "ws-broken-name", "run-errored")
	case r.Method == http.MethodGet && path == "/api/v2/organizations/"+f.org+"/runs":
		f.handleListOrgRuns(w, r)
	case r.Method == http.MethodPost && path == "/api/v2/runs":
		f.handleCreateRun(w, r)
	case strings.HasPrefix(path, "/api/v2/runs/"):
		f.handleRunRoutes(w, r)
	case strings.HasPrefix(path, "/api/v2/plans/"):
		f.handlePlanRoutes(w, r)
	case strings.HasPrefix(path, "/api/v2/applies/"):
		f.handleApplyRoutes(w, r)
	case strings.HasPrefix(path, "/api/v2/task-results/"):
		f.handleTaskResult(w, r)
	default:
		http.NotFound(w, r)
	}
}

func (f *FakeTFE) handleArchivistLog(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		http.Error(w, "unexpected Authorization header on archivist request", http.StatusBadRequest)
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/archivist/logs/")
	f.mu.Lock()
	content, ok := f.logs[id]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = io.WriteString(w, content)
}

func (f *FakeTFE) handleArchivistPlan(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("Authorization") != "" {
		http.Error(w, "unexpected Authorization header on archivist request", http.StatusBadRequest)
		return
	}
	rest := strings.TrimPrefix(r.URL.Path, "/archivist/plans/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || r.Method != http.MethodGet ||
		(parts[1] != "json-output-redacted" && parts[1] != "json-output") {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"format_version":    "1.2",
		"terraform_version": "1.10.0",
		"resource_changes": []any{
			map[string]any{
				"address": "aws_s3_bucket.logs",
				"type":    "aws_s3_bucket",
				"change":  map[string]any{"actions": []any{"create"}},
			},
		},
		"variables": map[string]any{
			"db_password": map[string]any{"value": "sandbox-secret-value"},
		},
	})
}

func (f *FakeTFE) handleAccountDetails(w http.ResponseWriter) {
	writeJSONAPI(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"id":   "user-alice",
			"type": "users",
			"attributes": map[string]any{
				"username": "sandbox-tester",
			},
		},
	})
}

func (f *FakeTFE) handleListWorkspaces(w http.ResponseWriter) {
	writeJSONAPI(w, http.StatusOK, map[string]any{
		"data": []any{
			map[string]any{"id": "ws-app", "type": "workspaces", "attributes": map[string]any{"name": "ws-app-name", "execution-mode": "remote"}},
			map[string]any{"id": "ws-broken", "type": "workspaces", "attributes": map[string]any{"name": "ws-broken-name", "execution-mode": "remote"}},
		},
	})
}

func (f *FakeTFE) handleGetWorkspace(w http.ResponseWriter, id, name, currentRun string) {
	writeJSONAPI(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"id":   id,
			"type": "workspaces",
			"attributes": map[string]any{
				"name": name,
			},
			"relationships": map[string]any{
				"organization": map[string]any{"data": map[string]any{"id": f.org, "type": "organizations"}},
				"current-run":  map[string]any{"data": map[string]any{"id": currentRun, "type": "runs"}},
			},
		},
	})
}

func (f *FakeTFE) handleListOrgRuns(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	statusGroup := r.URL.Query().Get("filter[status_group]")
	var filtered []*fakeRun
	for _, id := range f.runOrder {
		run := f.runs[id]
		if statusGroup == "non_final" && isFinalStatus(run.Status) {
			continue
		}
		filtered = append(filtered, run)
	}

	pageSize := 2
	if raw := r.URL.Query().Get("page[size]"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			pageSize = n
		}
	}
	pageNum := 1
	if raw := r.URL.Query().Get("page[number]"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			pageNum = n
		}
	}

	start := (pageNum - 1) * pageSize
	if start > len(filtered) {
		start = len(filtered)
	}
	end := start + pageSize
	if end > len(filtered) {
		end = len(filtered)
	}

	data := make([]any, 0, end-start)
	for _, run := range filtered[start:end] {
		data = append(data, serializeRun(run))
	}

	var nextLink any
	if end < len(filtered) {
		q := url.Values{}
		q.Set("page[number]", strconv.Itoa(pageNum+1))
		q.Set("page[size]", strconv.Itoa(pageSize))
		if statusGroup != "" {
			q.Set("filter[status_group]", statusGroup)
		}
		nextLink = f.baseURL + "/api/v2/organizations/" + f.org + "/runs?" + q.Encode()
	}

	writeJSONAPI(w, http.StatusOK, map[string]any{
		"data":  data,
		"links": map[string]any{"next": nextLink},
		"meta": map[string]any{
			"pagination": map[string]any{
				"current-page": pageNum,
				"page-size":    pageSize,
				"total-count":  len(filtered),
			},
		},
	})
}

func (f *FakeTFE) handleCreateRun(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Data struct {
			Attributes struct {
				Message string `json:"message"`
			} `json:"attributes"`
			Relationships struct {
				Workspace struct {
					Data struct {
						ID string `json:"id"`
					} `json:"data"`
				} `json:"workspace"`
			} `json:"relationships"`
		} `json:"data"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeJSONAPI(w, http.StatusBadRequest, map[string]any{
			"errors": []any{map[string]any{
				"status": "400",
				"title":  "invalid request body",
				"detail": err.Error(),
			}},
		})
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	f.nextSeq++
	id := fmt.Sprintf("run-created-%d", f.nextSeq)
	wsID := body.Data.Relationships.Workspace.Data.ID
	if wsID == "" {
		wsID = "ws-app"
	}
	run := &fakeRun{
		ID:          id,
		WorkspaceID: wsID,
		Status:      "planning",
		Message:     body.Data.Attributes.Message,
		PlanID:      "plan-planned",
		PlanStatus:  "finished",
		ApplyID:     "apply-applied",
		ApplyStatus: "finished",
		CreatedBy:   "user-alice",
		AutoAdvance: true,
	}
	f.runs[id] = run
	f.runOrder = append(f.runOrder, id)

	writeJSONAPI(w, http.StatusCreated, map[string]any{
		"data": serializeRun(run),
	})
}

func (f *FakeTFE) handleRunRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v2/runs/")
	parts := strings.Split(rest, "/")
	runID := parts[0]

	f.mu.Lock()
	run, ok := f.runs[runID]
	if !ok {
		f.mu.Unlock()
		http.NotFound(w, r)
		return
	}

	if len(parts) == 1 && r.Method == http.MethodGet {
		if run.AutoAdvance {
			run.PollCount++
			if run.PollCount >= 2 {
				run.Status = "applied"
				run.Confirmable = false
				if run.ApplyID != "" {
					run.ApplyStatus = "finished"
					if _, exists := f.logs[run.ApplyID]; !exists {
						f.logs[run.ApplyID] = "\x02Terraform v1.10.0\n" +
							`{"@level":"info","@message":"aws_s3_bucket.logs: Creating...","type":"apply_start"}` + "\n" +
							`{"@level":"info","@message":"aws_s3_bucket.logs: Creation complete after 1s [id=sandbox-logs]","type":"apply_complete"}` + "\n" +
							`{"@level":"info","@message":"Apply complete! Resources: 1 added, 0 changed, 0 destroyed.","type":"change_summary"}` + "\n\x03"
					}
				}
			}
		}
		payload := map[string]any{"data": serializeRun(run)}
		if strings.Contains(r.URL.Query().Get("include"), "created_by") {
			payload["included"] = []any{
				map[string]any{"id": "user-alice", "type": "users", "attributes": map[string]any{"username": "alice"}},
				map[string]any{"id": "user-bob", "type": "users", "attributes": map[string]any{"username": "bob"}},
			}
		}
		f.mu.Unlock()
		writeJSONAPI(w, http.StatusOK, payload)
		return
	}

	if len(parts) == 2 && r.Method == http.MethodGet {
		switch parts[1] {
		case "plan":
			planID := run.PlanID
			planStatus := run.PlanStatus
			logURL := f.baseURL + "/archivist/logs/" + planID + "?X-Amz-Signature=fake-sig"
			f.mu.Unlock()
			writeJSONAPI(w, http.StatusOK, map[string]any{
				"data": map[string]any{
					"id":   planID,
					"type": "plans",
					"attributes": map[string]any{
						"status":       planStatus,
						"has-changes":  true,
						"log-read-url": logURL,
					},
				},
			})
			return
		case "policy-checks":
			f.mu.Unlock()
			writeJSONAPI(w, http.StatusOK, map[string]any{"data": []any{}})
			return
		case "task-stages":
			f.mu.Unlock()
			if runID == "run-applied" {
				writeJSONAPI(w, http.StatusOK, map[string]any{
					"data": []any{
						map[string]any{
							"id": "ts-1", "type": "task-stages",
							"attributes": map[string]any{"stage": "post_plan", "status": "passed"},
							"relationships": map[string]any{
								"policy-evaluations": map[string]any{"data": []any{}},
								"task-results":       map[string]any{"data": []any{map[string]any{"id": "taskrs-1", "type": "task-results"}}},
							},
						},
					},
				})
				return
			}
			writeJSONAPI(w, http.StatusOK, map[string]any{"data": []any{}})
			return
		}
	}

	if len(parts) == 3 && parts[1] == "actions" && r.Method == http.MethodPost {
		action := parts[2]
		switch action {
		case "apply":
			if !run.Confirmable || isFinalStatus(run.Status) {
				status := run.Status
				f.mu.Unlock()
				writeConflictError(w, runID, action, status)
				return
			}
			run.Status = "applying"
			run.Confirmable = false
			run.ConfirmedBy = "user-bob"
			run.AutoAdvance = true
			run.PollCount = 0
			if run.ApplyID != "" {
				run.ApplyStatus = "running"
			}
		case "cancel", "force-cancel":
			if isFinalStatus(run.Status) {
				status := run.Status
				f.mu.Unlock()
				writeConflictError(w, runID, action, status)
				return
			}
			run.Status = "canceled"
			run.Confirmable = false
			run.CanceledBy = "user-bob"
		case "discard":
			if !run.Confirmable || isFinalStatus(run.Status) {
				status := run.Status
				f.mu.Unlock()
				writeConflictError(w, runID, action, status)
				return
			}
			run.Status = "discarded"
			run.Confirmable = false
			run.DiscardedBy = "user-bob"
		default:
			f.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		f.actionCounts[runID]++
		f.mu.Unlock()

		// Intentionally respond with chunked 202 Accepted and an empty body to
		// reproduce real HCP Terraform / TFE behavior (PR #134).
		w.Header().Set("Content-Type", "application/vnd.api+json; charset=utf-8")
		w.WriteHeader(http.StatusAccepted)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		return
	}

	f.mu.Unlock()
	http.NotFound(w, r)
}

func (f *FakeTFE) handlePlanRoutes(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v2/plans/")
	parts := strings.Split(rest, "/")
	if len(parts) != 2 || r.Method != http.MethodGet {
		http.NotFound(w, r)
		return
	}
	planID := parts[0]
	switch parts[1] {
	case "json-output-redacted":
		// Redirect cross-host from 127.0.0.1 to localhost so Go's http.Client
		// strips Authorization, matching real HCP Terraform archivist behavior.
		target := f.archivistBase() + "/archivist/plans/" + planID + "/json-output-redacted"
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	case "json-output":
		if planID == "plan-planned" {
			// Simulate restricted token permission returning 404 on unredacted plan JSON.
			writeJSONAPI(w, http.StatusNotFound, map[string]any{
				"errors": []any{map[string]any{"status": "404", "title": "not found"}},
			})
			return
		}
		target := f.archivistBase() + "/archivist/plans/" + planID + "/json-output"
		http.Redirect(w, r, target, http.StatusTemporaryRedirect)
	default:
		http.NotFound(w, r)
	}
}

func (f *FakeTFE) handleApplyRoutes(w http.ResponseWriter, r *http.Request) {
	applyID := strings.TrimPrefix(r.URL.Path, "/api/v2/applies/")
	status := "finished"
	f.mu.Lock()
	for _, run := range f.runs {
		if run.ApplyID == applyID && run.ApplyStatus != "" {
			status = run.ApplyStatus
			break
		}
	}
	f.mu.Unlock()
	logURL := f.baseURL + "/archivist/logs/" + applyID + "?X-Amz-Signature=fake-sig"
	writeJSONAPI(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"id":   applyID,
			"type": "applies",
			"attributes": map[string]any{
				"status":       status,
				"log-read-url": logURL,
			},
		},
	})
}

func (f *FakeTFE) handleTaskResult(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/v2/task-results/")
	writeJSONAPI(w, http.StatusOK, map[string]any{
		"data": map[string]any{
			"id":   id,
			"type": "task-results",
			"attributes": map[string]any{
				"task-name":                        "sandbox-policy-scan",
				"status":                           "passed",
				"message":                          "All checks passed",
				"workspace-task-enforcement-level": "advisory",
				"stage":                            "post_plan",
			},
		},
	})
}

func serializeRun(r *fakeRun) map[string]any {
	rels := map[string]any{
		"workspace": map[string]any{"data": map[string]any{"id": r.WorkspaceID, "type": "workspaces"}},
	}
	if r.ApplyID != "" {
		rels["apply"] = map[string]any{"data": map[string]any{"id": r.ApplyID, "type": "applies"}}
	}
	if r.CreatedBy != "" {
		rels["created-by"] = map[string]any{"data": map[string]any{"id": r.CreatedBy, "type": "users"}}
	}
	if r.ConfirmedBy != "" {
		rels["confirmed-by"] = map[string]any{"data": map[string]any{"id": r.ConfirmedBy, "type": "users"}}
	}
	if r.CanceledBy != "" {
		rels["canceled-by"] = map[string]any{"data": map[string]any{"id": r.CanceledBy, "type": "users"}}
	}
	if r.DiscardedBy != "" {
		rels["discarded-by"] = map[string]any{"data": map[string]any{"id": r.DiscardedBy, "type": "users"}}
	}

	return map[string]any{
		"id":   r.ID,
		"type": "runs",
		"attributes": map[string]any{
			"status":      r.Status,
			"message":     r.Message,
			"has-changes": true,
			"is-destroy":  false,
			"actions": map[string]any{
				"is-confirmable": r.Confirmable,
			},
		},
		"relationships": rels,
	}
}

func isFinalStatus(status string) bool {
	switch status {
	case "applied", "planned_and_finished", "planned_and_saved", "errored", "canceled", "discarded":
		return true
	default:
		return false
	}
}

func writeJSONAPI(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/vnd.api+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeConflictError(w http.ResponseWriter, runID, action, status string) {
	writeJSONAPI(w, http.StatusConflict, map[string]any{
		"errors": []any{map[string]any{
			"status": "409",
			"title":  "transition not allowed",
			"detail": fmt.Sprintf("cannot %s run %s in status %q", action, runID, status),
		}},
	})
}

// StartHTTPS starts the fake TFE server on an ephemeral loopback TLS port and
// returns the server, its base URL, and the PEM-encoded CA certificate.
func StartHTTPS(handler *FakeTFE) (*http.Server, string, []byte, error) {
	cert, caPEM, err := generateLocalCert()
	if err != nil {
		return nil, "", nil, err
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", nil, err
	}

	tlsLn := tls.NewListener(ln, &tls.Config{
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{cert},
	})

	addr := ln.Addr().String()
	baseURL := "https://" + addr
	handler.baseURL = baseURL
	if _, port, splitErr := net.SplitHostPort(addr); splitErr == nil && port != "" {
		handler.archivistBaseURL = "https://localhost:" + port
	}

	srv := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		if serveErr := srv.Serve(tlsLn); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			fmt.Fprintf(os.Stderr, "faketfe server error: %v\n", serveErr)
		}
	}()

	return srv, baseURL, caPEM, nil
}

func generateLocalCert() (tls.Certificate, []byte, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}

	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tfctl-sandbox-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		DNSNames:     []string{"localhost"},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caTmpl, &srvKey.PublicKey, caKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	srvCertPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srvDER})
	srvKeyDER, err := x509.MarshalECPrivateKey(srvKey)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	srvKeyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: srvKeyDER})

	tlsCert, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		return tls.Certificate{}, nil, err
	}
	return tlsCert, caPEM, nil
}
