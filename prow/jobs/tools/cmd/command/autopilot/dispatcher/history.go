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
	"strings"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

// Reading what happened from an item's history. The tick's metrics
// and the daily health report both use these, so they always agree.

// RunClass is how a workflow run ended.
type RunClass int

const (
	// RunNone: the entry does not end a reconciled run.
	RunNone RunClass = iota
	// RunCompleted: the run reported pr_opened, pr_updated or
	// completed_no_change and the Dispatcher accepted it (RUNNING -> GATING
	// or DONE). sdk-bump's failed GATE_ENV with a PR also lands here: the run
	// opened its PR and only the in-process gate's environment failed, which
	// the gate retries without charging an attempt. So does an LLM lane's
	// run that found nothing to change and goes to a person (ESCALATED
	// NO_CODE_CHANGE: completed_no_change from an older image, or the
	// Dispatcher-run needs_human NO_CODE_CHANGE that replaced it), and a rerun
	// that found nothing to change in its open PR (NO_CHANGE_PR_OPEN).
	RunCompleted
	// RunFailed: failed or needs_human, and every run the Dispatcher ended
	// for it (RUNNING -> QUEUED "RETRY <reason>", "NEW_GENERATION <n>
	// <reason>", or ESCALATED): a job error, an aborted job, a result that
	// contradicts the job state, an unknown outcome, an invalid PR link, a
	// status that stayed unreadable (STATUS_UNREADABLE), and a reaped run
	// (INFRA_NO_VERDICT, RUN_OVERDUE). A reaped run did not do its job, so it
	// counts as failed. InfraFailure tells the infrastructure's apart. A
	// launch the launcher refused (INVALID_LAUNCH_ARGS) never ran: it is an
	// escalation, not a run.
	RunFailed
	// RunWontFix: the run reported wont_fix:<reason>; neither completed nor
	// failed (the failure rate excludes WONT_FIX). An LLM lane's
	// wont_fix:* goes to a person (ESCALATED) and still counts here.
	RunWontFix
)

// RunEnd classifies w.History[i] as the end of a workflow run. Only a lane
// workflow (sdk-bump, add-field, add-resource) moves an item to RUNNING:
// triage runs leave the item DETECTED (TRIAGE_FAILED stays there) and dod
// gate jobs hold GATING. So entry i ends a run exactly when entry i-1 moved
// the item to RUNNING. An abort by policy (ABORTED_BY_POLICY) is not a
// reconciled run. An escalated run is classified by what it reported
// (RunOutcome).
func RunEnd(w *ledger.WorkItem, i int) RunClass {
	h := w.History
	if i <= 0 || i >= len(h) || h[i-1].To != ledger.Running {
		return RunNone
	}
	e := h[i]
	switch {
	case e.To == ledger.Gating, e.To == ledger.Done:
		return RunCompleted
	case e.To == ledger.WontFix:
		return RunWontFix
	case e.To == ledger.Escalated && e.Reason == "ABORTED_BY_POLICY":
		return RunNone
	case e.To == ledger.Escalated && (e.Reason == "NO_CHANGE_PR_OPEN" || e.Reason == "NO_CODE_CHANGE"):
		return RunCompleted
	case e.To == ledger.Escalated:
		switch o := RunOutcome(w, i); {
		case o == OutcomeNoChange:
			return RunCompleted
		case strings.HasPrefix(o, wontFixPrefix):
			return RunWontFix
		}
		return RunFailed
	case e.To == ledger.Queued && (strings.HasPrefix(e.Reason, "RETRY ") || strings.HasPrefix(e.Reason, newGenerationReason+" ")):
		return RunFailed
	}
	return RunNone
}

// RunOutcome is the outcome w's verdict records for entry i, when that
// verdict is entry i's: i is the item's last move into a final state
// (ESCALATED, WONT_FIX, DONE) and the verdict is still set. Otherwise it is
// read back from the reason a run with no reason of its own leaves
// (COMPLETED_NO_CHANGE, WONT_FIX_<reason>), or empty. An escalated item
// whose PR a person merged has its verdict cleared (ESCALATED -> MERGED ->
// DONE), so its escalation is read back this way too.
func RunOutcome(w *ledger.WorkItem, i int) string {
	if w.Verdict != nil && i == lastFinal(w.History) {
		return w.Verdict.Outcome
	}
	switch r := w.History[i].Reason; {
	case r == outcomeToken(OutcomeNoChange):
		return OutcomeNoChange
	case strings.HasPrefix(r, "WONT_FIX_"):
		return wontFixPrefix + strings.ToLower(strings.TrimPrefix(r, "WONT_FIX_"))
	}
	return ""
}

