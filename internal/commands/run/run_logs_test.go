// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package run

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/client"
	"github.com/hashicorp/tfctl-cli/internal/pkg/cmd"
	"github.com/hashicorp/tfctl-cli/internal/pkg/format"
	"github.com/hashicorp/tfctl-cli/internal/pkg/iostreams"
	"github.com/hashicorp/tfctl-cli/internal/pkg/logging"
	"github.com/hashicorp/tfctl-cli/internal/pkg/profile"
	"github.com/hashicorp/tfctl-cli/internal/pkg/redact"
)

func TestRunLogs_PlanFormattedByDefault(t *testing.T) {
	t.Parallel()

	logURL := logHandler(t, "\x02Terraform v1.10.0\n"+
		"on linux_amd64\n"+
		`{"@level":"info","@message":"Plan: 1 to add, 0 to change, 0 to destroy.","type":"change_summary"}`+"\n\x03")

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-1": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "run-1", "type": "runs",
					"attributes": map[string]any{"status": "planned"},
				},
			})
		},
		"GET /api/v2/runs/run-1/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-1", "type": "plans",
					"attributes": map[string]any{
						"status":       "finished",
						"log-read-url": logURL,
					},
				},
			})
		},
	})

	io := iostreams.Test()
	out := format.New(io)
	err := runLogs(context.Background(), &LogsOpts{
		IO:     io,
		Output: out,
		Client: c,
		ID:     "run-1",
	})
	require.NoError(t, err)
	assert.Contains(t, io.Output.String(), "Plan: 1 to add, 0 to change, 0 to destroy.")
	assert.NotContains(t, io.Output.String(), `"change_summary"`)
}

func TestRunLogs_RawFlagPreservesJSONLines(t *testing.T) {
	t.Parallel()

	logURL := logHandler(t, "\x02"+`{"@level":"info","@message":"Plan: 1 to add","type":"change_summary"}`+"\x03")

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-1/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-1", "type": "plans",
					"attributes": map[string]any{
						"status":       "finished",
						"log-read-url": logURL,
					},
				},
			})
		},
	})

	io := iostreams.Test()
	out := format.New(io)
	err := runLogs(context.Background(), &LogsOpts{
		IO:     io,
		Output: out,
		Client: c,
		ID:     "run-1",
		Plan:   true,
		Raw:    true,
	})
	require.NoError(t, err)
	assert.Contains(t, io.Output.String(), `"type":"change_summary"`)
	assert.NotContains(t, io.Output.String(), "\x02")
}

func TestRunLogs_ApplyPhaseAndRedaction(t *testing.T) {
	t.Parallel()

	awsKey := "AKIAIOSFODNN7EXAMPLE"
	logURL := logHandler(t, "\x02Apply complete! Key="+awsKey+"\x03")

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-2": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "run-2", "type": "runs",
					"attributes":    map[string]any{"status": "applied"},
					"relationships": map[string]any{"apply": map[string]any{"data": map[string]any{"id": "apply-2", "type": "applies"}}},
				},
			})
		},
		"GET /api/v2/applies/apply-2": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "apply-2", "type": "applies",
					"attributes": map[string]any{
						"status":       "finished",
						"log-read-url": logURL,
					},
				},
			})
		},
	})

	io := iostreams.Test()
	out := format.New(io)
	out.SetRedactor(redact.New(redact.ModeStrict))
	out.SetFormat(format.JSON)

	err := runLogs(context.Background(), &LogsOpts{
		IO:     io,
		Output: out,
		Client: c,
		ID:     "run-2",
		Apply:  true,
	})
	require.NoError(t, err)

	var payload map[string]any
	require.NoError(t, json.Unmarshal(io.Output.Bytes(), &payload))
	assert.Equal(t, "apply", payload["phase"])
	assert.NotContains(t, io.Output.String(), awsKey)
	assert.Contains(t, io.Output.String(), redact.Placeholder)
}

