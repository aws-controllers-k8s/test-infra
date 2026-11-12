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

package autopilot

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dispatchScript is scripts/autopilot-dispatch.sh, relative to this package.
const dispatchScript = "../../../../../../scripts/autopilot-dispatch.sh"

// runDispatchScript runs the dispatch script with a fake git that, on clone,
// records what the askpass helper hands it and then fails, so nothing is
// fetched. It returns the script's output and the recorded password, or ""
// when git never ran a clone.
func runDispatchScript(t *testing.T, env ...string) (string, string) {
	t.Helper()
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	pass := filepath.Join(dir, "password")
	fakeGit := "#!/bin/sh\nfor a in \"$@\"; do\n  if [ \"$a\" = clone ]; then \"$GIT_ASKPASS\" > " + pass + "; exit 1; fi\ndone\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(fakeGit), 0o755))
	bin := filepath.Join(dir, "ack-build-tools")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	cmd := exec.Command("sh", dispatchScript, "aws-controllers-k8s")
	cmd.Env = append([]string{
		"PATH=" + dir + ":" + os.Getenv("PATH"),
		"HOME=" + dir,
		"AUTOPILOT_BIN=" + bin,
		"AUTOPILOT_LEDGER_REPO=" + filepath.Join(dir, "ack-private"),
		"GITHUB_TOKEN=shared-pat",
	}, env...)
	out, err := cmd.CombinedOutput()
	require.Error(t, err, "the fake clone always fails")
	got, err := os.ReadFile(pass)
	if os.IsNotExist(err) {
		return string(out), ""
	}
	require.NoError(t, err)
	return string(out), string(got)
}

func TestDispatchScriptWriteModeNeedsLedgerToken(t *testing.T) {
	out, pass := runDispatchScript(t, "AUTOPILOT_LEDGER_WRITE=true")
	assert.Contains(t, out, "needs AUTOPILOT_LEDGER_TOKEN")
	assert.Empty(t, pass, "must fail before cloning")
}

func TestDispatchScriptWriteModeRefusesSharedToken(t *testing.T) {
	out, pass := runDispatchScript(t, "AUTOPILOT_LEDGER_WRITE=true", "AUTOPILOT_LEDGER_TOKEN=shared-pat")
	assert.Contains(t, out, "must not be the shared GITHUB_TOKEN")
	assert.Empty(t, pass, "must fail before cloning")
}

func TestDispatchScriptWriteModeUsesLedgerToken(t *testing.T) {
	out, pass := runDispatchScript(t, "AUTOPILOT_LEDGER_WRITE=true", "AUTOPILOT_LEDGER_TOKEN=ledger-token")
	assert.Contains(t, out, "could not clone")
	assert.Equal(t, "ledger-token\n", pass)
}

func TestDispatchScriptDryRunUsesGitHubToken(t *testing.T) {
	out, pass := runDispatchScript(t, "AUTOPILOT_LEDGER_TOKEN=ledger-token")
	assert.Contains(t, out, "could not clone")
	assert.Equal(t, "shared-pat\n", pass)
}

func TestDispatchScriptCommentNeedsLedgerWrite(t *testing.T) {
	out, pass := runDispatchScript(t, "AUTOPILOT_COMMENT=true", "AUTOPILOT_LEDGER_TOKEN=ledger-token")
	assert.Contains(t, out, "AUTOPILOT_COMMENT=true needs AUTOPILOT_LEDGER_WRITE=true")
	assert.Empty(t, pass, "must fail before cloning")
}