// lastFinal is the index of the last entry into ESCALATED, WONT_FIX or DONE,
// or -1: finish sets the verdict with those moves, and every later one that
// sets or clears it is a later entry.
func lastFinal(h []ledger.Transition) int {
	for i := len(h) - 1; i >= 0; i-- {
		switch h[i].To {
		case ledger.Escalated, ledger.WontFix, ledger.Done:
			return i
		}
	}
	return -1
}

// infraProblems are the Dispatcher's own reasons for a run or gate the
// infrastructure failed: the job errored, left no verdict or no readable
// file, its status stayed unreadable, it ran past its deadline, or the
// gate's environment never recovered; and a dod pair with no exec job of
// its own (GATE_EXEC_MISSING, which re-gates). With verdictIntegrity,
// InfraReason (a run's own "failed" reasons) and triage's TRIAGE_OVERDUE
// they are what InfraFailure counts. RESULT_INVALID, RESULT_TOO_LARGE,
// RESULT_FOR_OTHER_*, RESULT_STATE_MISMATCH and RESULT_SCHEMA_UNSUPPORTED
// are the run's own; so is GATE_EXEC_FAILED, the exec job's build or
// regeneration of the PR failing.
var infraProblems = map[string]bool{
	"INFRA_JOB_ERROR": true, "INFRA_NO_VERDICT": true,
	ProblemResultMissing: true, ProblemResultUnlocatable: true,
	"STATUS_UNREADABLE": true, "RUN_OVERDUE": true,
	"GATE_ENV_EXHAUSTED": true, "GATE_STALLED": true,
	"GATE_EXEC_MISSING": true,
}

// verdictIntegrity are the gate's reasons for a verdict it cannot trust,
// one class, all the infrastructure's: they say nothing about the PR's
// change. The escalations: a dod verdict without a valid signature
// (GATE_VERDICT_UNSIGNED), a verdict for another item, class or repo
// (GATE_VERDICT_FOR_OTHER_ITEM), one from a tool built from no pinned
// commit (GATE_TOOL_UNPINNED), a signed static verdict that does not
// delegate exactly the exec checks (GATE_VERDICT_NOT_DELEGATED) or
// delegates them to another gate (GATE_DELEGATED_REF_MISMATCH). The env
// retries, already the infrastructure's as moves into RETRY_ENV and named
// here for the exhausted item they leave: a verdict that does not parse or
// names no exact commit (GATE_VERDICT_INVALID), a digest, tree or base that
// does not match (GATE_VERIFY_FAILED), and an sdk-bump PR without its
// Gate-Verdict trailer (GATE_TRAILER_MISSING).
var verdictIntegrity = map[string]bool{
	"GATE_VERDICT_UNSIGNED": true, "GATE_VERDICT_FOR_OTHER_ITEM": true, "GATE_TOOL_UNPINNED": true,
	"GATE_VERDICT_NOT_DELEGATED": true, "GATE_DELEGATED_REF_MISMATCH": true,
	"GATE_VERDICT_INVALID": true, "GATE_VERIFY_FAILED": true, "GATE_TRAILER_MISSING": true,
}

// FailureReason is the reason entry i failed for, without its prefix:
// "RETRY <r>" and "NEW_GENERATION <n> <r>" give r, "TRIAGE_FAILED <r>" gives
// r, a RETRY_ENV move gives its first token (without " GATE_ENV_BACKOFF"),
// and ATTEMPTS_EXHAUSTED or GATE_ENV_EXHAUSTED gives the verdict's reason
// when the verdict is the entry's (RunOutcome).
func FailureReason(w *ledger.WorkItem, i int) string {
	e := w.History[i]
	r := e.Reason
	switch {
	case strings.HasPrefix(r, "RETRY "):
		r = strings.TrimPrefix(r, "RETRY ")
	case strings.HasPrefix(r, newGenerationReason+" "):
		f := strings.Fields(r)
		if len(f) >= 3 {
			r = f[2]
		}
	case strings.HasPrefix(r, triageFailedReason+" "):
		r = strings.TrimPrefix(r, triageFailedReason+" ")
	case (r == "ATTEMPTS_EXHAUSTED" || r == "GATE_ENV_EXHAUSTED") && w.Verdict != nil && w.Verdict.Reason != "" && i == lastFinal(w.History):
		r = w.Verdict.Reason
	}
	r, _, _ = strings.Cut(r, " ")
	return r
}

