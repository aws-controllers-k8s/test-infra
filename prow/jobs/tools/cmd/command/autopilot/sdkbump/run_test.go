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

package sdkbump

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod/dodtest"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

type bumpFixture struct {
	*repos
	t        *testing.T
	ledger   string
	forge    *FakeForge
	runs     []string
	envs     [][]string // env of each run
	builds   int
	svcPin   string // the aws_service_sdk_version fake regeneration writes
	failMake string // make's stderr when it fails
	failGet  string // go get's stderr when it fails
	noRegen  bool   // make writes nothing
	onMake   func() // runs in each make, like a build step would
	// noAttribution and noACKGenerate run without --attribution-gen and
	// --ack-generate.
	noAttribution, noACKGenerate bool
	verdict                      dod.Verdict
	gateErr                      error
	gate                         []dod.Options
	gateHook                     func(context.Context, dod.Options) (*dod.Verdict, error) // replaces Gate
	// sandboxed are the commands that ran through the fake sandbox
	// (/opt/sandbox env <env...> <name> ...), by name; prepared are the
	// directories opened to it before each.
	sandboxed []string
	prepared  []sandboxDirs
}

func newBumpFixture(t *testing.T) *bumpFixture {
	f := &bumpFixture{repos: newRepos(t), t: t, forge: NewFakeForge("ack-bot"), svcPin: "v1.97.3"}
	f.saveLedger(bumpItem(ledger.Queued), dependent("Bucket", "logging.prefix", ServerDefaultWork, ledger.Blocked))
	f.verdict = gateVerdict(nil, nil)
	return f
}

func TestGateVerdictFixtureIsConsistent(t *testing.T) {
	v := gateVerdict(nil, nil)
	require.NoError(t, dod.Consistent(&v))
	assert.Equal(t, dod.StatusPass, v.Verdict)
	assert.Contains(t, v.NotCovered, "verify-attribution")
}

// gateVerdict is the verdict dod writes for an SDK-bump whose checks fail
// with the given signatures (check id -> signatures) and reclassify as given:
// it passes dod.Consistent, so verify-verdict would accept it.
func gateVerdict(fails map[string][]string, reclassify map[string]string) dod.Verdict {
	var checks []dod.Check
	for _, id := range dod.CheckOrder {
		c := dod.Check{ID: id, Status: dod.StatusPass, Reasons: []string{}, Findings: []dod.Finding{}, Reclassify: reclassify[id]}
		for _, sig := range fails[id] {
			c.Status = dod.StatusFail
			c.Reasons = append(c.Reasons, sig)
			c.Findings = append(c.Findings, dod.Finding{Signature: sig, Fails: true})
		}
		sort.Strings(c.Reasons)
		checks = append(checks, c)
	}
	v := dod.Decide(dod.ClassSDKBump, true, checks)
	v.Tool.Name = dod.ToolName
	v.Inputs.ChangeClass = dod.ClassSDKBump
	return v
}

// saveLedger replaces the ledger with exactly ws.
func (f *bumpFixture) saveLedger(ws ...*ledger.WorkItem) {
	f.ledger = f.t.TempDir()
	require.NoError(f.t, ledger.Save(f.ledger, itemsOf(ws...)))
}

