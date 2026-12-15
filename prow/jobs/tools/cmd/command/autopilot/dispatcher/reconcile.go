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
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/policy"
)

// Outcomes a run may report, plus pr_opened for a run that left
// a PR for the next state.
const (
	OutcomePROpened   = "pr_opened"
	OutcomePRUpdated  = "pr_updated" // address-feedback's, or a run that refreshed its open PR
	OutcomeNoChange   = "completed_no_change"
	OutcomeNeedsHuman = "needs_human"
	OutcomeFailed     = "failed"
	wontFixPrefix     = "wont_fix:"
)

var (
	wontFixReasons = map[string]bool{"not_real": true, "aws_api_blocker": true, "env_blocker": true, "product_decision": true}
	reasonRE       = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)
	outcomeRE      = regexp.MustCompile(`^[a-z][a-z0-9_:]{0,47}$`)
)

// runFileProblems are the Status problems about the content of a file the run
// wrote. They are retried at once, as a "failed" run's own work is; every
// other problem is the job's environment and backs off.
var runFileProblems = map[string]bool{
	ProblemResultTooLarge: true, ProblemResultInvalid: true,
	ProblemResultForOtherJob: true, ProblemResultForOtherWorkflow: true,
}

// statusUnreadableGrace is how much longer than the reaper grace a run whose
// status cannot be read keeps its claim before it is escalated.
const statusUnreadableGrace = 2 * time.Hour

// reconcile applies the result of every active run that finished and reaps
// runs past their deadline plus grace. It returns one problem per run whose
// status could not be read. Such an item is left as it is until its deadline
// plus grace plus statusUnreadableGrace, then escalated as STATUS_UNREADABLE,
// so it stops holding its repo's slot. It is never requeued: the run may still
// be live.
func reconcile(ctx context.Context, items map[string]*ledger.WorkItem, l Launcher, b policy.Budgets, now time.Time) []string {
	return reconcileWith(ctx, items, l, b, now, nil)
}

// bumpPROpen reports whether an open PR comes from the item's sdk-bump branch.
type bumpPROpen func(ctx context.Context, w *ledger.WorkItem) (bool, error)

// reconcileWith is reconcile with the no-change check: an sdk-bump run with no PR
// link that says it changed nothing (a result file anyone with bucket write
// could forge) goes to DONE only when no PR is open from the item's branch;
// with one, it escalates NO_CHANGE_PR_OPEN. NEWER_BUMP_OPEN names that PR
// itself, so it is not checked. A failed lookup leaves the run as it is, as
// an unreadable status does. A nil prOpen skips the check.
func reconcileWith(ctx context.Context, items map[string]*ledger.WorkItem, l Launcher, b policy.Budgets, now time.Time, prOpen bumpPROpen) []string {
	ts := now.UTC().Format(time.RFC3339)
	var problems []string
	for _, k := range sortedKeys(items) {
		w := items[k]
		// GATING and RETRY_ENV belong to gate.
		if w.State != ledger.Running || w.Claim == nil {
			continue
		}
		st, err := l.Status(ctx, w.Claim.LaunchID)
		if err != nil {
			problems = append(problems, fmt.Sprintf("status of %s for %s: %v", w.Claim.LaunchID, w.Key, err))
			if overdue(w.Claim, b.ReaperGrace()+statusUnreadableGrace, now) {
				finish(w, ledger.Escalated, ts, "STATUS_UNREADABLE", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "STATUS_UNREADABLE"})
			}
			continue
		}
		switch {
		case st.Phase == PhaseFinished && st.Job == JobAborted:
			// Someone stopped the job (Deck, a newer run): a person decides
			// what happens next, so it is not retried.
			finish(w, ledger.Escalated, ts, "RUN_ABORTED", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "RUN_ABORTED"})
		case st.Phase == PhaseFinished && st.Job == JobErrored:
			// Prow could not run the job (the pod never started, a bad spec).
			infraRetry(w, "INFRA_JOB_ERROR", b, now)
		case st.Phase == PhaseFinished && st.Result != nil && !consistent(st.Job, st.Result.Outcome) && llmDecision(w, st.Result.Outcome):
			// An LLM run asking for a human, or to close its finding, goes to
			// one even when the exit code disagrees: that is the safe side.
			// Nothing else in the file is used.
			escalateDecision(w, RunResult{Outcome: st.Result.Outcome, Reason: st.Result.Reason}, ts)
		case st.Phase == PhaseFinished && st.Result != nil && !consistent(st.Job, st.Result.Outcome):
			// The file and the exit code disagree: an agent may have written
			// the file. Nothing it reports reaches the ledger.
			retry(w, "RESULT_STATE_MISMATCH", ts)
		case st.Phase == PhaseFinished && st.Result != nil && prOpen != nil && unlinkedBumpNoChange(w, *st.Result):
			open, err := prOpen(ctx, w)
			switch {
			case err != nil:
				problems = append(problems, fmt.Sprintf("open PRs for %s: %v", w.Key, err))
				if overdue(w.Claim, b.ReaperGrace()+statusUnreadableGrace, now) {
					finish(w, ledger.Escalated, ts, "STATUS_UNREADABLE", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "STATUS_UNREADABLE"})
				}
			case open:
				addUsage(w, *st.Result)
				finish(w, ledger.Escalated, ts, "NO_CHANGE_PR_OPEN", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "NO_CHANGE_PR_OPEN"})
			default:
				apply(w, *st.Result, b, now)
			}
		case st.Phase == PhaseFinished && st.Result != nil:
			apply(w, *st.Result, b, now)
		case st.Phase == PhaseFinished && st.Problem == ProblemResultSchema:
			// Retrying cannot help until the Dispatcher can read the schema.
			finish(w, ledger.Escalated, ts, ProblemResultSchema, &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: ProblemResultSchema})
		case st.Phase == PhaseFinished && runFileProblems[st.Problem]:
			// The run wrote a file reconcile cannot use: its own failure.
			retry(w, st.Problem, ts)
		case st.Phase == PhaseFinished:
			// The job ended without a verdict: it errored, or its pod died.
			infraRetry(w, cleanReason(st.Problem, "INFRA_NO_VERDICT"), b, now)
		case overdue(w.Claim, b.ReaperGrace(), now) && (st.Phase == PhasePending || st.Phase == PhaseRunning):
			// Requeueing a live run could open a second PR while the first
			// is going, so stop it first, then escalate. A shadow (or
			// dry-run) launcher stops nothing.
			if !l.Shadow() {
				if err := l.Abort(ctx, w.Claim.LaunchID); err != nil {
					problems = append(problems, fmt.Sprintf("abort overdue %s for %s: %v", w.Claim.LaunchID, w.Key, err))
					continue
				}
			}
			finish(w, ledger.Escalated, ts, "RUN_OVERDUE", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "RUN_OVERDUE"})
		case overdue(w.Claim, b.ReaperGrace(), now):
			// Timed out, or the launcher lost it.
			infraRetry(w, "INFRA_NO_VERDICT", b, now)
		}
	}
	return problems
}

