// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/hashicorp/go-hclog"
	"github.com/stretchr/testify/require"

	"github.com/hashicorp/tfctl-cli/internal/pkg/logging"
)

// TestRetryServerErrors verifies that 5xx responses are retried when
// RetryServerErrors is enabled in the tfe.Config.
func TestRetryServerErrors(t *testing.T) {
	t.Parallel()

	var attempts int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&attempts, 1)
		if n < 3 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`ok`))
	}))
	t.Cleanup(srv.Close)

	c, err := New(context.Background(), srv.URL, "test-token", nil)
	require.NoError(t, err)

	resp, err := c.TFE.GetStream(context.Background(), "/test", nil)
	require.NoError(t, err)
	resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.GreaterOrEqual(t, atomic.LoadInt64(&attempts), int64(3))
}

// TestRetryRateLimited verifies that 429 responses are retried when
// RetryRateLimited is enabled in the tfe.Config.
func TestRetryRateLimited(t *testing.T) {
	t.Parallel()

	var attempts int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&attempts, 1)
		if n < 3 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`ok`))
	}))
	t.Cleanup(srv.Close)

	c, err := New(context.Background(), srv.URL, "test-token", nil)
	require.NoError(t, err)

	resp, err := c.TFE.GetStream(context.Background(), "/test", nil)
	require.NoError(t, err)
	resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.GreaterOrEqual(t, atomic.LoadInt64(&attempts), int64(3))
}

// TestRetryLogHook verifies that the RetryHook is invoked on each retry,
// producing debug-level log output that does not contain the signed URL.
func TestRetryLogHook(t *testing.T) {
	t.Parallel()

	var attempts int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&attempts, 1)
		if n < 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`ok`))
	}))
	t.Cleanup(srv.Close)

	var logs bytes.Buffer
	ctx := logging.WithLogger(context.Background(), hclog.New(&hclog.LoggerOptions{Level: hclog.Debug, Output: &logs}))
	c, err := New(ctx, srv.URL, "test-token", nil)
	require.NoError(t, err)

	log, err := c.FetchLog(ctx, srv.URL+signedLogPath)
	require.NoError(t, err)
	require.Equal(t, "ok", log)
	require.GreaterOrEqual(t, atomic.LoadInt64(&attempts), int64(2))
	require.Contains(t, logs.String(), "Retrying API request")
	require.Contains(t, logs.String(), srv.URL+"/(redacted)")
	assertNoSignedURL(t, logs.String())
}

// TestRetryInternalServerError verifies that 500 responses are retried.
func TestRetryInternalServerError(t *testing.T) {
	t.Parallel()

	var attempts int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&attempts, 1)
		if n < 3 {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`ok`))
	}))
	t.Cleanup(srv.Close)

	c, err := New(context.Background(), srv.URL, "test-token", nil)
	require.NoError(t, err)

	resp, err := c.TFE.GetStream(context.Background(), "/test", nil)
	require.NoError(t, err)
	resp.Body.Close()

	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.GreaterOrEqual(t, atomic.LoadInt64(&attempts), int64(3))
}
