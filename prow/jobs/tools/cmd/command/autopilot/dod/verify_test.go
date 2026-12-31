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
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod/dodtest"
)

func TestVerify(t *testing.T) {
	ctx := context.Background()
	r := dodtest.NewRepo(t)
	r.Write("a.txt", "a\n")
	base := r.Commit("base")
	r.Write("a.txt", "b\n")
	head := r.Commit("head")

	v := consistentVerdict()
	v.Subject.BaseSHA, v.Subject.HeadSHA, v.Subject.HeadTree = base, head, r.Git("rev-parse", head+"^{tree}")
	data, err := Marshal(v)
	require.NoError(t, err)

	_, err = Verify(ctx, r.Dir, head, data, Digest(data))
	require.NoError(t, err)

	// A message-only amend (adding the trailer) keeps the tree: still valid.
	r.Git("commit", "--quiet", "--amend", "-m", "head\n\n"+Trailer(data))
	_, err = Verify(ctx, r.Dir, "HEAD", data, Digest(data))
	require.NoError(t, err)

	tampered := append([]byte{}, data...)
	tampered[len(tampered)-3] = ' '
	_, err = Verify(ctx, r.Dir, "HEAD", tampered, Digest(data))
	assert.Error(t, err)

	_, err = Verify(ctx, r.Dir, base, data, Digest(data))
	assert.True(t, errors.Is(err, ErrTreeMismatch), "%v", err)

	r.Git("checkout", "--quiet", "-b", "side", base)
	r.Write("a.txt", "side\n")
	side := r.Commit("side")
	v.Subject.BaseSHA = side
	other, err := Marshal(v)
	require.NoError(t, err)
	_, err = Verify(ctx, r.Dir, head, other, Digest(other))
	assert.True(t, errors.Is(err, ErrBaseNotAncestor), "%v", err)

	_, err = Verify(ctx, r.Dir, head, data, "sha256:00")
	assert.True(t, errors.Is(err, ErrDigestMismatch), "%v", err)
}

// consistentVerdict is what decide writes for a failing SDK-bump.
func consistentVerdict() *Verdict {
	var checks []Check
	for _, id := range CheckOrder {
		var fs []Finding
		if id == CheckPathAllowlist {
			fs = []Finding{{Signature: "PATH_NOT_ALLOWED", File: "pkg/resource/bucket/hook.go", Fails: true}}
		}
		c := newCheck(id, fs)
		if id == CheckPathAllowlist {
			c.Reclassify = ClassHandWritten
		}
		checks = append(checks, c)
	}
	checks[len(checks)-1] = skipCheck(CheckIgnore, "SKIPPED_BY_FLAG")
	v := decide(ClassSDKBump, true, checks)
	s := sampleVerdict()
	v.Tool, v.Subject, v.Inputs = s.Tool, s.Subject, s.Inputs
	return &v
}

func TestConsistent(t *testing.T) {
	require.NoError(t, Consistent(consistentVerdict()))
	// A fixture outside dod: every check passing, through Decide.
	var all []Check
	for _, id := range CheckOrder {
		all = append(all, Check{ID: id, Status: StatusPass})
	}
	fixture := Decide(ClassConfigOnly, true, all)
	fixture.Tool.Name, fixture.Inputs.ChangeClass = ToolName, ClassConfigOnly
	require.NoError(t, Consistent(&fixture))
	b, err := Marshal(consistentVerdict())
	require.NoError(t, err)
	parsed, err := ParseVerdict(b)
	require.NoError(t, err)
	require.NoError(t, Consistent(parsed), "after a round trip")

	handWritten, err := ParseVerdict([]byte(`{"schema":"ack.autopilot.verdict/v2","verdict":"pass","tool":{"name":"ack-build-tools autopilot dod","revision":"x"},"inputs":{"change_class":"SDK-bump"}}`))
	require.NoError(t, err)
	assert.ErrorIs(t, Consistent(handWritten), ErrInconsistent, "no checks")

	for name, edit := range map[string]func(v *Verdict){
		"tool":             func(v *Verdict) { v.Tool.Name = "other" },
		"class":            func(v *Verdict) { v.Inputs.ChangeClass = ClassBreakingAPI },
		"verdict":          func(v *Verdict) { v.Verdict = StatusPass },
		"reasons":          func(v *Verdict) { v.Reasons = nil },
		"reclassify":       func(v *Verdict) { v.ReclassifyTo = "" },
		"not covered":      func(v *Verdict) { v.NotCovered = nil },
		"labels":           func(v *Verdict) { v.Labels = []string{"x"} },
		"binding":          func(v *Verdict) { v.Checks[0].Binding = false },
		"check order":      func(v *Verdict) { v.Checks[0], v.Checks[1] = v.Checks[1], v.Checks[0] },
		"missing check":    func(v *Verdict) { v.Checks = v.Checks[1:] },
		"status":           func(v *Verdict) { v.Checks[0].Status = StatusPass },
		"failing findings": func(v *Verdict) { v.Checks[1].Findings = []Finding{{Signature: "X", Fails: true}} },
		"skip findings":    func(v *Verdict) { v.Checks[len(v.Checks)-1].Findings = []Finding{{Signature: "X"}} },
		"odd status":       func(v *Verdict) { v.Checks[1].Status = "maybe" },
	} {
		v := consistentVerdict()
		edit(v)
		assert.ErrorIs(t, Consistent(v), ErrInconsistent, name)
	}
}

