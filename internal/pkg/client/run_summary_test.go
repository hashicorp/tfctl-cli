// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	tfe "github.com/hashicorp/go-tfe/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseDiagnostics_Structured(t *testing.T) {
	log := `Terraform v1.5.0
on linux_amd64
Initializing plugins...
{"@level":"error","@message":"Error: Reference to undeclared resource","type":"diagnostic","diagnostic":{"severity":"error","summary":"Reference to undeclared resource","detail":"A managed resource \"random_string\" \"example\" has not been declared in the root module."}}
{"@level":"info","@message":"some info","type":"info"}
{"@level":"error","@message":"Error: Missing required argument","type":"diagnostic","diagnostic":{"severity":"error","summary":"Missing required argument","detail":"The argument \"name\" is required."}}`

	diags := ParseDiagnostics(log)
	if len(diags) != 2 {
		t.Fatalf("expected 2 diagnostics, got %d", len(diags))
	}

	if diags[0].Summary != "Reference to undeclared resource" {
		t.Errorf("unexpected summary: %s", diags[0].Summary)
	}
	if diags[1].Summary != "Missing required argument" {
		t.Errorf("unexpected summary: %s", diags[1].Summary)
	}
}

func TestParseDiagnostics_NotStructured(t *testing.T) {
	log := `Terraform v1.5.0
on linux_amd64
Initializing plugins...
Error: something went wrong
This is plain text output, not JSON.`

	diags := ParseDiagnostics(log)
	if diags != nil {
		t.Fatalf("expected nil diagnostics for non-structured log, got %d", len(diags))
	}
}

func TestParseDiagnostics_TooShort(t *testing.T) {
	log := `line1
line2
line3`

	diags := ParseDiagnostics(log)
	if diags != nil {
		t.Fatalf("expected nil for short log, got %d", len(diags))
	}
}

func TestParseDiagnostics_NoDiagnosticType(t *testing.T) {
	log := `header1
header2
header3
{"@level":"info","@message":"Apply complete","type":"apply_complete"}`

	diags := ParseDiagnostics(log)
	if len(diags) != 0 {
		t.Fatalf("expected 0 diagnostics, got %d", len(diags))
	}
}

func TestParseDiagnostics_RealHCPTerraformLog(t *testing.T) {
	log := "\x02Terraform v1.14.9\n" +
		"on linux_amd64\n" +
		"Initializing plugins and modules...\n" +
		`{"@level":"info","@message":"Terraform 1.14.9","@module":"terraform.ui","@timestamp":"2026-04-29T21:25:36.140680Z","terraform":"1.14.9","type":"version","ui":"1.2"}` + "\n" +
		`{"@level":"error","@message":"Error: Reference to undeclared resource","@module":"terraform.ui","@timestamp":"2026-04-29T21:25:37.016838Z","diagnostic":{"severity":"error","summary":"Reference to undeclared resource","detail":"A managed resource \"random_string\" \"example\" has not been declared in the root module.","range":{"filename":"main.tf","start":{"line":73,"column":11,"byte":1375},"end":{"line":73,"column":32,"byte":1396}},"snippet":{"context":"output \"random_string\"","code":"  value = random_string.example.result","start_line":73,"highlight_start_offset":10,"highlight_end_offset":31,"values":[]}},"type":"diagnostic"}` + "\n" +
		"Operation failed: failed running terraform plan (exit 1)\x03"

	diags := ParseDiagnostics(log)
	if len(diags) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d", len(diags))
	}

	if diags[0].Severity != "error" {
		t.Errorf("expected severity 'error', got %q", diags[0].Severity)
	}
	if diags[0].Summary != "Reference to undeclared resource" {
		t.Errorf("expected summary 'Reference to undeclared resource', got %q", diags[0].Summary)
	}
	if diags[0].Detail != `A managed resource "random_string" "example" has not been declared in the root module.` {
		t.Errorf("unexpected detail: %q", diags[0].Detail)
	}
	if diags[0].Range == nil {
		t.Fatal("expected range to be parsed")
	}
	if diags[0].Range.Filename != "main.tf" {
		t.Errorf("expected filename 'main.tf', got %q", diags[0].Range.Filename)
	}
	if diags[0].Range.Start.Line != 73 {
		t.Errorf("expected start line 73, got %d", diags[0].Range.Start.Line)
	}
	if diags[0].Snippet == nil {
		t.Fatal("expected snippet to be parsed")
	}
	if diags[0].Snippet.Code != "  value = random_string.example.result" {
		t.Errorf("unexpected snippet code: %q", diags[0].Snippet.Code)
	}
	if diags[0].Snippet.StartLine != 73 {
		t.Errorf("expected snippet start line 73, got %d", diags[0].Snippet.StartLine)
	}
	if diags[0].Snippet.HighlightStartOffset != 10 || diags[0].Snippet.HighlightEndOffset != 31 {
		t.Errorf("unexpected highlight offsets: %d-%d", diags[0].Snippet.HighlightStartOffset, diags[0].Snippet.HighlightEndOffset)
	}
}

