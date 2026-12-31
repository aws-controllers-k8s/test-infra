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

package dod

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod/dodtest"
)

// noTools is a Runner a static run without --ack-generate must never call:
// git runs directly, not through the Runner, and nothing else may run.
func noTools(t *testing.T) Runner {
	return func(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, []byte, error) {
		t.Errorf("a static run ran %s %v", name, args)
		return nil, nil, errors.New("no tools")
	}
}

// crdCompatOnly is a Runner for a static run with --ack-generate: it answers
// exactly crd-compat-check (fakeTools checks its arguments and that it runs
// in the scratch clone), records every call, and fails anything else.
func crdCompatOnly(t *testing.T, f fixture, doc []byte, calls *[]string) Runner {
	inner := fakeTools(t, f, doc, 0)
	return func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
		*calls = append(*calls, name+" "+strings.Join(args, " "))
		if !strings.HasSuffix(name, "/ack-generate") || len(args) == 0 || args[0] != "crd-compat-check" {
			t.Errorf("a static run ran %s %v", name, args)
			return nil, nil, errors.New("no tools")
		}
		return inner(ctx, dir, env, name, args...)
	}
}

// cacheModel writes testdata/widgets.json where fetchModelFile would put the
// core pin's model, and records the fetch.
func cacheModel(t *testing.T, calls *[]string) modelFetcher {
	return func(_ context.Context, cacheDir, core, pkg, model, service string) error {
		*calls = append(*calls, strings.Join([]string{core, pkg, model, service}, " "))
		b, err := os.ReadFile("testdata/widgets.json")
		require.NoError(t, err)
		dir := filepath.Join(cacheDir, "models", core, "codegen", "sdk-codegen", "aws-models")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		return os.WriteFile(filepath.Join(dir, model+".json"), b, 0o644)
	}
}

// staticOptions is options for --checks static: no code-generator.
func staticOptions(t *testing.T, f fixture) Options {
	o := options(t, f)
	o.CheckSet, o.CodegenDir, o.Run = CheckSetStatic, "", noTools(t)
	return o
}

// execOptions is options for --checks exec: none of the static inputs.
func execOptions(t *testing.T, f fixture) Options {
	o := options(t, f)
	o.CheckSet, o.CRDCompatJSON, o.SDKModelPath = CheckSetExec, nil, ""
	return o
}

func checkByID(checks []Check, id string) (Check, bool) {
	for _, c := range checks {
		if c.ID == id {
			return c, true
		}
	}
	return Check{}, false
}

func TestRunStaticDelegatesTheExecChecks(t *testing.T) {
	f := sdkBump(t)
	o := staticOptions(t, f)
	o.DelegatedRef = "launch:dod-exec-1@" + f.head
	v, err := Run(context.Background(), o)
	require.NoError(t, err)
	require.NoError(t, Consistent(v))
	assert.Equal(t, StatusPending, v.Verdict, "%v", v.Reasons)
	assert.Empty(t, v.Reasons)
	assert.Equal(t, CheckSetStatic, v.CheckSet)
	assert.Equal(t, o.DelegatedRef, v.DelegatedRef)
	assert.Empty(t, v.Inputs.CodegenSHA, "no code-generator in a static run")
	var ids []string
	for _, c := range v.Checks {
		ids = append(ids, c.ID)
		if slices.Contains(ExecChecks, c.ID) {
			assert.Equal(t, DelegatedCheck(c.ID).Status, c.Status, c.ID)
			assert.Equal(t, []string{ReasonDelegated}, c.Reasons, c.ID)
			assert.True(t, c.Binding, "%s binds an SDK-bump, elsewhere", c.ID)
			continue
		}
		assert.Equal(t, StatusPass, c.Status, "%s %v", c.ID, c.Reasons)
	}
	assert.Equal(t, CheckOrder, ids, "a static verdict still lists every check")

	b, err := Marshal(v)
	require.NoError(t, err)
	var text bytes.Buffer
	require.NoError(t, WriteText(&text, v, Digest(b)))
	assert.Contains(t, text.String(), "verdict pending")
	assert.Contains(t, text.String(), "delegated build,regen-clean: not run here")
}