// staticVerdict is what decide writes for a static run of an SDK-bump whose
// checks that ran all pass: build and regen-clean delegated.
func staticVerdict() *Verdict {
	var checks []Check
	for _, id := range CheckOrder {
		c := newCheck(id, nil)
		if slices.Contains(ExecChecks, id) {
			c = DelegatedCheck(id)
		}
		checks = append(checks, c)
	}
	v := decide(ClassSDKBump, true, checks)
	s := sampleVerdict()
	v.Tool, v.Subject, v.Inputs = s.Tool, s.Subject, s.Inputs
	return &v
}

// A static verdict is consistent with build and regen-clean delegated, but
// only as pending (or fail), never pass, and only with exactly those two.
func TestConsistentStatic(t *testing.T) {
	v := staticVerdict()
	require.NoError(t, Consistent(v))
	assert.Equal(t, StatusPending, v.Verdict)
	assert.Equal(t, CheckSetStatic, v.CheckSet)
	assert.Equal(t, []string{CheckRegenClean, CheckBuild}, v.Delegated, "in CheckOrder until Marshal sorts")
	withRef := staticVerdict()
	withRef.DelegatedRef = "launch:abc123@0123456789abcdef"
	require.NoError(t, Consistent(withRef))
	b, err := Marshal(staticVerdict())
	require.NoError(t, err)
	parsed, err := ParseVerdict(b)
	require.NoError(t, err)
	require.NoError(t, Consistent(parsed), "after a round trip")
	assert.Equal(t, []string{CheckBuild, CheckRegenClean}, parsed.Delegated)

	at := func(v *Verdict, id string) *Check {
		for i := range v.Checks {
			if v.Checks[i].ID == id {
				return &v.Checks[i]
			}
		}
		t.Fatalf("no check %s", id)
		return nil
	}
	for name, edit := range map[string]func(v *Verdict){
		"pending read as pass":   func(v *Verdict) { v.Verdict = StatusPass },
		"check set all":          func(v *Verdict) { v.CheckSet = CheckSetAll },
		"check set empty":        func(v *Verdict) { v.CheckSet = "" },
		"delegated dropped":      func(v *Verdict) { v.Delegated = nil },
		"delegated build only":   func(v *Verdict) { v.Delegated = []string{CheckBuild} },
		"regen-clean ran":        func(v *Verdict) { *at(v, CheckRegenClean) = newCheck(CheckRegenClean, nil) },
		"static check delegated": func(v *Verdict) { *at(v, CheckCodeScan) = DelegatedCheck(CheckCodeScan) },
		"delegated findings":     func(v *Verdict) { at(v, CheckBuild).Findings = []Finding{{Signature: "X"}} },
		"delegated labels":       func(v *Verdict) { at(v, CheckBuild).Labels = []string{LabelSensitivePath} },
		"delegated reclassify":   func(v *Verdict) { at(v, CheckBuild).Reclassify = ClassHandWritten },
		"delegated reason":       func(v *Verdict) { at(v, CheckBuild).Reasons = []string{"RAN_ELSEWHERE"} },
		"delegated binding":      func(v *Verdict) { at(v, CheckBuild).Binding = false },
		"delegated ref token":    func(v *Verdict) { v.DelegatedRef = "two words" },
	} {
		v := staticVerdict()
		edit(v)
		assert.ErrorIs(t, Consistent(v), ErrInconsistent, name)
	}

	// A failing check that ran fails the verdict whatever the delegated
	// checks do.
	failing := staticVerdict()
	*at(failing, CheckLeaks) = newCheck(CheckLeaks, []Finding{{Signature: "AWS_ACCESS_KEY", Fails: true}})
	d := decide(failing.Inputs.ChangeClass, true, failing.Checks)
	failing.Verdict, failing.Reasons = d.Verdict, d.Reasons
	require.NoError(t, Consistent(failing))
	assert.Equal(t, StatusFail, failing.Verdict)
	assert.Equal(t, []string{"leak-inventory:AWS_ACCESS_KEY"}, failing.Reasons)

	// delegated_ref belongs to static verdicts only.
	all := consistentVerdict()
	all.DelegatedRef = "launch:abc123"
	assert.ErrorIs(t, Consistent(all), ErrInconsistent)
}

