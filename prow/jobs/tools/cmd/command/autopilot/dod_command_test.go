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
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod/dodtest"
)

// mechanicalRepo is a stdlib-only module whose head raises the go directive,
// so the real go command runs offline.
func mechanicalRepo(t *testing.T) (*dodtest.Repo, string) {
	t.Helper()
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOWORK", "off")
	t.Setenv("GOFLAGS", "")
	t.Setenv("GOTOOLCHAIN", "local")
	r := dodtest.NewRepo(t)
	r.Write("go.mod", "module example.com/c\n\ngo 1.22\n")
	r.Write("main.go", "package main\n\nfunc main() {}\n")
	base := r.Commit("base")
	r.Write("go.mod", "module example.com/c\n\ngo 1.23\n")
	r.Commit("go 1.23")
	return r, base
}

func exitCodeOf(t *testing.T, err error) int {
	t.Helper()
	var ec interface{ ExitCode() int }
	require.True(t, errors.As(err, &ec), "%v", err)
	return ec.ExitCode()
}

func TestRunDodPassWritesVerdictAndTrailer(t *testing.T) {
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "json",
		verdictOut: filepath.Join(dir, "verdict.json"), trailerOut: filepath.Join(dir, "gate-verdict.txt")}
	var out bytes.Buffer
	require.NoError(t, runDod(context.Background(), f, strings.NewReader(""), &out, io.Discard))

	b, err := os.ReadFile(f.verdictOut)
	require.NoError(t, err)
	assert.Equal(t, out.String(), string(b), "stdout is the exact bytes that were hashed")
	tr, err := os.ReadFile(f.trailerOut)
	require.NoError(t, err)
	assert.Equal(t, dod.Trailer(b)+"\n", string(tr))
	v, err := dod.ParseVerdict(b)
	require.NoError(t, err)
	assert.Equal(t, dod.StatusPass, v.Verdict)

	body := filepath.Join(dir, "body.md")
	require.NoError(t, os.WriteFile(body, []byte("Bump.\n\nProducer: autopilot/x\n"+dod.Trailer(b)+"\n"), 0o644))
	var vout bytes.Buffer
	require.NoError(t, runVerify(context.Background(), verifyFlags{file: f.verdictOut, repoDir: r.Dir, commit: "HEAD", prBody: body}, &vout))
	assert.Contains(t, vout.String(), "verdict ok")

	require.NoError(t, os.WriteFile(body, []byte("no trailer\n"), 0o644))
	assert.Equal(t, 2, exitCodeOf(t, runVerify(context.Background(), verifyFlags{file: f.verdictOut, repoDir: r.Dir, commit: "HEAD", prBody: body}, io.Discard)))
}

func TestRunDodExitCodes(t *testing.T) {
	r, base := mechanicalRepo(t)
	r.Write("pkg/x.go", "package pkg\n")
	r.Commit("hand-written")
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "text"}
	var out bytes.Buffer
	err := runDod(context.Background(), f, strings.NewReader(""), &out, io.Discard)
	assert.Equal(t, 1, exitCodeOf(t, err))
	assert.Contains(t, out.String(), "verdict fail")

	f.changeClass = "breaking-API"
	assert.Equal(t, 2, exitCodeOf(t, runDod(context.Background(), f, strings.NewReader(""), io.Discard, io.Discard)))
	f.changeClass, f.output = "mechanical", "yaml"
	assert.Equal(t, 2, exitCodeOf(t, runDod(context.Background(), f, strings.NewReader(""), io.Discard, io.Discard)))
	f.output, f.crdCompat, f.prBody = "text", "-", "-"
	assert.Equal(t, 2, exitCodeOf(t, runDod(context.Background(), f, strings.NewReader(""), io.Discard, io.Discard)))
}