func (f *bumpFixture) runner(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
	if name == fakeSandbox {
		// Unwrap: the step runs with only the env on its command line.
		require.NotEmpty(f.t, args)
		require.Equal(f.t, "env", args[0])
		i := 1
		var inner []string
		for ; i < len(args) && strings.Contains(args[i], "=") && !strings.HasPrefix(args[i], "-"); i++ {
			inner = append(inner, args[i])
		}
		require.Less(f.t, i, len(args), "a command after the env")
		assert.Empty(f.t, env, "the sandbox gets its env on its command line only")
		f.sandboxed = append(f.sandboxed, args[i])
		return f.runner(ctx, dir, inner, args[i], args[i+1:]...)
	}
	f.runs = append(f.runs, name+" "+strings.Join(args, " "))
	f.envs = append(f.envs, env)
	switch {
	case name == "git":
		return dod.ExecRunner(ctx, dir, env, name, args...)
	case name == "go" && len(args) == 2 && args[0] == "get":
		if f.failGet != "" {
			return nil, []byte(f.failGet), errors.New("exit status 1")
		}
		_, v, _ := strings.Cut(args[1], "@")
		f.ctrl.Write("go.mod", goMod(v))
		return nil, nil, nil
	case name == "go" && len(args) == 2 && args[0] == "mod" && args[1] == "tidy":
		return nil, nil, nil
	case name == "make":
		if f.failMake != "" {
			return []byte("make output\n"), []byte(f.failMake), errors.New("exit status 2")
		}
		if f.onMake != nil {
			f.onMake()
		}
		if f.noRegen {
			f.ctrl.Git("checkout", "--quiet", "--", ".")
			return nil, nil, nil
		}
		assert.Contains(f.t, env, "AWS_SERVICE_SDK_VERSION=v1.97.3")
		assert.Contains(f.t, env, "SERVICE_CONTROLLER_SOURCE_PATH="+f.ctrl.Dir)
		f.builds++
		f.ctrl.Write(metaPath, genMeta(f.cgSHA, f.svcPin, fmt.Sprintf("2026-11-16T00:00:%02dZ", f.builds)))
		f.ctrl.Write("pkg/resource/bucket/sdk.go", dodtest.GoHeader+"package bucket\n\nvar LoggingPrefix string\n")
		return nil, nil, nil
	case strings.HasSuffix(name, "attribution-gen"):
		assert.Equal(f.t, []string{"--modfile", "go.mod", "--output", "ATTRIBUTION.md"}, args)
		if f.noRegen {
			return nil, nil, nil
		}
		mod, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		require.NoError(f.t, err)
		f.ctrl.Write("ATTRIBUTION.md", fmt.Sprintf("attribution for %d bytes of go.mod\n", len(mod)))
		return nil, nil, nil
	case strings.HasSuffix(name, "ack-generate"):
		return []byte(crdDocJSON), nil, nil
	}
	return nil, nil, fmt.Errorf("unexpected command %s %v", name, args)
}

func (f *bumpFixture) options() Options {
	o := Options{
		Inputs: Inputs{Service: svc, SDKTo: to, WorkItem: wi, ChangeClass: "SDK-bump"},
		Mode:   ModeBump, Org: "aws-controllers-k8s",
		ControllerDir: f.ctrl.Dir, CodegenRepo: f.codegen.Dir, RuntimeRepo: f.runtime.Dir,
		ACKGenerate: "/opt/codegen/bin/ack-generate", CRDCompatRef: "v1.0.14", CRDCompatRev: sha, AttributionGen: "/opt/bin/attribution-gen", LedgerDir: f.ledger,
		BotName: "ack-bot", BotEmail: botEmail, BotLogin: "ack-bot",
		Remote: f.remote, ArtifactsDir: f.t.TempDir(), JobURL: "https://prow.example/view/1",
		Forge: f.forge, Run: f.runner,
		Gate: func(_ context.Context, o dod.Options) (*dod.Verdict, error) {
			f.gate = append(f.gate, o)
			v := f.verdict
			return &v, f.gateErr
		},
		Log: io.Discard,
	}
	if f.gateHook != nil {
		o.Gate = f.gateHook
	}
	return o
}

// fakeSandbox is the BuildSandbox the sandbox tests set.
const fakeSandbox = "/opt/sandbox"

// sandboxed is f.options() with the build sandbox on and its directory
// preparation recorded.
func (f *bumpFixture) sandboxedOptions() Options {
	o := f.options()
	o.BuildSandbox = []string{fakeSandbox}
	o.prepareDirs = func(d sandboxDirs) error {
		f.prepared = append(f.prepared, d)
		return nil
	}
	return o
}

// fresh puts the controller checkout back on main, as a new job clone is.
func (f *bumpFixture) fresh() { f.ctrl.Git("checkout", "--quiet", "--force", "main") }

func (f *bumpFixture) remoteHead() (string, bool) {
	h, ok, err := gitOps{dir: f.ctrl.Dir, run: dod.ExecRunner}.remoteBranch(context.Background(), f.remote, svc)
	require.NoError(f.t, err)
	return h, ok
}

func (f *bumpFixture) status(sha, context string) string {
	return f.forge.Statuses[testRepo+"@"+sha+"@"+context].State
}