func TestRunLogs_RejectsBothPlanAndApply(t *testing.T) {
	t.Parallel()

	io := iostreams.Test()
	err := runLogs(context.Background(), &LogsOpts{
		IO:     io,
		Output: format.New(io),
		ID:     "run-1",
		Plan:   true,
		Apply:  true,
	})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cannot specify both --plan and --apply")
}

func TestRunLogs_FollowStreamsUntilComplete(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	logSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := calls.Add(1)
		if n == 1 {
			fmt.Fprint(w, "\x02Line 1\n")
			return
		}
		fmt.Fprint(w, "\x02Line 1\nLine 2\n\x03")
	}))
	t.Cleanup(logSrv.Close)

	c := testAPI(t, routeMap{
		"GET /api/v2/runs/run-follow/plan": func(w http.ResponseWriter, _ *http.Request) {
			status := "running"
			if calls.Load() >= 1 {
				status = "finished"
			}
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-f", "type": "plans",
					"attributes": map[string]any{
						"status":       status,
						"log-read-url": logSrv.URL,
					},
				},
			})
		},
	})

	io := iostreams.Test()
	err := runLogs(context.Background(), &LogsOpts{
		IO:           io,
		Output:       format.New(io),
		Client:       c,
		ID:           "run-follow",
		Plan:         true,
		Follow:       true,
		PollInterval: 5 * time.Millisecond,
	})
	require.NoError(t, err)
	assert.Equal(t, "Line 1\nLine 2\n", io.Output.String())
}

func TestNewCmdRunLogs_CommandWiring(t *testing.T) {
	t.Parallel()

	logURL := logHandler(t, "\x02hello workspace log\x03")

	srv := httptest.NewServer(routeMap{
		"GET /api/v2/organizations/my-org/workspaces/my-ws": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "ws-1", "type": "workspaces",
					"relationships": map[string]any{
						"current-run": map[string]any{
							"data": map[string]any{"id": "run-latest", "type": "runs"},
						},
					},
				},
			})
		},
		"GET /api/v2/runs/run-latest/plan": func(w http.ResponseWriter, _ *http.Request) {
			jsonapi(w, map[string]any{
				"data": map[string]any{
					"id": "plan-latest", "type": "plans",
					"attributes": map[string]any{"status": "finished", "log-read-url": logURL},
				},
			})
		},
	})
	t.Cleanup(srv.Close)

	io := iostreams.Test()
	p := profile.TestProfile(t)
	p.Hostname = srv.URL
	p.DefaultOrganization = "my-org"
	inv := &cmd.Invocation{
		IO:          io,
		Output:      format.New(io),
		ShutdownCtx: context.Background(),
		Profile:     p,
	}

	c := NewCmdRunLogs(inv)
	root := &cmd.Command{Name: "tfctl"}
	cmd.ConfigureRootCommand(inv, root)
	root.AddChild(c)

	code := c.Run([]string{"my-ws", "--plan"}, inv)
	require.Equal(t, 0, code, "stderr: %s", io.Error.String())
	assert.Contains(t, io.Output.String(), "hello workspace log")
}

// recordingIO records each stdout write, so that a test can assert what each
// poll emitted. It can also report color support, which iostreams.Testing
// cannot.
type recordingIO struct {
	*iostreams.Testing
	color  bool
	writes []string
}

func newRecordingIO() *recordingIO { return &recordingIO{Testing: iostreams.Test()} }

func (r *recordingIO) ColorEnabled() bool { return r.color }
func (r *recordingIO) Out() io.Writer     { return r }
func (r *recordingIO) Write(p []byte) (int, error) {
	r.writes = append(r.writes, string(p))
	return r.Output.Write(p)
}

