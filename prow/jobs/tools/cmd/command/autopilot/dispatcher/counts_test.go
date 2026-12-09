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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

func hist(entries ...ledger.Transition) []ledger.Transition { return entries }

func to(s ledger.State, reason string) ledger.Transition {
	return ledger.Transition{TS: t0, To: s, By: actor, Reason: reason}
}

// itemWith is an item whose history is h and whose verdict is v.
func itemWith(v *ledger.Verdict, h ...ledger.Transition) *ledger.WorkItem {
	return &ledger.WorkItem{History: h, Verdict: v}
}

func TestRunEnd(t *testing.T) {
	run := to(ledger.Running, "autopilot-x-g1-r1")
	for name, tc := range map[string]struct {
		end     ledger.Transition
		verdict *ledger.Verdict
		want    RunClass
	}{
		"pr opened":          {to(ledger.Gating, "PR_OPENED"), nil, RunCompleted},
		"pr updated":         {to(ledger.Gating, "PR_UPDATED"), nil, RunCompleted},
		"sdk-bump GATE_ENV":  {to(ledger.Gating, "FAILED"), nil, RunCompleted},
		"no change":          {to(ledger.Done, "COMPLETED_NO_CHANGE"), nil, RunCompleted},
		"needs human":        {to(ledger.Escalated, "NEEDS_HUMAN"), nil, RunFailed},
		"invalid pr link":    {to(ledger.Escalated, "INVALID_PR_LINK"), nil, RunFailed},
		"failed, retried":    {to(ledger.Queued, "RETRY BUILD_FAILED"), nil, RunFailed},
		"reaped, retried":    {to(ledger.Queued, "RETRY INFRA_NO_VERDICT"), nil, RunFailed},
		"new generation":     {to(ledger.Queued, "NEW_GENERATION 2 INFRA_JOB_ERROR"), nil, RunFailed},
		"reaped, exhausted":  {to(ledger.Escalated, "ATTEMPTS_EXHAUSTED"), nil, RunFailed},
		"overdue":            {to(ledger.Escalated, "RUN_OVERDUE"), nil, RunFailed},
		"status unreadable":  {to(ledger.Escalated, "STATUS_UNREADABLE"), nil, RunFailed},
		"schema unsupported": {to(ledger.Escalated, "RESULT_SCHEMA_UNSUPPORTED"), nil, RunFailed},
		"job aborted":        {to(ledger.Escalated, "RUN_ABORTED"), nil, RunFailed},
		"wont fix":           {to(ledger.WontFix, "WONT_FIX_NOT_REAL"), nil, RunWontFix},
		"aborted by policy":  {to(ledger.Escalated, "ABORTED_BY_POLICY"), nil, RunNone},
		"hand-edited, other": {to(ledger.Blocked, "X"), nil, RunNone},
		// An LLM lane's decisions go to a person: classified by what the run said.
		"llm no change": {to(ledger.Escalated, "COMPLETED_NO_CHANGE"),
			&ledger.Verdict{Outcome: OutcomeNoChange, Reason: "COMPLETED_NO_CHANGE"}, RunCompleted},
		"llm no change, own reason": {to(ledger.Escalated, "NOTHING_TO_ADD"),
			&ledger.Verdict{Outcome: OutcomeNoChange, Reason: "NOTHING_TO_ADD"}, RunCompleted},
		"llm wont fix": {to(ledger.Escalated, "NOT_IN_SDK"),
			&ledger.Verdict{Outcome: "wont_fix:aws_api_blocker", Reason: "NOT_IN_SDK"}, RunWontFix},
		"llm wont fix, no verdict":  {to(ledger.Escalated, "WONT_FIX_NOT_REAL"), nil, RunWontFix},
		"llm no change, no verdict": {to(ledger.Escalated, "COMPLETED_NO_CHANGE"), nil, RunCompleted},
		"llm needs human": {to(ledger.Escalated, "NO_CODE_CHANGE"),
			&ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "NO_CODE_CHANGE"}, RunCompleted},
		"llm needs human, no verdict": {to(ledger.Escalated, "NO_CODE_CHANGE"), nil, RunCompleted},
		"no change, PR open": {to(ledger.Escalated, "NO_CHANGE_PR_OPEN"),
			&ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "NO_CHANGE_PR_OPEN"}, RunCompleted},
		// #1232–#1235 reasons.
		"sdk-bump no diff": {to(ledger.Escalated, "NO_DIFF"),
			&ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "NO_DIFF"}, RunFailed},
		"token too privileged": {to(ledger.Escalated, "IDENTITY_TOO_PRIVILEGED"),
			&ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "IDENTITY_TOO_PRIVILEGED"}, RunFailed},
		"regen env, new generation": {to(ledger.Queued, "NEW_GENERATION 2 REGEN_ENV_FAILED"), nil, RunFailed},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, RunEnd(itemWith(tc.verdict, to(ledger.Queued, ""), run, tc.end), 2))
		})
	}
	w := itemWith(nil, to(ledger.Queued, ""), to(ledger.Gating, "PR_OPENED"), to(ledger.Queued, "RETRY GATE_FAILED"))
	assert.Equal(t, RunNone, RunEnd(w, 2), "a gate requeue ends no run")
	assert.Equal(t, RunNone, RunEnd(w, 0))
	assert.Equal(t, RunNone, RunEnd(w, 3))
	triage := itemWith(nil, to(ledger.Detected, ""), to(ledger.Detected, "TRIAGE_FAILED MODEL_CALL_FAILED"))
	assert.Equal(t, RunNone, RunEnd(triage, 1), "a triage run is not a workflow run")
	invalid := itemWith(nil, to(ledger.Detected, ""), to(ledger.Queued, ""), to(ledger.Escalated, ReasonInvalidLaunchArgs))
	assert.Equal(t, RunNone, RunEnd(invalid, 2), "a launch the launcher refused never ran")
	feedback := itemWith(nil, to(ledger.HumanReview, "MARKED_READY"), to(ledger.Feedback, "FEEDBACK"), to(ledger.HumanReview, "FEEDBACK_NO_PUSH"))
	assert.Equal(t, RunNone, RunEnd(feedback, 2), "address-feedback is agent-plugin's job, not a lane run")

	// An escalated item whose PR a person merged (#1235): the verdict is
	// cleared and DONE is the last final, so the escalated run is read back
	// from its reason.
	merged := itemWith(nil, to(ledger.Queued, ""), run, to(ledger.Escalated, "COMPLETED_NO_CHANGE"),
		to(ledger.Merged, "PR_MERGED"), to(ledger.Done, "PR_MERGED"))
	assert.Equal(t, RunCompleted, RunEnd(merged, 2))
	assert.Equal(t, RunNone, RunEnd(merged, 4))

	// A verdict belongs to the last move into a final state only.
	old := itemWith(&ledger.Verdict{Outcome: "wont_fix:not_real"}, to(ledger.Queued, ""), run,
		to(ledger.Escalated, "AMBIGUOUS_SPEC"), to(ledger.Queued, "REQUEUED"), run, to(ledger.WontFix, "NOT_REAL"))
	assert.Equal(t, RunFailed, RunEnd(old, 2))
	assert.Equal(t, RunWontFix, RunEnd(old, 5))
}