func TestBumpOpensABlockedDraftPR(t *testing.T) {
	f := newBumpFixture(t)
	o := f.options()
	o.BotLogin = "" // defaults to DefaultBotLogin
	rep := Run(context.Background(), o)
	require.Equal(t, Result{Outcome: OutcomePROpened, PR: "https://github.com/" + testRepo + "/pull/1"}, rep.Result)
	assert.True(t, rep.Pushed)
	head, ok := f.remoteHead()
	require.True(t, ok)
	assert.Equal(t, rep.Head, head)
	assert.Equal(t, botEmail+" "+botEmail, f.ctrl.Git("show", "-s", "--format=%ae %ce", head))
	v, ok := trailerValue(f.ctrl.Git("show", "-s", "--format=%B", head), "Work-Item")
	require.True(t, ok)
	assert.Equal(t, wi, v)
	assert.Equal(t, 2, f.builds, "build, tidy, build")
	assert.Contains(t, strings.Fields(f.ctrl.Git("show", "--name-only", "--format=", head)), "ATTRIBUTION.md", "regenerated with go.mod")

	pr := f.forge.PRs[testRepo][0]
	assert.True(t, pr.Draft)
	assert.Equal(t, [3]string{"autopilot/s3/sdk-bump", "main", "Update aws-sdk-go-v2/service/s3 to v1.97.3"},
		[3]string{pr.HeadRef, pr.BaseRef, pr.Title})
	assert.Contains(t, pr.Body, "- [ ] `Bucket` `logging.prefix`")
	assert.Contains(t, pr.Body, "From `crd-compat-check` of code-generator `v1.0.14` (`0123456789ab`).")
	digest, ok := dod.TrailerValue([]byte(pr.Body))
	require.True(t, ok)
	assert.Equal(t, dod.Digest(rep.VerdictBytes), digest)
	assert.ElementsMatch(t, []string{LabelAutoGen, LabelClass, LabelLevel, LabelBlockedServerDefault}, pr.Labels)
	assert.Equal(t, "success", f.status(head, ContextGate))
	assert.Equal(t, "failure", f.status(head, ContextServerDefault))
	assert.NotContains(t, strings.Join(f.forge.Calls, "\n"), "SetDraft")

	require.Len(t, f.gate, 1)
	g := f.gate[0]
	assert.Equal(t, dod.ClassSDKBump, g.ChangeClass)
	assert.Equal(t, wi, g.WorkItem)
	assert.Equal(t, []string{botEmail}, g.BotEmails)
	assert.Equal(t, head, g.HeadRef)
	assert.Equal(t, "ack-bot", g.PRAuthor, "the bump PR is always ack-bot's")
	assert.Equal(t, []string{"ack-bot"}, g.BotLogins)
	var want map[string]any
	require.NoError(t, json.Unmarshal([]byte(crdDocJSON), &want))
	want["head_ref"] = head // dod accepts a file document only for this run's head
	wantJSON, err := json.Marshal(want)
	require.NoError(t, err)
	assert.JSONEq(t, string(wantJSON), string(g.CRDCompatJSON))
	artifact, err := os.ReadFile(filepath.Join(o.ArtifactsDir, "crd-compat.json"))
	require.NoError(t, err)
	assert.Equal(t, string(g.CRDCompatJSON), string(artifact), "the artifact is the document dod read")
	assert.Empty(t, g.ACKGenerate, "exactly one CRD source")
	assert.NotContains(t, string(g.PRBody), sectionBegin(sectionGate), "dod scans the card, not its own summary")
	for _, name := range []string{"verdict.json", "gate-verdict.txt", "pr-body.md", "crd-compat.json"} {
		assert.FileExists(t, filepath.Join(o.ArtifactsDir, name))
	}
}

func TestBumpIsIdempotent(t *testing.T) {
	f := newBumpFixture(t)
	first := Run(context.Background(), f.options())
	require.Equal(t, OutcomePROpened, first.Outcome)
	f.fresh()
	calls := len(f.forge.Calls)
	o := f.options()
	o.JobURL = "https://prow.example/view/2" // another run of the same bump
	second := Run(context.Background(), o)
	assert.Equal(t, first.Result, second.Result)
	assert.False(t, second.Pushed, "only build_date differs: the remote head is kept")
	assert.Equal(t, first.Head, second.Head)
	assert.Equal(t, first.Body, second.Body, "the body names no run")
	assert.Equal(t, dod.Digest(first.VerdictBytes), dod.Digest(second.VerdictBytes))
	assert.Len(t, f.forge.PRs[testRepo], 1)
	for _, c := range f.forge.Calls[calls:] {
		assert.NotRegexp(t, `^(CreatePR|EditPR)`, c)
	}
}