// A static run may run ack-generate crd-compat-check, which only parses the
// PR's CRD YAML, and nothing else besides git.
func TestRunStaticRunsOnlyCRDCompatCheck(t *testing.T) {
	f := sdkBump(t)
	o := staticOptions(t, f)
	var calls []string
	o.CRDCompatJSON, o.ACKGenerate = nil, "/opt/codegen/bin/ack-generate"
	o.Run = crdCompatOnly(t, f, compatJSON(t, f.base), &calls)
	v, err := Run(context.Background(), o)
	require.NoError(t, err)
	require.NoError(t, Consistent(v))
	assert.Equal(t, StatusPending, v.Verdict, "%v", v.Reasons)
	assert.Equal(t, "ack-generate", v.Inputs.CRDCompatSource)
	assert.Equal(t, []string{"/opt/codegen/bin/ack-generate crd-compat-check --output json --base-ref " + f.base}, calls)
}

// A static run fetches the head pin's model into the cache as data, the way
// regeneration does in an all run; an all run leaves that to regeneration.
func TestRunStaticFetchesTheSDKModel(t *testing.T) {
	f := sdkBump(t)
	o := staticOptions(t, f)
	var fetches []string
	o.SDKModelPath, o.CacheDir, o.fetchModel = "", t.TempDir(), cacheModel(t, &fetches)
	v, err := Run(context.Background(), o)
	require.NoError(t, err)
	assert.Equal(t, StatusPending, v.Verdict, "%v", v.Reasons)
	assert.Equal(t, []string{"v1.48.0 widgets widgets "}, fetches)
	assert.Equal(t, "v1.48.0 widgets.json", v.Inputs.SDKModel)
	assert.NotEmpty(t, v.Inputs.SDKModelSHA256)

	// A warm cache is read, not fetched again.
	fetches = nil
	_, err = Run(context.Background(), o)
	require.NoError(t, err)
	assert.Empty(t, fetches)

	// An all run never fetches: regeneration fills the cache.
	a := options(t, f)
	a.SDKModelPath, a.CacheDir, a.fetchModel = "", t.TempDir(), cacheModel(t, &fetches)
	_, err = Run(context.Background(), a)
	require.NoError(t, err)
	assert.Empty(t, fetches)
}

// The PR controls the pin and the model name; one that is not a plain version
// or name is not fetched (it would go into the URL and the cache path), and
// the checks that need the model fail rather than give no verdict.
func TestRunStaticDoesNotFetchABadPin(t *testing.T) {
	for name, edit := range map[string]func(f *fixture){
		"pin":   func(f *fixture) { f.repo.Write(metadataPath, "aws_sdk_go_version: v1.48.0/../../x\n") },
		"model": func(f *fixture) { f.repo.Write("generator.yaml", "sdk_names:\n  model_name: \"wid gets?\"\n") },
	} {
		f := sdkBump(t)
		edit(&f)
		f.head = f.repo.CommitAs(dodtest.Bot, "edit"+bumpTrailers)
		o := staticOptions(t, f)
		var fetches []string
		o.SDKModelPath, o.CacheDir, o.fetchModel = "", t.TempDir(), cacheModel(t, &fetches)
		o.CRDCompatJSON = compatJSON(t, f.base, f.head)
		v, err := Run(context.Background(), o)
		require.NoError(t, err, name)
		assert.Empty(t, fetches, name)
		assert.Equal(t, StatusFail, v.Verdict, name)
		assert.Contains(t, v.Reasons, "sensitive-field:SDK_MODEL_MISSING", name)
	}
}

// A failing check that ran fails a static verdict: the exec job cannot pass it.
func TestRunStaticFailureIsFinal(t *testing.T) {
	f := sdkBump(t)
	f.repo.Write("pkg/resource/widget/hook.go", "package widget\n")
	f.head = f.repo.CommitAs(dodtest.Bot, "hook"+bumpTrailers)
	o := staticOptions(t, f)
	o.CRDCompatJSON = compatJSON(t, f.base, f.head)
	v, err := Run(context.Background(), o)
	require.NoError(t, err)
	require.NoError(t, Consistent(v))
	assert.Equal(t, StatusFail, v.Verdict)
	assert.Contains(t, v.Reasons, "path-allowlist:PATH_NOT_ALLOWED")
	assert.Equal(t, ClassHandWritten, v.ReclassifyTo)
	assert.Equal(t, []string{CheckBuild, CheckRegenClean}, sortedUnique(v.Delegated))
}