func apply(w *ledger.WorkItem, r RunResult, b policy.Budgets, now time.Time) {
	ts := now.UTC().Format(time.RFC3339)
	addUsage(w, r)
	token := outcomeToken(r.Outcome)
	switch {
	case noChangeWithPR(w, r):
		// A rerun (after GATE_FAILED or STALE) found nothing to change, so
		// the item's PR is redundant, and the Dispatcher cannot close it.
		finish(w, ledger.Escalated, ts, "NO_CHANGE_PR_OPEN", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "NO_CHANGE_PR_OPEN"})
	case llmDecision(w, r.Outcome):
		escalateDecision(w, r, ts)
	case r.Outcome == OutcomePROpened || r.Outcome == OutcomePRUpdated ||
		(r.Outcome == OutcomeFailed && r.Reason == "GATE_ENV" && r.PR != ""):
		// RUNNING -> GATING: gate reads the verdict for
		// the PR head. sdk-bump's GATE_ENV is a PR whose in-process gate
		// hit an environment failure: gate retries it with a dod gate.
		if !ledger.PRInRepo(w.Repo, r.PR) || (w.Links.PR != "" && w.Links.PR != r.PR) {
			finish(w, ledger.Escalated, ts, "INVALID_PR_LINK", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "INVALID_PR_LINK"})
			return
		}
		w.Links.PR = r.PR
		w.Verdict = nil
		transition(w, ledger.Gating, ts, strings.ToUpper(r.Outcome))
	case r.Outcome == OutcomeNoChange:
		// sdk-bump's no-change reasons are deterministic: the item is done.
		reason := cleanReason(r.Reason, token)
		finish(w, ledger.Done, ts, reason, &ledger.Verdict{Outcome: r.Outcome, Reason: reason})
	case r.Outcome == OutcomeNeedsHuman:
		reason := cleanReason(r.Reason, token)
		finish(w, ledger.Escalated, ts, reason, &ledger.Verdict{Outcome: r.Outcome, Reason: reason})
	case strings.HasPrefix(r.Outcome, wontFixPrefix) && wontFixReasons[strings.TrimPrefix(r.Outcome, wontFixPrefix)]:
		reason := cleanReason(r.Reason, token)
		finish(w, ledger.WontFix, ts, reason, &ledger.Verdict{Outcome: r.Outcome, Reason: reason})
	case r.Outcome == OutcomeFailed && InfraReason(r.Reason):
		infraRetry(w, r.Reason, b, now)
	case r.Outcome == OutcomeFailed:
		retry(w, cleanReason(r.Reason, "FAILED"), ts)
	default:
		// The outcome is untrusted: keep it only if it looks like a token.
		reason := fmt.Sprintf("UNKNOWN_VERDICT len=%d", len(r.Outcome))
		if outcomeRE.MatchString(r.Outcome) {
			reason = "UNKNOWN_VERDICT " + strconv.Quote(r.Outcome)
		}
		finish(w, ledger.Escalated, ts, "UNKNOWN_VERDICT", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: reason})
	}
}

