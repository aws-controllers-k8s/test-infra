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

// pairGating is an add-field item whose dod gate has just launched on head1.
func pairGating(t *testing.T) (*ledger.WorkItem, *fakeGH, gateLauncher, prEnv) {
	t.Helper()
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	e := testEnv(gh, l, true)
	require.Empty(t, gate(context.Background(), ledgerOf(w), e))
	require.Equal(t, ledger.Gating, w.State)
	require.Len(t, l.launched, 2)
	return w, gh, l, e
}

// The pair's outcomes once the static job's verdict is in: only a pending
// static verdict and an exec job that succeeded pass. A failed static verdict
// decides at once and stops the exec job; a failed exec job is the PR's own
// failure; an exec job Prow did not run to an end is the environment's.
func TestGatePairOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status  dod.Status
		reasons []string
		exec    JobState
		pinned  bool
		state   ledger.State
		reason  string
		verdict string
		gexec   string
		aborted bool
	}{
		"both pass":            {dod.StatusPending, nil, JobSucceeded, false, ledger.HumanReview, "MARKED_READY", ledger.GatePass, ledger.GateExecSucceeded, false},
		"static fails":         {dod.StatusFail, []string{"leak-inventory:LEAK_FOUND"}, "", false, ledger.Queued, "RETRY GATE_FAILED", ledger.GateFail, "", true},
		"static and exec fail": {dod.StatusFail, []string{"leak-inventory:LEAK_FOUND"}, JobFailed, false, ledger.Queued, "RETRY GATE_FAILED", ledger.GateFail, "", true},
		"model fetch fails":    {dod.StatusFail, []string{"sensitive-field:SDK_MODEL_MISSING"}, "", false, ledger.RetryEnv, "GATE_ENV", ledger.GateFail, "", true},
		"model missing and a leak": {dod.StatusFail, []string{"sensitive-field:SDK_MODEL_MISSING", "leak-inventory:LEAK_FOUND"}, "", false,
			ledger.Queued, "RETRY GATE_FAILED", ledger.GateFail, "", true},
		"exec fails":                {dod.StatusPending, nil, JobFailed, false, ledger.Queued, "RETRY GATE_EXEC_FAILED", ledger.GateFail, ledger.GateExecFailed, false},
		"exec fails after a review": {dod.StatusPending, nil, JobFailed, true, ledger.Escalated, "GATE_EXEC_FAILED_AFTER_REVIEW", ledger.GateFail, ledger.GateExecFailed, false},
		"exec errors":               {dod.StatusPending, nil, JobErrored, false, ledger.RetryEnv, "GATE_EXEC_JOB_ERRORED", "", ledger.GateExecErrored, true},
		"exec aborted":              {dod.StatusPending, nil, JobAborted, false, ledger.RetryEnv, "GATE_EXEC_JOB_ABORTED", "", ledger.GateExecAborted, true},
	} {
		t.Run(name, func(t *testing.T) {
			w, gh, l, e := pairGating(t)
			if tc.pinned {
				w.Review = &ledger.Review{Number: 7, Author: "ack-agent", PinnedHumanMerge: true, WouldMerge: ledger.WouldMergeNo, HumanCommits: 1}
			}
			d, x := w.Claim.LaunchID, w.Gate.ExecLaunchID
			finishGate(t, l, w, tc.status, tc.exec, tc.reasons...)
			items := ledgerOf(w)
			assert.Empty(t, gate(context.Background(), items, e))
			assert.Equal(t, tc.state, w.State)
			assert.Equal(t, tc.reason, last(w).Reason)
			assert.Equal(t, tc.verdict, w.Gate.Verdict)
			assert.Equal(t, tc.gexec, w.Gate.Exec)
			assert.Equal(t, x, w.Gate.ExecLaunchID)
			if tc.exec == JobFailed && tc.status == dod.StatusPending {
				assert.Equal(t, []string{ReasonExecFailed}, w.Gate.Reasons)
			}
			if tc.aborted {
				assert.Equal(t, []string{d, x}, l.aborted, "whatever is left of the pair stops")
			} else {
				assert.Empty(t, l.aborted)
			}
			if tc.state != ledger.HumanReview {
				assert.Empty(t, gh.ready)
			}
			assertLints(t, items)
		})
	}
}

