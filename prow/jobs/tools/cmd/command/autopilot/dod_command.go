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
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
)

// exitError carries a process exit code to command.Execute.
type exitError struct {
	code int
	err  error
}

func (e exitError) Error() string { return e.err.Error() }
func (e exitError) Unwrap() error { return e.err }
func (e exitError) ExitCode() int { return e.code }

type dodFlags struct {
	repoDir, repo, service, baseRef, headRef, changeClass, workItem string
	prAuthor                                                        string
	botEmails, botLogins, skip                                      []string
	codegenDir, runtimeDir, ackGenerate, crdCompat, sdkModel        string
	cacheDir, prBody, output, verdictOut, trailerOut                string
	checks, delegatedRef, execResultOut                             string
	buildSandbox, signKey, signatureOut                             string
	timeout                                                         time.Duration
}

type verifyFlags struct {
	file, repoDir, commit, gateVerdict, prBody string
	publicKey, signature                       string
	allowFail                                  bool
}

var (
	dodOpts    dodFlags
	verifyOpts verifyFlags
)

var dodCmd = &cobra.Command{
	Use:   "dod",
	Short: "run the ack-dod gates on a controller PR and write its verdict (or, with --checks exec, an unsigned exec result)",
	Long: `Runs ACK Autopilot's Definition-of-Done checks (path-allowlist, provenance,
regen-clean, build, crd-diff, sensitive-field, code-scan, leak-inventory,
sdk-pin, ignore-effective) on --base-ref (its merge base with --head-ref) ..
--head-ref of the controller checkout at --repo-dir, which is never written.
--change-class picks the binding checks. Prints the ack.autopilot.verdict/v2
document (--output json) or a summary (text), and writes the exact bytes to
--verdict-out and "Gate-Verdict: sha256:<hex>" to --trailer-out.
--checks picks what runs. all (the default) runs every check here, as
sdk-bump does in-process. static runs everything but build and regen-clean, none of
which executes PR code: besides git it runs only --ack-generate's
crd-compat-check (or reads --crd-compat-json), and it fetches the head pin's
SDK model JSON into --cache-dir as data when it is not there. It takes no
--codegen-dir or --runtime-dir and lists build and regen-clean as delegated:
they did not run, the verdict does not cover them, and its verdict is pending, never
pass, when every check that ran passes. exec runs only build and regen-clean
and writes an unsigned exec result to --exec-result-out instead of a verdict;
it is for people reading the job's artifacts, and no gate trusts it.
Exit 0 = pass, 1 = fail, 2 = no verdict (or no exec result), 3 = pending (a
static run whose checks passed; the delegated checks must pass in their own
job). Needs no credentials.`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runDod(cmd.Context(), dodOpts, cmd.InOrStdin(), cmd.OutOrStdout(), cmd.ErrOrStderr())
	},
}

var verifyVerdictCmd = &cobra.Command{
	Use:   "verify-verdict",
	Short: "check that a verdict file, its Gate-Verdict value and a commit agree",
	Long: `Checks that a verdict is consistent: the verdict file's SHA-256 is the
Gate-Verdict value (--gate-verdict, or the last Gate-Verdict trailer in
--pr-body-file), its verdict follows from its own checks, --commit has the
verdict's head tree and the verdict's base is its ancestor.
Consistent is not authentic: anyone who can write the file can make a
consistent one. A verdict is authentic only if its source is: a PR body only
the bot writes (sdk-bump), or, for a dod job's verdict, its signature, which
--public-key and --signature-file check.
A static run's verdict is consistent with build and regen-clean delegated;
its verdict is then pending (or fail), and the output names the delegated
checks, which this command cannot see: they must pass in their own job.
Exit 0 = consistent (and signed, with --public-key) and its verdict is pass;
1 = the same but its verdict is fail; 3 = the same but it is pending (0 for
either with --allow-fail); 2 = not consistent
(no trailer, digest, tree or base mismatch, checks that do not give the
verdict, unparseable file), a missing or bad signature, or any other error.`,
	SilenceUsage: true,
	RunE: func(cmd *cobra.Command, _ []string) error {
		return runVerify(cmd.Context(), verifyOpts, cmd.OutOrStdout())
	},
}

func defaultCacheDir() string {
	if d := os.Getenv("ACK_GENERATE_CACHE_DIR"); d != "" {
		return d
	}
	if home, err := os.UserHomeDir(); err == nil {
		return filepath.Join(home, ".cache", "aws-controllers-k8s")
	}
	return ""
}