// logSequence serves one entry per request and then repeats the last entry. An
// empty entry is served as HTTP 404.
func logSequence(t *testing.T, logs ...string) string {
	t.Helper()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		content := logs[min(int(calls.Add(1)), len(logs))-1]
		if content == "" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		fmt.Fprint(w, content)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func phaseHandler(kind, status string, logURL any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		jsonapi(w, map[string]any{"data": map[string]any{
			"id": kind + "-1", "type": kind,
			"attributes": map[string]any{"status": status, "log-read-url": logURL},
		}})
	}
}

func runHandler(status string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		jsonapi(w, map[string]any{"data": map[string]any{
			"id": "run-1", "type": "runs",
			"attributes": map[string]any{"status": status},
			"relationships": map[string]any{
				"apply": map[string]any{"data": map[string]any{"id": "apply-1", "type": "applies"}},
			},
		}})
	}
}

func followOpts(streams iostreams.IOStreams, c *client.Client) *LogsOpts {
	return &LogsOpts{
		IO:           streams,
		Output:       format.New(streams),
		Client:       c,
		ID:           "run-1",
		Plan:         true,
		Follow:       true,
		PollInterval: time.Millisecond,
	}
}

func TestRunLogs_FollowChunks(t *testing.T) {
	t.Parallel()

	const (
		begin  = "-----BEGIN RSA PRIVATE KEY-----\n"
		end    = "-----END RSA PRIVATE KEY-----\n"
		awsKey = "AKIAIOSFODNN7EXAMPLE"
	)

	cases := map[string]struct {
		logs   []string
		raw    bool
		redact redact.Mode
		want   []string
	}{
		"partial text line": {
			logs: []string{"\x02one\ntw", "\x02one\ntwo\nthr", "\x02one\ntwo\nthree\x03"},
			want: []string{"one\n", "two\n", "three\n"},
		},
		"partial JSON line": {
			logs: []string{
				"\x02" + `{"@level":"info","@mess`,
				"\x02" + `{"@level":"info","@message":"hello","type":"log"}` + "\n\x03",
			},
			want: []string{"hello\n"},
		},
		"JSON line that renders to nothing does not add a blank line": {
			logs: []string{
				"\x02a\n" + `{"@level":"info","@message":"","type":"log"}` + "\n",
				"\x02a\n" + `{"@level":"info","@message":"","type":"log"}` + "\nb\n\x03",
			},
			want: []string{"a\n", "b\n"},
		},
		"blank lines at a poll boundary are kept": {
			logs: []string{"\x02a\n\n", "\x02a\n\n\nb\n\x03"},
			want: []string{"a\n\n", "\nb\n"},
		},
		"short response does not repeat output": {
			logs: []string{"\x02a\nb\n", "\x02a\n", "\x02a\nb\nc\n\x03"},
			want: []string{"a\nb\n", "c\n"},
		},
		"private key split across polls": {
			logs: []string{
				"\x02before\n" + begin + "BODYONE\n",
				"\x02before\n" + begin + "BODYONE\nBODYTWO\n" + end + "after\nlast\n\x03",
			},
			want: []string{"before\n", redact.Placeholder + "\nafter\nlast\n"},
		},
		"private key split across polls with color codes in the marker": {
			logs: []string{
				"\x02before\n-----BEGIN RSA \x1b[1mPRIVATE KEY-----\nBODYONE\n",
				"\x02before\n-----BEGIN RSA \x1b[1mPRIVATE KEY-----\nBODYONE\n" + end + "after\n\x03",
			},
			want: []string{"before\n", redact.Placeholder + "\nafter\n"},
		},
		"second private key is open": {
			logs: []string{
				"\x02" + begin + "BODYONE\n" + end + "mid\n" + begin + "BODYTWO\n",
				"\x02" + begin + "BODYONE\n" + end + "mid\n" + begin + "BODYTWO\n" + end + "after\n\x03",
			},
			want: []string{redact.Placeholder + "\nmid\n", redact.Placeholder + "\nafter\n"},
		},
		"truncated private key at completion": {
			logs: []string{"\x02before\n" + begin + "BODYONE\n", "\x02before\n" + begin + "BODYONE\nBODY\x03"},
			want: []string{"before\n", redact.Placeholder + "\n"},
		},
		"token with redaction": {
			logs: []string{"\x02key=AKIAIOSF", "\x02key=" + awsKey + "\nnext\n\x03"},
			want: []string{"key=" + redact.Placeholder + "\nnext\n"},
		},
		"no redaction": {
			logs:   []string{"\x02key=" + awsKey + "\n" + begin, "\x02key=" + awsKey + "\n" + begin + "BODY\n" + end + "\x03"},
			redact: redact.ModeOff,
			want:   []string{"key=" + awsKey + "\n", begin + "BODY\n" + end},
		},
		"raw keeps JSON and color codes": {
			logs: []string{"\x02" + `{"@message":"x"}` + "\n", "\x02" + `{"@message":"x"}` + "\n\x1b[1mbold\x1b[0m\n\x03"},
			raw:  true,
			want: []string{`{"@message":"x"}` + "\n", "\x1b[1mbold\x1b[0m\n"},
		},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			streams := newRecordingIO()
			opts := followOpts(streams, testAPI(t, routeMap{
				"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "running", logSequence(t, tc.logs...)),
			}))
			opts.Raw = tc.raw
			opts.Output.SetRedactor(redact.New(tc.redact))

			require.NoError(t, runLogs(context.Background(), opts))
			assert.Equal(t, tc.want, streams.writes)
		})
	}
}