// Until the exec job ends, a passing static verdict waits: the exec job
// running, not started yet or unknown to the launcher (no ProwJob). Past the
// claim's deadline and grace, both jobs stop and the gate retries for the
// environment. A failed exec job waits for the static verdict, which decides
// first.
func TestGatePairWaitsForBothJobs(t *testing.T) {
	for name, st := range map[string]Status{
		"exec running": {Phase: PhaseRunning},
		"exec pending": {Phase: PhasePending},
		"exec unknown": {Phase: PhaseUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			w, _, l, e := pairGating(t)
			d, x := w.Claim.LaunchID, w.Gate.ExecLaunchID
			finishGate(t, l, w, dod.StatusPending, "")
			if st.Phase != PhaseUnknown {
				l.statuses[x] = st
			}
			items := ledgerOf(w)
			n := len(w.History)
			assert.Empty(t, gate(context.Background(), items, e))
			assert.Equal(t, ledger.Gating, w.State)
			assert.Len(t, w.History, n)
			assert.Empty(t, w.Gate.Verdict)

			e = at(e, e.now.Add(dodTimeout+e.grace+time.Minute))
			assert.Empty(t, gate(context.Background(), items, e))
			assert.Equal(t, ledger.RetryEnv, w.State)
			assert.Equal(t, "GATE_OVERDUE", last(w).Reason)
			assert.Subset(t, l.aborted, []string{d, x})
			assertLints(t, items)
		})
	}

	w, _, l, e := pairGating(t)
	x := w.Gate.ExecLaunchID
	l.statuses[x] = Status{Phase: PhaseFinished, Job: JobFailed}
	l.statuses[w.Claim.LaunchID] = Status{Phase: PhaseRunning}
	assert.Empty(t, gate(context.Background(), ledgerOf(w), e))
	assert.Equal(t, ledger.Gating, w.State, "the static job still runs")
	finishGate(t, l, w, dod.StatusFail, "", "code-scan:RISKY_CALL")
	assert.Empty(t, gate(context.Background(), ledgerOf(w), e))
	assert.Equal(t, "RETRY GATE_FAILED", last(w).Reason, "the static verdict's reasons, not the exec job's")
	assert.Equal(t, []string{"code-scan:RISKY_CALL"}, w.Gate.Reasons)
}

// A signed static verdict counts only for this gate: it must delegate exactly
// the exec checks, to this gate's exec job, on the gated head. Anything else
// was signed for another gate or by a job that ran the PR's code with the
// key, and escalates (never retried) with both jobs stopped.
func TestGatePairRejectsAVerdictForAnotherGate(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(t *testing.T, w *ledger.WorkItem, b []byte) []byte
		reason string
	}{
		"another exec job": {func(t *testing.T, w *ledger.WorkItem, b []byte) []byte {
			return reVerdict(t, b, func(v *dod.Verdict) {
				v.DelegatedRef = execID(w.Claim.LaunchID[:len(w.Claim.LaunchID)-1]+"9") + "@" + head1
			})
		}, "GATE_DELEGATED_REF_MISMATCH"},
		"another head": {func(t *testing.T, w *ledger.WorkItem, b []byte) []byte {
			return reVerdict(t, b, func(v *dod.Verdict) { v.DelegatedRef = w.Gate.ExecLaunchID + "@" + head2 })
		}, "GATE_DELEGATED_REF_MISMATCH"},
		"no delegated ref": {func(t *testing.T, w *ledger.WorkItem, b []byte) []byte {
			return reVerdict(t, b, func(v *dod.Verdict) { v.DelegatedRef = "" })
		}, "GATE_DELEGATED_REF_MISMATCH"},
		"the exec checks ran here": {func(t *testing.T, w *ledger.WorkItem, _ []byte) []byte {
			return verdictFor(t, w, dod.StatusPass, "")
		}, "GATE_VERDICT_NOT_DELEGATED"},
	} {
		t.Run(name, func(t *testing.T) {
			w, gh, l, e := pairGating(t)
			d, x := w.Claim.LaunchID, w.Gate.ExecLaunchID
			passGateJobs(t, l, w)
			l.verdicts[d] = tc.edit(t, w, l.verdicts[d])
			l.sigs[d] = signFor(t, l.verdicts[d])
			items := ledgerOf(w)
			assert.Empty(t, gate(context.Background(), items, e))
			assert.Equal(t, ledger.Escalated, w.State)
			assert.Equal(t, tc.reason, last(w).Reason)
			assert.Equal(t, []string{d, x}, l.aborted)
			assert.Nil(t, w.Claim)
			assert.Empty(t, gh.ready)
			assert.Len(t, l.launched, 2, "never retried")
			assertLints(t, items)
		})
	}
}

