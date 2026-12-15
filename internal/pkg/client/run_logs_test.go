// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	tfe "github.com/hashicorp/go-tfe/v2"
	"github.com/hashicorp/go-tfe/v2/api/models"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/logging"
)

const signedLogPath = "/v1/object/path-secret_1?X-Amz-Signature=query-secret"

func assertNoSignedURL(t *testing.T, text string) {
	t.Helper()
	for _, secret := range []string{"path-secret_1", "query-secret", "/v1/object/"} {
		assert.NotContains(t, text, secret)
	}
}

func TestFetchLog_ErrorsDoNotLeakSignedURL(t *testing.T) {
	t.Parallel()

	statusServer := func(status int) *httptest.Server {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		t.Cleanup(srv.Close)
		return srv
	}

	for _, tc := range []struct {
		status   int
		wantErr  error
		notReady bool
	}{
		{http.StatusUnauthorized, tfe.ErrUnauthorized, false},
		{http.StatusForbidden, tfe.ErrForbidden, false},
		{http.StatusNotFound, tfe.ErrNotFound, true},
	} {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			t.Parallel()
			srv := statusServer(tc.status)

			_, err := newTestClient(t).FetchLog(context.Background(), srv.URL+signedLogPath)
			require.ErrorIs(t, err, tc.wantErr)
			if tc.notReady {
				require.ErrorIs(t, err, ErrLogNotReady)
			} else {
				require.NotErrorIs(t, err, ErrLogNotReady)
			}
			assertNoSignedURL(t, err.Error())

			// The default HTTP client reports a status instead of an API error.
			var noClient *Client
			_, err = noClient.FetchLog(context.Background(), srv.URL+signedLogPath)
			require.Error(t, err)
			if tc.notReady {
				require.ErrorIs(t, err, ErrLogNotReady)
			} else {
				require.NotErrorIs(t, err, ErrLogNotReady)
			}
			assertNoSignedURL(t, err.Error())
		})
	}

	t.Run("timeout", func(t *testing.T) {
		t.Parallel()
		c := newTestClient(t)
		c.Adapter.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			<-req.Context().Done()
			return nil, req.Context().Err()
		})
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
		defer cancel()

		_, err := c.FetchLog(ctx, "https://archivist.terraform.io"+signedLogPath)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, ErrLogNotReady)
		assertNoSignedURL(t, err.Error())
	})

	t.Run("malformed URL", func(t *testing.T) {
		t.Parallel()
		_, err := newTestClient(t).FetchLog(context.Background(), "https://archivist.terraform.io:bad"+signedLogPath)
		require.Error(t, err)
		assertNoSignedURL(t, err.Error())
	})
}

func TestFetchLog_SizeLimit(t *testing.T) {
	t.Parallel()

	fetch := func(size int64) (string, error) {
		c := newTestClient(t)
		c.Adapter.Client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(io.LimitReader(repeatReader('x'), size)),
				Request:    req,
			}, nil
		})
		return c.FetchLog(context.Background(), "https://archivist.terraform.io"+signedLogPath)
	}

	log, err := fetch(maxLogBytes)
	require.NoError(t, err)
	require.Len(t, log, maxLogBytes)

	log, err = fetch(maxLogBytes + 1)
	require.ErrorContains(t, err, "log exceeds 32 MiB limit")
	require.Empty(t, log)
}

// repeatReader yields one byte forever.
type repeatReader byte

func (r repeatReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(r)
	}
	return len(p), nil
}

// logAPI serves one run. An empty apply or plan body returns 404 for that path.
type logAPI struct {
	noApply bool
	plan    string
	apply   string
}

func (a logAPI) client(t *testing.T) *Client {
	t.Helper()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/vnd.api+json")
		body := ""
		switch r.URL.Path {
		case "/api/v2/runs/run-1":
			body = `{"data":{"id":"run-1","type":"runs","attributes":{"status":"applying"},"relationships":{"apply":{"data":{"id":"apply-1","type":"applies"}}}}}`
			if a.noApply {
				body = `{"data":{"id":"run-1","type":"runs","attributes":{"status":"planning"}}}`
			}
		case "/api/v2/runs/run-1/plan":
			body = a.plan
		case "/api/v2/applies/apply-1":
			body = a.apply
		case "/logs/plan":
			body = "\x02plan text\x03"
		case "/logs/apply":
			body = "\x02apply text"
		}
		if body == "" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, strings.ReplaceAll(body, "{{host}}", srv.URL))
	}))
	t.Cleanup(srv.Close)

	c, err := New(context.Background(), srv.URL, "test-token", nil)
	require.NoError(t, err)
	return c
}