// TestVerifyVerdictExitCodes: 0 only for a consistent passing verdict; 1 for
// a consistent failing one (0 with --allow-fail); 2 for anything else.
func TestVerifyVerdictExitCodes(t *testing.T) {
	ctx := context.Background()
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	pass := filepath.Join(dir, "pass.json")
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "json", verdictOut: pass}
	require.NoError(t, runDod(ctx, f, strings.NewReader(""), io.Discard, io.Discard))
	pb, err := os.ReadFile(pass)
	require.NoError(t, err)

	r.Write("pkg/x.go", "package pkg\n")
	r.Commit("hand-written")
	failing := filepath.Join(dir, "fail.json")
	f.verdictOut = failing
	require.Equal(t, 1, exitCodeOf(t, runDod(ctx, f, strings.NewReader(""), io.Discard, io.Discard)))
	fb, err := os.ReadFile(failing)
	require.NoError(t, err)

	verify := func(file, commit, want string, allowFail bool) error {
		return runVerify(ctx, verifyFlags{file: file, repoDir: r.Dir, commit: commit, gateVerdict: want, allowFail: allowFail}, io.Discard)
	}
	assert.NoError(t, verify(pass, "HEAD~1", dod.Digest(pb), false), "consistent pass")
	assert.Equal(t, 1, exitCodeOf(t, verify(failing, "HEAD", dod.Digest(fb), false)), "consistent fail")
	assert.NoError(t, verify(failing, "HEAD", dod.Digest(fb), true), "--allow-fail: consistent is enough")

	assert.Equal(t, 2, exitCodeOf(t, verify(pass, "HEAD~1", dod.Digest(fb), false)), "digest mismatch")
	assert.Equal(t, 2, exitCodeOf(t, verify(pass, "HEAD", dod.Digest(pb), false)), "tree mismatch")
	assert.Equal(t, 2, exitCodeOf(t, verify(failing, "HEAD", dod.Digest(pb), true)), "--allow-fail never accepts a forgery")

	forged := filepath.Join(dir, "forged.json")
	fake := strings.Replace(string(fb), `"verdict": "fail"`, `"verdict": "pass"`, 1)
	require.NotEqual(t, string(fb), fake)
	require.NoError(t, os.WriteFile(forged, []byte(fake), 0o644))
	assert.Equal(t, 2, exitCodeOf(t, verify(forged, "HEAD", dod.Digest(fb), false)), "edited verdict")
	assert.Equal(t, 2, exitCodeOf(t, verify(forged, "HEAD", dod.Digest([]byte(fake)), false)), "an edited verdict with its own digest does not follow from its checks")
}

// With --public-key, only a verdict signed by the matching key passes.
func TestVerifyVerdictSignature(t *testing.T) {
	ctx := context.Background()
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "verdict.json")
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "json", verdictOut: file}
	require.NoError(t, runDod(ctx, f, strings.NewReader(""), io.Discard, io.Discard))
	b, err := os.ReadFile(file)
	require.NoError(t, err)

	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	pubB64 := base64.StdEncoding.EncodeToString(pub)
	sig := filepath.Join(dir, "verdict.sig")
	require.NoError(t, os.WriteFile(sig, []byte(base64.StdEncoding.EncodeToString(ed25519.Sign(priv, b))+"\n"), 0o644))
	verify := func(key, sigFile string) (string, error) {
		var out bytes.Buffer
		err := runVerify(ctx, verifyFlags{file: file, repoDir: r.Dir, commit: "HEAD", gateVerdict: dod.Digest(b), publicKey: key, signature: sigFile}, &out)
		return out.String(), err
	}
	out, err := verify(pubB64, sig)
	require.NoError(t, err)
	assert.Contains(t, out, "signature=valid")
	out, err = verify("", "")
	require.NoError(t, err)
	assert.Contains(t, out, "signature=unchecked")

	other, _, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	_, err = verify(base64.StdEncoding.EncodeToString(other), sig)
	assert.Equal(t, 2, exitCodeOf(t, err), "another key")
	empty := filepath.Join(dir, "empty.sig")
	require.NoError(t, os.WriteFile(empty, nil, 0o644))
	_, err = verify(pubB64, empty)
	assert.Equal(t, 2, exitCodeOf(t, err), "unsigned")
	_, err = verify(pubB64, "")
	assert.Equal(t, 2, exitCodeOf(t, err), "--public-key needs --signature-file")
}