// A dod job whose gate names no exec job of its own (a hand-edited ledger)
// can never pass: the head gates again as a pair.
func TestGatePairWithoutAnExecJobRegates(t *testing.T) {
	w, _, l, e := pairGating(t)
	d := w.Claim.LaunchID
	passGateJobs(t, l, w)
	w.Gate.ExecLaunchID = ""
	items := ledgerOf(w)
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, ledger.Gating, w.State)
	assert.Contains(t, last(w).Reason, "GATE_EXEC_MISSING")
	require.Len(t, l.launched, 4)
	assert.Equal(t, []string{d}, l.aborted)
	assert.Equal(t, execID(w.Claim.LaunchID), w.Gate.ExecLaunchID)
	assertLints(t, items)
}

// The pair launches whole: an exec id another request holds burns both ids
// and stops the dod job this tick started; another error leaves it to be
// adopted next tick.
func TestGatePairLaunchesWhole(t *testing.T) {
	w := gating(running(early(item(fieldKey, "config-only", ledger.Queued)), "2026-11-12T07:00:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	d, _ := nextDodID(w)
	x := execID(d)
	l := &fakeLauncher{launchErrFor: map[string]error{x: ErrLaunchIDTaken}}
	e := testEnv(gh, l, true)
	items := ledgerOf(w)
	require.Len(t, gate(context.Background(), items, e), 1)
	assert.Equal(t, []string{d}, l.aborted, "the started half stops")
	assert.Equal(t, []string{d, x}, w.Links.ProwJobs[len(w.Links.ProwJobs)-2:])
	assertLints(t, items)

	d2, _ := nextDodID(w)
	l.launchErrFor = map[string]error{execID(d2): assert.AnError}
	l.aborted = nil
	before := len(w.Links.ProwJobs)
	require.Len(t, gate(context.Background(), items, e), 1)
	assert.Empty(t, l.aborted, "left running, adopted next tick")
	assert.Len(t, w.Links.ProwJobs, before)

	l.launchErrFor = nil
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, d2, w.Claim.LaunchID)
	assert.Equal(t, execID(d2), w.Gate.ExecLaunchID)
	require.Len(t, l.launched, 4)
	assert.Equal(t, []string{d2, execID(d2)}, []string{l.launched[2].LaunchID, l.launched[3].LaunchID}, "the same pair asked again")
	assertLints(t, items)
}

// A gating item claims its dod job, and its gate claims the exec job: an
// exec job in flight is no orphan, and abort_inflight stops both.
func TestTickTreatsTheGatePairAsOneClaim(t *testing.T) {
	w, gh, l, _ := pairGating(t)
	d, x := w.Claim.LaunchID, w.Gate.ExecLaunchID
	l.statuses[d] = Status{Phase: PhaseRunning}
	l.statuses[x] = Status{Phase: PhaseRunning}
	l.active = []ActiveJob{{LaunchID: d, Workflow: dodWorkflow, Service: "s3"}, {LaunchID: x, Workflow: dodExecWorkflow, Service: "s3"}}
	inv := gateInventory{l}
	p := testPolicy(t)
	cfg := Config{Now: now, Policy: &p, Launcher: inv, GitHub: gh, PRWriter: gh, DodPublicKey: testDodPub(),
		PRAuthors: map[string]string{"sdk-bump": "ack-bot", "add-field": "ack-agent"}, BotLogins: []string{"ack-bot", "ack-agent"}}
	items := ledgerOf(w)
	res := Tick(context.Background(), cfg, items)
	for _, pr := range res.Problems {
		assert.NotContains(t, pr, "orphan", "the exec job is claimed with its dod job")
	}
	assert.Equal(t, ledger.Gating, w.State)

	p.Switches.AbortInflight = true
	Tick(context.Background(), cfg, items)
	assert.Subset(t, l.aborted, []string{d, x})
	assert.Equal(t, ledger.Escalated, w.State)
	assertLints(t, items)
}

// gateInventory is a gateLauncher that also lists its active runs.
type gateInventory struct{ gateLauncher }

func (g gateInventory) Active(context.Context) ([]ActiveJob, error) { return g.active, g.activeErr }

// The static job's state does not decide: its signed verdict is read
// whether Prow recorded the job as a success (a pending verdict, exit 0) or
// a failure (any other exit), and only that verdict and the exec job pass.
func TestGatePairReadsTheVerdictWhateverTheStaticJobState(t *testing.T) {
	for _, job := range []JobState{JobSucceeded, JobFailed} {
		w, gh, l, e := pairGating(t)
		passGateJobs(t, l, w)
		l.statuses[w.Claim.LaunchID] = Status{Phase: PhaseFinished, Job: job}
		items := ledgerOf(w)
		assert.Empty(t, gate(context.Background(), items, e), job)
		assert.Equal(t, ledger.HumanReview, w.State, job)
		assert.Equal(t, ledger.GatePass, w.Gate.Verdict, job)
		assert.Equal(t, []int{7}, gh.ready, job)
		assertLints(t, items)
	}
}

// A signed verdict that ran every check itself (pass, check_set all) never
// passes a Dispatcher gate, whatever the exec job did: the gate escalates,
// records no pass and marks nothing ready. gateFailed, which decides
// failures, escalates one too if it is ever handed one.
func TestGateNeverPassesAnUndelegatedVerdict(t *testing.T) {
	for _, exec := range []JobState{JobSucceeded, JobFailed} {
		w, gh, l, e := pairGating(t)
		finishGate(t, l, w, dod.StatusPending, exec)
		d := w.Claim.LaunchID
		l.verdicts[d] = verdictFor(t, w, dod.StatusPass, "")
		l.sigs[d] = signFor(t, l.verdicts[d])
		items := ledgerOf(w)
		assert.Empty(t, gate(context.Background(), items, e), exec)
		assert.Equal(t, ledger.Escalated, w.State, exec)
		assert.Equal(t, "GATE_VERDICT_NOT_DELEGATED", last(w).Reason, exec)
		assert.NotEqual(t, ledger.GatePass, w.Gate.Verdict, exec)
		assert.Empty(t, gh.ready, exec)
		assertLints(t, items)
	}

	for _, wf := range []string{dodWorkflow, "sdk-bump"} {
		w, gh, _, e := pairGating(t)
		w.Claim.Workflow = wf
		v, err := dod.ParseVerdict(verdictFor(t, w, dod.StatusPass, ""))
		require.NoError(t, err)
		pr := gh.prs[7]
		require.NoError(t, gateFailed(context.Background(), w, pr, e, v, dod.Digest([]byte("x"))), wf)
		assert.Equal(t, ledger.Escalated, w.State, wf)
		assert.Equal(t, "GATE_VERDICT_NOT_DELEGATED", last(w).Reason, wf)
		assert.NotEqual(t, ledger.GatePass, w.Gate.Verdict, wf)
		assert.Empty(t, gh.ready, wf)
		assert.Nil(t, w.Claim, wf)
	}
}
