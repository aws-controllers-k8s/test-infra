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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/issuefinder"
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

// pushHarness runs the dispatch script in write mode against a local bare
// repo (through url.insteadOf) with a fake ack-build-tools whose dispatch
// writes one ledger file per call and its metrics file (tick<n>), whose
// health-report writes the day's report, and whose publish-metrics logs
// "rc=<exit code> in=<saved metrics or none>". The first races calls also
// push a commit to main from elsewhere, so the script's push loses the race.
// It returns the script's output, how often dispatch ran, the bare repo, the
// publish log, and the script's error.
func pushHarness(t *testing.T, races int, hook string) (string, int, string, string, error) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git")
	}
	dir := t.TempDir()
	bare := filepath.Join(dir, "remote", "aws-controllers-k8s", "ack-private.git")
	other := filepath.Join(dir, "other")
	gitEnv := []string{"HOME=" + dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + filepath.Join(dir, "gitconfig"),
		"GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@x", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@x"}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "gitconfig"), []byte(
		"[url \"file://"+filepath.Join(dir, "remote", "aws-controllers-k8s")+"/\"]\n\tinsteadOf = https://x-access-token@github.com/aws-controllers-k8s/\n"), 0o644))
	run := func(wd string, args ...string) {
		t.Helper()
		c := exec.Command("git", args...)
		c.Dir, c.Env = wd, append(os.Environ(), gitEnv...)
		out, err := c.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	require.NoError(t, os.MkdirAll(bare, 0o755))
	run(bare, "init", "-q", "--bare", "-b", "main")
	run(dir, "clone", "-q", bare, other)
	require.NoError(t, os.MkdirAll(filepath.Join(other, "autopilot", "workitems"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(other, "autopilot", "workitems", "README"), []byte("x\n"), 0o644))
	run(other, "add", "-A")
	run(other, "commit", "-q", "-m", "bootstrap")
	run(other, "push", "-q", "origin", "HEAD:refs/heads/main")
	if hook != "" {
		require.NoError(t, os.WriteFile(filepath.Join(bare, "hooks", "pre-receive"), []byte(hook), 0o755))
	}

	ledger := filepath.Join(dir, "ack-private")
	calls := filepath.Join(dir, "calls")
	publishes := filepath.Join(dir, "publishes")
	raceCmd := ""
	if races > 0 {
		raceCmd = fmt.Sprintf("  [ \"$n\" -le %d ] && (cd %s && echo race$n > autopilot/race && git add -A && git commit -q -m race && git push -q origin HEAD:refs/heads/main)\n", races, other)
	}
	bin := filepath.Join(dir, "ack-build-tools")
	report := "[ \"$2\" = health-report ] && { mkdir -p " + ledger + "/autopilot/reports && echo report > " + ledger + "/autopilot/reports/day.md; exit 0; }\n"
	publish := "if [ \"$2\" = publish-metrics ]; then\n  while [ $# -gt 0 ]; do case \"$1\" in --in) in=\"$2\" ;; --exit-code) rc=\"$2\" ;; esac; shift; done\n" +
		"  c=none; [ -f \"$in\" ] && c=$(cat \"$in\")\n  echo \"rc=$rc in=$c\" >> " + publishes + "\n  exit 0\nfi\n"
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n"+report+publish+"[ \"$2\" = dispatch ] || exit 0\n"+
		"n=$(( $(cat "+calls+" 2>/dev/null || echo 0) + 1 )); echo $n > "+calls+"\n"+
		"echo \"args $*\"\n"+
		"prev=; for a in \"$@\"; do [ \"$prev\" = --metrics-out ] && echo tick$n > \"$a\"; prev=$a; done\n"+
		"echo tick$n > "+ledger+"/autopilot/workitems/tick\n"+raceCmd+"exit 0\n"), 0o755))

	cmd := exec.Command("sh", dispatchScript, "aws-controllers-k8s")
	cmd.Env = append(append(os.Environ(), gitEnv...),
		"AUTOPILOT_BIN="+bin, "AUTOPILOT_LEDGER_REPO="+ledger,
		"GITHUB_TOKEN=shared-pat", "AUTOPILOT_LEDGER_WRITE=true", "AUTOPILOT_LEDGER_TOKEN=ledger-token")
	out, err := cmd.CombinedOutput()
	b, rerr := os.ReadFile(calls)
	require.NoError(t, rerr)
	var n int
	_, _ = fmt.Sscan(string(b), &n)
	p, _ := os.ReadFile(publishes)
	return string(out), n, bare, string(p), err
}