// --checks static writes a pending verdict (exit 3) that verify-verdict finds
// consistent and reports as pending (exit 3, 0 with --allow-fail), naming the
// delegated checks. The mechanical class binds no CRD check, so no document
// is needed.
func TestRunDodStaticIsPending(t *testing.T) {
	ctx := context.Background()
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "verdict.json")
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "text",
		checks: dod.CheckSetStatic, delegatedRef: "launch:exec-1", verdictOut: file}
	var out bytes.Buffer
	err := runDod(ctx, f, strings.NewReader(""), &out, io.Discard)
	assert.Equal(t, 3, exitCodeOf(t, err), "%v", err)
	assert.Contains(t, out.String(), "verdict pending")
	assert.Contains(t, out.String(), "check_set=static delegated=build,regen-clean")
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	v, err := dod.ParseVerdict(b)
	require.NoError(t, err)
	assert.Equal(t, dod.StatusPending, v.Verdict)
	assert.Equal(t, "launch:exec-1", v.DelegatedRef)

	verify := func(allowFail bool) (string, error) {
		var vout bytes.Buffer
		err := runVerify(ctx, verifyFlags{file: file, repoDir: r.Dir, commit: "HEAD", gateVerdict: dod.Digest(b), allowFail: allowFail}, &vout)
		return vout.String(), err
	}
	vout, err := verify(false)
	assert.Equal(t, 3, exitCodeOf(t, err), "pending is not pass")
	assert.Contains(t, vout, "verdict ok")
	assert.Contains(t, vout, "verdict=pending")
	assert.Contains(t, vout, "check_set=static delegated=build,regen-clean")
	assert.Contains(t, vout, "they must pass in their own job")
	_, err = verify(true)
	assert.NoError(t, err, "--allow-fail: consistent is enough")

	forged := filepath.Join(dir, "forged.json")
	fake := strings.Replace(string(b), `"verdict": "pending"`, `"verdict": "pass"`, 1)
	require.NotEqual(t, string(b), fake)
	require.NoError(t, os.WriteFile(forged, []byte(fake), 0o644))
	assert.Equal(t, 2, exitCodeOf(t, runVerify(ctx, verifyFlags{file: forged, repoDir: r.Dir, commit: "HEAD", gateVerdict: dod.Digest([]byte(fake))}, io.Discard)),
		"a static verdict edited to pass does not follow from its checks")

	for name, mut := range map[string]func(*dodFlags){
		"static with codegen":     func(f *dodFlags) { f.codegenDir = r.Dir },
		"static with exec result": func(f *dodFlags) { f.execResultOut = filepath.Join(dir, "x.json") },
		"unknown set":             func(f *dodFlags) { f.checks = "most" },
	} {
		g := f
		g.verdictOut = ""
		mut(&g)
		assert.Equal(t, 2, exitCodeOf(t, runDod(ctx, g, strings.NewReader(""), io.Discard, io.Discard)), name)
	}
}

// --checks exec writes the unsigned exec result and no verdict; the real go
// command runs offline.
func TestRunDodExecWritesAnUnsignedResult(t *testing.T) {
	ctx := context.Background()
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "exec-result.json")
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "json",
		checks: dod.CheckSetExec, execResultOut: file}
	var out bytes.Buffer
	require.NoError(t, runDod(ctx, f, strings.NewReader(""), &out, io.Discard))
	b, err := os.ReadFile(file)
	require.NoError(t, err)
	assert.Equal(t, out.String(), string(b))
	var res dod.ExecResult
	require.NoError(t, json.Unmarshal(b, &res))
	assert.Equal(t, dod.ExecSchema, res.Schema)
	assert.Equal(t, dod.ExecNotice, res.Notice)
	assert.Equal(t, dod.StatusPass, res.Outcome, "%v", res.Reasons)
	assert.Equal(t, r.Git("rev-parse", "HEAD"), res.Subject.HeadSHA)
	_, err = dod.ParseVerdict(b)
	assert.Error(t, err, "an exec result is not a verdict")

	r.Write("main.go", "package main\n\nfunc main() { undefined() }\n")
	r.Commit("broken")
	err = runDod(ctx, f, strings.NewReader(""), io.Discard, io.Discard)
	assert.Equal(t, 1, exitCodeOf(t, err), "%v", err)

	for name, mut := range map[string]func(*dodFlags){
		"exec with verdict-out": func(f *dodFlags) { f.verdictOut = filepath.Join(dir, "v.json") },
		"exec with trailer-out": func(f *dodFlags) { f.trailerOut = filepath.Join(dir, "t.txt") },
		"exec with pr body":     func(f *dodFlags) { f.prBody = "-" },
		"exec-result-out alone": func(f *dodFlags) { f.checks = "" },
	} {
		g := f
		mut(&g)
		assert.Equal(t, 2, exitCodeOf(t, runDod(ctx, g, strings.NewReader("body"), io.Discard, io.Discard)), name)
	}
}

// --build-sandbox runs every go step through one executable; one that cannot
// run fails the build closed.
func TestRunDodBuildSandbox(t *testing.T) {
	require.NotNil(t, dodCmd.Flags().Lookup("build-sandbox"))
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	ok := filepath.Join(dir, "ok.sh")
	require.NoError(t, os.WriteFile(ok, []byte("#!/bin/sh\necho \"$*\" >> "+log+"\nexec \"$@\"\n"), 0o755))
	bad := filepath.Join(dir, "bad.sh")
	require.NoError(t, os.WriteFile(bad, []byte("#!/bin/sh\nexit 125\n"), 0o755))

	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "json",
		buildSandbox: ok}
	var out bytes.Buffer
	require.NoError(t, runDod(context.Background(), f, strings.NewReader(""), &out, io.Discard))
	calls, err := os.ReadFile(log)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(string(calls), "true\ngo build ./...\n"), "%s", calls)

	f.buildSandbox = bad
	out.Reset()
	assert.Equal(t, 1, exitCodeOf(t, runDod(context.Background(), f, strings.NewReader(""), &out, io.Discard)))
	v, err := dod.ParseVerdict(out.Bytes())
	require.NoError(t, err)
	assert.Contains(t, v.Reasons, "build:BUILD_SANDBOX_FAILED")
}