func TestInfraFailure(t *testing.T) {
	run := to(ledger.Running, "autopilot-x-g1-r1")
	gating := to(ledger.Gating, "PR_OPENED")
	for name, tc := range map[string]struct {
		prev    ledger.Transition
		e       ledger.Transition
		verdict *ledger.Verdict
		reason  string
		infra   bool
	}{
		"job error":            {run, to(ledger.Queued, "RETRY INFRA_JOB_ERROR"), nil, "INFRA_JOB_ERROR", true},
		"no verdict":           {run, to(ledger.Queued, "RETRY INFRA_NO_VERDICT"), nil, "INFRA_NO_VERDICT", true},
		"result missing":       {run, to(ledger.Queued, "RETRY RESULT_MISSING"), nil, "RESULT_MISSING", true},
		"result unlocatable":   {run, to(ledger.Queued, "RETRY RESULT_UNLOCATABLE"), nil, "RESULT_UNLOCATABLE", true},
		"harness infra reason": {run, to(ledger.Queued, "RETRY E2E_SETUP_FAILED"), nil, "E2E_SETUP_FAILED", true},
		"preflight down":       {run, to(ledger.Queued, "RETRY PREFLIGHT_UNAVAILABLE"), nil, "PREFLIGHT_UNAVAILABLE", true},
		"new generation":       {run, to(ledger.Queued, "NEW_GENERATION 3 MODEL_UNAVAILABLE"), nil, "MODEL_UNAVAILABLE", true},
		"status unreadable":    {run, to(ledger.Escalated, "STATUS_UNREADABLE"), nil, "STATUS_UNREADABLE", true},
		"overdue":              {run, to(ledger.Escalated, "RUN_OVERDUE"), nil, "RUN_OVERDUE", true},
		"exhausted, infra": {run, to(ledger.Escalated, "ATTEMPTS_EXHAUSTED"),
			&ledger.Verdict{Outcome: OutcomeFailed, Reason: "INFRA_NO_VERDICT"}, "INFRA_NO_VERDICT", true},
		"exhausted, work": {run, to(ledger.Escalated, "ATTEMPTS_EXHAUSTED"),
			&ledger.Verdict{Outcome: OutcomeFailed, Reason: "BUILD_FAILED"}, "BUILD_FAILED", false},
		"exhausted, no verdict": {run, to(ledger.Escalated, "ATTEMPTS_EXHAUSTED"), nil, "ATTEMPTS_EXHAUSTED", false},
		"build failed":          {run, to(ledger.Queued, "RETRY BUILD_FAILED"), nil, "BUILD_FAILED", false},
		"preflight failed":      {run, to(ledger.Queued, "RETRY PREFLIGHT_FAILED"), nil, "PREFLIGHT_FAILED", false},
		"result invalid":        {run, to(ledger.Queued, "RETRY RESULT_INVALID"), nil, "RESULT_INVALID", false},
		"result too large":      {run, to(ledger.Queued, "RETRY RESULT_TOO_LARGE"), nil, "RESULT_TOO_LARGE", false},
		"other job":             {run, to(ledger.Queued, "RETRY RESULT_FOR_OTHER_JOB"), nil, "RESULT_FOR_OTHER_JOB", false},
		"state mismatch":        {run, to(ledger.Queued, "RETRY RESULT_STATE_MISMATCH"), nil, "RESULT_STATE_MISMATCH", false},
		"schema":                {run, to(ledger.Escalated, "RESULT_SCHEMA_UNSUPPORTED"), nil, "RESULT_SCHEMA_UNSUPPORTED", false},
		"aborted":               {run, to(ledger.Escalated, "RUN_ABORTED"), nil, "RUN_ABORTED", false},
		"unknown":               {run, to(ledger.Queued, "RETRY SOMETHING_NEW"), nil, "SOMETHING_NEW", false},
		"gate env":              {gating, to(ledger.RetryEnv, "GATE_ENV"), nil, "GATE_ENV", true},
		"gate env long": {gating, to(ledger.RetryEnv, "GATE_NO_VERDICT GATE_ENV_BACKOFF"), nil,
			"GATE_NO_VERDICT", true},
		"gate verify failed": {gating, to(ledger.RetryEnv, "GATE_VERIFY_FAILED"), nil, "GATE_VERIFY_FAILED", true},
		"gate env exhausted": {gating, to(ledger.Escalated, "GATE_ENV_EXHAUSTED"),
			&ledger.Verdict{Outcome: OutcomeFailed, Reason: "GATE_NO_VERDICT"}, "GATE_NO_VERDICT", true},
		"gate stalled":     {gating, to(ledger.Escalated, "GATE_STALLED"), nil, "GATE_STALLED", true},
		"gate failed":      {gating, to(ledger.Queued, "RETRY GATE_FAILED"), nil, "GATE_FAILED", false},
		"gate tool":        {gating, to(ledger.Escalated, "GATE_TOOL_UNPINNED"), nil, "GATE_TOOL_UNPINNED", true},
		"gate unsigned":    {gating, to(ledger.Escalated, "GATE_VERDICT_UNSIGNED"), nil, "GATE_VERDICT_UNSIGNED", true},
		"triage infra":     {to(ledger.Detected, ""), to(ledger.Detected, "TRIAGE_FAILED MODEL_CALL_FAILED"), nil, "MODEL_CALL_FAILED", true},
		"triage overdue":   {to(ledger.Detected, ""), to(ledger.Detected, "TRIAGE_FAILED TRIAGE_OVERDUE"), nil, "TRIAGE_OVERDUE", true},
		"triage own":       {to(ledger.Detected, ""), to(ledger.Detected, "TRIAGE_FAILED RESULT_INVALID"), nil, "RESULT_INVALID", false},
		"triage by policy": {to(ledger.Detected, ""), to(ledger.Detected, "TRIAGE_FAILED ABORTED_BY_POLICY"), nil, "ABORTED_BY_POLICY", false},
		// The run's own failed reasons go through InfraReason; the
		// Dispatcher's other escalations are the work's.
		"regen env":          {run, to(ledger.Queued, "RETRY REGEN_ENV_FAILED"), nil, "REGEN_ENV_FAILED", true},
		"identity down":      {run, to(ledger.Queued, "RETRY IDENTITY_LOOKUP_FAILED"), nil, "IDENTITY_LOOKUP_FAILED", true},
		"triage clone":       {to(ledger.Detected, ""), to(ledger.Detected, "TRIAGE_FAILED CONTROLLER_CLONE_FAILED"), nil, "CONTROLLER_CLONE_FAILED", true},
		"branch moved":       {run, to(ledger.Queued, "RETRY BRANCH_MOVED"), nil, "BRANCH_MOVED", false},
		"invalid launch":     {to(ledger.Queued, ""), to(ledger.Escalated, ReasonInvalidLaunchArgs), nil, ReasonInvalidLaunchArgs, false},
		"invalid dod launch": {gating, to(ledger.Escalated, ReasonInvalidLaunchArgs), nil, ReasonInvalidLaunchArgs, false},
		"pr identity":        {gating, to(ledger.Escalated, "PR_IDENTITY_MISMATCH"), nil, "PR_IDENTITY_MISMATCH", false},
		"too privileged":     {run, to(ledger.Escalated, "IDENTITY_TOO_PRIVILEGED"), nil, "IDENTITY_TOO_PRIVILEGED", false},
		"bump pr open":       {run, to(ledger.Escalated, "NO_CHANGE_PR_OPEN"), nil, "NO_CHANGE_PR_OPEN", false},
		"triage retry":       {to(ledger.Detected, "TRIAGE_FAILED RESULT_INVALID"), to(ledger.Detected, "TRIAGE_RETRY by alice"), nil, "TRIAGE_RETRY", false},
		"feedback no push":   {to(ledger.Feedback, "FEEDBACK"), to(ledger.HumanReview, "FEEDBACK_NO_PUSH"), nil, "FEEDBACK_NO_PUSH", false},
		// The dod gate's pair: the exec job's failure is the PR's own; an
		// exec job Prow did not run to an end, an overrun pair, a static
		// verdict that only missed the SDK model, a pair with no exec job
		// and a signed verdict that does not delegate to this gate are the
		// infrastructure's.
		"exec failed":       {gating, to(ledger.Queued, "RETRY GATE_EXEC_FAILED"), nil, "GATE_EXEC_FAILED", false},
		"exec after review": {gating, to(ledger.Escalated, "GATE_EXEC_FAILED_AFTER_REVIEW"), nil, "GATE_EXEC_FAILED_AFTER_REVIEW", false},
		"exec exhausted": {gating, to(ledger.Escalated, "ATTEMPTS_EXHAUSTED"),
			&ledger.Verdict{Outcome: OutcomeFailed, Reason: "GATE_EXEC_FAILED"}, "GATE_EXEC_FAILED", false},
		"exec errored": {gating, to(ledger.RetryEnv, "GATE_EXEC_JOB_ERRORED"), nil, "GATE_EXEC_JOB_ERRORED", true},
		"exec aborted": {gating, to(ledger.RetryEnv, "GATE_EXEC_JOB_ABORTED"), nil, "GATE_EXEC_JOB_ABORTED", true},
		"exec unknown": {gating, to(ledger.RetryEnv, "GATE_EXEC_JOB_UNKNOWN GATE_ENV_BACKOFF"), nil, "GATE_EXEC_JOB_UNKNOWN", true},
		"pair overdue": {gating, to(ledger.RetryEnv, "GATE_OVERDUE"), nil, "GATE_OVERDUE", true},
		"model fetch":  {gating, to(ledger.RetryEnv, "GATE_ENV"), nil, "GATE_ENV", true},
		"exec env exhausted": {to(ledger.RetryEnv, "GATE_EXEC_JOB_ERRORED"), to(ledger.Escalated, "GATE_ENV_EXHAUSTED"),
			&ledger.Verdict{Outcome: OutcomeFailed, Reason: "GATE_EXEC_JOB_ERRORED"}, "GATE_EXEC_JOB_ERRORED", true},
		"exec missing":  {gating, to(ledger.Gating, "GATE_EXEC_MISSING autopilot-x-g1-d2"), nil, "GATE_EXEC_MISSING", true},
		"not delegated": {gating, to(ledger.Escalated, "GATE_VERDICT_NOT_DELEGATED"), nil, "GATE_VERDICT_NOT_DELEGATED", true},
		// Every verdict the gate cannot trust is the infrastructure's.
		"other item verdict": {gating, to(ledger.Escalated, "GATE_VERDICT_FOR_OTHER_ITEM"), nil, "GATE_VERDICT_FOR_OTHER_ITEM", true},
		"verdict invalid":    {gating, to(ledger.RetryEnv, "GATE_VERDICT_INVALID"), nil, "GATE_VERDICT_INVALID", true},
		"trailer missing":    {gating, to(ledger.RetryEnv, "GATE_TRAILER_MISSING"), nil, "GATE_TRAILER_MISSING", true},
		"integrity exhausted": {to(ledger.RetryEnv, "GATE_VERIFY_FAILED"), to(ledger.Escalated, "GATE_ENV_EXHAUSTED"),
			&ledger.Verdict{Outcome: OutcomeFailed, Reason: "GATE_VERIFY_FAILED"}, "GATE_VERIFY_FAILED", true},
		"delegated to another gate": {gating, to(ledger.Escalated, "GATE_DELEGATED_REF_MISMATCH"), nil, "GATE_DELEGATED_REF_MISMATCH", true},
		// A hold and its resume keep the item where it is: no failure.
		"held in RETRY_ENV":    {to(ledger.RetryEnv, "GATE_EXEC_JOB_ERRORED"), to(ledger.RetryEnv, ReasonGateHeld), nil, ReasonGateHeld, false},
		"resumed in RETRY_ENV": {to(ledger.RetryEnv, ReasonGateHeld), to(ledger.RetryEnv, ReasonGateResumed), nil, ReasonGateResumed, false},
		"held in GATING":       {gating, to(ledger.Gating, ReasonGateHeld), nil, ReasonGateHeld, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := itemWith(tc.verdict, tc.prev, tc.e)
			assert.Equal(t, tc.reason, FailureReason(w, 1))
			assert.Equal(t, tc.infra, InfraFailure(w, 1))
		})
	}
}

