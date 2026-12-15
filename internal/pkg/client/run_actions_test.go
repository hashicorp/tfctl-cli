// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package client

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	tfe "github.com/hashicorp/go-tfe/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExecuteRunAction_RejectsInvalidRunID(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"empty":          "",
		"blank":          "  ",
		"fragment":       "run-1#f",
		"query":          "run-1?x=1",
		"path traversal": "run-1/../../x",
		"dot":            ".",
		"dot dot":        "..",
	}
	for name, runID := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var calls atomic.Int32
			c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				calls.Add(1)
				w.WriteHeader(http.StatusAccepted)
			}))

			err := c.ExecuteRunAction(context.Background(), runID, RunActionApply, "")
			require.ErrorContains(t, err, "invalid run ID")
			assert.Zero(t, calls.Load(), "an invalid run ID must not reach the API")
		})
	}
}

func TestExecuteRunAction_EscapesRunID(t *testing.T) {
	t.Parallel()

	var gotURI string
	c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotURI = r.RequestURI
		w.WriteHeader(http.StatusAccepted)
	}))

	require.NoError(t, c.ExecuteRunAction(context.Background(), "run-1%2Fx y", RunActionCancel, ""))
	assert.Equal(t, "/api/v2/runs/run-1%252Fx%20y/actions/cancel", gotURI)
}

func TestExecuteRunAction_UnsupportedAction(t *testing.T) {
	t.Parallel()

	c := testAPI(t, http.NotFoundHandler())
	err := c.ExecuteRunAction(context.Background(), "run-1", RunAction("destroy"), "")
	require.ErrorContains(t, err, `unsupported run action "destroy"`)
}

func TestExecuteRunAction_APIErrors(t *testing.T) {
	t.Parallel()

	for _, status := range []int{http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()
			c := testAPI(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/vnd.api+json")
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"errors":[{"title":"nope","detail":"transition not allowed"}]}`)
			}))

			err := c.ExecuteRunAction(context.Background(), "run-1", RunActionApply, "")
			require.ErrorContains(t, err, "failed to apply run run-1")
			var apiErr *tfe.APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, status, apiErr.StatusCode)
		})
	}
}

// A transport without the go-tfe error middleware returns the raw response. The
// status must still surface as an API error so that exit codes stay correct.
func TestExecuteRunAction_APIErrorWithoutMiddleware(t *testing.T) {
	t.Parallel()

	c := testAPI(t, http.NotFoundHandler())
	c.Adapter.Client = &http.Client{}

	err := c.ExecuteRunAction(context.Background(), "run-1", RunActionApply, "")
	require.ErrorIs(t, err, tfe.ErrNotFound)
	require.ErrorContains(t, err, "failed to apply run run-1")
}