func TestRunDodSignsTheVerdictBytes(t *testing.T) {
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	seed, pubB64, err := dod.GenerateKey()
	require.NoError(t, err)
	key := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(key, []byte(seed+"\n"), 0o600))
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "json",
		verdictOut: filepath.Join(dir, "verdict.json"), signKey: key, signatureOut: filepath.Join(dir, "verdict.sig")}
	require.NoError(t, runDod(context.Background(), f, strings.NewReader(""), io.Discard, io.Discard))
	b, err := os.ReadFile(f.verdictOut)
	require.NoError(t, err)
	sig, err := os.ReadFile(f.signatureOut)
	require.NoError(t, err)
	pub, err := dod.ParsePublicKey(pubB64)
	require.NoError(t, err)
	require.NoError(t, dod.VerifySignature(pub, b, sig))
}

func TestRunDodSigningFlagErrors(t *testing.T) {
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	seed, _, err := dod.GenerateKey()
	require.NoError(t, err)
	key := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(key, []byte(seed), 0o644))
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "text"}

	f.signKey = key
	err = runDod(context.Background(), f, strings.NewReader(""), io.Discard, io.Discard)
	assert.Equal(t, 2, exitCodeOf(t, err))
	assert.ErrorContains(t, err, "--sign-key and --signature-out")
	f.signKey, f.signatureOut = "", filepath.Join(dir, "verdict.sig")
	assert.Equal(t, 2, exitCodeOf(t, runDod(context.Background(), f, strings.NewReader(""), io.Discard, io.Discard)))

	f.signKey = key // mode 0644: refused, no verdict and no signature
	f.verdictOut = filepath.Join(dir, "verdict.json")
	err = runDod(context.Background(), f, strings.NewReader(""), io.Discard, io.Discard)
	assert.Equal(t, 2, exitCodeOf(t, err))
	assert.NoFileExists(t, f.verdictOut)
	assert.NoFileExists(t, f.signatureOut)
}

// The Dispatcher's gate signs a static run's pending verdict. An exec run has
// no verdict to sign, and a static run builds nothing to sandbox.
func TestRunDodSignsAStaticVerdictOnly(t *testing.T) {
	ctx := context.Background()
	r, base := mechanicalRepo(t)
	dir := t.TempDir()
	seed, pubB64, err := dod.GenerateKey()
	require.NoError(t, err)
	key := filepath.Join(dir, "key")
	require.NoError(t, os.WriteFile(key, []byte(seed+"\n"), 0o600))
	f := dodFlags{repoDir: r.Dir, service: "c", baseRef: base, headRef: "HEAD", changeClass: "mechanical", output: "json",
		checks: dod.CheckSetStatic, delegatedRef: "autopilot-0123456789abcdef-g1-x1@" + r.Git("rev-parse", "HEAD"),
		verdictOut: filepath.Join(dir, "verdict.json"), signKey: key, signatureOut: filepath.Join(dir, "verdict.sig")}
	assert.Equal(t, 3, exitCodeOf(t, runDod(ctx, f, strings.NewReader(""), io.Discard, io.Discard)))
	b, err := os.ReadFile(f.verdictOut)
	require.NoError(t, err)
	sig, err := os.ReadFile(f.signatureOut)
	require.NoError(t, err)
	pub, err := dod.ParsePublicKey(pubB64)
	require.NoError(t, err)
	require.NoError(t, dod.VerifySignature(pub, b, sig))
	v, err := dod.ParseVerdict(b)
	require.NoError(t, err)
	assert.Equal(t, dod.StatusPending, v.Verdict)
	assert.Equal(t, f.delegatedRef, v.DelegatedRef)

	for name, mut := range map[string]func(*dodFlags){
		"exec with sign-key": func(f *dodFlags) {
			f.checks, f.delegatedRef, f.verdictOut = dod.CheckSetExec, "", ""
			f.execResultOut = filepath.Join(dir, "x.json")
		},
		"static with a build sandbox": func(f *dodFlags) { f.buildSandbox = "/bin/true" },
	} {
		g := f
		g.signatureOut = filepath.Join(dir, "other.sig")
		mut(&g)
		assert.Equal(t, 2, exitCodeOf(t, runDod(ctx, g, strings.NewReader(""), io.Discard, io.Discard)), name)
		assert.NoFileExists(t, g.signatureOut, name)
	}
}
