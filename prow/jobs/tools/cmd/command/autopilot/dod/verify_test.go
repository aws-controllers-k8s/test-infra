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

	handWritten, err := ParseVerdict([]byte(`{"schema":"ack.autopilot.verdict/v1","verdict":"pass","tool":{"name":"ack-build-tools autopilot dod","revision":"x"},"inputs":{"change_class":"SDK-bump"}}`))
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