func init() {
	f := dodCmd.Flags()
	f.StringVar(&dodOpts.repoDir, "repo-dir", ".", "controller checkout (read only)")
	f.StringVar(&dodOpts.repo, "repo", "", "owner/name, recorded in the verdict")
	f.StringVar(&dodOpts.service, "service", "", "service alias, e.g. s3")
	f.StringVar(&dodOpts.baseRef, "base-ref", "", "the PR's base; dod diffs from its merge base with --head-ref")
	f.StringVar(&dodOpts.headRef, "head-ref", "HEAD", "the PR's head")
	f.StringVar(&dodOpts.changeClass, "change-class", "", "mechanical, docs-only, SDK-bump, config-only, hand-written-code or new-resource")
	f.StringVar(&dodOpts.workItem, "work-item", "", "ledger key hash (sha256:<16 hex>); makes provenance binding (so does an autopilot PR: --pr-author, else a bot-authored or Producer: autopilot/* head)")
	f.StringArrayVar(&dodOpts.botEmails, "bot-email", nil, "author email of autopilot commits (repeatable)")
	f.StringVar(&dodOpts.prAuthor, "pr-author", "", "the PR's GitHub author; when set, only it (against --bot-login) makes this an autopilot PR")
	f.StringArrayVar(&dodOpts.botLogins, "bot-login", nil, "GitHub login of the autopilot bot (repeatable)")
	f.StringVar(&dodOpts.codegenDir, "codegen-dir", "", "code-generator checkout at the pinned SHA (regen-clean skips without it)")
	f.StringVar(&dodOpts.runtimeDir, "runtime-dir", "", "runtime checkout at the pinned SHA (RUNTIME_CRD_DIR for regeneration)")
	f.StringVar(&dodOpts.ackGenerate, "ack-generate", "", "built ack-generate with crd-compat-check --output json; run in the scratch clone")
	f.StringVar(&dodOpts.crdCompat, "crd-compat-json", "", `ack.crd-compat/v1 document file, or "-" for stdin; must carry base_ref and head_ref for this run`)
	f.StringVar(&dodOpts.sdkModel, "sdk-model", "", "SDK model JSON (default: the head pin's model in --cache-dir)")
	f.StringVar(&dodOpts.cacheDir, "cache-dir", defaultCacheDir(), "ack-generate model cache (ACK_GENERATE_CACHE_DIR)")
	f.StringVar(&dodOpts.prBody, "pr-body-file", "", `PR description to scan for leaks, or "-" for stdin`)
	f.StringArrayVar(&dodOpts.skip, "skip-check", nil, "check to skip (repeatable); a skipped binding check fails the verdict")
	f.StringVar(&dodOpts.output, "output", "text", "text or json")
	f.StringVar(&dodOpts.verdictOut, "verdict-out", "", "write the verdict document here")
	f.StringVar(&dodOpts.trailerOut, "trailer-out", "", "write the Gate-Verdict trailer line here")
	f.StringVar(&dodOpts.checks, "checks", dod.CheckSetAll, "all, static (runs no PR code: no regeneration, no go; build and regen-clean delegated) or exec (build and regen-clean only; writes --exec-result-out, no verdict)")
	f.StringVar(&dodOpts.delegatedRef, "delegated-ref", "", "with --checks static: where the delegated checks run, recorded as delegated_ref")
	f.StringVar(&dodOpts.execResultOut, "exec-result-out", "", "with --checks exec: write the unsigned exec result here")
	f.StringVar(&dodOpts.buildSandbox, "build-sandbox", "", "with --checks all or exec: run every build step as <path> go <args> (an unprivileged sandbox); a sandbox that cannot run fails the build check")
	f.StringVar(&dodOpts.signKey, "sign-key", "", "Ed25519 seed file (base64, mode 0600 or tighter) to sign the verdict bytes with; needs --signature-out, not with --checks exec")
	f.StringVar(&dodOpts.signatureOut, "signature-out", "", "write the verdict's signature (base64) here; needs --sign-key")
	f.DurationVar(&dodOpts.timeout, "timeout", 90*time.Minute, "give up (exit 2) after this long")
	for _, name := range []string{"service", "base-ref", "change-class"} {
		_ = dodCmd.MarkFlagRequired(name)
	}

	v := verifyVerdictCmd.Flags()
	v.StringVar(&verifyOpts.file, "file", "", "verdict document")
	v.StringVar(&verifyOpts.repoDir, "repo-dir", ".", "controller checkout")
	v.StringVar(&verifyOpts.commit, "commit", "HEAD", "commit the verdict must describe (a PR head)")
	v.StringVar(&verifyOpts.gateVerdict, "gate-verdict", "", "expected sha256:<hex>")
	v.StringVar(&verifyOpts.prBody, "pr-body-file", "", "read the Gate-Verdict trailer from this PR body")
	v.StringVar(&verifyOpts.publicKey, "public-key", "", "dod verdict public key (base64 Ed25519); the verdict must carry a valid --signature-file")
	v.StringVar(&verifyOpts.signature, "signature-file", "", "the verdict's signature (verdict.sig, base64); needs --public-key")
	v.BoolVar(&verifyOpts.allowFail, "allow-fail", false, "exit 0 for a consistent verdict even if it is fail or pending")
	_ = verifyVerdictCmd.MarkFlagRequired("file")

	Command.AddCommand(dodCmd, verifyVerdictCmd)
}