func TestRunExecRunsOnlyBuildAndRegen(t *testing.T) {
	f := sdkBump(t)
	o := execOptions(t, f)
	var ran []string
	inner := o.Run
	o.Run = func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
		ran = append(ran, name)
		return inner(ctx, dir, env, name, args...)
	}
	r, err := RunExec(context.Background(), o)
	require.NoError(t, err)
	assert.Equal(t, StatusPass, r.Outcome, "%v", r.Reasons)
	assert.Equal(t, ExecSchema, r.Schema)
	assert.Equal(t, ExecNotice, r.Notice)
	assert.Equal(t, f.head, r.Subject.HeadSHA)
	assert.Equal(t, f.repo.Git("rev-parse", f.head+"^{tree}"), r.Subject.HeadTree)
	assert.Equal(t, f.repo.Git("-C", f.codegen, "rev-parse", "HEAD"), r.CodegenSHA)
	var ids []string
	for _, c := range r.Checks {
		ids = append(ids, c.ID)
		assert.True(t, c.Binding, c.ID)
	}
	assert.Equal(t, []string{CheckRegenClean, CheckBuild}, ids)
	assert.Contains(t, ran, "make")
	assert.Contains(t, ran, "go")
	assert.NotContains(t, ran, "/opt/codegen/bin/ack-generate")

	b, err := MarshalExecResult(r)
	require.NoError(t, err)
	var back ExecResult
	require.NoError(t, json.Unmarshal(b, &back))
	assert.Equal(t, *r, back)
	_, err = ParseVerdict(b)
	assert.Error(t, err, "an exec result is not a verdict")
	var text bytes.Buffer
	require.NoError(t, WriteExecText(&text, r))
	assert.Contains(t, text.String(), "exec pass head="+f.head)
	assert.Contains(t, text.String(), "no gate reads or trusts this file")
}

func TestRunExecFails(t *testing.T) {
	f := sdkBump(t)
	o := execOptions(t, f)
	inner := o.Run
	o.Run = func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
		if name == "go" {
			return nil, []byte("FAIL"), exitCode(1)
		}
		return inner(ctx, dir, env, name, args...)
	}
	r, err := RunExec(context.Background(), o)
	require.NoError(t, err)
	assert.Equal(t, StatusFail, r.Outcome)
	require.NotEmpty(t, r.Reasons)
	for _, reason := range r.Reasons {
		assert.Regexp(t, `^build:`, reason)
	}
	c, ok := checkByID(r.Checks, CheckBuild)
	require.True(t, ok)
	assert.Equal(t, StatusFail, c.Status)

	// A skipped binding exec check fails, as in a verdict.
	o = execOptions(t, f)
	o.Skip = []string{CheckBuild}
	r, err = RunExec(context.Background(), o)
	require.NoError(t, err)
	assert.Equal(t, StatusFail, r.Outcome)
	assert.Equal(t, []string{"build:SKIPPED_BY_FLAG"}, r.Reasons)
	assert.Equal(t, []string{CheckBuild}, r.SkippedByFlag)
}

func TestRunCheckSetRejectsOptions(t *testing.T) {
	f := sdkBump(t)
	for name, tc := range map[string]struct {
		opts func(*testing.T, fixture) Options
		mut  func(*Options)
		exec bool // RunExec, not Run
	}{
		"unknown set":                 {options, func(o *Options) { o.CheckSet = "some" }, false},
		"exec through Run":            {execOptions, func(*Options) {}, false},
		"all through RunExec":         {options, func(*Options) {}, true},
		"static through RunExec":      {staticOptions, func(*Options) {}, true},
		"static with both documents":  {staticOptions, func(o *Options) { o.ACKGenerate = "/x/ack-generate" }, false},
		"static with codegen":         {staticOptions, func(o *Options) { o.CodegenDir = f.codegen }, false},
		"static with runtime":         {staticOptions, func(o *Options) { o.RuntimeDir = f.codegen }, false},
		"static with a sandbox":       {staticOptions, func(o *Options) { o.BuildSandbox = []string{"/x/sandbox"} }, false},
		"static skips build":          {staticOptions, func(o *Options) { o.Skip = []string{CheckBuild} }, false},
		"static bad delegated ref":    {staticOptions, func(o *Options) { o.DelegatedRef = "a b" }, false},
		"all with delegated ref":      {options, func(o *Options) { o.DelegatedRef = "launch:1" }, false},
		"exec with delegated ref":     {execOptions, func(o *Options) { o.DelegatedRef = "launch:1" }, true},
		"exec with crd document":      {execOptions, func(o *Options) { o.CRDCompatJSON = compatJSON(t, f.base, f.head) }, true},
		"exec with ack-generate":      {execOptions, func(o *Options) { o.ACKGenerate = "/x/ack-generate" }, true},
		"exec with sdk model":         {execOptions, func(o *Options) { o.SDKModelPath = "testdata/widgets.json" }, true},
		"exec with pr body":           {execOptions, func(o *Options) { o.PRBody = []byte("body") }, true},
		"exec skips a static check":   {execOptions, func(o *Options) { o.Skip = []string{CheckLeaks} }, true},
		"exec skips an unknown check": {execOptions, func(o *Options) { o.Skip = []string{"nope"} }, true},
	} {
		o := tc.opts(t, f)
		o.Run = func(context.Context, string, []string, string, ...string) ([]byte, []byte, error) {
			t.Errorf("%s: a rejected run ran a tool", name)
			return nil, nil, errors.New("no tools")
		}
		mut := tc.mut
		mut(&o)
		var err error
		if tc.exec {
			_, err = RunExec(context.Background(), o)
		} else {
			_, err = Run(context.Background(), o)
		}
		assert.Error(t, err, name)
	}
}