func TestBumpReplacesABranchOnAnOldBase(t *testing.T) {
	f := newBumpFixture(t)
	first := Run(context.Background(), f.options())
	f.fresh()
	f.ctrl.Write("README.md", "news\n")
	f.ctrl.Commit("main moved")
	second := Run(context.Background(), f.options())
	require.Equal(t, OutcomePROpened, second.Outcome)
	assert.True(t, second.Pushed)
	head, _ := f.remoteHead()
	assert.Equal(t, second.Head, head)
	assert.NotEqual(t, first.Head, head)
	assert.Len(t, f.forge.PRs[testRepo], 1, "the same PR, force-updated")
}

func TestBumpNeverForcePushesOverHumans(t *testing.T) {
	f := newBumpFixture(t)
	first := Run(context.Background(), f.options())
	f.ctrl.Git("checkout", "--quiet", "--force", first.Head)
	f.ctrl.Write("generator.yaml", "resources:\n  Bucket:\n    fields:\n      Logging.Prefix:\n        late_initialize: {}\n")
	human := f.ctrl.Commit("Decide late_initialize for logging.prefix")
	f.ctrl.Git("push", "--quiet", f.remote, human+":refs/heads/autopilot/s3/sdk-bump")
	f.fresh()
	f.forge.PRs[testRepo][0].HeadSHA = human
	builds := f.builds

	rep := Run(context.Background(), f.options())
	assert.Equal(t, Result{Outcome: OutcomeNeedsHuman, Reason: "HUMAN_COMMITS_ON_BRANCH", PR: first.PR}, rep.Result)
	assert.Equal(t, builds, f.builds, "no regeneration")
	head, _ := f.remoteHead()
	assert.Equal(t, human, head)
	pr := f.forge.PRs[testRepo][0]
	assert.Equal(t, "success", f.status(human, ContextServerDefault), "decided in generator.yaml")
	assert.True(t, pr.Draft, "a head this workflow's gate never saw is not marked ready here")
	assert.Contains(t, pr.Body, "- [x] `Bucket` `logging.prefix`")
	assert.NotContains(t, pr.Labels, LabelBlockedServerDefault)

	// The Dispatcher's dod gate judged the human's head and marked the PR
	// ready: a later run leaves it ready while nothing blocks.
	pr.Draft = false
	f.fresh()
	rep = Run(context.Background(), f.options())
	assert.Equal(t, "HUMAN_COMMITS_ON_BRANCH", rep.Reason)
	assert.False(t, f.forge.PRs[testRepo][0].Draft, "no draft/ready flip on a head the Dispatcher's gate owns")
}

func TestBumpLeavesReadyToTheDispatcher(t *testing.T) {
	f := newBumpFixture(t)
	f.saveLedger(bumpItem(ledger.Queued), dependent("Bucket", "logging.prefix", ServerDefaultWork, ledger.WontFix))
	rep := Run(context.Background(), f.options())
	require.Equal(t, OutcomePROpened, rep.Outcome)
	pr := f.forge.PRs[testRepo][0]
	assert.True(t, pr.Draft, "nothing blocks, but only the Dispatcher's signed dod gate marks it ready")
	assert.Equal(t, "success", f.status(rep.Head, ContextServerDefault))
	assert.NotContains(t, pr.Labels, LabelBlockedServerDefault)
}

func TestBumpOutcomeFollowsTheVerdict(t *testing.T) {
	for name, c := range map[string]struct {
		v       dod.Verdict
		outcome string
		reason  string
	}{
		"reclassify": {gateVerdict(map[string][]string{"path-allowlist": {"PATH_NOT_ALLOWED"}}, map[string]string{"path-allowlist": "hand-written-code"}),
			OutcomeNeedsHuman, "RECLASSIFY_HAND_WRITTEN_CODE"},
		"breaking": {gateVerdict(map[string][]string{"crd-diff": {"CRD_NOT_ADDITIVE"}}, map[string]string{"crd-diff": "breaking-API"}),
			OutcomeNeedsHuman, "RECLASSIFY_BREAKING_API"},
		"env": {gateVerdict(map[string][]string{"regen-clean": {"REGEN_FAILED"}, "crd-diff": {"CRD_COMPAT_RUN_FAILED"}}, nil),
			OutcomeFailed, "GATE_ENV"},
		"other": {gateVerdict(map[string][]string{"regen-clean": {"REGEN_FAILED"}, "build": {"BUILD_FAILED"}}, nil),
			OutcomeNeedsHuman, "GATE_FAILED"},
	} {
		require.NoError(t, dod.Consistent(&c.v), name)
		f := newBumpFixture(t)
		f.verdict = c.v
		rep := Run(context.Background(), f.options())
		assert.Equal(t, Result{Outcome: c.outcome, Reason: c.reason, PR: "https://github.com/" + testRepo + "/pull/1"}, rep.Result, name)
		assert.True(t, f.forge.PRs[testRepo][0].Draft, name)
		assert.Equal(t, "failure", f.status(rep.Head, ContextGate), name)
	}
}