func readInput(name string, stdin io.Reader) ([]byte, error) {
	if name == "-" {
		return io.ReadAll(io.LimitReader(stdin, 64<<20))
	}
	return os.ReadFile(name)
}

func runDod(ctx context.Context, f dodFlags, stdin io.Reader, out, errw io.Writer) error {
	noVerdict := func(err error) error { return exitError{code: 2, err: err} }
	if f.output != "text" && f.output != "json" {
		return noVerdict(fmt.Errorf(`--output must be "text" or "json", got %q`, f.output))
	}
	if f.crdCompat == "-" && f.prBody == "-" {
		return noVerdict(errors.New(`only one of --crd-compat-json and --pr-body-file can be "-"`))
	}
	exec := f.checks == dod.CheckSetExec
	switch {
	case exec && (f.verdictOut != "" || f.trailerOut != ""):
		return noVerdict(errors.New("--checks exec writes no verdict: give --exec-result-out, not --verdict-out or --trailer-out"))
	case !exec && f.execResultOut != "":
		return noVerdict(errors.New("--exec-result-out needs --checks exec"))
	case exec && (f.signKey != "" || f.signatureOut != ""):
		return noVerdict(errors.New("--checks exec writes no verdict to sign: no --sign-key or --signature-out"))
	}
	if (f.signKey == "") != (f.signatureOut == "") {
		return noVerdict(errors.New("give both --sign-key and --signature-out, or neither"))
	}
	// Load the key before the run: a key that cannot sign is no verdict.
	var signKey ed25519.PrivateKey
	if f.signKey != "" {
		k, err := dod.LoadSigningKey(f.signKey)
		if err != nil {
			return noVerdict(err)
		}
		signKey = k
	}
	o := dod.Options{
		RepoDir: f.repoDir, Repo: f.repo, Service: f.service, BaseRef: f.baseRef, HeadRef: f.headRef,
		ChangeClass: f.changeClass, WorkItem: f.workItem, BotEmails: f.botEmails,
		PRAuthor: f.prAuthor, BotLogins: f.botLogins,
		CodegenDir: f.codegenDir, RuntimeDir: f.runtimeDir, ACKGenerate: f.ackGenerate,
		SDKModelPath: f.sdkModel, CacheDir: f.cacheDir, Skip: f.skip,
		CheckSet: f.checks, DelegatedRef: f.delegatedRef,
		ToolRevision: dod.BuildRevision(), Log: errw,
	}
	if f.buildSandbox != "" {
		o.BuildSandbox = []string{f.buildSandbox}
	}
	var err error
	if f.crdCompat != "" {
		if o.CRDCompatJSON, err = readInput(f.crdCompat, stdin); err != nil {
			return noVerdict(err)
		}
	}
	if f.prBody != "" {
		if o.PRBody, err = readInput(f.prBody, stdin); err != nil {
			return noVerdict(err)
		}
	}
	if f.timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.timeout)
		defer cancel()
	}
	if exec {
		return runDodExec(ctx, f, o, out)
	}
	v, err := dod.Run(ctx, o)
	if err != nil {
		return noVerdict(err)
	}
	b, err := dod.Marshal(v)
	if err != nil {
		return noVerdict(err)
	}
	if f.verdictOut != "" {
		if err := os.WriteFile(f.verdictOut, b, 0o644); err != nil {
			return noVerdict(err)
		}
	}
	if signKey != nil {
		if err := os.WriteFile(f.signatureOut, dod.Sign(signKey, b), 0o644); err != nil {
			return noVerdict(err)
		}
		// What the gate will check, read back: a signature that does not
		// verify is no verdict.
		sig, err := os.ReadFile(f.signatureOut)
		if err == nil {
			err = dod.VerifySignature(signKey.Public().(ed25519.PublicKey), b, sig)
		}
		if err != nil {
			return noVerdict(fmt.Errorf("the signature written to %s does not verify: %w", f.signatureOut, err))
		}
	}
	if f.trailerOut != "" {
		if err := os.WriteFile(f.trailerOut, []byte(dod.Trailer(b)+"\n"), 0o644); err != nil {
			return noVerdict(err)
		}
	}
	if f.output == "json" {
		_, err = out.Write(b)
	} else {
		err = dod.WriteText(out, v, dod.Digest(b))
	}
	if err != nil {
		return noVerdict(err)
	}
	switch v.Verdict {
	case dod.StatusPass:
		return nil
	case dod.StatusPending:
		return exitError{code: 3, err: fmt.Errorf("verdict pending: %s delegated, not run here; they must pass in their own job", strings.Join(v.Delegated, ", "))}
	}
	return exitError{code: 1, err: fmt.Errorf("verdict fail: %s", strings.Join(v.Reasons, " "))}
}