// The default set is all: a run that names none is today's run.
func TestRunDefaultCheckSetIsAll(t *testing.T) {
	f := sdkBump(t)
	a, err := Run(context.Background(), options(t, f))
	require.NoError(t, err)
	o := options(t, f)
	o.CheckSet = CheckSetAll
	b, err := Run(context.Background(), o)
	require.NoError(t, err)
	ab, err := Marshal(a)
	require.NoError(t, err)
	bb, err := Marshal(b)
	require.NoError(t, err)
	assert.Equal(t, string(ab), string(bb))
	assert.Equal(t, StatusPass, a.Verdict)
	assert.Equal(t, CheckSetAll, a.CheckSet)
	assert.Empty(t, a.Delegated)
	assert.Empty(t, a.DelegatedRef)
}

// nonRegularCRDs are heads whose CRD paths crd-compat-check must not read:
// a symlinked CRD file, a symlinked CRD directory, a symlinked parent. Each
// returns the path dod reports.
var nonRegularCRDs = map[string]func(t *testing.T, f *fixture, target string) string{
	"file symlink": func(t *testing.T, f *fixture, target string) string {
		p := "config/crd/bases/widgets.yaml"
		f.repo.Remove(p)
		require.NoError(t, os.Symlink(target, filepath.Join(f.repo.Dir, p)))
		return p
	},
	"directory symlink": func(t *testing.T, f *fixture, target string) string {
		require.NoError(t, os.MkdirAll(filepath.Join(f.repo.Dir, "helm"), 0o755))
		require.NoError(t, os.Symlink(filepath.Dir(target), filepath.Join(f.repo.Dir, "helm", "crds")))
		return "helm/crds"
	},
	"parent symlink": func(t *testing.T, f *fixture, target string) string {
		require.NoError(t, os.RemoveAll(filepath.Join(f.repo.Dir, "config")))
		require.NoError(t, os.Symlink(filepath.Dir(target), filepath.Join(f.repo.Dir, "config")))
		return "config"
	},
}

// A head whose CRD paths hold anything but regular files fails crd-diff
// (binding) with CRD_PATH_NOT_REGULAR_FILE, and crd-compat-check, which
// reads them with os.ReadFile in the job that holds the signing key, never
// runs.
func TestRunRefusesNonRegularCRDPaths(t *testing.T) {
	for name, edit := range nonRegularCRDs {
		f := sdkBump(t)
		secret := filepath.Join(t.TempDir(), "key")
		require.NoError(t, os.WriteFile(secret, []byte("signing key"), 0o600))
		bad := edit(t, &f, secret)
		f.head = f.repo.CommitAs(dodtest.Bot, "edit"+bumpTrailers)

		o := staticOptions(t, f)
		var calls []string
		o.CRDCompatJSON, o.ACKGenerate = nil, "/opt/codegen/bin/ack-generate"
		o.Run = crdCompatOnly(t, f, compatJSON(t, f.base), &calls)
		v, err := Run(context.Background(), o)
		require.NoError(t, err, name)
		assert.Empty(t, calls, "%s: crd-compat-check must not run", name)
		assert.Equal(t, StatusFail, v.Verdict, name)
		assert.Contains(t, v.Reasons, "crd-diff:"+ReasonCRDPathNotRegular, name)
		c, ok := checkByID(v.Checks, CheckCRDDiff)
		require.True(t, ok, name)
		assert.True(t, c.Binding, name)
		require.NotEmpty(t, c.Findings, name)
		assert.Equal(t, bad, c.Findings[0].File, name)
		require.NoError(t, Consistent(v), name)

		// A document given as a file is refused for the same head.
		o = staticOptions(t, f)
		o.CRDCompatJSON = compatJSON(t, f.base, f.head)
		v, err = Run(context.Background(), o)
		require.NoError(t, err, name)
		assert.Contains(t, v.Reasons, "crd-diff:"+ReasonCRDPathNotRegular, name)
	}
}