func TestBumpStops(t *testing.T) {
	for name, c := range map[string]struct {
		setup  func(f *bumpFixture)
		result Result
	}{
		"at target": {func(f *bumpFixture) {
			f.ctrl.Write(metaPath, genMeta(f.cgSHA, "v1.97.3", "x"))
			f.ctrl.Commit("already bumped")
		}, Result{OutcomeNoChange, "ALREADY_AT_TARGET", ""}},
		"newer branch": {func(f *bumpFixture) {
			g := gitOps{dir: f.ctrl.Dir, run: dod.ExecRunner}
			base, _ := g.revParse(context.Background(), "HEAD")
			f.ctrl.Git("checkout", "--quiet", "--detach") // commitBump commits on HEAD; keep main at base
			f.ctrl.Write(metaPath, genMeta(f.cgSHA, "v1.98.0", "x"))
			c, err := g.commitBump(context.Background(), base, "newer", "ack-bot", botEmail)
			require.NoError(f.t, err)
			require.NoError(f.t, g.push(context.Background(), f.remote, svc, c, ""))
			f.fresh()
		}, Result{OutcomeNoChange, "NEWER_BUMP_OPEN", ""}},
		"closed by a human": {func(f *bumpFixture) {
			f.forge.Seed(testRepo, PR{State: "closed", HeadRef: Branch(svc), BaseRef: "main", Author: "ack-bot", Body: "x\n\nWork-Item: " + wi + "\n"})
		}, Result{OutcomeNeedsHuman, "PR_CLOSED_BY_HUMAN", "https://github.com/" + testRepo + "/pull/1"}},
		"retargeted": {func(f *bumpFixture) {
			f.forge.Seed(testRepo, PR{State: "open", HeadRef: Branch(svc), BaseRef: "release-1", Author: "ack-bot"})
		}, Result{OutcomeNeedsHuman, "BRANCH_MISMATCH", "https://github.com/" + testRepo + "/pull/1"}},
		"merged into another branch": {func(f *bumpFixture) {
			f.forge.Seed(testRepo, PR{State: "closed", Merged: true, HeadRef: Branch(svc), BaseRef: "release-1", Author: "ack-bot",
				Body: "x\n\nWork-Item: " + wi + "\n"})
		}, Result{OutcomeNeedsHuman, "PR_CLOSED_BY_HUMAN", "https://github.com/" + testRepo + "/pull/1"}},
		"codegen too old": {func(f *bumpFixture) {
			f.codegen.Write("cmd/ack-generate/command/root.go", "package command\n")
			f.cgSHA = f.codegen.Commit("old code-generator")
			f.ctrl.Write(metaPath, genMeta(f.cgSHA, "", "x"))
			f.ctrl.Commit("generated with an old code-generator")
		}, Result{OutcomeNeedsHuman, "CODEGEN_TOO_OLD", ""}},
		"build fails": {func(f *bumpFixture) { f.failMake = "pkg/resource/bucket/sdk.go: undefined: svcsdk.Logging" },
			Result{OutcomeNeedsHuman, "BUILD_CONTROLLER_FAILED", ""}},
		"build fails on the network": {func(f *bumpFixture) { f.failMake = "dial tcp: lookup proxy.golang.org: i/o timeout" },
			Result{OutcomeFailed, "REGEN_ENV_FAILED", ""}},
		"version not on the proxy": {func(f *bumpFixture) {
			f.failGet = "go: github.com/aws/aws-sdk-go-v2/service/s3@v1.97.3: reading https://proxy.golang.org/...: 404 Not Found"
		}, Result{OutcomeNeedsHuman, "SDK_VERSION_UNAVAILABLE", ""}},
		"no crd-compat release": {func(f *bumpFixture) { f.noACKGenerate = true }, Result{OutcomeNeedsHuman, "CRD_COMPAT_UNPINNED", ""}},
		"no attribution-gen":    {func(f *bumpFixture) { f.noAttribution = true }, Result{OutcomeNeedsHuman, "ATTRIBUTION_FAILED", ""}},
		"go get fails":          {func(f *bumpFixture) { f.failGet = "go: conflicting requirements" }, Result{OutcomeNeedsHuman, "GO_GET_FAILED", ""}},
		"gate errors":           {func(f *bumpFixture) { f.gateErr = errors.New("no verdict") }, Result{OutcomeFailed, "GATE_ERROR", ""}},
		"dirty checkout":        {func(f *bumpFixture) { f.ctrl.Write("stray.txt", "x") }, Result{OutcomeFailed, "DIRTY_CHECKOUT", ""}},
		"no diff":               {func(f *bumpFixture) { f.noRegen = true }, Result{OutcomeNeedsHuman, "NO_DIFF", ""}},
	} {
		f := newBumpFixture(t)
		c.setup(f)
		o := f.options()
		if f.noAttribution {
			o.AttributionGen = ""
		}
		if f.noACKGenerate {
			o.ACKGenerate = ""
		}
		rep := Run(context.Background(), o)
		assert.Equal(t, c.result, rep.Result, name)
		if c.result.Reason != "NEWER_BUMP_OPEN" {
			_, pushed := f.remoteHead()
			assert.False(t, pushed, name+": nothing pushed")
		}
		for _, call := range f.forge.Calls {
			assert.NotRegexp(t, `^(CreatePR|EditPR|SetStatus)`, call, name)
		}
	}
}