func TestGateVerdictAt(t *testing.T) {
	gating := to(ledger.Gating, "PR_OPENED")
	for name, tc := range map[string]struct {
		prev     ledger.Transition
		e        ledger.Transition
		pass, ok bool
	}{
		"passed":            {gating, to(ledger.PRReady, "GATE_PASSED"), true, true},
		"failed":            {gating, to(ledger.Queued, "RETRY GATE_FAILED"), false, true},
		"failed, exhausted": {gating, to(ledger.Escalated, "ATTEMPTS_EXHAUSTED"), false, true},
		"exhausted from env": {to(ledger.RetryEnv, "GATE_NO_VERDICT"), to(ledger.Escalated, "ATTEMPTS_EXHAUSTED"),
			false, true},
		"after review":  {gating, to(ledger.Escalated, "GATE_FAILED_AFTER_REVIEW"), false, true},
		"reclassify":    {gating, to(ledger.Escalated, "GATE_RECLASSIFY_HAND_WRITTEN_CODE"), false, true},
		"env retry":     {gating, to(ledger.RetryEnv, "GATE_ENV"), false, false},
		"env exhausted": {gating, to(ledger.Escalated, "GATE_ENV_EXHAUSTED"), false, false},
		"unsigned":      {gating, to(ledger.Escalated, "GATE_VERDICT_UNSIGNED"), false, false},
		"other item":    {gating, to(ledger.Escalated, "GATE_VERDICT_FOR_OTHER_ITEM"), false, false},
		"verify failed": {gating, to(ledger.RetryEnv, "GATE_VERIFY_FAILED"), false, false},
		"old head":      {gating, to(ledger.Gating, "GATE_HEAD_MOVED autopilot-x-g1-d2"), false, false},
		"stalled":       {gating, to(ledger.Escalated, "GATE_STALLED"), false, false},
		"run exhausted": {to(ledger.Running, "r1"), to(ledger.Escalated, "ATTEMPTS_EXHAUSTED"), false, false},
		"stale requeue": {to(ledger.Stale, "IDLE_14D"), to(ledger.Queued, "RETRY STALE_REQUEUE"), false, false},
		// sdk-bump's in-pod pass only launches the Dispatcher's dod job:
		// a bump PR's verdict is that job's.
		"bump advisory": {gating, to(ledger.Gating, "GATE_SDK_BUMP_ADVISORY autopilot-x-g1-d1"), false, false},
		"pr identity":   {gating, to(ledger.Escalated, "PR_IDENTITY_MISMATCH"), false, false},
		// The dod gate's pair: a failed exec job after a valid static
		// verdict is the PR's result; a verdict that does not delegate to
		// this gate's exec job, a pair with no exec job and an exec job Prow
		// did not finish are not results.
		"exec failed":       {gating, to(ledger.Queued, "RETRY GATE_EXEC_FAILED"), false, true},
		"exec after review": {gating, to(ledger.Escalated, "GATE_EXEC_FAILED_AFTER_REVIEW"), false, true},
		"not delegated":     {gating, to(ledger.Escalated, "GATE_VERDICT_NOT_DELEGATED"), false, false},
		"other exec job":    {gating, to(ledger.Escalated, "GATE_DELEGATED_REF_MISMATCH"), false, false},
		"exec missing":      {gating, to(ledger.Gating, "GATE_EXEC_MISSING autopilot-x-g1-d2"), false, false},
		"exec errored":      {gating, to(ledger.RetryEnv, "GATE_EXEC_JOB_ERRORED"), false, false},
		"pair overdue":      {gating, to(ledger.RetryEnv, "GATE_OVERDUE"), false, false},
		"held":              {gating, to(ledger.Gating, ReasonGateHeld), false, false},
	} {
		t.Run(name, func(t *testing.T) {
			pass, ok := GateVerdictAt(hist(tc.prev, tc.e), 1)
			assert.Equal(t, tc.ok, ok)
			assert.Equal(t, tc.pass, pass)
		})
	}
	_, ok := GateVerdictAt(nil, 0)
	assert.False(t, ok)
	h := hist(to(ledger.Gating, ""), to(ledger.Queued, "RETRY GATE_FAILED"), to(ledger.Gating, ""), to(ledger.PRReady, "GATE_PASSED"))
	assert.Equal(t, 1, FirstGateVerdict(h))
	assert.Equal(t, -1, FirstGateVerdict(h[:1]))
}

