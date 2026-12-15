// Copyright IBM Corp. 2026
// SPDX-License-Identifier: MPL-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestIsolatedLocalSandbox builds the real tfctl binary and exercises every
// stacked feature against a local HTTPS fake TFE server inside a completely
// empty env/HOME sandbox so real user profiles and work TFE are never touched.
func TestIsolatedLocalSandbox(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping binary sandbox e2e in short mode")
	}

	sandbox := t.TempDir()
	binPath := filepath.Join(sandbox, "tfctl")

	buildCmd := exec.Command("go", "build", "-o", binPath, "../../cmd/tfctl")
	buildOut, err := buildCmd.CombinedOutput()
	require.NoError(t, err, "build tfctl failed:\n%s", string(buildOut))

	fake := NewFakeTFE(defaultToken, "sandbox-org")
	srv, baseURL, caPEM, err := StartHTTPS(fake)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = srv.Shutdown(context.Background())
	})

	caPath := filepath.Join(sandbox, "ca.pem")
	require.NoError(t, os.WriteFile(caPath, caPEM, 0o600))

	u, err := url.Parse(baseURL)
	require.NoError(t, err)

	fakeHome := filepath.Join(sandbox, "home")
	configDir := filepath.Join(sandbox, "config")
	require.NoError(t, os.MkdirAll(filepath.Join(configDir, "profiles"), 0o700))
	require.NoError(t, os.MkdirAll(fakeHome, 0o700))

	require.NoError(t, os.WriteFile(filepath.Join(configDir, "active_profile.hcl"), []byte("name = \"default\"\n"), 0o600))
	profileHCL := "name = \"default\"\n" +
		"default_organization = \"sandbox-org\"\n" +
		"hostname = \"" + u.Host + "\"\n" +
		"token = \"" + defaultToken + "\"\n" +
		"telemetry = \"disabled\"\n"
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "profiles", "default.hcl"), []byte(profileHCL), 0o600))

	runTFCTL := func(args ...string) (stdout, stderr string, exitCode int) {
		cmd := exec.Command(binPath, args...)
		cmd.Env = []string{
			"PATH=" + os.Getenv("PATH"),
			"HOME=" + fakeHome,
			"TFCTL_CONFIG_DIR=" + configDir,
			"TFCTL_TELEMETRY=disabled",
			"CHECKPOINT_DISABLE=1",
			"TFCTL_SKIP_MIGRATE=1",
			"SSL_CERT_FILE=" + caPath,
		}
		var outBuf, errBuf bytes.Buffer
		cmd.Stdout = &outBuf
		cmd.Stderr = &errBuf
		err := cmd.Run()
		if err != nil {
			if ee, ok := err.(*exec.ExitError); ok {
				return outBuf.String(), errBuf.String(), ee.ExitCode()
			}
			t.Fatalf("exec error: %v", err)
		}
		return outBuf.String(), errBuf.String(), 0
	}

	// 1. Auth status works over local HTTPS CA with zero user config leakage.
	out, errOut, code := runTFCTL("auth", "status")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "sandbox-tester")

	// 2. `get workspaces` works against the local HTTPS fake server.
	out, errOut, code = runTFCTL("get", "workspaces")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "ws-app")

	// 3. Layer 3: `run status` parses >3-line preamble diagnostics and redacts secrets.
	out, errOut, code = runTFCTL("run", "status", "run-errored")
	require.Equal(t, 6, code, "errored run must exit 6; stderr: %s", errOut)
	assert.Contains(t, out, "Missing required argument")
	assert.NotContains(t, out, "AKIAIOSFODNN7EXAMPLE")
	assert.Contains(t, out, "(redacted)")

	// 4. Layer 4: `run logs` formats JSON lines, redacts secrets, and supports --raw.
	out, errOut, code = runTFCTL("run", "logs", "run-planned", "--plan")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "Plan: 1 to add, 0 to change, 0 to destroy.")
	assert.NotContains(t, out, `"change_summary"`)
	assert.NotContains(t, out, "AKIAIOSFODNN7EXAMPLE")

	out, errOut, code = runTFCTL("run", "logs", "run-planned", "--plan", "--raw", "--no-redact")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, `"change_summary"`)
	assert.Contains(t, out, "AKIAIOSFODNN7EXAMPLE")

	// 5. Layer 6: `run status --details` and `run plan` (redacted default + 404 unredacted hint).
	out, errOut, code = runTFCTL("run", "status", "run-applied", "--details")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "Created by: alice")
	assert.Contains(t, out, "Confirmed by: bob")
	assert.Contains(t, out, "sandbox-policy-scan")

	out, errOut, code = runTFCTL("run", "plan", "run-planned")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "aws_s3_bucket.logs")
	assert.Contains(t, out, "Plan: 1 to add, 0 to change, 0 to destroy.")

	out, errOut, code = runTFCTL("run", "plan", "run-planned", "--json")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	var planDoc map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &planDoc))
	assert.NotContains(t, out, "sandbox-secret-value")
	assert.Contains(t, out, "(redacted)")

	_, errOut, code = runTFCTL("run", "plan", "run-planned", "--unredacted")
	require.NotEqual(t, 0, code)
	assert.Contains(t, errOut, "without --unredacted")

	// 6. `run discard`, `run apply --dry-run`, `run apply --wait`, `run cancel --force`, and `run start --wait`.
	out, errOut, code = runTFCTL("run", "discard", "run-discardable", "--comment", "not needed")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "discard")

	_, errOut, code = runTFCTL("run", "apply", "run-planned", "--dry-run")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, errOut, "would apply run run-planned")

	out, errOut, code = runTFCTL("run", "apply", "run-planned", "--comment", "ship it", "--wait")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "Run succeeded")

	out, errOut, code = runTFCTL("run", "cancel", "run-running", "--force", "--comment", "stop")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "force-cancel")

	out, errOut, code = runTFCTL("run", "start", "ws-app", "--message", "sandbox run", "--wait")
	require.Equal(t, 0, code, "stderr: %s", errOut)
	assert.Contains(t, out, "Run succeeded")
}