func TestRegenerateKeepsTheFailedStepsOutput(t *testing.T) {
	f := newBumpFixture(t)
	f.failMake = "undefined: svcsdk.Logging"
	o := f.options()
	rep := Run(context.Background(), o)
	require.Equal(t, "BUILD_CONTROLLER_FAILED", rep.Reason)
	b, err := os.ReadFile(filepath.Join(o.ArtifactsDir, "regen-2-build-controller.log"))
	require.NoError(t, err)
	assert.Equal(t, "make output\nundefined: svcsdk.Logging", string(b), "stdout and stderr in full")
}

func TestBumpPushesOnlyTheBumpBranch(t *testing.T) {
	f := newBumpFixture(t)
	Run(context.Background(), f.options())
	f.fresh()
	f.ctrl.Write("README.md", "news\n")
	f.ctrl.Commit("main moved")
	Run(context.Background(), f.options())
	pushRE := regexp.MustCompile(`^git push --quiet --no-verify --porcelain --force-with-lease=refs/heads/autopilot/s3/sdk-bump:(?:[0-9a-f]{40})? file://\S+ [0-9a-f]{40}:refs/heads/autopilot/s3/sdk-bump$`)
	pushes := 0
	for _, r := range f.runs {
		if strings.HasPrefix(r, "git push") {
			pushes++
			assert.Regexp(t, pushRE, r)
		}
	}
	assert.Equal(t, 2, pushes)
}

func TestBumpGivesTheTokenOnlyToPush(t *testing.T) {
	f := newBumpFixture(t)
	o := f.options()
	o.PushToken = "ghp_secret"
	rep := Run(context.Background(), o)
	require.True(t, rep.Pushed)
	header := "GIT_CONFIG_VALUE_3=Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_secret"))
	pushes := 0
	for i, r := range f.runs {
		joined := strings.Join(f.envs[i], "\n")
		if strings.HasPrefix(r, "git push") {
			pushes++
			assert.Contains(t, f.envs[i], header)
			assert.Contains(t, f.envs[i], "GIT_CONFIG_KEY_2=credential.helper")
			continue
		}
		assert.NotContains(t, joined, "Authorization", r)
		assert.NotContains(t, joined, base64.StdEncoding.EncodeToString([]byte("x-access-token:ghp_secret")), r)
	}
	assert.Equal(t, 1, pushes)
	for _, g := range f.gate {
		assert.NotContains(t, fmt.Sprintf("%+v", g), "ghp_secret", "dod never sees the token")
	}
}

// A build step runs as the same user in and next to the checkout: whatever
// it puts in .git, the git commands after it (commit, push) run nothing of it.
func TestBumpIgnoresHooksABuildStepWrites(t *testing.T) {
	f := newBumpFixture(t)
	marker := filepath.Join(t.TempDir(), "hook-ran")
	f.onMake = func() {
		for _, h := range []string{"post-commit", "reference-transaction", "pre-push"} {
			require.NoError(t, os.WriteFile(filepath.Join(f.ctrl.Dir, ".git", "hooks", h), []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o755))
		}
	}
	rep := Run(context.Background(), f.options())
	require.Equal(t, OutcomePROpened, rep.Outcome)
	assert.True(t, rep.Pushed)
	assert.NoFileExists(t, marker)
}