// noChangeWithPR reports whether a run of an item that already has a PR
// changed nothing: completed_no_change, or an LLM lane's needs_human
// NO_CODE_CHANGE. sdk-bump's NEWER_BUMP_OPEN is not: its PR now holds the
// newer bump, so the item is done.
// unlinkedBumpNoChange: an sdk-bump run with no PR link reports no change
// for a reason other than NEWER_BUMP_OPEN (reconcileWith).
func unlinkedBumpNoChange(w *ledger.WorkItem, r RunResult) bool {
	return laneWorkflow(w) == "sdk-bump" && w.Links.PR == "" && r.Outcome == OutcomeNoChange && r.Reason != "NEWER_BUMP_OPEN"
}

func noChangeWithPR(w *ledger.WorkItem, r RunResult) bool {
	if w.Links.PR == "" {
		return false
	}
	switch {
	case r.Outcome == OutcomeNoChange:
		return !(laneWorkflow(w) == "sdk-bump" && r.Reason == "NEWER_BUMP_OPEN")
	case r.Outcome == OutcomeNeedsHuman && r.Reason == "NO_CODE_CHANGE":
		return llmDecision(w, r.Outcome)
	}
	return false
}

// humanDecides holds the workflows whose runs may not end a finding on their
// own word (owner decision 2026-12-04): an LLM agent's "nothing to do", "won't
// fix" or "needs a human" goes to a person as ESCALATED, never to DONE or
// WONT_FIX, and is not retried. sdk-bump's no-change reasons are
// deterministic and stay DONE; the human path to WONT_FIX is
// /autopilot wontfix.
var humanDecides = map[string]bool{"add-field": true, "add-resource": true}

// llmDecision reports whether outcome, from w's claimed run, is one a person
// must decide: completed_no_change (older images; newer ones report
// needs_human NO_CODE_CHANGE), needs_human, or a known wont_fix:*.
func llmDecision(w *ledger.WorkItem, outcome string) bool {
	if w.Claim == nil || !humanDecides[w.Claim.Workflow] {
		return false
	}
	return outcome == OutcomeNoChange || outcome == OutcomeNeedsHuman ||
		strings.HasPrefix(outcome, wontFixPrefix) && wontFixReasons[strings.TrimPrefix(outcome, wontFixPrefix)]
}

// escalateDecision sends an llmDecision outcome to a person. The verdict
// keeps what the run said, so the status line and metrics show it.
func escalateDecision(w *ledger.WorkItem, r RunResult, ts string) {
	reason := cleanReason(r.Reason, outcomeToken(r.Outcome))
	finish(w, ledger.Escalated, ts, reason, &ledger.Verdict{Outcome: r.Outcome, Reason: reason})
}

// outcomeToken is the token a terminal outcome with no reason records, e.g.
// COMPLETED_NO_CHANGE or WONT_FIX_NOT_REAL.
func outcomeToken(outcome string) string {
	return strings.ToUpper(strings.ReplaceAll(outcome, ":", "_"))
}

// consistent reports whether a run's reported outcome fits how its job ended
// (its exit code). prow-job.sh and sdk-bump exit 0 exactly when they
// record pr_opened, pr_updated or completed_no_change, and non-zero for failed
// and needs_human. An empty JobState (a launcher that cannot tell) skips the
// check.
func consistent(job JobState, outcome string) bool {
	switch job {
	case "":
		return true
	case JobSucceeded:
		return outcome == OutcomePROpened || outcome == OutcomePRUpdated || outcome == OutcomeNoChange
	case JobFailed:
		return outcome == OutcomeFailed || outcome == OutcomeNeedsHuman
	}
	return false
}

// retry requeues a run whose work failed (the run reported "failed" with a
// reason that is not InfraReason) while it has attempts left, else escalates.
// There is no back-off: the next run may start on the next tick, and
// max_runs_per_item bounds the cost.
func retry(w *ledger.WorkItem, reason, ts string) {
	if w.Attempts == nil || w.Attempts.Runs >= w.Attempts.MaxRuns {
		finish(w, ledger.Escalated, ts, "ATTEMPTS_EXHAUSTED", &ledger.Verdict{Outcome: OutcomeFailed, Reason: reason})
		return
	}
	w.Verdict = nil
	finish(w, ledger.Queued, ts, "RETRY "+reason, nil)
}

