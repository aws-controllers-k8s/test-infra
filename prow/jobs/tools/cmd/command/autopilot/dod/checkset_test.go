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
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod/dodtest"
)

// noTools is a Runner a static run must never call: it runs only git.
func noTools(t *testing.T) Runner {
	return func(_ context.Context, _ string, _ []string, name string, args ...string) ([]byte, []byte, error) {
		t.Errorf("a static run ran %s %v", name, args)
		return nil, nil, errors.New("no tools")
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
		"static with ack-generate":    {staticOptions, func(o *Options) { o.CRDCompatJSON, o.ACKGenerate = nil, "/x/ack-generate" }, false},
		"static with codegen":         {staticOptions, func(o *Options) { o.CodegenDir = f.codegen }, false},
		"static with runtime":         {staticOptions, func(o *Options) { o.RuntimeDir = f.codegen }, false},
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
