// Copyright Amazon.com Inc. or its affiliates. All Rights Reserved.
//
// Licensed under the Apache License, Version 2.0 (the "License"). You may
// not use this file except in compliance with the License. A copy of the
// License is located at
//
//     http://aws.amazon.com/apache2.0/
//
// or in the "license" file accompanying this file. This file is distributed
// on an "AS IS" BASIS, WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either
// express or implied. See the License for the specific language governing
// permissions and limitations under the License.

package prowlaunch

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scriptsDir holds the job scripts the dod job runs.
var scriptsDir = filepath.Join("..", "..", "..", "..", "..", "..", "..", "scripts")

// The dod-exec job's build runs as an unprivileged uid through
// scripts/autopilot-dod-sandbox.sh, which fails closed (125) unless it runs as
// root. The signing dod job builds nothing and has no sandbox.
func TestDodBuildSandboxScript(t *testing.T) {
	sb := filepath.Join(scriptsDir, "autopilot-dod-sandbox.sh")
	fi, err := os.Stat(sb)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), fi.Mode().Perm())
	for _, s := range []string{sb, filepath.Join(scriptsDir, "autopilot-dod.sh")} {
		out, err := exec.Command("bash", "-n", s).CombinedOutput()
		assert.NoError(t, err, "%s: %s", s, out)
	}
	b, err := os.ReadFile(sb)
	require.NoError(t, err)
	for _, want := range []string{
		"setpriv --reuid=65532 --regid=65532 --clear-groups --no-new-privs",
		"env -i", `chmod -R go+rX "$PWD"`,
		"AUTOPILOT_DOD_SANDBOX_DIR:-/tmp/dod-sandbox", "autopilot-dod-exec",
		// The dod image (Debian slim) has no procps: the kill scans
		// /proc/<pid>/status (the real uid survives PR_SET_DUMPABLE).
		`/^Uid:/`, "kill -9",
		// Staging e2e: VCS stamping fails for uid 65532 in the root-owned
		// checkout (exit 128), and is irrelevant to the checks.
		"-buildvcs=false",
		// The exec job's protected paths are probed as the sandbox uid
		// before every command; a probe that does not answer ok fails.
		`IFS=: read -r -a protect <<<"$AUTOPILOT_DOD_SANDBOX_PROTECT"`,
		`if [ -w "$p" ]; then echo "writable $p"; fi`, `[ "$probe" = ok ] || fail`,
	} {
		assert.True(t, strings.Contains(string(b), want), "the sandbox script has %q", want)
	}
	for _, unwanted := range []string{"pkill", "pgrep"} {
		assert.False(t, strings.Contains(string(b), unwanted), "the dod image has no %s", unwanted)
	}
	if os.Geteuid() != 0 {
		err := exec.Command(sb, "true").Run()
		var ee *exec.ExitError
		require.True(t, errors.As(err, &ee), "%v", err)
		assert.Equal(t, 125, ee.ExitCode(), "not root: fails closed")
	}

	d, err := os.ReadFile(filepath.Join(scriptsDir, "autopilot-dod.sh"))
	require.NoError(t, err)
	for _, want := range []string{
		`--build-sandbox "$DIR/autopilot-dod-sandbox.sh"`, "mktemp -d",
		// Before the first sandbox step, as root: $ARTIFACTS, Prow's logs
		// volume and the code volume down to this script are 0755 and
		// root's, and the sandbox probes that it cannot write them.
		`chmod 0755 "$d"`, "PROW_LOGS_DIR=/logs", "PROW_CODE_DIR=/home/prow/go",
		`lock_down "$ARTIFACTS" "$PROW_LOGS_DIR" "${code_dirs[@]}"`,
		`refuse_marker "$PROW_LOGS_DIR"`, "export AUTOPILOT_DOD_SANDBOX_PROTECT",
		`copy_out "$OUT_DIR/$f" "$ARTIFACTS" "$f"`, "(set -C; cat",
		// A pending static verdict is the signing job's success, once
		// checked.
		`[ "$verified" = 3 ] || die`, "code=0",
		// The static verdict is signed with the mounted key.
		"${AUTOPILOT_DOD_SIGNING_KEY:-/etc/autopilot-dod-signing/key}",
		`--sign-key "$SIGN_KEY"`, `--signature-out "$OUT_DIR/verdict.sig"`,
		"for f in exec-result.json; do",
		// Staging e2e: clonerefs checkouts have no "origin" remote, so the
		// PR head is fetched from the repository URL.
		`fetch --quiet --no-tags "https://github.com/${ORG}/${SERVICE}-controller.git" "pull/${AUTOPILOT_DOD_PR}/head"`,
	} {
		assert.True(t, strings.Contains(string(d), want), "autopilot-dod.sh has %q", want)
	}
	// Dispatched, the sandbox belongs to exec and the key to static.
	ds := string(d)
	static := strings.Index(ds, "    static)\n      # A Kubernetes secret")
	exec := strings.Index(ds, "    exec)\n      [ -z \"${AUTOPILOT_DOD_SIGNING_KEY:-}\" ]")
	end := strings.Index(ds, "the Dispatcher's jobs run AUTOPILOT_DOD_CHECKS=static or exec")
	require.True(t, static > 0 && exec > static && end > exec, "the dispatched case block")
	assert.Contains(t, ds[static:exec], "sign_args=(")
	assert.NotContains(t, ds[static:exec], "sandbox_args=(")
	assert.Contains(t, ds[exec:end], "sandbox_args=(")
	assert.NotContains(t, ds[exec:end], "sign_args=(")
	assert.False(t, strings.Contains(string(d), `origin "pull/`), "no fetch from origin: clonerefs adds no remote")
	// The lock-down, the marker check and the protected paths belong to
	// exec, and come before dod runs any sandbox step.
	assert.Contains(t, ds[exec:end], `lock_down "$ARTIFACTS"`)
	assert.Contains(t, ds[exec:end], `refuse_marker "$PROW_LOGS_DIR"`)
	assert.NotContains(t, ds[static:exec], "lock_down")
	run := strings.Index(ds, `/tmp/ack-build-tools "${args[@]}"`)
	require.Greater(t, run, end)
	after := ds[run:]
	assert.Less(t, strings.Index(after, `refuse_marker "$PROW_LOGS_DIR"`), strings.Index(after, "copy_out"), "the marker is checked again before the result is copied")
	assert.NotContains(t, ds, `cp "$OUT_DIR/$f"`, "no copy that writes through a planted file")
}

// TestSDKBumpScriptSandboxesItsBuilds: the sdk-bump job runs its own
// build steps (attribution-gen's install, crd-compat's ack-generate) as the
// sandbox, and hands the sandbox to ack-build-tools for the rest.
func TestSDKBumpScriptSandboxesItsBuilds(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(scriptsDir, "autopilot-sdk-bump.sh"))
	require.NoError(t, err)
	s := string(b)
	for _, want := range []string{
		`SANDBOX="$DIR/autopilot-dod-sandbox.sh"`,
		`"$SANDBOX" env GOBIN="$WORK/bin" go install "github.com/awslabs/attribution-gen@$ATTRIBUTION_GEN_VERSION"`,
		`"$SANDBOX" make build-ack-generate`,
		`--build-sandbox "$SANDBOX"`,
		"unset GITHUB_TOKEN GH_TOKEN GIT_ASKPASS",
	} {
		assert.Contains(t, s, want)
	}
	assert.NotContains(t, s, `make -C "$WORK/crd-compat" build-ack-generate`, "no build step as root")
	assert.Less(t, strings.Index(s, "unset GITHUB_TOKEN"), strings.Index(s, `"$SANDBOX"`), "the token is gone before the first build")
}