func TestRunLogs_FollowAutoPinsPhase(t *testing.T) {
	t.Parallel()

	planURL := logSequence(t, "\x02plan 1\n", "\x02plan 1\nplan 2\n\x03")
	applyURL := logHandler(t, "\x02apply 1\napply 2\n\x03")

	var applyCalls atomic.Int32
	streams := newRecordingIO()
	opts := followOpts(streams, testAPI(t, routeMap{
		"GET /api/v2/runs/run-1":      runHandler("applying"),
		"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "running", planURL),
		"GET /api/v2/applies/apply-1": func(w http.ResponseWriter, r *http.Request) {
			status := "running"
			if applyCalls.Add(1) == 1 {
				status = "pending"
			}
			phaseHandler("applies", status, applyURL)(w, r)
		},
	}))
	opts.Plan = false

	require.NoError(t, runLogs(context.Background(), opts))
	assert.Equal(t, "plan 1\nplan 2\n", streams.Output.String())
}

func TestRunLogs_FollowRetriesUntilLogIsReady(t *testing.T) {
	t.Parallel()

	logURL := logSequence(t, "", "\x02ready\n\x03")
	var planCalls atomic.Int32
	streams := newRecordingIO()
	opts := followOpts(streams, testAPI(t, routeMap{
		"GET /api/v2/runs/run-1": runHandler("planning"),
		"GET /api/v2/runs/run-1/plan": func(w http.ResponseWriter, r *http.Request) {
			var u any
			if planCalls.Add(1) > 1 {
				u = logURL
			}
			phaseHandler("plans", "running", u)(w, r)
		},
	}))

	logs := &strings.Builder{}
	ctx := logging.WithLogger(context.Background(), hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: logs}))
	require.NoError(t, runLogs(ctx, opts))
	assert.Equal(t, "ready\n", streams.Output.String())
	assert.Equal(t, int32(3), planCalls.Load())
	assert.Contains(t, logs.String(), "run log is not ready")
	assert.NotContains(t, logs.String(), logURL)
	assert.NotContains(t, logs.String(), "ready\\n")
}