func TestDispatchScriptRetriesALostPushRace(t *testing.T) {
	out, calls, bare, published, err := pushHarness(t, 1, "")
	require.NoError(t, err, out)
	// One publish, of the attempt that pushed.
	assert.Equal(t, "rc=0 in=tick2\n", published)
	assert.Contains(t, out, "push rejected (attempt 1): main moved; retrying")
	assert.Contains(t, out, "ledger pushed")
	assert.Equal(t, 2, calls)
	// The health report rides in the tick's commit, so it shares the retry.
	show := exec.Command("git", "show", "--name-only", "--format=", "main")
	show.Dir = bare
	files, serr := show.CombinedOutput()
	require.NoError(t, serr, string(files))
	assert.Contains(t, string(files), "autopilot/reports/day.md")
	assert.Contains(t, string(files), "autopilot/workitems/tick")
}

// The script changes into the ledger clone before it runs dispatch, so the
// default aliases path must be absolute, and the default alias must exist in
// this repo's OWNERS_ALIASES.
func TestDispatchScriptPassesTheRepoOwnersAliases(t *testing.T) {
	out, _, _, _, err := pushHarness(t, 0, "")
	require.NoError(t, err, out)
	m := regexp.MustCompile(`--owners-aliases (\S+) --team-alias (\S+)`).FindStringSubmatch(out)
	require.NotNil(t, m, out)
	require.True(t, filepath.IsAbs(m[1]), m[1])
	team, err := issuefinder.LoadTeam(m[1], m[2])
	require.NoError(t, err)
	assert.NotEmpty(t, team)
}

func TestDispatchScriptDoesNotRetryOtherPushFailures(t *testing.T) {
	out, calls, _, published, err := pushHarness(t, 0, "#!/bin/sh\necho protected >&2\nexit 1\n")
	require.Error(t, err)
	assert.Equal(t, "rc=1 in=none\n", published, "an unsaved tick publishes RunSucceeded=0 alone")
	assert.Contains(t, out, "push failed and was not a lost race; not retrying")
	assert.Contains(t, out, "[remote rejected]")
	assert.Equal(t, 1, calls)
}

// dodScript is scripts/autopilot-dod.sh, relative to this package.
const dodScript = "../../../../../../scripts/autopilot-dod.sh"

// runDodScript runs the dod script with only env set (bash: ACK_TEST_BASH, or
// bash on PATH) and returns its output and exit code.
func runDodScript(t *testing.T, env ...string) (string, int) {
	t.Helper()
	bash := os.Getenv("ACK_TEST_BASH")
	if bash == "" {
		var err error
		if bash, err = exec.LookPath("bash"); err != nil {
			t.Skip("no bash")
		}
	}
	cmd := exec.Command(bash, dodScript)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH"), "HOME=" + t.TempDir()}, env...)
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	require.ErrorAs(t, err, &ee, string(out))
	return string(out), ee.ExitCode()
}

