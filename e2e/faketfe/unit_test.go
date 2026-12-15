// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func doAuthedRequest(t *testing.T, handler http.Handler, method, target, body string) *httptest.ResponseRecorder {
	t.Helper()
	var req *http.Request
	if body != "" {
		req = httptest.NewRequest(method, target, strings.NewReader(body))
	} else {
		req = httptest.NewRequest(method, target, nil)
	}
	req.Header.Set("Authorization", "Bearer "+defaultToken)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func TestFakeTFE_RunStatusAndActionTransitions(t *testing.T) {
	fake := NewFakeTFE(defaultToken, "sandbox-org")

	assert.Equal(t, "planned", fake.RunStatus("run-planned"))
	assert.Equal(t, "planned", fake.RunStatus("run-discardable"))
	assert.Equal(t, "planning", fake.RunStatus("run-running"))
	assert.Equal(t, "applied", fake.RunStatus("run-applied"))
	assert.Equal(t, "errored", fake.RunStatus("run-errored"))
	assert.Equal(t, "", fake.RunStatus("run-missing"))
	assert.Equal(t, 0, fake.ActionCount("run-planned"))

	// Applying a non-confirmable/final run returns 409 Conflict.
	rec := doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs/run-applied/actions/apply", "")
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "applied", fake.RunStatus("run-applied"))

	// Discarding a non-confirmable/running run returns 409 Conflict.
	rec = doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs/run-running/actions/discard", "")
	assert.Equal(t, http.StatusConflict, rec.Code)
	assert.Equal(t, "planning", fake.RunStatus("run-running"))

	// Canceling or force-canceling final runs returns 409 Conflict.
	for _, runID := range []string{"run-applied", "run-errored"} {
		for _, action := range []string{"cancel", "force-cancel"} {
			rec = doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs/"+runID+"/actions/"+action, "")
			assert.Equal(t, http.StatusConflict, rec.Code, "run=%s action=%s", runID, action)
		}
	}

	// Valid discard transitions run-discardable to discarded, then a second discard returns 409.
	rec = doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs/run-discardable/actions/discard", "")
	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, "discarded", fake.RunStatus("run-discardable"))
	assert.Equal(t, 1, fake.ActionCount("run-discardable"))

	rec = doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs/run-discardable/actions/discard", "")
	assert.Equal(t, http.StatusConflict, rec.Code)
	rec = doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs/run-discardable/actions/cancel", "")
	assert.Equal(t, http.StatusConflict, rec.Code)

	// Valid apply transitions run-planned to applying, auto-advances to applied, populates apply-planned log, and rejects re-apply with 409.
	rec = doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs/run-planned/actions/apply", "")
	assert.Equal(t, http.StatusAccepted, rec.Code)
	assert.Equal(t, "applying", fake.RunStatus("run-planned"))
	assert.Equal(t, 1, fake.ActionCount("run-planned"))

	// Poll twice to reach applied.
	rec = doAuthedRequest(t, fake, http.MethodGet, "/api/v2/runs/run-planned", "")
	assert.Equal(t, http.StatusOK, rec.Code)
	rec = doAuthedRequest(t, fake, http.MethodGet, "/api/v2/runs/run-planned", "")
	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "applied", fake.RunStatus("run-planned"))

	// Apply log fixture for apply-planned is now available via archivist.
	logReq := httptest.NewRequest(http.MethodGet, "/archivist/logs/apply-planned", nil)
	logRec := httptest.NewRecorder()
	fake.ServeHTTP(logRec, logReq)
	assert.Equal(t, http.StatusOK, logRec.Code)
	assert.Contains(t, logRec.Body.String(), "Apply complete!")

	// Re-applying run-planned now returns 409 Conflict.
	rec = doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs/run-planned/actions/apply", "")
	assert.Equal(t, http.StatusConflict, rec.Code)
}

func TestFakeTFE_PlanRedirectAndArchivistAuth(t *testing.T) {
	fake := NewFakeTFE(defaultToken, "sandbox-org")
	fake.baseURL = "https://127.0.0.1:43210"

	// Redacted plan JSON redirects 307 to cross-host localhost archivist URL.
	rec := doAuthedRequest(t, fake, http.MethodGet, "/api/v2/plans/plan-planned/json-output-redacted", "")
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	loc, err := url.Parse(rec.Header().Get("Location"))
	require.NoError(t, err)
	assert.Equal(t, "https", loc.Scheme)
	assert.Equal(t, "localhost:43210", loc.Host)
	assert.Equal(t, "/archivist/plans/plan-planned/json-output-redacted", loc.Path)

	// Unredacted plan JSON for plan-planned simulates 404 restricted permission.
	rec = doAuthedRequest(t, fake, http.MethodGet, "/api/v2/plans/plan-planned/json-output", "")
	assert.Equal(t, http.StatusNotFound, rec.Code)

	// Unredacted plan JSON for plan-applied redirects 307 to cross-host localhost archivist URL.
	rec = doAuthedRequest(t, fake, http.MethodGet, "/api/v2/plans/plan-applied/json-output", "")
	require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
	assert.Equal(t, "https://localhost:43210/archivist/plans/plan-applied/json-output", rec.Header().Get("Location"))

	// Archivist rejects requests carrying Authorization header.
	authedArchivist := doAuthedRequest(t, fake, http.MethodGet, "/archivist/plans/plan-planned/json-output-redacted", "")
	assert.Equal(t, http.StatusBadRequest, authedArchivist.Code)

	// Archivist serves plan JSON when Authorization header is absent.
	unauthedReq := httptest.NewRequest(http.MethodGet, "/archivist/plans/plan-planned/json-output-redacted", nil)
	unauthedRec := httptest.NewRecorder()
	fake.ServeHTTP(unauthedRec, unauthedReq)
	require.Equal(t, http.StatusOK, unauthedRec.Code)
	var doc map[string]any
	require.NoError(t, json.Unmarshal(unauthedRec.Body.Bytes(), &doc))
	assert.Equal(t, "1.10.0", doc["terraform_version"])
}

func TestFakeTFE_CreateRunMalformedJSONAndWorkspaceNameLookup(t *testing.T) {
	fake := NewFakeTFE(defaultToken, "sandbox-org")

	// Malformed JSON body returns 400 Bad Request instead of creating a run.
	rec := doAuthedRequest(t, fake, http.MethodPost, "/api/v2/runs", "{not-json")
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Equal(t, "", fake.RunStatus("run-created-1"))

	// Lookup ws-broken-name by organization workspace name works consistently.
	rec = doAuthedRequest(t, fake, http.MethodGet, "/api/v2/organizations/sandbox-org/workspaces/ws-broken-name", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"ws-broken"`)
	assert.Contains(t, rec.Body.String(), `"run-errored"`)
}