func TestRunLogs_FollowStopsWhenRunEndsWithoutLog(t *testing.T) {
	t.Parallel()

	opts := followOpts(iostreams.Test(), testAPI(t, routeMap{
		"GET /api/v2/runs/run-1":      runHandler("planned_and_finished"),
		"GET /api/v2/applies/apply-1": phaseHandler("applies", "unreachable", nil),
	}))
	opts.Plan, opts.Apply = false, true
	opts.Timeout = 10 * time.Second

	err := runLogs(context.Background(), opts)
	require.ErrorIs(t, err, client.ErrLogNotReady)
	assert.Contains(t, err.Error(), "planned_and_finished")
}

// A log can become available between the failed fetch and the status check.
func TestRunLogs_FollowFetchesAgainAfterRunEnds(t *testing.T) {
	t.Parallel()

	streams := iostreams.Test()
	opts := followOpts(streams, testAPI(t, routeMap{
		"GET /api/v2/runs/run-1":      runHandler("errored"),
		"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "errored", logSequence(t, "", "\x02late\n\x03")),
	}))

	require.NoError(t, runLogs(context.Background(), opts))
	assert.Equal(t, "late\n", streams.Output.String())
}

func TestRunLogs_FollowFatalErrors(t *testing.T) {
	t.Parallel()

	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(http.StatusText(code), func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			opts := followOpts(iostreams.Test(), testAPI(t, routeMap{
				"GET /api/v2/runs/run-1": func(w http.ResponseWriter, _ *http.Request) {
					calls.Add(1)
					w.WriteHeader(code)
				},
			}))
			opts.Plan = false
			opts.Timeout = 10 * time.Second

			err := runLogs(context.Background(), opts)
			require.Error(t, err)
			require.NotErrorIs(t, err, errFollowTimeout)
			assert.Equal(t, int32(1), calls.Load())
		})
	}
}

func TestRunLogs_FollowJSONEmitsOneDocument(t *testing.T) {
	t.Parallel()

	streams := newRecordingIO()
	opts := followOpts(streams, testAPI(t, routeMap{
		"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "running", logSequence(t, "\x02a\n", "\x02a\nb\n\x03")),
	}))
	opts.Output.SetFormat(format.JSON)

	require.NoError(t, runLogs(context.Background(), opts))

	dec := json.NewDecoder(strings.NewReader(streams.Output.String()))
	var payload map[string]any
	require.NoError(t, dec.Decode(&payload))
	assert.Equal(t, "a\nb", payload["log"])
	assert.ErrorIs(t, dec.Decode(&payload), io.EOF)
}

// blockingLog returns a signed log URL whose response never completes, and a
// channel that receives a value for each request.
func blockingLog(t *testing.T) (string, <-chan struct{}) {
	t.Helper()
	started := make(chan struct{}, 10)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		started <- struct{}{}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/_archivist/log?sig=SIGNEDSECRET", started
}

func TestRunLogs_FollowTimeout(t *testing.T) {
	t.Parallel()

	blocked, _ := blockingLog(t)
	for name, logURL := range map[string]string{
		"during a fetch": blocked,
		"between polls":  logHandler(t, "\x02still running\n") + "/?sig=SIGNEDSECRET",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			opts := followOpts(iostreams.Test(), testAPI(t, routeMap{
				"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "running", logURL),
			}))
			opts.Timeout = 200 * time.Millisecond
			opts.PollInterval = time.Minute

			err := runLogs(context.Background(), opts)
			require.ErrorIs(t, err, errFollowTimeout)
			assert.Equal(t, "--follow timeout exceeded after 200ms", err.Error())
		})
	}
}

func TestRunLogs_FollowCancelKeepsContextCanceled(t *testing.T) {
	t.Parallel()

	t.Run("during a fetch", func(t *testing.T) {
		t.Parallel()
		logURL, started := blockingLog(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-started
			cancel()
		}()
		opts := followOpts(iostreams.Test(), testAPI(t, routeMap{
			"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "running", logURL),
		}))
		opts.Timeout = time.Minute

		err := runLogs(ctx, opts)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotContains(t, err.Error(), "SIGNEDSECRET")
	})

	t.Run("between polls", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		opts := followOpts(cancelOnWrite{iostreams.Test(), cancel}, testAPI(t, routeMap{
			"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "running", logHandler(t, "\x02a\n")),
		}))
		opts.Timeout = time.Minute
		opts.PollInterval = time.Minute

		require.ErrorIs(t, runLogs(ctx, opts), context.Canceled)
	})
}