// Back-off after infrastructure failures. Within a generation,
// the run after run n waits roundBackoff[n-1] (the last entry for later
// runs). When a generation's runs are used up, the item starts generation+1
// with fresh attempts after generationBackoff[i] for its i-th new
// generation; after the last one it escalates.
var (
	roundBackoff      = []time.Duration{time.Hour, 4 * time.Hour}
	generationBackoff = []time.Duration{24 * time.Hour, 72 * time.Hour, 168 * time.Hour}
)

// newGenerationReason starts the history reason of a back-off generation bump.
const newGenerationReason = "NEW_GENERATION"

// infraRetry handles a run that failed for an infrastructure reason: the job
// errored or timed out, or the run reported "failed" with an InfraReason.
// It requeues with a not-before time, starts a new generation once the
// attempts are used up, or escalates after the last one. The wait is visible
// as RETRY_BACKOFF in schedule's waiting lines.
func infraRetry(w *ledger.WorkItem, reason string, b policy.Budgets, now time.Time) {
	ts := now.UTC().Format(time.RFC3339)
	switch gen := newGenerations(w); {
	case w.Attempts != nil && w.Attempts.Runs < w.Attempts.MaxRuns:
		w.Verdict = nil
		finish(w, ledger.Queued, ts, "RETRY "+reason, nil)
		i := min(w.Attempts.Runs, len(roundBackoff)) - 1
		w.NotBefore = now.Add(roundBackoff[max(i, 0)]).UTC().Format(time.RFC3339)
	case w.Attempts != nil && gen < len(generationBackoff):
		// A new launch id space (launchID includes the generation) and fresh
		// attempts under the current policy.
		w.Generation++
		w.Attempts = &ledger.Attempts{MaxRuns: b.MaxRunsPerItem}
		w.Verdict = nil
		finish(w, ledger.Queued, ts, fmt.Sprintf("%s %d %s", newGenerationReason, w.Generation, reason), nil)
		w.NotBefore = now.Add(generationBackoff[gen]).UTC().Format(time.RFC3339)
	default:
		finish(w, ledger.Escalated, ts, "ATTEMPTS_EXHAUSTED", &ledger.Verdict{Outcome: OutcomeFailed, Reason: reason})
	}
}

// newGenerations counts the back-off generations infraRetry has started.
func newGenerations(w *ledger.WorkItem) int {
	n := 0
	for _, h := range w.History {
		if strings.HasPrefix(h.Reason, newGenerationReason+" ") {
			n++
		}
	}
	return n
}

func finish(w *ledger.WorkItem, to ledger.State, ts, reason string, v *ledger.Verdict) {
	w.Claim = nil
	if v != nil {
		w.Verdict = v
	}
	transition(w, to, ts, reason)
}

// cleanReason keeps a SCREAMING_SNAKE signature, uses fallback for an empty
// one, and replaces anything else, so a run's free text never reaches the
// ledger or the status comment.
func cleanReason(s, fallback string) string {
	switch {
	case s == "":
		return fallback
	case !reasonRE.MatchString(s):
		return "INVALID_REASON"
	}
	return s
}

// overdue reports whether the claim's deadline plus grace has passed. An
// unreadable deadline counts as passed, so a hand-edited claim is reaped.
func overdue(c *ledger.Claim, grace time.Duration, now time.Time) bool {
	d, err := time.Parse(time.RFC3339, c.Deadline)
	return err != nil || now.After(d.Add(grace))
}

// addUsage adds what a finished run spent to the item. apply runs once per
// run, because it clears the claim. The sums saturate rather than wrap:
// ParseResult bounds each run, and this is the backstop.
func addUsage(w *ledger.WorkItem, r RunResult) {
	if r.Tokens <= 0 && r.E2ERuns <= 0 {
		return
	}
	if w.Usage == nil {
		w.Usage = &ledger.Usage{}
	}
	if r.Tokens > 0 {
		if w.Usage.Tokens > math.MaxInt64-r.Tokens {
			w.Usage.Tokens = math.MaxInt64
		} else {
			w.Usage.Tokens += r.Tokens
		}
	}
	if r.E2ERuns > 0 {
		if w.Usage.E2ERuns > math.MaxInt-r.E2ERuns {
			w.Usage.E2ERuns = math.MaxInt
		} else {
			w.Usage.E2ERuns += r.E2ERuns
		}
	}
}