func phaseBody(kind, status, logURL string) string {
	return fmt.Sprintf(`{"data":{"id":"%s-1","type":"%s","attributes":{"status":%q,"log-read-url":%q}}}`, kind, kind, status, logURL)
}

func TestFetchRunLog(t *testing.T) {
	t.Parallel()

	plan := phaseBody("plans", "finished", "{{host}}/logs/plan")
	apply := func(status string) string { return phaseBody("applies", status, "{{host}}/logs/apply") }

	for name, tc := range map[string]struct {
		api          logAPI
		phase        LogPhase
		wantPhase    string
		wantLog      string
		wantComplete bool
		notReady     bool
	}{
		"plan":                          {api: logAPI{plan: plan}, phase: LogPhasePlan, wantPhase: "plan", wantLog: "plan text", wantComplete: true},
		"apply":                         {api: logAPI{apply: apply("running")}, phase: LogPhaseApply, wantPhase: "apply", wantLog: "apply text"},
		"auto selects started apply":    {api: logAPI{plan: plan, apply: apply("running")}, phase: LogPhaseAuto, wantPhase: "apply", wantLog: "apply text"},
		"empty phase is auto":           {api: logAPI{plan: plan, apply: apply("finished")}, wantPhase: "apply", wantLog: "apply text", wantComplete: true},
		"auto skips queued apply":       {api: logAPI{plan: plan, apply: apply("queued")}, phase: LogPhaseAuto, wantPhase: "plan", wantLog: "plan text", wantComplete: true},
		"auto without apply":            {api: logAPI{noApply: true, plan: plan}, phase: LogPhaseAuto, wantPhase: "plan", wantLog: "plan text", wantComplete: true},
		"apply relationship missing":    {api: logAPI{noApply: true}, phase: LogPhaseApply, notReady: true},
		"apply log URL empty":           {api: logAPI{apply: phaseBody("applies", "pending", "")}, phase: LogPhaseApply, notReady: true},
		"plan log URL empty":            {api: logAPI{plan: phaseBody("plans", "pending", "")}, phase: LogPhasePlan, notReady: true},
		"plan data missing":             {api: logAPI{plan: `{"data":null}`}, phase: LogPhasePlan, notReady: true},
		"log object not yet in archive": {api: logAPI{plan: phaseBody("plans", "running", "{{host}}/logs/missing")}, phase: LogPhasePlan, notReady: true},
		"apply object not yet archived": {api: logAPI{apply: phaseBody("applies", "running", "{{host}}/logs/missing")}, phase: LogPhaseAuto, notReady: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := tc.api.client(t).FetchRunLog(context.Background(), "run-1", tc.phase)
			if tc.notReady {
				require.ErrorIs(t, err, ErrLogNotReady)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantPhase, got.Phase)
			assert.Equal(t, tc.wantLog, got.Raw)
			assert.Equal(t, tc.wantLog, got.Formatted)
			assert.Equal(t, tc.wantComplete, got.Complete)
		})
	}

	t.Run("missing run is fatal", func(t *testing.T) {
		t.Parallel()
		_, err := logAPI{}.client(t).FetchRunLog(context.Background(), "run-missing", LogPhaseAuto)
		require.Error(t, err)
		require.NotErrorIs(t, err, ErrLogNotReady)
	})

	t.Run("unsupported phase", func(t *testing.T) {
		t.Parallel()
		_, err := logAPI{}.client(t).FetchRunLog(context.Background(), "run-1", "bogus")
		require.ErrorContains(t, err, "unsupported log phase")
	})

	t.Run("auto logs the fallback after an apply lookup error", func(t *testing.T) {
		t.Parallel()
		var logs bytes.Buffer
		ctx := logging.WithLogger(context.Background(), hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: &logs}))
		got, err := logAPI{plan: plan}.client(t).FetchRunLog(ctx, "run-1", LogPhaseAuto)
		require.NoError(t, err)
		assert.Equal(t, "plan", got.Phase)
		assert.Contains(t, logs.String(), "falling back to plan log")
		assert.Contains(t, logs.String(), "apply-1")
	})
}