// InfraFailure reports whether entry i is a failure the infrastructure
// caused rather than the run's own work: every NEW_GENERATION requeue and
// every move into RETRY_ENV (both only follow infrastructure failures: for
// the dod gate also an exec job Prow aborted or errored, GATE_OVERDUE, and
// a static verdict failing only for SDK_MODEL_MISSING), a triage failure
// triage backs off for, and any other entry whose FailureReason is
// InfraReason or one of infraProblems or verdictIntegrity. A hold or its resume
// (IsHoldReason) keeps a RETRY_ENV item where it is and is no failure. An
// exhausted item is the infrastructure's when its last failure was.
// Anything else (an unknown reason included) is the work's.
func InfraFailure(w *ledger.WorkItem, i int) bool {
	e := w.History[i]
	switch {
	case IsHoldReason(e.Reason):
		return false
	case strings.HasPrefix(e.Reason, newGenerationReason+" "), e.To == ledger.RetryEnv:
		return true
	case strings.HasPrefix(e.Reason, triageFailedReason+" "):
		return triageInfra(FailureReason(w, i))
	case e.Reason == "GATE_ENV_EXHAUSTED":
		return true
	}
	r := FailureReason(w, i)
	return InfraReason(r) || infraProblems[r] || verdictIntegrity[r]
}

// GateVerdictAt reports whether h[i] records a valid gate result for the
// item's PR, and whether it passed. Valid means gate checked the verdict
// (signature, digest, tree, item) and acted on it: GATE_PASSED (for the dod
// gate, a signed pending static verdict and its exec job's success), a
// GATE_FAILED requeue (or ATTEMPTS_EXHAUSTED straight out of GATING),
// GATE_FAILED_AFTER_REVIEW or GATE_RECLASSIFY_*. A dod gate whose static
// verdict was valid and whose exec job failed (a GATE_EXEC_FAILED requeue,
// GATE_EXEC_FAILED_AFTER_REVIEW) is a valid result that failed: the PR's own
// build or regeneration failed. Environment failures (RETRY_ENV,
// GATE_ENV_EXHAUSTED), tampered, invalid or misdelegated verdicts
// (GATE_VERDICT_*, GATE_DELEGATED_REF_MISMATCH, GATE_VERIFY_FAILED), a pair
// that re-gates (GATE_EXEC_MISSING) and verdicts for an old head
// (GATE_HEAD_MOVED) never match. Neither does GATE_SDK_BUMP_ADVISORY:
// sdk-bump's in-pod pass only launches the Dispatcher's dod gate, so a bump
// PR's first verdict is an in-pod failure or that gate's. PR_IDENTITY_MISMATCH
// checks the PR, not a verdict. A pending static verdict is never recorded
// on its own: it waits for the exec job.
func GateVerdictAt(h []ledger.Transition, i int) (pass, ok bool) {
	if i < 0 || i >= len(h) {
		return false, false
	}
	switch r := h[i].Reason; {
	case r == "GATE_PASSED":
		return true, true
	case r == "RETRY GATE_FAILED", r == "GATE_FAILED_AFTER_REVIEW", strings.HasPrefix(r, "GATE_RECLASSIFY"),
		r == "RETRY GATE_EXEC_FAILED", r == "GATE_EXEC_FAILED_AFTER_REVIEW":
		return false, true
	case r == "ATTEMPTS_EXHAUSTED" && i > 0 && (h[i-1].To == ledger.Gating || h[i-1].To == ledger.RetryEnv):
		// gate's only retries are GATE_FAILED and GATE_EXEC_FAILED;
		// reconcile's come out of RUNNING.
		return false, true
	}
	return false, false
}

// FirstGateVerdict is the index of the item's first valid verdict, or -1. An
// item has one PR for life (reconcile refuses a second links.pr), so the
// first verdict in its history is the first for its current PR.
func FirstGateVerdict(h []ledger.Transition) int {
	for i := range h {
		if _, ok := GateVerdictAt(h, i); ok {
			return i
		}
	}
	return -1
}