func TestParseDiagnostics_RealConsoleLog(t *testing.T) {
	// Real console-mode plan log (pre-0.15.3 format) with \x02/\x03 framing.
	log := "\x02Terraform v0.14.11\n" +
		"on linux_amd64\n" +
		"Configuring remote state backend...\n" +
		"Initializing provider plugins...\n" +
		"- Using previously-installed hashicorp/aws v3.74.3\n" +
		"- Using previously-installed hashicorp/random v3.1.0\n" +
		"\n" +
		"Terraform has been successfully initialized!\n" +
		"\n" +
		"\n" +
		"------------------------------------------------------------------------\n" +
		"\n" +
		"Error: Reference to undeclared resource\n" +
		"\n" +
		"  on main.tf line 73, in output \"random_string\":\n" +
		"  73:   value = random_string.example.result\n" +
		"\n" +
		"A managed resource \"random_string\" \"example\" has not been declared in the\n" +
		"root module.\n" +
		"\n" +
		"\n" +
		"Error: Missing required argument\n" +
		"\n" +
		"  on main.tf line 15, in resource \"aws_instance\" \"web\":\n" +
		"  15:   ami = \"\"\n" +
		"\n" +
		"The argument \"ami\" is required, but no definition was found.\n" +
		"\n" +
		"Operation failed: failed running terraform plan (exit 1)\x03"

	diags := ParseDiagnostics(log)
	if diags != nil {
		t.Fatalf("expected nil diagnostics for console-mode log, got %d", len(diags))
	}
}

func Test_PopulatePolicyCheckSummary(t *testing.T) {
	t.Parallel()

	const wantBody = "redirect target content"

	// Target server that serves the final content.
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Logf("target Received request for %s\n", r.URL.Path)
		w.Header().Set("Content-Type", "application/octet-stream")
		fmt.Fprint(w, wantBody)
	}))
	t.Cleanup(target.Close)

	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/runs/run-1/policy-checks" {
			w.Header().Set("Content-Type", "application/vnd.api+json")
			fmt.Fprint(w, `{"data":[{"id":"polchk-1","attributes":{"status":"hard_failed"}}]}`)
			return
		}
		if r.URL.Path == "/api/v2/policy-checks/polchk-1/output" {
			t.Logf("api Received request for %s\n", r.URL.Path)
			http.Redirect(w, r, target.URL+"/log.txt", http.StatusFound)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(api.Close)

	c, err := New(context.Background(), api.URL, "test-token", nil)
	if err != nil {
		t.Fatalf("creating client: %v", err)
	}

	result := &RunSummary{}

	ctx := context.Background()
	err = populatePolicyCheckSummary(ctx, c, "run-1", result)
	if err != nil {
		t.Fatalf("populatePolicyCheckSummary: %v", err)
	}

	if result.PolicyCheckLog != wantBody {
		t.Errorf("got %q, want %q", result.PolicyCheckLog, wantBody)
	}
}

func TestParseDiagnostics_MoreThanThreeHeaderLines(t *testing.T) {
	t.Parallel()

	log := "\x02Running plan in Terraform Enterprise...\n" +
		"Preparing the remote backend...\n" +
		"Terraform v1.10.0\n" +
		"on linux_amd64\n" +
		"Initializing plugins and modules...\n" +
		`{"@level":"info","@message":"Terraform 1.10.0","type":"version"}` + "\n" +
		`{"@level":"error","@message":"Error: Invalid resource","type":"diagnostic","diagnostic":{"severity":"error","summary":"Invalid resource","detail":"Bad config."}}` + "\n" +
		"Operation failed: failed running terraform plan (exit 1)\x03"

	diags := ParseDiagnostics(log)
	if len(diags) != 1 {
		t.Fatalf("expected 1 diagnostic with >3 header lines, got %d", len(diags))
	}
	if diags[0].Summary != "Invalid resource" {
		t.Errorf("got summary %q, want %q", diags[0].Summary, "Invalid resource")
	}
}