// The same holds for an all run, which also runs crd-compat-check.
func TestRunAllRefusesASymlinkedCRD(t *testing.T) {
	f := sdkBump(t)
	secret := filepath.Join(t.TempDir(), "key")
	require.NoError(t, os.WriteFile(secret, []byte("signing key"), 0o600))
	nonRegularCRDs["file symlink"](t, &f, secret)
	f.head = f.repo.CommitAs(dodtest.Bot, "edit"+bumpTrailers)
	delete(f.regen, "config/crd/bases/widgets.yaml")
	o := options(t, f)
	o.CRDCompatJSON, o.ACKGenerate = nil, "/opt/codegen/bin/ack-generate"
	inner := fakeTools(t, f, compatJSON(t, f.base), 0)
	o.Run = func(ctx context.Context, dir string, env []string, name string, args ...string) ([]byte, []byte, error) {
		if strings.HasSuffix(name, "ack-generate") {
			t.Errorf("crd-compat-check ran: %v", args)
		}
		return inner(ctx, dir, env, name, args...)
	}
	v, err := Run(context.Background(), o)
	require.NoError(t, err)
	assert.Equal(t, StatusFail, v.Verdict)
	assert.Contains(t, v.Reasons, "crd-diff:"+ReasonCRDPathNotRegular)
	b, err := os.ReadFile(secret)
	require.NoError(t, err)
	assert.Equal(t, "signing key", string(b))
}

// Regular CRD files, executable or not, are what crd-compat-check reads.
func TestCRDPathProblemAllowsRegularFiles(t *testing.T) {
	f := sdkBump(t)
	f.repo.Write("helm/crds/widgets.yaml", crdFixture)
	require.NoError(t, os.Chmod(filepath.Join(f.repo.Dir, "helm/crds/widgets.yaml"), 0o755))
	f.repo.Write("helm/crds/sub/README.md", "x\n")
	f.repo.Write("config/rbac/role.yaml", "x\n")
	head := f.repo.CommitAs(dodtest.Bot, "edit"+bumpTrailers)
	bad, err := crdPathProblem(context.Background(), gitRepo{dir: f.repo.Dir}, head)
	require.NoError(t, err)
	assert.Empty(t, bad)
	assert.Empty(t, crdDiskProblem(f.repo.Dir))
}

// crdDiskProblem checks the checkout itself before the tool runs there.
func TestCRDDiskProblem(t *testing.T) {
	dir := t.TempDir()
	assert.Empty(t, crdDiskProblem(dir), "no CRD directories")
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "config/crd/bases"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "config/crd/bases/a.yaml"), nil, 0o644))
	assert.Empty(t, crdDiskProblem(dir))
	require.NoError(t, os.Symlink("/dev/zero", filepath.Join(dir, "config/crd/bases/b.yaml")))
	assert.Equal(t, "config/crd/bases/b.yaml", crdDiskProblem(dir))

	dir = t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "helm"), 0o755))
	require.NoError(t, os.Symlink("/etc", filepath.Join(dir, "helm/crds")))
	assert.Equal(t, "helm/crds", crdDiskProblem(dir))
}

// A submodule under a CRD path is not a regular file either. (A head that
// adds one gives no verdict before this, since the diff cannot read it, so
// this asks crdPathProblem directly.)
func TestCRDPathProblemRefusesASubmodule(t *testing.T) {
	f := sdkBump(t)
	p := "config/crd/bases/vendored.yaml"
	sub := filepath.Join(f.repo.Dir, filepath.FromSlash(p))
	require.NoError(t, os.MkdirAll(sub, 0o755))
	for _, args := range [][]string{{"init", "--quiet"}, {"-c", "user.email=x@example.com", "-c", "user.name=x", "commit", "--quiet", "--allow-empty", "-m", "sub"}} {
		out, err := exec.Command("git", append([]string{"-C", sub}, args...)...).CombinedOutput()
		require.NoError(t, err, string(out))
	}
	head := f.repo.CommitAs(dodtest.Bot, "edit"+bumpTrailers)
	bad, err := crdPathProblem(context.Background(), gitRepo{dir: f.repo.Dir}, head)
	require.NoError(t, err)
	assert.Equal(t, p, bad)
}