func TestHasStartedApply(t *testing.T) {
	t.Parallel()

	assert.False(t, hasStartedApply(nil))
	for status, want := range map[models.Applies_attributes_status]bool{
		models.CREATED_APPLIES_ATTRIBUTES_STATUS:      false,
		models.PENDING_APPLIES_ATTRIBUTES_STATUS:      false,
		models.QUEUED_APPLIES_ATTRIBUTES_STATUS:       false,
		models.AGENT_QUEUED_APPLIES_ATTRIBUTES_STATUS: false,
		models.UNREACHABLE_APPLIES_ATTRIBUTES_STATUS:  false,
		models.RUNNING_APPLIES_ATTRIBUTES_STATUS:      true,
		models.ERRORED_APPLIES_ATTRIBUTES_STATUS:      true,
		models.CANCELED_APPLIES_ATTRIBUTES_STATUS:     true,
		models.FINISHED_APPLIES_ATTRIBUTES_STATUS:     true,
	} {
		assert.Equal(t, want, hasStartedApply(&status), status.String())
	}
}

func TestFormatLog_PreservesForeignJSONLines(t *testing.T) {
	t.Parallel()

	for _, line := range []string{
		`{"type":"service_account","project_id":"demo"}`,
		`  {"type":"diagnostic"}`,
		`{"@level":"info","custom":"value"}`,
		`{"plain":"object"}`,
	} {
		assert.Equal(t, "before\n"+line+"\nafter", FormatLog("before\n"+line+"\nafter"))
	}
}

func TestPopulateLogDiagnostics_RawLog(t *testing.T) {
	t.Parallel()

	const (
		warning = `{"@level":"warn","@message":"Warning: old","type":"diagnostic","diagnostic":{"severity":"warning","summary":"old"}}`
		failure = `{"@level":"error","@message":"Error: boom","type":"diagnostic","diagnostic":{"severity":"error","summary":"boom"}}`
	)

	for name, tc := range map[string]struct {
		log, wantRaw string
		wantDiags    int
	}{
		"warning keeps plain-text error": {warning + "\nfatal: exit 1", "Warning: old\nfatal: exit 1", 1},
		"error diagnostic is enough":     {warning + "\n" + failure, "", 2},
		"no diagnostics":                 {"fatal: exit 1", "fatal: exit 1", 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				fmt.Fprint(w, tc.log)
			}))
			t.Cleanup(srv.Close)

			result := &RunSummary{}
			require.NoError(t, populateLogDiagnostics(context.Background(), newTestClient(t), result, srv.URL))
			assert.Len(t, result.Diagnostics, tc.wantDiags)
			assert.Equal(t, tc.wantRaw, result.RawLog)
		})
	}
}

func TestRunAppURL(t *testing.T) {
	t.Parallel()

	var noClient *Client
	assert.Empty(t, noClient.RunAppURL("org", "ws", "run-1"))
	assert.Empty(t, (&Client{}).RunAppURL("org", "ws", "run-1"))

	c := &Client{BaseURL: &url.URL{Scheme: "http", Host: "tfe.local:8080"}}
	assert.Equal(t, "http://tfe.local:8080/app/org/workspaces/ws/runs/run-1", c.RunAppURL("org", "ws", "run-1"))

	c = &Client{BaseURL: &url.URL{Host: "tfe.local"}}
	assert.Equal(t, "https://tfe.local/app/org/workspaces/ws/runs/run-1", c.RunAppURL("org", "ws", "run-1"))
}

func TestSanitizeLogURL(t *testing.T) {
	t.Parallel()

	assert.Empty(t, sanitizeLogURL(nil))
	for raw, want := range map[string]string{
		"https://archivist.terraform.io/v1/object/tok":                 "https://archivist.terraform.io/(redacted)",
		"https://archivist.terraform.io/other/tok?a=b#frag":            "https://archivist.terraform.io/(redacted)",
		"https://ARCHIVIST.terraform.io:443/tok":                       "https://ARCHIVIST.terraform.io:443/(redacted)",
		"https://eu.archivist.terraform.io/tok":                        "https://eu.archivist.terraform.io/(redacted)",
		"https://tfe.local/_archivist/v1/object/tok-1":                 "https://tfe.local/(redacted)",
		"https://tfe.local/_archivist/tok?token=x":                     "https://tfe.local/(redacted)",
		"https://cdn.local/v1/object/tok_1":                            "https://cdn.local/(redacted)",
		"https://acct.blob.core.windows.net/logs/plan.log?sv=1&sig=x":  "https://acct.blob.core.windows.net/logs/plan.log?(redacted)",
		"https://s3.amazonaws.com/b/k?X-Amz-Signature=x":               "https://s3.amazonaws.com/b/k?(redacted)",
		"https://app.terraform.io/api/v2/runs/run-1?include=workspace": "https://app.terraform.io/api/v2/runs/run-1?include=workspace",
		"https://notarchivist.terraform.io/api":                        "https://notarchivist.terraform.io/api",
	} {
		u, err := url.Parse(raw)
		require.NoError(t, err)
		assert.Equal(t, want, sanitizeLogURL(u), raw)
	}
}