// runDodExec is dod --checks exec: the exec checks and their unsigned result.
func runDodExec(ctx context.Context, f dodFlags, o dod.Options, out io.Writer) error {
	noResult := func(err error) error { return exitError{code: 2, err: err} }
	r, err := dod.RunExec(ctx, o)
	if err != nil {
		return noResult(err)
	}
	b, err := dod.MarshalExecResult(r)
	if err != nil {
		return noResult(err)
	}
	if f.execResultOut != "" {
		if err := os.WriteFile(f.execResultOut, b, 0o644); err != nil {
			return noResult(err)
		}
	}
	if f.output == "json" {
		_, err = out.Write(b)
	} else {
		err = dod.WriteExecText(out, r)
	}
	if err != nil {
		return noResult(err)
	}
	if r.Outcome != dod.StatusPass {
		return exitError{code: 1, err: fmt.Errorf("exec fail: %s", strings.Join(r.Reasons, " "))}
	}
	return nil
}

func runVerify(ctx context.Context, f verifyFlags, out io.Writer) error {
	rejected := func(err error) error { return exitError{code: 2, err: err} }
	if (f.publicKey == "") != (f.signature == "") {
		return rejected(errors.New("give both --public-key and --signature-file, or neither"))
	}
	data, err := os.ReadFile(f.file)
	if err != nil {
		return rejected(err)
	}
	want := f.gateVerdict
	if want == "" && f.prBody != "" {
		body, err := os.ReadFile(f.prBody)
		if err != nil {
			return rejected(err)
		}
		var ok bool
		if want, ok = dod.TrailerValue(body); !ok {
			return rejected(errors.New("the PR body has no Gate-Verdict trailer"))
		}
	}
	if want == "" {
		return rejected(errors.New("give --gate-verdict or --pr-body-file"))
	}
	signature := "unchecked"
	if f.publicKey != "" {
		pub, err := dod.ParsePublicKey(f.publicKey)
		if err != nil {
			return rejected(err)
		}
		sig, err := os.ReadFile(f.signature)
		if err != nil {
			return rejected(err)
		}
		if err := dod.VerifySignature(pub, data, sig); err != nil {
			return rejected(err)
		}
		signature = "valid"
	}
	v, err := dod.Verify(ctx, f.repoDir, f.commit, data, want)
	if err != nil {
		return rejected(err)
	}
	if _, err := fmt.Fprintf(out, "verdict ok digest=%s verdict=%s reclassify_to=%q signature=%s check_set=%s delegated=%s delegated_ref=%q\n",
		want, v.Verdict, v.ReclassifyTo, signature, v.CheckSet, strings.Join(v.Delegated, ","), v.DelegatedRef); err != nil {
		return rejected(err)
	}
	if len(v.Delegated) > 0 {
		// The checks that ran agree with the verdict; the delegated ones are
		// not in this file at all.
		if _, err := fmt.Fprintf(out, "delegated %s: not run by this verdict's job and not covered by it; they must pass in their own job\n", strings.Join(v.Delegated, ",")); err != nil {
			return rejected(err)
		}
	}
	switch {
	case v.Verdict == dod.StatusPass || f.allowFail:
		return nil
	case v.Verdict == dod.StatusPending:
		return exitError{code: 3, err: fmt.Errorf("consistent verdict, but it is pending: %s delegated", strings.Join(v.Delegated, ", "))}
	}
	return exitError{code: 1, err: fmt.Errorf("consistent verdict, but it is %s: %s", v.Verdict, strings.Join(v.Reasons, " "))}
}