func TestBumpStopsWhenTheGitConfigChanges(t *testing.T) {
	setURL := func(f *bumpFixture) {
		f.ctrl.Git("config", "url.https://example.com/.insteadOf", "https://github.com/")
	}
	for name, setup := range map[string]func(f *bumpFixture){
		"during regeneration": func(f *bumpFixture) { f.onMake = func() { setURL(f) } },
		"during the gate": func(f *bumpFixture) {
			gate := f.options().Gate
			f.gateHook = func(ctx context.Context, o dod.Options) (*dod.Verdict, error) {
				setURL(f)
				return gate(ctx, o)
			}
		},
	} {
		f := newBumpFixture(t)
		setup(f)
		rep := Run(context.Background(), f.options())
		assert.Equal(t, [2]string{OutcomeNeedsHuman, "CHECKOUT_TAMPERED"}, [2]string{rep.Outcome, rep.Reason}, name)
		_, pushed := f.remoteHead()
		assert.False(t, pushed, name+": nothing pushed")
		assert.False(t, rep.Pushed, name)
	}
}

func TestRunRefusesUnsafeOptions(t *testing.T) {
	f := newBumpFixture(t)
	for name, mutate := range map[string]func(*Options){
		"write to a file remote":    func(o *Options) { o.Write = true },
		"write without a work item": func(o *Options) { o.Write, o.Remote, o.WorkItem, o.ChangeClass = true, "", "", "" },
		"GitHub forge, no --write":  func(o *Options) { o.Forge = writingForge{NewFakeForge("x")} },
		"another remote":            func(o *Options) { o.Remote = "https://github.com/someone/s3-controller.git" },
		"bad mode":                  func(o *Options) { o.Mode = "merge" },
		"bad service":               func(o *Options) { o.Service = "S3" },
		"no gate":                   func(o *Options) { o.Gate = nil },
		// A published bump never builds next to the token.
		"write without a sandbox": func(o *Options) {
			o.Write, o.Remote, o.Forge, o.BuildSandbox = true, "", writingForge{NewFakeForge("x")}, nil
		},
	} {
		o := f.options()
		mutate(&o)
		assert.Equal(t, Result{Outcome: OutcomeNeedsHuman, Reason: "INVALID_INPUT"}, Run(context.Background(), o).Result, name)
	}
	assert.Empty(t, f.forge.Calls)
	assert.Empty(t, f.runs)
}

// writingForge is a FakeForge that reports it writes to GitHub.
type writingForge struct{ *FakeForge }

func (writingForge) Writes() bool { return true }

// The codegen and runtime checkouts are fresh worktrees in unrelated temporary
// directories: build-controller-release.sh looks for ack-generate and the
// templates at a GOPATH-relative path, and for the runtime next to the
// code-generator, unless told where they are (as dod's regen-clean is).
func TestRegeneratePointsMakeAtTheCodegenWorktree(t *testing.T) {
	type call struct {
		dir string
		env []string
	}
	var makes []call
	run := func(_ context.Context, dir string, env []string, name string, _ ...string) ([]byte, []byte, error) {
		if name == "make" {
			makes = append(makes, call{dir, env})
		}
		return nil, nil, nil
	}
	o := Options{Inputs: Inputs{Service: svc}, ControllerDir: "/work/controller", CacheDir: "/work/cache",
		AttributionGen: "/work/bin/attribution-gen", Run: run, Log: io.Discard}
	cg, rt := "/work/cg", "/work/rt"
	outcome, why := regenerate(context.Background(), o, Target{Package: "s3", Version: "v1.97.3"}, cg, rt)
	require.Equal(t, [2]string{}, [2]string{outcome, why})
	require.Len(t, makes, 2)
	for _, m := range makes {
		assert.Equal(t, cg, m.dir)
		assert.Contains(t, m.env, "ACK_GENERATE_BIN_PATH="+filepath.Join(cg, "bin", "ack-generate"))
		assert.Contains(t, m.env, "TEMPLATES_DIR="+filepath.Join(cg, "templates"))
		assert.Contains(t, m.env, "RUNTIME_CRD_DIR="+filepath.Join(rt, "config"))
		assert.Contains(t, m.env, "RUNTIME_DIR="+rt)
		assert.Contains(t, m.env, "ACK_GENERATE_CACHE_DIR=/work/cache")
	}
}