// TestTickCountsNothingToDo: a tick that changes nothing counts all zeros.
func TestTickCountsNothingToDo(t *testing.T) {
	p := testPolicy(t)
	cfg := Config{Now: now, Policy: &p, Launcher: &fakeLauncher{}}
	assert.Equal(t, Counts{}, Tick(context.Background(), cfg, ledgerOf()).Counts)

	// Items that only wait: an observe item, and a run still going.
	obs := item("api-change|iam|Role|spec:X|manual-review", "manual-review", ledger.Detected)
	obs.AutonomyLevel = "observe"
	live := running(item("sdk-bump|rds|*|service/rds/v1.2.0", "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	l := &fakeLauncher{statuses: map[string]Status{live.Claim.LaunchID: {Phase: PhaseRunning}}}
	cfg.Launcher = l
	res := Tick(context.Background(), cfg, ledgerOf(obs, live))
	assert.Equal(t, Counts{}, res.Counts)
	assert.Equal(t, 0, res.Reaped)
}

// TestTickCountsRuns: one tick reconciles one run of each kind.
func TestTickCountsRuns(t *testing.T) {
	p := testPolicy(t)
	run := func(svc string) *ledger.WorkItem {
		return running(item("sdk-bump|"+svc+"|*|service/"+svc+"/v1.2.0", "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	}
	opened, noChange, human, failed, live, wont := run("s3"), run("iam"), run("rds"), run("ec2"), run("sns"), run("sqs")
	reaped := running(item("sdk-bump|eks|*|service/eks/v1.2.0", "SDK-bump", ledger.Queued), "2026-11-12T03:29:00Z", 1, 3)
	exhausted := running(item("sdk-bump|ecr|*|service/ecr/v1.2.0", "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 3, 3)
	l := &fakeLauncher{statuses: map[string]Status{
		opened.Claim.LaunchID:    *finished("pr_opened", "", s3PR),
		noChange.Claim.LaunchID:  *finished("completed_no_change", "", ""),
		human.Claim.LaunchID:     *finished("needs_human", "AMBIGUOUS_SPEC", ""),
		failed.Claim.LaunchID:    *finished("failed", "BUILD_FAILED", ""),
		live.Claim.LaunchID:      {Phase: PhaseRunning},
		wont.Claim.LaunchID:      *finished("wont_fix:not_real", "", ""),
		exhausted.Claim.LaunchID: *finished("failed", "BUILD_FAILED", ""),
		// reaped: no status (PhaseUnknown), past deadline plus grace.
	}}
	items := ledgerOf(opened, noChange, human, failed, live, wont, reaped, exhausted)
	cfg := Config{Now: now, Policy: &p, Launcher: l}
	res := Tick(context.Background(), cfg, items)
	require.Equal(t, ledger.Gating, opened.State)
	require.Equal(t, ledger.Done, noChange.State)
	require.Equal(t, ledger.WontFix, wont.State)
	require.Equal(t, ledger.Escalated, exhausted.State)
	assert.Equal(t, Counts{RunsCompleted: 2, RunsFailed: 4, RunsFailedInfra: 1, ItemsEscalated: 2}, res.Counts)
	assert.Equal(t, 1, res.Reaped)

	// Nothing is counted twice: the next tick reconciles nothing new.
	l.statuses[live.Claim.LaunchID] = Status{Phase: PhaseRunning}
	res = Tick(context.Background(), cfg, items)
	assert.Equal(t, 0, res.Counts.RunsCompleted+res.Counts.RunsFailed+res.Counts.ItemsEscalated)
}

// TestTickCountsAbortInflightAsEscalationsOnly: runs stopped by policy are
// escalations, not reconciled runs.
func TestTickCountsAbortInflightAsEscalationsOnly(t *testing.T) {
	p := testPolicy(t)
	p.Switches.AbortInflight = true
	w := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	l := &fakeLauncher{statuses: map[string]Status{w.Claim.LaunchID: {Phase: PhaseRunning}}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: l}, ledgerOf(w))
	require.Equal(t, "ABORTED_BY_POLICY", last(w).Reason)
	assert.Equal(t, Counts{ItemsEscalated: 1}, res.Counts)
}

// TestTickCountsDryRun: a dry run counts what it did in memory.
func TestTickCountsDryRun(t *testing.T) {
	p := testPolicy(t)
	w := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	l := &fakeLauncher{statuses: map[string]Status{w.Claim.LaunchID: *finished("needs_human", "", "")}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: l, DryRun: true}, ledgerOf(w))
	assert.Equal(t, Counts{RunsFailed: 1, ItemsEscalated: 1}, res.Counts)
	assert.Empty(t, l.launched)
}

// gateCounts runs one gate pass over w and counts it.
func gateCounts(t *testing.T, w *ledger.WorkItem, gh *fakeGH, l gateLauncher) Counts {
	t.Helper()
	items := ledgerOf(w)
	before := historyLens(items)
	assert.Empty(t, gate(context.Background(), items, testEnv(gh, l, true)))
	assertLints(t, items)
	return countTick(before, items)
}

func TestCountsGateFirstVerdicts(t *testing.T) {
	t.Run("sdk-bump's in-pod pass is not a verdict", func(t *testing.T) {
		// It only launches the Dispatcher's dod job.
		w, gh, l := bumpGating(t, dod.StatusPass, "")
		assert.Equal(t, Counts{}, gateCounts(t, w, gh, l))
		assert.Contains(t, last(w).Reason, "GATE_SDK_BUMP_ADVISORY")
	})
	t.Run("first pass", func(t *testing.T) {
		w, gh, l := bumpPassed(t)
		assert.Equal(t, Counts{GateFirstPass: 1}, gateCounts(t, w, gh, l))
	})
	t.Run("first fail", func(t *testing.T) {
		w, gh, l := bumpGating(t, dod.StatusFail, "", "build:BUILD_FAILED")
		assert.Equal(t, Counts{GateFirstFail: 1}, gateCounts(t, w, gh, l))
		assert.Equal(t, "RETRY GATE_FAILED", last(w).Reason)
	})
	t.Run("first fail, attempts exhausted", func(t *testing.T) {
		w, gh, l := bumpGating(t, dod.StatusFail, "", "build:BUILD_FAILED")
		w.Attempts.Runs = w.Attempts.MaxRuns
		assert.Equal(t, Counts{GateFirstFail: 1, ItemsEscalated: 1}, gateCounts(t, w, gh, l))
		assert.Equal(t, "ATTEMPTS_EXHAUSTED", last(w).Reason)
	})
	t.Run("reclassify is a fail", func(t *testing.T) {
		w, gh, l := bumpGating(t, dod.StatusFail, "hand-written-code", "path-allowlist:PATH_NOT_ALLOWED")
		assert.Equal(t, Counts{GateFirstFail: 1, ItemsEscalated: 1}, gateCounts(t, w, gh, l))
	})
	t.Run("environment failure is not a verdict", func(t *testing.T) {
		w, gh, l := bumpGating(t, dod.StatusFail, "", "regen-clean:REGEN_FAILED")
		assert.Equal(t, Counts{}, gateCounts(t, w, gh, l))
		assert.Contains(t, states(w), ledger.RetryEnv)
	})
	t.Run("second verdict is not first", func(t *testing.T) {
		w, gh, l := bumpPassed(t)
		// An earlier gate on the same PR failed and the item was rerun.
		earlier := []ledger.Transition{to(ledger.Gating, "PR_OPENED"), to(ledger.Queued, "RETRY GATE_FAILED")}
		w.History = append(w.History[:1], append(earlier, w.History[1:]...)...)
		assert.Equal(t, Counts{}, gateCounts(t, w, gh, l))
		assert.Equal(t, ledger.HumanReview, w.State)
	})
	t.Run("tampered verdict is not a verdict", func(t *testing.T) {
		w, gh, l, _, _ := dodGating(t)
		c := gateCounts(t, w, gh, l)
		assert.Equal(t, "GATE_VERDICT_UNSIGNED", last(w).Reason)
		assert.Equal(t, Counts{ItemsEscalated: 1, ItemsEscalatedInfra: 1}, c)
	})
	t.Run("verdict for an old head is not a verdict", func(t *testing.T) {
		w, gh, l, _, id := dodGating(t)
		l.sigs[id] = signFor(t, l.verdicts[id])
		p := gh.prs[7]
		p.HeadSHA = head2
		gh.prs[7] = p
		assert.Equal(t, Counts{}, gateCounts(t, w, gh, l))
		assert.Contains(t, last(w).Reason, "GATE_HEAD_MOVED")
	})
}

// TestTickCountsLifecycle: the gating lifecycle ticks. The first reconciles
// the bump run and its in-pod pass only launches the Dispatcher's dod job
// : one completed run, no gate verdict yet. The second reads
// the dod job's signed pass: one first pass.
func TestTickCountsLifecycle(t *testing.T) {
	p := testPolicy(t)
	bump := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	v := verdictFor(t, bump, dod.StatusPass, "")
	gh := newFakeGH()
	pr := openPR(bump, "ack-bot")
	pr.Body = "card\n\nWork-Item: " + bump.KeyHash + "\n" + dod.Trailer(v)
	gh.prs[7] = pr
	run := bump.Claim.LaunchID
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{
		run: *finishedAs(JobSucceeded, "pr_opened", "", s3PR),
	}}, verdicts: map[string][]byte{run: v}, sigs: map[string][]byte{}}
	cfg := Config{Now: now, Policy: &p, Launcher: l, GitHub: gh, PRWriter: gh, Team: map[string]bool{"alice": true},
		DodPublicKey: testDodPub(), PRAuthors: map[string]string{"sdk-bump": "ack-bot"}, BotLogins: []string{"ack-bot"}}
	items := ledgerOf(bump)
	res := Tick(context.Background(), cfg, items)
	require.Equal(t, ledger.Gating, bump.State)
	require.Equal(t, dodWorkflow, bump.Claim.Workflow)
	assert.Equal(t, Counts{RunsCompleted: 1}, res.Counts)

	// The gate is a pair: Launched has the dod job and its exec job.
	var flows []string
	for _, x := range res.Launched {
		flows = append(flows, x.Workflow)
	}
	assert.ElementsMatch(t, []string{dodWorkflow, dodExecWorkflow}, flows)

	passGateJobs(t, l, bump)
	cfg.Now = now.Add(time.Hour)
	res = Tick(context.Background(), cfg, items)
	require.Equal(t, ledger.HumanReview, bump.State)
	assert.Equal(t, Counts{GateFirstPass: 1}, res.Counts)
}

// TestCountsGatePair: the dod gate's two jobs give one result. A failed exec
// job is a first fail; an exec job that errored, or a verdict that does not
// delegate to this gate, is no verdict, and its escalation is the
// infrastructure's.
func TestCountsGatePair(t *testing.T) {
	otherGate := func(v *dod.Verdict) { v.DelegatedRef = "autopilot-x-g1-x9@" + head1 }
	for name, tc := range map[string]struct {
		status  dod.Status
		reasons []string
		exec    JobState
		edit    func(v *dod.Verdict)
		want    Counts
		reason  string
	}{
		"pass":           {dod.StatusPending, nil, JobSucceeded, nil, Counts{GateFirstPass: 1}, "MARKED_READY"},
		"exec failed":    {dod.StatusPending, nil, JobFailed, nil, Counts{GateFirstFail: 1}, "RETRY GATE_EXEC_FAILED"},
		"exec errored":   {dod.StatusPending, nil, JobErrored, nil, Counts{}, "GATE_EXEC_JOB_ERRORED"},
		"model missing":  {dod.StatusFail, []string{"sensitive-field:SDK_MODEL_MISSING"}, "", nil, Counts{}, "GATE_ENV"},
		"static failed":  {dod.StatusFail, []string{"leak-inventory:LEAK_FOUND"}, "", nil, Counts{GateFirstFail: 1}, "RETRY GATE_FAILED"},
		"other exec job": {dod.StatusPending, nil, JobSucceeded, otherGate, Counts{ItemsEscalated: 1, ItemsEscalatedInfra: 1}, "GATE_DELEGATED_REF_MISMATCH"},
	} {
		t.Run(name, func(t *testing.T) {
			w, _, l, e := pairGating(t)
			finishGate(t, l, w, tc.status, tc.exec, tc.reasons...)
			if tc.edit != nil {
				d := w.Claim.LaunchID
				l.verdicts[d] = reVerdict(t, l.verdicts[d], tc.edit)
				l.sigs[d] = signFor(t, l.verdicts[d])
			}
			items := ledgerOf(w)
			before := historyLens(items)
			assert.Empty(t, gate(context.Background(), items, e))
			assert.Equal(t, tc.reason, last(w).Reason)
			assert.Equal(t, tc.want, countTick(before, items))
			assertLints(t, items)
		})
	}
}

// TestTickCountsLLMDecisionsAndBackoff: an LLM lane's escalated decisions
// count by what the run said, and an infrastructure failure that starts a
// new generation is a failed run the infrastructure caused.
func TestTickCountsLLMDecisionsAndBackoff(t *testing.T) {
	p := testPolicy(t)
	field := func(name string) *ledger.WorkItem {
		return running(item("api-change|s3|Bucket|spec:"+name+"|needs-config", "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	}
	wont, noChange := field("A"), field("B")
	gen := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 3, 3)
	l := &fakeLauncher{statuses: map[string]Status{
		wont.Claim.LaunchID:     *finished("wont_fix:not_real", "", ""),
		noChange.Claim.LaunchID: *finished("completed_no_change", "", ""),
		gen.Claim.LaunchID:      *finished("failed", "E2E_SETUP_FAILED", ""),
	}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: l, DryRun: true}, ledgerOf(wont, noChange, gen))
	require.Equal(t, ledger.Escalated, wont.State)
	require.Equal(t, ledger.Escalated, noChange.State)
	require.Contains(t, last(gen).Reason, "NEW_GENERATION 2 E2E_SETUP_FAILED")
	assert.Equal(t, Counts{RunsCompleted: 1, RunsFailed: 1, RunsFailedInfra: 1, ItemsEscalated: 2}, res.Counts)
}

// TestTickCountsSpend: the tick's spend is what the items'
// usage gained, not their lifetime totals.
func TestTickCountsSpend(t *testing.T) {
	p := testPolicy(t)
	a := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	a.Usage = &ledger.Usage{Tokens: 1000, E2ERuns: 1}
	b := running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	sa, sb := finished("needs_human", "AMBIGUOUS_SPEC", ""), finished("failed", "BUILD_FAILED", "")
	sa.Result.Tokens, sa.Result.E2ERuns = 500, 2
	sb.Result.Tokens = 70
	l := &fakeLauncher{statuses: map[string]Status{a.Claim.LaunchID: *sa, b.Claim.LaunchID: *sb}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: l, DryRun: true}, ledgerOf(a, b))
	assert.Equal(t, int64(570), res.Counts.TokensSpent)
	assert.Equal(t, 2, res.Counts.E2ERuns)
	assert.Equal(t, int64(1500), a.Usage.Tokens)
}

// TestRunsOverdue: runs in flight past their deadline, before the reaper's
// grace ends them.
func TestRunsOverdue(t *testing.T) {
	late := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	late.Claim.Deadline = "2026-11-12T08:59:00Z"
	onTime := running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	onTime.Claim.Deadline = "2026-11-12T10:00:00Z"
	gatingRun := gating(running(item("api-change|s3|Bucket|spec:C|needs-config", "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gatingRun.Claim.Deadline = "2026-11-12T08:00:00Z" // the finished run's claim, not a dod job
	dodLate := gating(running(item("api-change|s3|Bucket|spec:D|needs-config", "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	dodLate.Claim.Workflow, dodLate.Claim.Deadline = dodWorkflow, "2026-11-12T08:00:00Z"
	triaging := item("api-change|s3|Bucket|spec:E|needs-config", "config-only", ledger.Detected)
	triaging.Triage = &ledger.Triage{Mode: ledger.TriageModeAPI, Claim: &ledger.Claim{LaunchID: "t", Deadline: "2026-11-12T08:00:00Z"}}
	assert.Equal(t, 3, RunsOverdue(ledgerOf(late, onTime, gatingRun, dodLate, triaging), now))
}

// TestCountsHoldIsNoFailure: a switch that holds a RETRY_ENV item and then
// releases it adds two entries into RETRY_ENV, neither an env retry nor a
// failure: the tick counts nothing for either.
func TestCountsHoldIsNoFailure(t *testing.T) {
	w, _, l, e := pairGating(t)
	finishGate(t, l, w, dod.StatusPending, JobErrored)
	items := ledgerOf(w)
	assert.Empty(t, gate(context.Background(), items, e))
	require.Equal(t, ledger.RetryEnv, w.State)

	on := e.sw
	e.sw.Paused = true
	e = at(e, e.now.Add(10*time.Minute))
	before := historyLens(items)
	assert.Empty(t, gate(context.Background(), items, e))
	require.Equal(t, ReasonGateHeld, last(w).Reason)
	assert.Equal(t, Counts{}, countTick(before, items))
	assert.False(t, InfraFailure(w, len(w.History)-1))

	e.sw = on
	e = at(e, e.now.Add(10*time.Minute))
	before = historyLens(items)
	assert.Empty(t, gate(context.Background(), items, e))
	require.Equal(t, ReasonGateResumed, last(w).Reason)
	require.Equal(t, ledger.RetryEnv, last(w).To)
	assert.Equal(t, Counts{}, countTick(before, items))
	assert.False(t, InfraFailure(w, len(w.History)-1))
	assertLints(t, items)
}