// Verify accepts a consistent static verdict and returns it pending: it
// shows agreement, and the caller sees the delegated checks.
func TestVerifyStaticIsPending(t *testing.T) {
	ctx := context.Background()
	r := dodtest.NewRepo(t)
	r.Write("a.txt", "a\n")
	base := r.Commit("base")
	r.Write("a.txt", "b\n")
	head := r.Commit("head")
	v := staticVerdict()
	v.Subject.BaseSHA, v.Subject.HeadSHA, v.Subject.HeadTree = base, head, r.Git("rev-parse", head+"^{tree}")
	data, err := Marshal(v)
	require.NoError(t, err)
	got, err := Verify(ctx, r.Dir, head, data, Digest(data))
	require.NoError(t, err)
	assert.Equal(t, StatusPending, got.Verdict)
	assert.NotEqual(t, StatusPass, got.Verdict)
	assert.Equal(t, []string{CheckBuild, CheckRegenClean}, got.Delegated)
}

func TestVerifyRejectsAnInconsistentVerdict(t *testing.T) {
	ctx := context.Background()
	r := dodtest.NewRepo(t)
	r.Write("a.txt", "a\n")
	base := r.Commit("base")
	v := sampleVerdict() // one check only
	v.Subject.BaseSHA, v.Subject.HeadTree = base, r.Git("rev-parse", base+"^{tree}")
	data, err := Marshal(v)
	require.NoError(t, err)
	_, err = Verify(ctx, r.Dir, base, data, Digest(data))
	assert.ErrorIs(t, err, ErrInconsistent)
}

func TestVerifySignature(t *testing.T) {
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	data := []byte("{}\n")
	sig := []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, data)) + "\n")

	key, err := ParsePublicKey(base64.StdEncoding.EncodeToString(pub))
	require.NoError(t, err)
	require.NoError(t, VerifySignature(key, data, sig))
	assert.ErrorIs(t, VerifySignature(key, []byte("{} \n"), sig), ErrSignatureInvalid)
	assert.ErrorIs(t, VerifySignature(key, data, []byte("  \n")), ErrSignatureMissing)
	assert.ErrorIs(t, VerifySignature(key, data, []byte("not base64")), ErrSignatureInvalid)
	other, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	assert.ErrorIs(t, VerifySignature(other, data, sig), ErrSignatureInvalid)

	_, err = ParsePublicKey("AAAA")
	assert.Error(t, err)
	_, err = ParsePublicKey("!")
	assert.Error(t, err)
}

// fakeCommits answers Commits from maps.
type fakeCommits struct {
	trees     map[string]string
	ancestors map[[2]string]bool
	err       error
}

func (f fakeCommits) TreeSHA(_ context.Context, c string) (string, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.trees[c], nil
}

func (f fakeCommits) IsAncestor(_ context.Context, base, c string) (bool, error) {
	return f.ancestors[[2]string{base, c}], nil
}

func TestVerifyWith(t *testing.T) {
	v := consistentVerdict()
	v.Subject.BaseSHA, v.Subject.HeadTree = "base", "tree1"
	data, err := Marshal(v)
	require.NoError(t, err)
	want := Digest(data)
	good := fakeCommits{trees: map[string]string{"head": "tree1"}, ancestors: map[[2]string]bool{{"base", "head"}: true}}

	got, err := VerifyWith(context.Background(), good, "head", data, want)
	require.NoError(t, err)
	assert.Equal(t, v.Verdict, got.Verdict)

	_, err = VerifyWith(context.Background(), good, "head", data, "sha256:other")
	assert.ErrorIs(t, err, ErrDigestMismatch)
	_, err = VerifyWith(context.Background(), fakeCommits{trees: map[string]string{"head": "tree2"}}, "head", data, want)
	assert.ErrorIs(t, err, ErrTreeMismatch)
	_, err = VerifyWith(context.Background(), fakeCommits{trees: map[string]string{"head": "tree1"}}, "head", data, want)
	assert.ErrorIs(t, err, ErrBaseNotAncestor)
	_, err = VerifyWith(context.Background(), fakeCommits{err: errors.New("API down")}, "head", data, want)
	assert.ErrorContains(t, err, "API down")
}