// cancelOnWrite cancels a context on the first stdout write.
type cancelOnWrite struct {
	*iostreams.Testing
	cancel context.CancelFunc
}

func (c cancelOnWrite) Out() io.Writer { return c }
func (c cancelOnWrite) Write(p []byte) (int, error) {
	c.cancel()
	return len(p), nil
}

type failingIO struct{ *iostreams.Testing }

var errBrokenPipe = errors.New("broken pipe")

func (f failingIO) Out() io.Writer            { return f }
func (f failingIO) Write([]byte) (int, error) { return 0, errBrokenPipe }

func TestRunLogs_FollowStopsOnWriteError(t *testing.T) {
	t.Parallel()

	opts := followOpts(failingIO{iostreams.Test()}, testAPI(t, routeMap{
		"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "running", logHandler(t, "\x02a\n")),
	}))
	opts.Timeout = 10 * time.Second
	require.ErrorIs(t, runLogs(context.Background(), opts), errBrokenPipe)
}

func TestRunLogs_TimeoutValidation(t *testing.T) {
	t.Parallel()

	streams := iostreams.Test()
	base := LogsOpts{IO: streams, Output: format.New(streams), ID: "run-1"}

	noFollow := base
	noFollow.Timeout = time.Minute
	require.EqualError(t, runLogs(context.Background(), &noFollow), "--timeout requires --follow")

	negative := base
	negative.Follow = true
	negative.Timeout = -time.Minute
	require.EqualError(t, runLogs(context.Background(), &negative), "--timeout must not be negative")
}

func TestRunLogs_ANSI(t *testing.T) {
	t.Parallel()

	const colored = "\x1b[1mbold\x1b[0m\n"
	cases := map[string]struct {
		color, raw bool
		want       string
	}{
		"no color strips formatted":  {want: "bold\n"},
		"color keeps formatted":      {color: true, want: colored},
		"no color keeps raw":         {raw: true, want: colored},
		"color keeps raw with color": {color: true, raw: true, want: colored},
	}
	for name, tc := range cases {
		for _, follow := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s follow=%t", name, follow), func(t *testing.T) {
				t.Parallel()
				streams := newRecordingIO()
				streams.color = tc.color
				opts := followOpts(streams, testAPI(t, routeMap{
					"GET /api/v2/runs/run-1/plan": phaseHandler("plans", "finished", logHandler(t, "\x02"+colored+"\x03")),
				}))
				opts.Follow = follow
				opts.Raw = tc.raw

				require.NoError(t, runLogs(context.Background(), opts))
				assert.Equal(t, tc.want, streams.Output.String())
			})
		}
	}
}

func TestLogsDisplayer_TrimsOneTrailingNewline(t *testing.T) {
	t.Parallel()

	d := newLogsDisplayer(&client.RunLog{Raw: "a\n\n"}, true, false)
	assert.Equal(t, "a\n", d.StringPayload(format.Pretty))
}

func TestLogsDisplayer_MarkdownFence(t *testing.T) {
	t.Parallel()

	cases := map[string]struct{ log, want string }{
		"plain":            {log: "a `b`", want: "```text\na `b`\n```"},
		"embedded fence":   {log: "```hcl\nx\n```", want: "````text\n```hcl\nx\n```\n````"},
		"longer embedding": {log: "`````", want: "``````text\n`````\n``````"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newLogsDisplayer(&client.RunLog{Formatted: tc.log}, false, false)
			assert.Equal(t, tc.want, d.StringPayload(format.Markdown))
		})
	}
}