// The check-set selector is checked before anything is read or built.
func TestDodScriptChecksSelector(t *testing.T) {
	for name, tc := range map[string]struct {
		env  []string
		want string
	}{
		"unknown set":            {[]string{"AUTOPILOT_DOD_CHECKS=most"}, "AUTOPILOT_DOD_CHECKS must be all, static or exec"},
		"crd document with all":  {[]string{"AUTOPILOT_DOD_CRD_COMPAT_JSON=/x.json"}, "are for AUTOPILOT_DOD_CHECKS=static"},
		"delegated ref for exec": {[]string{"AUTOPILOT_DOD_CHECKS=exec", "AUTOPILOT_DOD_DELEGATED_REF=x"}, "are for AUTOPILOT_DOD_CHECKS=static"},
		"ack-generate with all":  {[]string{"AUTOPILOT_DOD_ACK_GENERATE=/x"}, "are for AUTOPILOT_DOD_CHECKS=static"},
		"both crd sources":       {[]string{"AUTOPILOT_DOD_CHECKS=static", "AUTOPILOT_DOD_ACK_GENERATE=/x", "AUTOPILOT_DOD_CRD_COMPAT_JSON=/y"}, "not both"},
		// A valid set gets as far as the next required input.
		"static is accepted": {[]string{"AUTOPILOT_DOD_CHECKS=static", "AUTOPILOT_DOD_DELEGATED_REF=x"}, "SERVICE must be set"},
		"default is all":     {nil, "SERVICE must be set"},
	} {
		out, code := runDodScript(t, tc.env...)
		assert.Equal(t, 2, code, name)
		assert.Contains(t, out, tc.want, name)
	}
}

// TestDispatchScriptPublishesOnceWhenThePushNeverLands: three
// lost races fail the job; it publishes once, RunSucceeded=0 and no counts.
func TestDispatchScriptPublishesOnceWhenThePushNeverLands(t *testing.T) {
	out, calls, _, published, err := pushHarness(t, 3, "")
	require.Error(t, err)
	assert.Contains(t, out, "could not push the ledger after 3 attempts")
	assert.Equal(t, 3, calls)
	assert.Equal(t, "rc=1 in=none\n", published)
}

// The gate's PR authors come from the job's configuration, so a deployment
// whose agent token is not ack-agent (staging's ack-test-agent) sets
// AUTOPILOT_AGENT_AUTHOR.
func TestDispatchScriptPassesThePRAuthors(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	for name, tc := range map[string]struct {
		env          []string
		agent, bumpr string
	}{
		"defaults":  {nil, "ack-agent", "ack-bot"},
		"overrides": {[]string{"AUTOPILOT_AGENT_AUTHOR=ack-test-agent", "AUTOPILOT_SDK_BUMP_AUTHOR=ack-test-bot"}, "ack-test-agent", "ack-test-bot"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			// clone makes an empty checkout; everything else succeeds.
			fakeGit := "#!/bin/sh\nif [ \"$1\" = -c ]; then shift 2; fi\nif [ \"$1\" = clone ]; then for a in \"$@\"; do d=\"$a\"; done; mkdir -p \"$d/.git\"; fi\nexit 0\n"
			require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(fakeGit), 0o755))
			args := filepath.Join(dir, "args")
			bin := filepath.Join(dir, "ack-build-tools")
			require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n[ \"$2\" = dispatch ] && echo \"$@\" > "+args+"\nexit 0\n"), 0o755))
			cmd := exec.Command("sh", dispatchScript, "aws-controllers-k8s")
			cmd.Env = append([]string{
				"PATH=" + dir + ":" + os.Getenv("PATH"), "HOME=" + dir, "AUTOPILOT_BIN=" + bin,
				"AUTOPILOT_LEDGER_REPO=" + filepath.Join(dir, "ack-private"), "GITHUB_TOKEN=shared-pat",
			}, tc.env...)
			out, err := cmd.CombinedOutput()
			require.NoError(t, err, string(out))
			got, err := os.ReadFile(args)
			require.NoError(t, err, string(out))
			assert.Contains(t, string(got), "--agent-author "+tc.agent+" --sdk-bump-author "+tc.bumpr+" ")
			assert.True(t, strings.HasSuffix(string(got), " --dry-run\n"), string(got))
		})
	}
}