func TestFormatLog_StructuredJSONLines(t *testing.T) {
	t.Parallel()

	raw := "\x02Terraform v1.10.0\n" +
		"on linux_amd64\n" +
		`{"@level":"info","@message":"Terraform 1.10.0","type":"version","ui":"1.2"}` + "\n" +
		`{"@level":"info","@message":"null_resource.demo: Creating...","type":"apply_start"}` + "\n" +
		`{"@level":"info","@message":"Apply complete! Resources: 1 added, 0 changed, 0 destroyed.","type":"change_summary"}` + "\n" +
		"Done\x03"

	got := FormatLog(raw)
	if got == raw {
		t.Fatal("expected FormatLog to render structured JSON lines")
	}
	for _, want := range []string{
		"Terraform v1.10.0",
		"null_resource.demo: Creating...",
		"Apply complete! Resources: 1 added, 0 changed, 0 destroyed.",
		"Done",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatLog missing %q in:\n%s", want, got)
		}
	}
	for _, unwanted := range []string{"\x02", "\x03", `"@level"`, `"apply_start"`} {
		if strings.Contains(got, unwanted) {
			t.Errorf("FormatLog kept raw artifact %q in:\n%s", unwanted, got)
		}
	}
}

func TestClientFetchLog_HonorsContextAndOmitsAuth(t *testing.T) {
	t.Parallel()

	var gotAuth string
	logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		fmt.Fprint(w, "hello log")
	}))
	t.Cleanup(logSrv.Close)

	c, err := New(context.Background(), logSrv.URL, "secret-api-token", nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	got, err := c.FetchLog(context.Background(), logSrv.URL+"/signed/log")
	if err != nil {
		t.Fatalf("FetchLog: %v", err)
	}
	if got != "hello log" {
		t.Errorf("got %q, want %q", got, "hello log")
	}
	if gotAuth != "" {
		t.Errorf("expected no Authorization header on archivist log fetch, got %q", gotAuth)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.FetchLog(canceledCtx, logSrv.URL+"/signed/log"); err == nil {
		t.Fatal("expected error for canceled context")
	}
}

func TestNewRunSummary_ApplyErrorFetchesRunOnce(t *testing.T) {
	t.Parallel()

	logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"@level":"error","@message":"Error: apply boom","type":"diagnostic","diagnostic":{"severity":"error","summary":"apply boom","detail":"boom detail"}}`)
	}))
	t.Cleanup(logSrv.Close)

	runFetches := 0
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.api+json")
		switch r.URL.Path {
		case "/api/v2/runs/run-once":
			runFetches++
			fmt.Fprint(w, `{"data":{"id":"run-once","type":"runs","attributes":{"status":"errored"},"relationships":{"apply":{"data":{"id":"apply-1","type":"applies"}}}}}`)
		case "/api/v2/runs/run-once/plan":
			fmt.Fprint(w, `{"data":{"id":"plan-1","type":"plans","attributes":{"status":"finished"}}}`)
		case "/api/v2/runs/run-once/policy-checks":
			fmt.Fprint(w, `{"data":[]}`)
		case "/api/v2/runs/run-once/task-stages":
			fmt.Fprint(w, `{"data":[]}`)
		case "/api/v2/applies/apply-1":
			fmt.Fprintf(w, `{"data":{"id":"apply-1","type":"applies","attributes":{"status":"errored","log-read-url":%q}}}`, logSrv.URL)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(apiSrv.Close)

	c, err := New(context.Background(), apiSrv.URL, "test-token", nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	summary, err := NewRunSummary(context.Background(), c, "run-once")
	if err != nil {
		t.Fatalf("NewRunSummary: %v", err)
	}
	if runFetches != 1 {
		t.Errorf("expected GET /runs/run-once to be called once, got %d", runFetches)
	}
	if summary.Phase != "apply" || len(summary.Diagnostics) != 1 {
		t.Errorf("unexpected summary: %+v", summary)
	}
}

// detailsServer serves a run with two task stages, two policy checks, and
// per-path overrides. It records every request URI.
func detailsServer(t *testing.T, overrides map[string]http.HandlerFunc) (*Client, func() []string) {
	t.Helper()

	var (
		mu       sync.Mutex
		requests []string
	)
	bodies := map[string]string{
		"/api/v2/runs/run-d": `{"data":{"id":"run-d","type":"runs","attributes":{"status":"applied"},"relationships":{
			"created-by":{"data":{"id":"user-1","type":"users"}},
			"confirmed-by":{"data":{"id":"user-2","type":"users"}},
			"canceled-by":{"data":{"id":"user-3","type":"users"}}}},
			"included":[{"id":"user-1","type":"users","attributes":{"username":"alice"}}]}`,
		"/api/v2/users/user-2": `{"data":{"id":"user-2","type":"users","attributes":{"username":"bob"}}}`,
		"/api/v2/runs/run-d/policy-checks": `{"data":[
			{"id":"polchk-org","type":"policy-checks","attributes":{"status":"passed","scope":"organization"}},
			{"id":"polchk-ws","type":"policy-checks","attributes":{"status":"passed","scope":"workspace"}}]}`,
		"/api/v2/policy-checks/polchk-org/output": "org sentinel log",
		"/api/v2/policy-checks/polchk-ws/output":  "ws sentinel log",
		"/api/v2/runs/run-d/task-stages": `{"data":[
			{"id":"ts-2","type":"task-stages","attributes":{"stage":"pre_apply","status":"passed"},"relationships":{
				"task-results":{"data":[{"id":"taskrs-3","type":"task-results"}]}}},
			{"id":"ts-1","type":"task-stages","attributes":{"stage":"post_plan","status":"failed"},"relationships":{
				"policy-evaluations":{"data":[{"id":"poleval-1","type":"policy-evaluations"},{"id":"poleval-2","type":"policy-evaluations"}]},
				"task-results":{"data":[{"id":"taskrs-1","type":"task-results"},{"id":"taskrs-2","type":"task-results"}]}}}]}`,
		"/api/v2/policy-evaluations/poleval-1":                     `{"data":{"id":"poleval-1","type":"policy-evaluations","attributes":{"policy-kind":"sentinel"}}}`,
		"/api/v2/policy-evaluations/poleval-2":                     `{"data":{"id":"poleval-2","type":"policy-evaluations","attributes":{"policy-kind":"opa"}}}`,
		"/api/v2/policy-evaluations/poleval-1/policy-set-outcomes": `{"data":[{"id":"psout-1","type":"policy-set-outcomes","attributes":{"policy-set-name":"set-1"}}]}`,
		"/api/v2/policy-evaluations/poleval-2/policy-set-outcomes": `{"data":[{"id":"psout-2","type":"policy-set-outcomes","attributes":{"policy-set-name":"set-2"}}]}`,
		"/api/v2/task-results/taskrs-1":                            `{"data":{"id":"taskrs-1","type":"task-results","attributes":{"task-name":"task-1","status":"failed"}}}`,
		"/api/v2/task-results/taskrs-2":                            `{"data":{"id":"taskrs-2","type":"task-results","attributes":{"task-name":"task-2","status":"passed"}}}`,
		"/api/v2/task-results/taskrs-3":                            `{"data":{"id":"taskrs-3","type":"task-results","attributes":{"task-name":"task-3","status":"passed"}}}`,
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.URL.RequestURI())
		mu.Unlock()

		if h, ok := overrides[r.URL.Path]; ok {
			h(w, r)
			return
		}
		body, ok := bodies[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.api+json")
		if strings.HasSuffix(r.URL.Path, "/output") {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)

	c, err := New(context.Background(), srv.URL, "test-token", nil)
	require.NoError(t, err)
	return c, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(requests)
	}
}

func respondWith(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.api+json")
		fmt.Fprint(w, body)
	}
}

func taskNames(s *RunSummary) []string {
	var names []string
	for _, tr := range s.TaskResults {
		names = append(names, tr.TaskName)
	}
	return names
}

func policySetNames(s *RunSummary) []string {
	var names []string
	for _, pe := range s.PolicyEvaluations {
		names = append(names, pe.PolicySetName)
	}
	return names
}

func TestRunSummaryDetails_Actors(t *testing.T) {
	t.Parallel()

	c, requests := detailsServer(t, nil)
	summary, err := NewRunSummaryWithOptions(context.Background(), c, "run-d", SummaryOptions{IncludeDetails: true})
	require.NoError(t, err)

	// user-1 is side-loaded, user-2 needs a lookup, and the lookup of user-3 fails.
	require.Equal(t, &RunActors{CreatedBy: "alice", ConfirmedBy: "bob", CanceledBy: "user-3"}, summary.Actors)

	got := requests()
	assert.Contains(t, got, "/api/v2/runs/run-d?include=created_by")
	assert.Contains(t, got, "/api/v2/users/user-2")
	assert.NotContains(t, got, "/api/v2/users/user-1")
	for _, uri := range got {
		assert.NotContains(t, uri, "confirmed_by")
	}
}

func TestRunSummaryDetails_LoadsAllChecks(t *testing.T) {
	t.Parallel()

	c, _ := detailsServer(t, nil)
	summary, err := NewRunSummaryWithOptions(context.Background(), c, "run-d", SummaryOptions{IncludeDetails: true})
	require.NoError(t, err)

	assert.False(t, summary.Incomplete)
	assert.Empty(t, summary.Phase, "a passing check must not change the run phase")
	assert.Equal(t, []string{"task-1", "task-2", "task-3"}, taskNames(summary))
	assert.Equal(t, []string{"set-1", "set-2"}, policySetNames(summary))
	assert.Equal(t, []PolicyCheckResult{
		{Scope: "organization", Status: "passed", Log: "org sentinel log"},
		{Scope: "workspace", Status: "passed", Log: "ws sentinel log"},
	}, summary.PolicyChecks)
}

func TestRunSummaryDetails_ContinuesAfterItemErrors(t *testing.T) {
	t.Parallel()

	c, _ := detailsServer(t, map[string]http.HandlerFunc{
		"/api/v2/task-results/taskrs-1":                            http.NotFound,
		"/api/v2/policy-evaluations/poleval-1/policy-set-outcomes": http.NotFound,
		"/api/v2/policy-checks/polchk-org/output":                  http.NotFound,
	})
	summary, err := NewRunSummaryWithOptions(context.Background(), c, "run-d", SummaryOptions{IncludeDetails: true})
	require.NoError(t, err)

	assert.True(t, summary.Incomplete)
	assert.Equal(t, []string{"task-2", "task-3"}, taskNames(summary))
	assert.Equal(t, []string{"set-2"}, policySetNames(summary))
	assert.Equal(t, []PolicyCheckResult{
		{Scope: "organization", Status: "passed"},
		{Scope: "workspace", Status: "passed", Log: "ws sentinel log"},
	}, summary.PolicyChecks)
}

// erroredRun makes the base summary load the failed post_plan stage before the
// details are loaded.
func erroredRun() map[string]http.HandlerFunc {
	return map[string]http.HandlerFunc{
		"/api/v2/runs/run-d":               respondWith(`{"data":{"id":"run-d","type":"runs","attributes":{"status":"errored"}}}`),
		"/api/v2/runs/run-d/plan":          respondWith(`{"data":{"id":"plan-1","type":"plans","attributes":{"status":"finished"}}}`),
		"/api/v2/runs/run-d/policy-checks": respondWith(`{"data":[]}`),
	}
}

func TestRunSummaryDetails_ReloadsStagesAfterFailure(t *testing.T) {
	t.Parallel()

	c, _ := detailsServer(t, erroredRun())

	base, err := NewRunSummary(context.Background(), c, "run-d")
	require.NoError(t, err)
	assert.Equal(t, []string{"task-1", "task-2"}, taskNames(base))

	summary, err := NewRunSummaryWithOptions(context.Background(), c, "run-d", SummaryOptions{IncludeDetails: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"task-1", "task-2", "task-3"}, taskNames(summary))
	assert.Equal(t, []string{"set-1", "set-2"}, policySetNames(summary))
	assert.False(t, summary.Incomplete)
}

func TestRunSummaryDetails_KeepsFailedStageWhenListingFails(t *testing.T) {
	t.Parallel()

	var listings atomic.Int64
	overrides := erroredRun()
	stages := respondWith(`{"data":[{"id":"ts-1","type":"task-stages","attributes":{"stage":"post_plan","status":"failed"},
		"relationships":{"task-results":{"data":[{"id":"taskrs-1","type":"task-results"}]}}}]}`)
	overrides["/api/v2/runs/run-d/task-stages"] = func(w http.ResponseWriter, r *http.Request) {
		if listings.Add(1) > 1 {
			http.NotFound(w, r)
			return
		}
		stages(w, r)
	}

	c, _ := detailsServer(t, overrides)
	summary, err := NewRunSummaryWithOptions(context.Background(), c, "run-d", SummaryOptions{IncludeDetails: true})
	require.NoError(t, err)
	assert.Equal(t, []string{"task-1"}, taskNames(summary))
	assert.True(t, summary.Incomplete)
}

func TestRunSummaryDetails_FailedStageItemError(t *testing.T) {
	t.Parallel()

	overrides := erroredRun()
	overrides["/api/v2/task-results/taskrs-1"] = http.NotFound
	c, _ := detailsServer(t, overrides)

	// Without details, the lookup error is still fatal.
	_, err := NewRunSummary(context.Background(), c, "run-d")
	require.Error(t, err)

	summary, err := NewRunSummaryWithOptions(context.Background(), c, "run-d", SummaryOptions{IncludeDetails: true})
	require.NoError(t, err)
	assert.True(t, summary.Incomplete)
	assert.Equal(t, "post_plan", summary.Phase)
	assert.Equal(t, []string{"task-2", "task-3"}, taskNames(summary))
}

func TestRunSummaryDetails_FailedPolicyCheckOutputError(t *testing.T) {
	t.Parallel()

	overrides := erroredRun()
	overrides["/api/v2/runs/run-d/policy-checks"] = respondWith(`{"data":[{"id":"polchk-org","type":"policy-checks","attributes":{"status":"hard_failed","scope":"organization"}}]}`)
	overrides["/api/v2/policy-checks/polchk-org/output"] = http.NotFound
	c, _ := detailsServer(t, overrides)

	summary, err := NewRunSummaryWithOptions(context.Background(), c, "run-d", SummaryOptions{IncludeDetails: true})
	require.NoError(t, err)
	assert.True(t, summary.Incomplete)
	assert.Equal(t, "policy_check", summary.Phase)
	assert.Equal(t, []PolicyCheckResult{{Scope: "organization", Status: "hard_failed"}}, summary.PolicyChecks)
	assert.Equal(t, []string{"task-1", "task-2", "task-3"}, taskNames(summary))
}

func TestWrapPlanJSONError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		status      int
		unredacted  bool
		unavailable bool
		want        []string
		notWant     []string
	}{
		{"404 redacted", http.StatusNotFound, false, true, []string{"read-plan permissions"}, []string{"--unredacted"}},
		{"403 unredacted", http.StatusForbidden, true, true, []string{"without --unredacted"}, nil},
		{"422 redacted", http.StatusUnprocessableEntity, false, true, []string{">= 0.15.2", "--unredacted", ">= 0.12"}, nil},
		{"422 unredacted", http.StatusUnprocessableEntity, true, true, []string{">= 0.12"}, []string{"0.15.2", "--unredacted"}},
		{"401", http.StatusUnauthorized, false, false, []string{"401"}, nil},
		{"500", http.StatusInternalServerError, false, false, []string{"500"}, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := wrapPlanJSONError("plan-1", "json-output", tt.unredacted, &tfe.APIError{StatusCode: tt.status})
			for _, want := range tt.want {
				assert.ErrorContains(t, err, want)
			}
			for _, notWant := range tt.notWant {
				assert.NotContains(t, err.Error(), notWant)
			}

			// An unavailable plan must not expose the API error, because the CLI
			// would print generic text instead of the hint. Other errors must
			// expose it, because the CLI selects the exit code from it.
			var apiErr *tfe.APIError
			assert.Equal(t, tt.unavailable, errors.Is(err, ErrPlanJSONUnavailable))
			assert.Equal(t, !tt.unavailable, errors.As(err, &apiErr))
		})
	}
}