// TestBumpRunsEveryBuildStepInTheSandbox: with BuildSandbox, every
// regeneration step and crd-compat-check runs as the sandbox, with its
// environment on the command line and no token anywhere in it; git runs as
// the root process. The controller checkout is opened for writing, the
// code-generator and runtime worktrees for reading, code-generator's bin/
// for writing. The gate gets the sandbox for its build check and for its
// other steps (regen-clean's make writes only its scratch clone).
func TestBumpRunsEveryBuildStepInTheSandbox(t *testing.T) {
	f := newBumpFixture(t)
	o := f.sandboxedOptions()
	o.PushToken = "ghp_secret"
	rep := Run(context.Background(), o)
	require.Equal(t, OutcomePROpened, rep.Outcome, rep.Reason)
	assert.Equal(t, []string{"go", "make", "go", "make", "/opt/bin/attribution-gen", "/opt/codegen/bin/ack-generate"}, f.sandboxed)
	for i, r := range f.runs {
		if !strings.HasPrefix(r, "git ") {
			continue
		}
		assert.NotContains(t, f.sandboxed, "git", "git runs as root (%d)", i)
	}
	for _, env := range f.envs {
		for _, kv := range env {
			assert.NotContains(t, kv, "ghp_secret")
		}
	}
	require.Len(t, f.prepared, len(f.sandboxed))
	for _, d := range f.prepared {
		assert.Equal(t, []string{f.ctrl.Dir}, d.Write)
		require.Len(t, d.Read, 2)
		assert.Equal(t, "bin", filepath.Base(d.WriteTop[0]))
		assert.Equal(t, filepath.Dir(d.WriteTop[0]), d.Read[0], "code-generator's worktree is read, its bin/ written")
	}

	require.Len(t, f.gate, 1)
	g := f.gate[0]
	assert.Equal(t, []string{fakeSandbox}, g.BuildSandbox)
	f.sandboxed, f.prepared = nil, nil
	_, _, err := g.Run(context.Background(), f.codegen.Dir, []string{"SERVICE_CONTROLLER_SOURCE_PATH=" + f.ctrl.Dir, "AWS_SERVICE_SDK_VERSION=v1.97.3"}, "make", "build-controller")
	require.NoError(t, err)
	assert.Equal(t, []string{"make"}, f.sandboxed, "regen-clean's make runs in the sandbox")
	require.Len(t, f.prepared, 1)
	assert.Equal(t, []string{f.ctrl.Dir}, f.prepared[0].Write, "regen-clean writes its scratch clone")
	f.sandboxed = nil
	_, _, _ = g.Run(context.Background(), f.ctrl.Dir, nil, fakeSandbox, "env", "go", "mod", "tidy")
	assert.Equal(t, []string{"go"}, f.sandboxed, "the build check's own sandbox prefix is not wrapped twice")
}

// TestSandboxFailureIsTheEnvironment: a step the sandbox cannot run is
// REGEN_ENV_FAILED (backed off), never the bump's own failure.
func TestSandboxFailureIsTheEnvironment(t *testing.T) {
	f := newBumpFixture(t)
	o := f.sandboxedOptions()
	o.prepareDirs = func(sandboxDirs) error { return errors.New("chown: operation not permitted") }
	rep := Run(context.Background(), o)
	assert.Equal(t, Result{Outcome: OutcomeFailed, Reason: "REGEN_ENV_FAILED"}, rep.Result)
	assert.Empty(t, f.sandboxed, "nothing ran unsandboxed or at all")
}

// TestPrepareDirs: Write opens everything below the directory to the
// sandbox group but the directory itself and .git; WriteTop the directory
// too; Read only reads (walk); symlinks are left alone. Without root, Lchown to the
// sandbox gid fails: that is an error, never a silent read-only tree.
func TestPrepareDirs(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("checks the non-root failure")
	}
	dir := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "ctrl", "apis"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ctrl", "apis", "x.go"), []byte("x"), 0o600))
	assert.Error(t, prepareDirs(sandboxDirs{Write: []string{filepath.Join(dir, "ctrl")}}))

	ro := filepath.Join(dir, "ro")
	require.NoError(t, os.MkdirAll(filepath.Join(ro, "sub"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(ro, "sub", "f"), []byte("x"), 0o600))
	require.NoError(t, os.Symlink("/etc/passwd", filepath.Join(ro, "link")))
	require.NoError(t, walk(ro, false, false))
	for p, want := range map[string]os.FileMode{ro: 0o755, filepath.Join(ro, "sub"): 0o755, filepath.Join(ro, "sub", "f"): 0o644} {
		info, err := os.Stat(p)
		require.NoError(t, err)
		assert.Equal(t, want, info.Mode().Perm(), p)
	}
}