// Dispatched (AUTOPILOT_DOD_HEAD_SHA set), the script runs only the
// Dispatcher's two jobs: static signs with the mounted key, exec holds none.
func TestDodScriptDispatchedChecks(t *testing.T) {
	head := "AUTOPILOT_DOD_HEAD_SHA=1111111111111111111111111111111111111111"
	for name, tc := range map[string]struct {
		env  []string
		want string
	}{
		"all":                 {nil, "the Dispatcher's jobs run AUTOPILOT_DOD_CHECKS=static or exec, not all"},
		"static with no key":  {[]string{"AUTOPILOT_DOD_CHECKS=static", "AUTOPILOT_DOD_SIGNING_KEY=/nonexistent/key"}, "no verdict signing key at /nonexistent/key"},
		"exec with a key":     {[]string{"AUTOPILOT_DOD_CHECKS=exec", "AUTOPILOT_DOD_SIGNING_KEY=/etc/key"}, "the exec job holds no signing key"},
		"exec delegating out": {[]string{"AUTOPILOT_DOD_CHECKS=exec", "AUTOPILOT_DOD_DELEGATED_REF=x"}, "are for AUTOPILOT_DOD_CHECKS=static"},
	} {
		env := append([]string{"SERVICE=s3", "ARTIFACTS=" + t.TempDir(), head}, tc.env...)
		out, code := runDodScript(t, env...)
		assert.Equal(t, 2, code, name)
		assert.Contains(t, out, tc.want, name)
	}
}

// dodScriptFunc runs one of autopilot-dod.sh's functions, with the script
// sourced (which defines its functions and runs nothing), and returns the
// output and exit code. Where stat has no -c (BSD), a shim answers stat -c %u.
func dodScriptFunc(t *testing.T, fn string, args ...string) (string, int) {
	t.Helper()
	bash := os.Getenv("ACK_TEST_BASH")
	if bash == "" {
		var err error
		if bash, err = exec.LookPath("bash"); err != nil {
			t.Skip("no bash")
		}
	}
	path := os.Getenv("PATH")
	if exec.Command("stat", "-c", "%u", ".").Run() != nil {
		shim := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(shim, "stat"), []byte("#!/bin/sh\n[ \"$1\" = -c ] && [ \"$2\" = %u ] && exec /usr/bin/stat -f %u \"$3\"\nexec /usr/bin/stat \"$@\"\n"), 0o755))
		path = shim + ":" + path
	}
	cmd := exec.Command(bash, append([]string{"-c", `source "$1" && shift && "$@"`, "script-test", dodScript, fn}, args...)...)
	cmd.Env = []string{"PATH=" + path, "HOME=" + t.TempDir()}
	out, err := cmd.CombinedOutput()
	if err == nil {
		return string(out), 0
	}
	var ee *exec.ExitError
	require.ErrorAs(t, err, &ee, string(out))
	return string(out), ee.ExitCode()
}

// Sourced, the script only defines its functions: main does not run.
func TestDodScriptSourcedRunsNothing(t *testing.T) {
	out, code := dodScriptFunc(t, "true")
	assert.Equal(t, 0, code, out)
	assert.Empty(t, out)
	b, err := os.ReadFile(dodScript)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	assert.Equal(t, `if [ "${BASH_SOURCE[0]}" != "$0" ]; then return 0; fi; main "$@"; exit $?`, lines[len(lines)-1],
		"main runs from the last line, so a rewrite of the file mid-run has no effect")
}

// The exec job makes the directories the sandbox must not write 0755, and
// refuses one that is a symlink.
func TestDodScriptLockDown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "logs")
	require.NoError(t, os.Mkdir(dir, 0o777))
	require.NoError(t, os.Chmod(dir, 0o777))
	out, code := dodScriptFunc(t, "lock_down", dir)
	require.Equal(t, 0, code, out)
	fi, err := os.Stat(dir)
	require.NoError(t, err)
	assert.Equal(t, os.FileMode(0o755), fi.Mode().Perm())

	link := filepath.Join(t.TempDir(), "link")
	require.NoError(t, os.Symlink(dir, link))
	out, code = dodScriptFunc(t, "lock_down", link)
	assert.Equal(t, 2, code)
	assert.Contains(t, out, "is not a directory")
}

