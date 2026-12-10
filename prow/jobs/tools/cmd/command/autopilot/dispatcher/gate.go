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

package dispatcher

import (
	"cmp"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/policy"
)

// dodWorkflow and dodExecWorkflow are the Dispatcher's own gate, two jobs on
// one PR head (prowlaunch Allowed). dod runs the static checks, which read
// only git objects, and signs its verdict; it runs no PR code. dod-exec runs
// build and regen-clean, the PR's code, on the build cluster and holds
// nothing: only its ProwJob's state, which Prow writes, counts. The claim
// holds the dod job; the gate records the exec job (Gate.ExecLaunchID).
const (
	dodWorkflow     = "dod"
	dodExecWorkflow = "dod-exec"
)

// dodTimeout bounds each gate job (a full dod run takes 30-90 minutes).
const dodTimeout = 2 * time.Hour

// GateTimeout bounds GATING and RETRY_ENV (timeout ladder: gates
// 24h), measured from the last move into either; then the item escalates
// GATE_STALLED. The clock stops while a switch holds the gate and starts
// again on the first tick after.
const GateTimeout = 24 * time.Hour

// ReasonGateHeld and ReasonGateResumed are the history reasons gate records
// when a switch holds a GATING or RETRY_ENV item and on the first tick after
// the hold lifts. Both keep the item's state (To is the state it was in), so
// they are not moves: only the stall clock restarts on a resume.
const (
	ReasonGateHeld    = "GATE_HELD"
	ReasonGateResumed = "GATE_RESUMED"
)

// IsHoldReason reports whether a history reason records a hold or its
// resume, not a move into the entry's state.
func IsHoldReason(reason string) bool {
	return reason == ReasonGateHeld || reason == ReasonGateResumed
}

// LabelBlockedServerDefault and ContextServerDefault are sdk-bump's merge
// block (sdkbump LabelBlockedServerDefault and ContextServerDefault; a test
// keeps them equal): while the label is on the PR, or the commit status on
// its head is anything but success, the Dispatcher leaves the PR draft.
const (
	LabelBlockedServerDefault = "autopilot/blocked-server-default"
	ContextServerDefault      = "autopilot/server-default"
)

// envSignatures are dod reasons that say the environment failed, not the
// change (sdkbump envReasons). BUILD_SANDBOX_FAILED is a pod that could not
// sandbox the build: it retries, then escalates, and never passes. Only
// sdk-bump's in-process verdict can still carry the regen and sandbox ones:
// the dod gate's static verdict delegates those checks, and the exec job's
// failure says nothing about why.
var envSignatures = map[string]bool{"REGEN_FAILED": true, "REGEN_SETUP_FAILED": true, "CRD_COMPAT_RUN_FAILED": true,
	"BUILD_SANDBOX_FAILED": true}

// staticEnvSignatures are also environment failures in the dod gate's static
// verdict: SDK_MODEL_MISSING there is a model fetch that failed (the network
// or GitHub), since the static job fetches the SDK model as data.
var staticEnvSignatures = map[string]bool{"SDK_MODEL_MISSING": true}

// prEnv is what the PR steps (gate, trackPRs) share in one tick.
type prEnv struct {
	gh PRClient
	// pw is nil unless PR writes are on.
	pw PRWriter
	l  Launcher
	// team are the logins whose reviews count as feedback.
	team map[string]bool
	// authors maps a lane's workflow to the login its PRs must have.
	authors map[string]string
	// bots are logins whose commits are not human.
	bots []string
	// dodKey verifies dod verdicts' signatures; nil trusts none.
	dodKey ed25519.PublicKey
	// sw holds gate launches like any launch: paused, abort_inflight, a
	// paused repo or a service not enabled.
	sw    policy.Switches
	grace time.Duration
	now   time.Time
	ts    string
	// launched, when set, collects the gate launches (both jobs of each).
	launched *[]Launch
}

// gate runs GATING for every item in GATING or RETRY_ENV:
// it reads the verdict for the PR head (sdk-bump's own, which can only fail
// the gate or launch the dod gate, or the signed static verdict of the dod
// gate it launches), checks it with dod.VerifyWith against the head through
// the GitHub API and, for the dod gate, reads its exec job's ProwJob state.
// It moves the item to PR_READY -> HUMAN_REVIEW, RETRY_ENV (which waits out a
// back-off before the next gate), back to QUEUED (attempt+1) or ESCALATED. It
// returns one problem per item it could not read; those items stay as they
// are.
func gate(ctx context.Context, items map[string]*ledger.WorkItem, e prEnv) []string {
	var problems []string
	for _, k := range sortedKeys(items) {
		w := items[k]
		if w.State != ledger.Gating && w.State != ledger.RetryEnv {
			continue
		}
		last := ""
		if n := len(w.History); n > 0 {
			last = w.History[n-1].Reason
		}
		switch {
		case gateHeld(w, e.sw):
			// A switch holds the launch, so the stall clock stops (recorded
			// once per hold).
			if last != ReasonGateHeld {
				transition(w, w.State, e.ts, ReasonGateHeld)
			}
		case last == ReasonGateHeld:
			// The first tick after the hold: the clock starts again here.
			transition(w, w.State, e.ts, ReasonGateResumed)
		case gateStalled(w, e.now):
			// Even if the PR or the verdict cannot be read.
			abortClaim(ctx, w, e)
			finish(w, ledger.Escalated, e.ts, "GATE_STALLED", &ledger.Verdict{Outcome: OutcomeFailed, Reason: "GATE_STALLED"})
			continue
		}
		if err := gateOne(ctx, w, e); err != nil {
			problems = append(problems, fmt.Sprintf("gate %s: %v", w.Key, err))
		}
	}
	return problems
}