// A marker file (or a symlink named like it) that is there before the job
// ends was not written by Prow: the job fails.
func TestDodScriptRefusesAPlantedMarker(t *testing.T) {
	logs := t.TempDir()
	out, code := dodScriptFunc(t, "refuse_marker", logs)
	assert.Equal(t, 0, code, out)

	require.NoError(t, os.WriteFile(filepath.Join(logs, "marker-file.txt"), []byte("0"), 0o644))
	out, code = dodScriptFunc(t, "refuse_marker", logs)
	assert.Equal(t, 2, code)
	assert.Contains(t, out, "marker-file.txt exists before this job ended")

	logs = t.TempDir()
	require.NoError(t, os.Symlink("/nonexistent", filepath.Join(logs, "marker-file.txt")))
	_, code = dodScriptFunc(t, "refuse_marker", logs)
	assert.Equal(t, 2, code, "a dangling symlink too")
}

// exec-result.json is copied out by exclusive create: an existing file or a
// planted symlink is never written, or written through.
func TestDodScriptCopyOutIsExclusive(t *testing.T) {
	src := filepath.Join(t.TempDir(), "exec-result.json")
	require.NoError(t, os.WriteFile(src, []byte("result"), 0o600))

	dst := t.TempDir()
	out, code := dodScriptFunc(t, "copy_out", src, dst, "exec-result.json")
	require.Equal(t, 0, code, out)
	b, err := os.ReadFile(filepath.Join(dst, "exec-result.json"))
	require.NoError(t, err)
	assert.Equal(t, "result", string(b))

	out, code = dodScriptFunc(t, "copy_out", src, dst, "exec-result.json")
	assert.Equal(t, 2, code)
	assert.Contains(t, out, "already exists")

	victim := filepath.Join(t.TempDir(), "autopilot-dod.sh")
	require.NoError(t, os.WriteFile(victim, []byte("script"), 0o644))
	dst = t.TempDir()
	require.NoError(t, os.Symlink(victim, filepath.Join(dst, "exec-result.json")))
	out, code = dodScriptFunc(t, "copy_out", src, dst, "exec-result.json")
	assert.Equal(t, 2, code, out)
	b, err = os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "script", string(b), "not written through the symlink")

	dst = t.TempDir()
	require.NoError(t, os.Symlink("/nonexistent/x", filepath.Join(dst, "exec-result.json")))
	_, code = dodScriptFunc(t, "copy_out", src, dst, "exec-result.json")
	assert.Equal(t, 2, code, "a dangling symlink too")
}

// TestDispatchScriptDryRunPrintsTheReport: nobody can read a
// dry run's report file, so the job log carries it; the job publishes once,
// with the dry tick's saved metrics.
func TestDispatchScriptDryRunPrintsTheReport(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	fakeGit := "#!/bin/sh\nif [ \"$1\" = -c ]; then shift 2; fi\nif [ \"$1\" = clone ]; then for a in \"$@\"; do d=\"$a\"; done; mkdir -p \"$d/.git\" \"$d/autopilot\"; fi\nexit 0\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "git"), []byte(fakeGit), 0o755))
	publishes := filepath.Join(dir, "publishes")
	bin := filepath.Join(dir, "ack-build-tools")
	require.NoError(t, os.WriteFile(bin, []byte("#!/bin/sh\n"+
		"for a in \"$@\"; do case \"$prev\" in --out) echo '# ACK Autopilot health report' > \"$a\" ;; --metrics-out) echo dry > \"$a\" ;; --in) in=\"$a\" ;; --exit-code) rc=\"$a\" ;; esac; prev=$a; done\n"+
		"[ \"$2\" = publish-metrics ] && { c=none; [ -f \"$in\" ] && c=$(cat \"$in\"); echo \"rc=$rc in=$c\" >> "+publishes+"; }\nexit 0\n"), 0o755))
	cmd := exec.Command("sh", dispatchScript, "aws-controllers-k8s")
	cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH"), "HOME=" + dir, "AUTOPILOT_BIN=" + bin,
		"AUTOPILOT_LEDGER_REPO=" + filepath.Join(dir, "ack-private"), "GITHUB_TOKEN=shared-pat"}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, string(out))
	assert.Contains(t, string(out), "----- health report (dry run, not saved) -----\n# ACK Autopilot health report\n----- end of health report -----\n")
	got, err := os.ReadFile(publishes)
	require.NoError(t, err)
	assert.Equal(t, "rc=0 in=dry\n", string(got))
}