// gateHeld reports whether a switch holds the item's gate launch: paused,
// abort_inflight, a paused repo or a service not enabled.
func gateHeld(w *ledger.WorkItem, sw policy.Switches) bool {
	return sw.Paused || sw.AbortInflight || sw.RepoPaused(w.Repo) || !sw.ServiceEnabled(w.Service)
}

func gateOne(ctx context.Context, w *ledger.WorkItem, e prEnv) error {
	n, ok := prNumber(w)
	if !ok {
		finish(w, ledger.Escalated, e.ts, "INVALID_PR_LINK", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "INVALID_PR_LINK"})
		return nil
	}
	pr, err := e.gh.PR(ctx, w.Repo, n)
	if err != nil {
		return err
	}
	if pr.State != "open" {
		// trackPRs records the merge or close.
		return nil
	}
	if want := e.authors[laneWorkflow(w)]; want == "" || pr.Author != want {
		abortClaim(ctx, w, e)
		finish(w, ledger.Escalated, e.ts, "PR_AUTHOR_MISMATCH", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "PR_AUTHOR_MISMATCH"})
		return nil
	}
	if !prIdentity(w, pr) {
		// links.pr comes from the run's agent-result.json, which any job
		// that can write the logs bucket could forge (SECURITY-REVIEW
		// "Results are untrusted"): the PR must also come from the lane's
		// branch for this item and carry its Work-Item trailer.
		abortClaim(ctx, w, e)
		finish(w, ledger.Escalated, e.ts, "PR_IDENTITY_MISMATCH", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "PR_IDENTITY_MISMATCH"})
		return nil
	}
	if w.State == ledger.RetryEnv {
		// The verdict comes from a dod gate on the head, once the back-off
		// after the environment failure has passed.
		if !envRetryDue(w, e.now) {
			return nil
		}
		return launchGate(ctx, w, pr, e, "")
	}
	if w.Claim == nil || (w.Claim.Workflow != dodWorkflow && w.Claim.Workflow != "sdk-bump") {
		// An add-field/add-resource run that just opened its PR: the
		// verdict comes from a dod gate on the head.
		return launchGate(ctx, w, pr, e, "")
	}
	if w.Claim.Workflow == dodWorkflow {
		if w.Gate != nil && w.Gate.HeadSHA != "" && w.Gate.HeadSHA != pr.HeadSHA {
			// The head moved while the gate ran: neither job says anything
			// about the new head. Both stop, and the new head gates with no
			// env retry charged.
			abortClaim(ctx, w, e)
			return launchGate(ctx, w, pr, e, "GATE_HEAD_MOVED")
		}
		if w.Gate == nil || DodIDOfExec(w.Gate.ExecLaunchID) != w.Claim.LaunchID {
			// A dod job with no exec job of its own can never pass: gate the
			// head again as a pair.
			abortClaim(ctx, w, e)
			return launchGate(ctx, w, pr, e, "GATE_EXEC_MISSING")
		}
		st, err := e.l.Status(ctx, w.Claim.LaunchID)
		if err != nil {
			return err
		}
		// A finished job's verdict decides, not its state: the static job
		// succeeds on a pending verdict and fails on a failing one, and
		// either way its signed verdict is read.
		switch {
		case st.Phase == PhaseFinished && (st.Job == JobAborted || st.Job == JobErrored):
			return envRetry(ctx, w, pr, e, "GATE_JOB_"+strings.ToUpper(string(st.Job)))
		case st.Phase == PhaseFinished:
		case overdue(w.Claim, e.grace, e.now):
			if err := abortGate(ctx, w, e); err != nil {
				return err
			}
			return envRetry(ctx, w, pr, e, "GATE_OVERDUE")
		default:
			return nil // still gating
		}
	}
	data, sig, err := readVerdict(ctx, e.l, w.Claim.LaunchID)
	switch {
	case errors.Is(err, ErrNoVerdict):
		return envRetry(ctx, w, pr, e, "GATE_NO_VERDICT")
	case err != nil:
		return err
	}
	if w.Claim.Workflow == dodWorkflow {
		// Presubmits and the exec job run PR code and can write the logs
		// bucket, so a dod verdict counts only with a valid signature from
		// autopilot-dod-signing-key. sdk-bump's is bound to the trailer.
		if len(e.dodKey) == 0 {
			return errors.New("no dod public key: dod verdicts cannot be trusted")
		}
		if err := dod.VerifySignature(e.dodKey, data, sig); err != nil {
			// Tampering, not the environment: never retried.
			abortClaim(ctx, w, e)
			finish(w, ledger.Escalated, e.ts, "GATE_VERDICT_UNSIGNED", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_VERDICT_UNSIGNED"})
			return nil
		}
	}
	// sdk-bump's verdict is bound to the PR body's Gate-Verdict trailer; a
	// dod job's is the Dispatcher's own, so its digest is the file's.
	want := dod.Digest(data)
	head := pr.HeadSHA
	if w.Claim.Workflow == "sdk-bump" {
		t, ok := dod.TrailerValue([]byte(pr.Body))
		if !ok {
			return envRetry(ctx, w, pr, e, "GATE_TRAILER_MISSING")
		}
		want = t
	} else if w.Gate != nil && w.Gate.HeadSHA != "" {
		head = w.Gate.HeadSHA
	}
	if head != pr.HeadSHA {
		// The head moved while the dod job ran: gate the new head.
		return launchGate(ctx, w, pr, e, "GATE_HEAD_MOVED")
	}
	if pv, perr := dod.ParseVerdict(data); perr == nil && (!fullSHA(pv.Subject.BaseSHA) || !fullSHA(pv.Subject.HeadTree)) {
		// A subject that names no exact commit and tree.
		return envRetry(ctx, w, pr, e, "GATE_VERDICT_INVALID")
	}
	v, err := dod.VerifyWith(ctx, repoCommits{e.gh, w.Repo}, head, data, want)
	switch {
	case errors.Is(err, dod.ErrDigestMismatch), errors.Is(err, dod.ErrTreeMismatch), errors.Is(err, dod.ErrBaseNotAncestor):
		return envRetry(ctx, w, pr, e, "GATE_VERIFY_FAILED")
	case err != nil && v == nil:
		return envRetry(ctx, w, pr, e, "GATE_VERDICT_INVALID")
	case err != nil:
		return err
	}
	if v.Inputs.WorkItem != w.KeyHash || v.Inputs.ChangeClass != w.ChangeClass || v.Subject.Repo != w.Repo {
		abortClaim(ctx, w, e)
		finish(w, ledger.Escalated, e.ts, "GATE_VERDICT_FOR_OTHER_ITEM", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_VERDICT_FOR_OTHER_ITEM"})
		return nil
	}
	if v.Subject.HeadSHA != head {
		// The tree matches, but the verdict names another commit.
		// sdk-bump's is for the commit it pushed: a same-tree push
		// since then gets its own dod gate. A dod job checks out exactly
		// the head it was given, so its own mismatch is a verify failure.
		if w.Claim.Workflow == "sdk-bump" {
			return launchGate(ctx, w, pr, e, "GATE_HEAD_MOVED")
		}
		return envRetry(ctx, w, pr, e, "GATE_VERIFY_FAILED")
	}
	if !pinnedRevision(v.Tool.Revision) {
		// A verdict from a tool built from no commit, or from a modified
		// checkout, says nothing about which checks ran. A
		// rerun would build it the same way: a person fixes the job.
		abortClaim(ctx, w, e)
		finish(w, ledger.Escalated, e.ts, "GATE_TOOL_UNPINNED", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_TOOL_UNPINNED"})
		return nil
	}
	if w.Claim.Workflow == "sdk-bump" && v.Verdict == dod.StatusPass {
		// sdk-bump's in-pod verdict is advice: its pod builds code nobody
		// reviewed for this run, so only the Dispatcher's own dod gate on the
		// head (the signed static verdict and its exec job) may pass. A
		// failing one still stops the PR here.
		return launchGate(ctx, w, pr, e, "GATE_SDK_BUMP_ADVISORY")
	}
	if w.Claim.Workflow == dodWorkflow && v.Verdict != dod.StatusFail {
		return gateExec(ctx, w, pr, e, v, want)
	}
	return gateFailed(ctx, w, pr, e, v, want)
}

// gateFailed decides a gate on a failed verdict (for the dod gate, the
// static checks), which is the PR's answer whatever the exec job does: each
// way out below stops it. Only a failure gets here: a dod verdict that is
// not one goes to gateExec, and an sdk-bump pass to a dod gate. Anything
// else escalates and is never recorded, so no path through here passes a
// gate without its exec job.
func gateFailed(ctx context.Context, w *ledger.WorkItem, pr PR, e prEnv, v *dod.Verdict, want string) error {
	if v.Verdict != dod.StatusFail {
		abortClaim(ctx, w, e)
		finish(w, ledger.Escalated, e.ts, "GATE_VERDICT_NOT_DELEGATED", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_VERDICT_NOT_DELEGATED"})
		return nil
	}
	recordGate(w, pr, v, want, e.ts)
	switch {
	case v.ReclassifyTo != "":
		abortClaim(ctx, w, e)
		reason := "GATE_RECLASSIFY_" + strings.ToUpper(strings.ReplaceAll(v.ReclassifyTo, "-", "_"))
		finish(w, ledger.Escalated, e.ts, cleanReason(reason, "GATE_RECLASSIFY"), &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: cleanReason(reason, "GATE_RECLASSIFY")})
	case allEnvReasons(v.Reasons, v.CheckSet == dod.CheckSetStatic):
		return envRetry(ctx, w, pr, e, "GATE_ENV")
	case w.Review != nil && w.Review.PinnedHumanMerge:
		// A person has changed the PR: a new run would overwrite it.
		abortClaim(ctx, w, e)
		finish(w, ledger.Escalated, e.ts, "GATE_FAILED_AFTER_REVIEW", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_FAILED_AFTER_REVIEW"})
	default:
		abortClaim(ctx, w, e)
		retry(w, "GATE_FAILED", e.ts)
	}
	return nil
}

// gateExec decides the dod gate once its static verdict is signed, verified
// and not a failure. The gate passes only with a pending static verdict that
// delegates exactly dod.ExecChecks to this gate's own exec job on this head
// (delegated_ref <exec launch id>@<head>), and that exec job's ProwJob
// succeeded. A signed verdict that ran the exec checks itself (pass) or
// names another exec job never passes: the signing job must not run PR
// code, and a verdict copied from another gate must not vouch for this one.
// An exec job that failed is the PR's own failure (it ran the PR's build and
// regeneration; its result file cannot say why, and nothing reads it); one
// that was aborted, errored or overran is the environment's.
func gateExec(ctx context.Context, w *ledger.WorkItem, pr PR, e prEnv, v *dod.Verdict, digest string) error {
	xid := w.Gate.ExecLaunchID
	if v.Verdict != dod.StatusPending || v.CheckSet != dod.CheckSetStatic || !slices.Equal(v.Delegated, sortedExecChecks()) {
		abortClaim(ctx, w, e)
		finish(w, ledger.Escalated, e.ts, "GATE_VERDICT_NOT_DELEGATED", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_VERDICT_NOT_DELEGATED"})
		return nil
	}
	if v.DelegatedRef != xid+"@"+pr.HeadSHA {
		abortClaim(ctx, w, e)
		finish(w, ledger.Escalated, e.ts, "GATE_DELEGATED_REF_MISMATCH", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_DELEGATED_REF_MISMATCH"})
		return nil
	}
	xs, err := e.l.Status(ctx, xid)
	if err != nil {
		return err
	}
	switch {
	case xs.Phase == PhaseFinished && xs.Job == JobSucceeded:
		recordGate(w, pr, v, digest, e.ts)
		w.Gate.Verdict, w.Gate.Exec = ledger.GatePass, ledger.GateExecSucceeded
		return passGate(ctx, w, pr, e, needsJudgement(v))
	case xs.Phase == PhaseFinished && xs.Job == JobFailed:
		recordGate(w, pr, v, digest, e.ts)
		w.Gate.Verdict, w.Gate.Exec = ledger.GateFail, ledger.GateExecFailed
		w.Gate.Reasons = []string{ReasonExecFailed}
		if w.Review != nil && w.Review.PinnedHumanMerge {
			finish(w, ledger.Escalated, e.ts, "GATE_EXEC_FAILED_AFTER_REVIEW", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_EXEC_FAILED_AFTER_REVIEW"})
			return nil
		}
		retry(w, "GATE_EXEC_FAILED", e.ts)
		return nil
	case xs.Phase == PhaseFinished:
		// Aborted, errored, or a launcher that cannot say: Prow did not run
		// the PR's checks to an end.
		job := cmp.Or(string(xs.Job), "unknown")
		w.Gate.Exec = map[JobState]string{JobAborted: ledger.GateExecAborted, JobErrored: ledger.GateExecErrored}[xs.Job]
		return envRetry(ctx, w, pr, e, "GATE_EXEC_JOB_"+strings.ToUpper(job))
	case overdue(w.Claim, e.grace, e.now):
		if err := abortGate(ctx, w, e); err != nil {
			return err
		}
		return envRetry(ctx, w, pr, e, "GATE_OVERDUE")
	default:
		// Pending, running, or no job yet (unknown): wait, up to the
		// claim's deadline and grace.
		return nil
	}
}

// ReasonExecFailed is the gate reason a failed exec job records: one of
// the exec checks (build, regen-clean) failed on the PR's code, or the job
// gave no result. The exec result in its artifacts says which, for people.
const ReasonExecFailed = "dod-exec:EXEC_JOB_FAILED"

// sortedExecChecks is dod.ExecChecks in a verdict's delegated order.
func sortedExecChecks() []string {
	c := slices.Clone(dod.ExecChecks)
	slices.Sort(c)
	return c
}

// gateStalled reports whether the item has been in GATING or RETRY_ENV for
// longer than GateTimeout, from the last history entry that moved it into
// either (GATE_RESUMED, after a switch held it, counts as one). An item
// with no such entry (a hand-edited ledger) or an unparseable time is
// stalled: it fails closed to a person.
//
// A RETRY_ENV item's back-off (envWait) does not count: its clock starts
// when the wait ends.
func gateStalled(w *ledger.WorkItem, now time.Time) bool {
	since, ok := lastMoveInto(w, ledger.Gating, ledger.RetryEnv)
	if !ok {
		return true
	}
	if w.State == ledger.RetryEnv {
		since = since.Add(envWait(w))
	}
	return now.Sub(since) > GateTimeout
}

// launchGate starts the dod gate on the PR head, its dod job and its
// dod-exec job together, and moves the item to GATING holding the dod job.
// Both ids come from nextDodID (d<n> and x<n>), so a tick whose ledger push
// was lost asks for the same pair and the launcher adopts it. reason, when
// set, is why the item re-gates. With a shadow launcher nothing changes: the
// item waits where it is.
func launchGate(ctx context.Context, w *ledger.WorkItem, pr PR, e prEnv, reason string) error {
	if gateHeld(w, e.sw) {
		return nil // waits, like any launch; gate stops the stall clock
	}
	id, ok := nextDodID(w)
	if !ok {
		finish(w, ledger.Escalated, e.ts, "GATE_RUNS_EXHAUSTED", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "GATE_RUNS_EXHAUSTED"})
		return nil
	}
	xid := execID(id)
	args := map[string]string{
		"service": w.Service, "pr": strconv.Itoa(pr.Number), "head-sha": pr.HeadSHA, "base-sha": pr.BaseSHA,
		"pr-author": pr.Author, "work-item": w.KeyHash, "change-class": w.ChangeClass,
	}
	static := maps.Clone(args)
	static["delegated-ref"] = xid + "@" + pr.HeadSHA
	reqs := []LaunchRequest{
		{LaunchID: id, Workflow: dodWorkflow, Timeout: dodTimeout, Args: static},
		{LaunchID: xid, Workflow: dodExecWorkflow, Timeout: dodTimeout, Args: args},
	}
	for i, req := range reqs {
		err := e.l.Launch(ctx, req)
		if err == nil {
			continue
		}
		// Another error leaves a dod job this call started running: the
		// next tick asks for the same pair and adopts it.
		stopStarted := func() {
			if i > 0 && !e.l.Shadow() {
				_ = e.l.Abort(ctx, id)
			}
		}
		if errors.Is(err, ErrLaunchIDTaken) {
			// A job from a tick whose ledger push was lost holds an id, made
			// for another head: burn the pair, so the next tick asks for the
			// next one, and stop the half this call started.
			stopStarted()
			w.Links.ProwJobs = append(w.Links.ProwJobs, id, xid)
			return err
		} else if errors.Is(err, ErrLaunchInvalid) && !e.l.Shadow() {
			// The same request fails the same way every tick (#1233): a person
			// looks at the item instead.
			stopStarted()
			abortClaim(ctx, w, e)
			finish(w, ledger.Escalated, e.ts, ReasonInvalidLaunchArgs, &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: ReasonInvalidLaunchArgs})
			return fmt.Errorf("%w; escalated %s", err, ReasonInvalidLaunchArgs)
		}
		return err
	}
	if e.launched != nil {
		for _, req := range reqs {
			*e.launched = append(*e.launched, Launch{Key: w.Key, KeyHash: w.KeyHash, Workflow: req.Workflow, LaunchID: req.LaunchID, Shadow: e.l.Shadow()})
		}
	}
	if e.l.Shadow() {
		return nil
	}
	retries, rounds, gates := 0, 0, 0
	if g := w.Gate; g != nil {
		gates = g.Gates
		if g.HeadSHA == pr.HeadSHA {
			retries, rounds = g.EnvRetries, g.EnvRounds
		}
	}
	if w.State == ledger.RetryEnv && rounds == 0 {
		retries++
	}
	w.Gate = &ledger.Gate{Source: ledger.GateSourceDod, LaunchID: id, ExecLaunchID: xid, HeadSHA: pr.HeadSHA, BaseSHA: pr.BaseSHA,
		EnvRetries: retries, EnvRounds: rounds, Gates: gates + 1, TS: e.ts}
	clearReady(w)
	if w.Attempts == nil {
		w.Attempts = &ledger.Attempts{Runs: 0, MaxRuns: 1}
	}
	w.Claim = &ledger.Claim{LaunchID: id, Workflow: dodWorkflow, TS: e.ts, Deadline: e.now.Add(dodTimeout).UTC().Format(time.RFC3339)}
	w.Links.ProwJobs = append(w.Links.ProwJobs, id, xid)
	if reason == "" {
		reason = id
	} else {
		reason += " " + id
	}
	transition(w, ledger.Gating, e.ts, reason)
	return nil
}

// gateEnvBackoff is the wait before each dod gate after a head's
// MaxEnvRetries are used up (infraRetry's 1d/3d/7d, applied to the gate
// only: the agent's work is not in question, so it is not rerun).
var gateEnvBackoff = []time.Duration{24 * time.Hour, 72 * time.Hour, 168 * time.Hour}

// envRetry is GATING -> RETRY_ENV: no attempt is charged and
// the agent does not run again; only the gate is relaunched, after a
// back-off (envWait), and whatever is left of this one is stopped. A head gets ledger.MaxEnvRetries short ones (1h, 4h),
// then ledger.MaxEnvRounds long ones (1d, 3d, 7d), then it escalates
// GATE_ENV_EXHAUSTED. A PR a person has changed escalates once the short
// ones are used up, as before.
func envRetry(ctx context.Context, w *ledger.WorkItem, pr PR, e prEnv, reason string) error {
	abortClaim(ctx, w, e)
	used, rounds := 0, 0
	if w.Gate != nil && w.Gate.HeadSHA == pr.HeadSHA {
		used, rounds = w.Gate.EnvRetries, w.Gate.EnvRounds
	}
	if used >= ledger.MaxEnvRetries {
		if rounds >= ledger.MaxEnvRounds || (w.Review != nil && w.Review.PinnedHumanMerge) {
			abortClaim(ctx, w, e)
			finish(w, ledger.Escalated, e.ts, "GATE_ENV_EXHAUSTED", &ledger.Verdict{Outcome: OutcomeFailed, Reason: reason})
			return nil
		}
		w.Gate.EnvRounds = rounds + 1
		transition(w, ledger.RetryEnv, e.ts, fmt.Sprintf("%s %s", reason, gateEnvBackoffReason))
		return nil
	}
	transition(w, ledger.RetryEnv, e.ts, reason)
	return nil
}

// gateEnvBackoffReason marks a RETRY_ENV move that starts a long back-off.
const gateEnvBackoffReason = "GATE_ENV_BACKOFF"

// envWait is how long a RETRY_ENV item waits after its last move into
// RETRY_ENV: gateEnvBackoff[r-1] in its r-th long round, else
// roundBackoff[n] for its n-th env retry on this head.
func envWait(w *ledger.WorkItem) time.Duration {
	n, r := 0, 0
	if w.Gate != nil {
		n, r = w.Gate.EnvRetries, w.Gate.EnvRounds
	}
	if r > 0 {
		return gateEnvBackoff[min(r, len(gateEnvBackoff))-1]
	}
	return roundBackoff[min(n, len(roundBackoff)-1)]
}

// envRetryDue reports whether a RETRY_ENV item's back-off (envWait) has
// passed since its last move into RETRY_ENV. An unreadable time is due.
func envRetryDue(w *ledger.WorkItem, now time.Time) bool {
	due, ok := envRetryAt(w)
	return !ok || !now.Before(due)
}

// envRetryAt is when a RETRY_ENV item's back-off ends: envWait after its
// last move into RETRY_ENV. A hold and its resume are not moves, so a pause
// does not restart the back-off.
func envRetryAt(w *ledger.WorkItem) (time.Time, bool) {
	since, ok := lastMoveIntoSkipping(w, IsHoldReason, ledger.RetryEnv)
	if !ok {
		return time.Time{}, false
	}
	return since.Add(envWait(w)), true
}

// lastMoveInto is the time of w's last history entry into one of states.
func lastMoveInto(w *ledger.WorkItem, states ...ledger.State) (time.Time, bool) {
	return lastMoveIntoSkipping(w, nil, states...)
}

// lastMoveIntoSkipping is lastMoveInto, passing over entries whose reason
// skip reports (nil skips none).
func lastMoveIntoSkipping(w *ledger.WorkItem, skip func(reason string) bool, states ...ledger.State) (time.Time, bool) {
	for i := len(w.History) - 1; i >= 0; i-- {
		h := w.History[i]
		if skip != nil && skip(h.Reason) {
			continue
		}
		if slices.Contains(states, h.To) {
			since, err := time.Parse(time.RFC3339, h.TS)
			return since, err == nil
		}
	}
	return time.Time{}, false
}

// passGate is GATING -> PR_READY -> HUMAN_REVIEW: a human-merge draft is
// marked ready (when PR writes are on and nothing blocks it); a draft-level
// item (new-resource) stays draft for its API review. A pass that left a
// change for a person to judge (judgement) is not one Autopilot would have
// merged. A write error is returned; the item moves anyway.
func passGate(ctx context.Context, w *ledger.WorkItem, pr PR, e prEnv, judgement bool) error {
	if w.Review == nil {
		w.Review = &ledger.Review{Number: pr.Number, Author: pr.Author}
	}
	switch {
	case w.Review.PinnedHumanMerge:
	case judgement:
		w.Review.WouldMerge = ledger.WouldMergeNo
	default:
		w.Review.WouldMerge = ledger.WouldMergeYes
	}
	w.Review.LastActivity = latest(w.Review.LastActivity, e.ts)
	finish(w, ledger.PRReady, e.ts, "GATE_PASSED", nil)
	w.Verdict = nil
	reason := "READY_PENDING"
	ready, err := ensureReady(ctx, w, pr, e)
	switch {
	case ready && pr.Draft:
		reason = "MARKED_READY"
	case ready:
		reason = "ALREADY_READY"
	case err == nil && w.AutonomyLevel != "human-merge":
		reason = "DRAFT_LEVEL"
	}
	transition(w, ledger.HumanReview, e.ts, reason)
	return err
}

// ensureReady marks a gated human-merge draft ready for review once per gate
// pass, and reports whether the PR is ready now. It leaves the PR draft while
// sdk-bump's merge block is on, while PR writes are off, or when the gate did
// not pass for the current head. If the head moved by the time MarkReady
// landed (or the PR cannot be re-read), it turns the PR back into a draft
// and reports not ready.
func ensureReady(ctx context.Context, w *ledger.WorkItem, pr PR, e prEnv) (bool, error) {
	if w.AutonomyLevel != "human-merge" || w.Gate == nil || w.Gate.Verdict != ledger.GatePass || w.Gate.HeadSHA != pr.HeadSHA {
		return false, nil
	}
	if !pr.Draft {
		return true, nil
	}
	if e.pw == nil || (w.Review != nil && w.Review.ReadyAt != "") {
		return false, nil
	}
	if blocked, err := mergeBlocked(ctx, w, pr, e); err != nil || blocked {
		return false, err
	}
	if err := e.pw.MarkReady(ctx, w.Repo, pr.Number); err != nil {
		return false, fmt.Errorf("mark ready: %w", err)
	}
	w.Review.ReadyAt = e.ts
	now, err := e.gh.PR(ctx, w.Repo, pr.Number)
	if err == nil && now.HeadSHA == w.Gate.HeadSHA {
		return true, nil
	}
	// A push raced the write: the new head has no verdict yet.
	w.Review.ReadyAt = ""
	if derr := e.pw.MarkDraft(ctx, w.Repo, pr.Number); derr != nil {
		err = errors.Join(err, fmt.Errorf("mark draft: %w", derr))
	}
	return false, err
}

// mergeBlocked reports whether sdk-bump's server-default merge block holds
// the PR: its label, or an autopilot/server-default status on the head that
// is not success. sdk-bump and the Dispatcher may share a bot login, so a
// PR that bot turned back into a draft (redraftedByBot) must not be marked
// ready over the block.
func mergeBlocked(ctx context.Context, w *ledger.WorkItem, pr PR, e prEnv) (bool, error) {
	if slices.Contains(pr.Labels, LabelBlockedServerDefault) {
		return true, nil
	}
	state, err := e.gh.CommitStatus(ctx, w.Repo, pr.HeadSHA, ContextServerDefault)
	if err != nil {
		return false, fmt.Errorf("%s status: %w", ContextServerDefault, err)
	}
	return state != "" && state != "success", nil
}

// unready turns a PR the Dispatcher marked ready back into a draft before
// its new head re-gates. A PR a person marked ready
// (no ReadyAt), or one with writes off, is left alone.
func unready(ctx context.Context, w *ledger.WorkItem, pr PR, e prEnv) error {
	if e.pw == nil || pr.Draft || w.Review == nil || w.Review.ReadyAt == "" {
		return nil
	}
	w.Review.ReadyAt = ""
	if err := e.pw.MarkDraft(ctx, w.Repo, pr.Number); err != nil {
		return fmt.Errorf("mark draft: %w", err)
	}
	return nil
}

func recordGate(w *ledger.WorkItem, pr PR, v *dod.Verdict, digest, ts string) {
	g := w.Gate
	if g == nil || g.LaunchID != w.Claim.LaunchID {
		// sdk-bump's in-process gate, which only ever records a failure (a
		// pass launches the dod gate): the first gate of the PR.
		g = &ledger.Gate{Source: ledger.GateSourceSDKBump, LaunchID: w.Claim.LaunchID, Gates: 1}
		if w.Gate != nil {
			g.Gates = w.Gate.Gates + 1
		}
	}
	g.HeadSHA, g.BaseSHA, g.TS = pr.HeadSHA, v.Subject.BaseSHA, ts
	g.Verdict, g.Digest = string(v.Verdict), digest
	g.Reasons, g.ReclassifyTo, g.NotCovered = v.Reasons, v.ReclassifyTo, v.NotCovered
	w.Gate = g
	clearReady(w)
}

// clearReady starts a new gate pass: ReadyAt ("marked
// ready once; a person who turns it back to draft is not overruled") holds
// only until the next gate, or until a bot turns the PR back to draft
// (redraftedByBot).
func clearReady(w *ledger.WorkItem) {
	if w.Review != nil {
		w.Review.ReadyAt = ""
	}
}

func readVerdict(ctx context.Context, l Launcher, id string) (verdict, signature []byte, err error) {
	vr, ok := l.(VerdictReader)
	if !ok {
		return nil, nil, ErrNoVerdict
	}
	return vr.Verdict(ctx, id)
}

// abortClaim stops the item's gate jobs, if any; best effort.
func abortClaim(ctx context.Context, w *ledger.WorkItem, e prEnv) {
	_ = abortGate(ctx, w, e)
}

// abortGate stops the item's gate jobs, the dod job its claim holds and that
// gate's exec job, and returns the first error. Aborting a finished job
// changes nothing.
func abortGate(ctx context.Context, w *ledger.WorkItem, e prEnv) error {
	if w.Claim == nil || w.Claim.Workflow != dodWorkflow || e.l.Shadow() {
		return nil
	}
	err := e.l.Abort(ctx, w.Claim.LaunchID)
	if x := gateExecID(w); x != "" {
		err = errors.Join(err, e.l.Abort(ctx, x))
	}
	return err
}

// gateExecID is the exec job of the dod gate w's claim holds, or "".
func gateExecID(w *ledger.WorkItem) string {
	if w.Claim == nil || w.Claim.Workflow != dodWorkflow || w.Gate == nil || DodIDOfExec(w.Gate.ExecLaunchID) != w.Claim.LaunchID {
		return ""
	}
	return w.Gate.ExecLaunchID
}

// judgementSignatures are non-failing findings that leave a person a
// decision dod could not make (dod/crddiff.go: is_immutable's CEL rule and
// uncompared CRD changes).
var judgementSignatures = map[string]bool{"CRD_NEEDS_JUDGEMENT": true}

// needsJudgement reports whether any check of v has a judgement finding.
func needsJudgement(v *dod.Verdict) bool {
	for _, c := range v.Checks {
		for _, f := range c.Findings {
			if judgementSignatures[f.Signature] {
				return true
			}
		}
	}
	return false
}

// pinnedRevision reports whether a verdict's tool.revision names a clean
// commit: not empty, not "unknown" (no VCS stamp and no checkout) and not
// "<sha>-dirty" (a modified checkout; dod.BuildRevision).
func pinnedRevision(rev string) bool {
	return rev != "" && rev != "unknown" && !strings.HasSuffix(rev, "-dirty")
}

// allEnvReasons: every reason ("<check>:<signature>") is an environment one.
// static adds staticEnvSignatures, for the dod gate's static verdict.
func allEnvReasons(reasons []string, static bool) bool {
	if len(reasons) == 0 {
		return false
	}
	for _, r := range reasons {
		_, sig, _ := strings.Cut(r, ":")
		if !envSignatures[sig] && !(static && staticEnvSignatures[sig]) {
			return false
		}
	}
	return true
}

// nextDodID names the item's next dod job: autopilot-<hash>-g<gen>-d<n>,
// one past the d<n> ids links.prowjobs holds (burned ones included). Its
// exec job is execID of it.
func nextDodID(w *ledger.WorkItem) (string, bool) {
	prefix := fmt.Sprintf("autopilot-%s-g%d-d", strings.TrimPrefix(ledger.KeyHash(w.Key), "sha256:"), w.Generation)
	n := 1
	for _, id := range w.Links.ProwJobs {
		if strings.HasPrefix(id, prefix) {
			n++
		}
	}
	if n > 999 {
		return "", false
	}
	return prefix + strconv.Itoa(n), true
}

// execID is the dod-exec job of dod job id: x<n> for d<n>.
func execID(id string) string {
	i := strings.LastIndex(id, "-d")
	return id[:i] + "-x" + id[i+2:]
}

// DodIDOfExec is ledger.DodIDOfExec.
func DodIDOfExec(id string) string { return ledger.DodIDOfExec(id) }

// laneBranch is the head branch the lane's PR for w comes from: sdk-bump's
// autopilot/<svc>/sdk-bump (sdkbump.Branch), or prow-job.sh's
// <svc>-add-<Resource> (add-resource) and <svc>-add-<Resource>-<Field>
// (add-field). Empty for a lane with no PR.
func laneBranch(w *ledger.WorkItem) string {
	switch laneWorkflow(w) {
	case "sdk-bump":
		return "autopilot/" + w.Service + "/sdk-bump"
	case "add-field":
		return w.Service + "-add-" + w.Resource + "-" + w.FieldPath
	case "add-resource":
		return w.Service + "-add-" + w.Resource
	}
	return ""
}

// prIdentity reports whether pr is the PR the lane opens for w: its
// head branch is laneBranch(w) and its body has the trailer line
// "Work-Item: <w's key hash>". Both are the PR's own fields on GitHub, which
// a forged result file cannot change.
func prIdentity(w *ledger.WorkItem, pr PR) bool {
	branch := laneBranch(w)
	if branch == "" || pr.HeadRef != branch {
		return false
	}
	for _, line := range strings.Split(pr.Body, "\n") {
		if strings.TrimRight(line, "\r") == "Work-Item: "+w.KeyHash {
			return true
		}
	}
	return false
}

// laneWorkflow is the workflow the item's lane runs.
func laneWorkflow(w *ledger.WorkItem) string {
	return lanes[w.ChangeClass].Workflow
}

// fullSHA reports whether s is 40 lowercase hex.
func fullSHA(s string) bool { return shaRE.MatchString(s) }

var shaRE = regexp.MustCompile(`^[0-9a-f]{40}$`)

// latest returns the later of two RFC 3339 UTC timestamps.
func latest(a, b string) string {
	if a > b {
		return a
	}
	return b
}
