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
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/policy"
)

// bumpGating is an SDK-bump item gating its own PR, with its verdict and
// the PR's Gate-Verdict trailer.
func bumpGating(t *testing.T, status dod.Status, reclassify string, reasons ...string) (*ledger.WorkItem, *fakeGH, gateLauncher) {
	t.Helper()
	w := gating(running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	v := verdictFor(t, w, status, reclassify, reasons...)
	gh := newFakeGH()
	pr := openPR(w, "ack-bot")
	pr.Body = "card\n\nWork-Item: " + w.KeyHash + "\n" + dod.Trailer(v)
	gh.prs[7] = pr
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{w.Claim.LaunchID: v}, sigs: map[string][]byte{}}
	return w, gh, l
}

// bumpPassed is bumpGating's passing bump after its first gate tick
// : sdk-bump's in-pod verdict only launched the Dispatcher's
// own dod job, which has now finished with a signed pass for the head.
func bumpPassed(t *testing.T) (*ledger.WorkItem, *fakeGH, gateLauncher) {
	t.Helper()
	w, gh, l := bumpGating(t, dod.StatusPass, "")
	require.Empty(t, gate(context.Background(), ledgerOf(w), testEnv(gh, l, false)))
	require.Equal(t, ledger.Gating, w.State)
	require.Equal(t, dodWorkflow, w.Claim.Workflow)
	passGateJobs(t, l, w)
	return w, gh, l
}

// TestGateSDKBumpPassLaunchesADodJob: a passing sdk-bump
// verdict is advice. It launches the Dispatcher's own dod job on the head,
// records no gate and never marks the PR ready.
func TestGateSDKBumpPassLaunchesADodJob(t *testing.T) {
	w, gh, l := bumpGating(t, dod.StatusPass, "")
	bump := w.Claim.LaunchID
	items := ledgerOf(w)
	assert.Empty(t, gate(context.Background(), items, testEnv(gh, l, true)))
	assert.Equal(t, ledger.Gating, w.State)
	require.Len(t, l.launched, 2, "the dod gate's two jobs")
	assert.Equal(t, dodWorkflow, l.launched[0].Workflow)
	assert.Equal(t, dodExecWorkflow, l.launched[1].Workflow)
	assert.Equal(t, head1, l.launched[0].Args["head-sha"])
	assert.Equal(t, head1, l.launched[1].Args["head-sha"])
	assert.Equal(t, "GATE_SDK_BUMP_ADVISORY "+l.launched[0].LaunchID, last(w).Reason)
	assert.Equal(t, l.launched[0].LaunchID, w.Claim.LaunchID)
	require.NotNil(t, w.Gate)
	assert.Equal(t, ledger.GateSourceDod, w.Gate.Source)
	assert.Empty(t, w.Gate.Verdict, "the in-pod pass is not recorded as the gate")
	assert.NotEqual(t, bump, w.Gate.LaunchID)
	assert.Empty(t, gh.ready)
	assertLints(t, items)
}

// TestGateSDKBumpDodPassMarksReady: the dod job the bump launched passes,
// and that marks the PR ready.
func TestGateSDKBumpDodPassMarksReady(t *testing.T) {
	w, gh, l := bumpPassed(t)
	items := ledgerOf(w)
	assert.Empty(t, gate(context.Background(), items, testEnv(gh, l, true)))
	assert.Equal(t, ledger.HumanReview, w.State)
	assert.Equal(t, []ledger.State{ledger.PRReady, ledger.HumanReview}, states(w)[len(w.History)-2:])
	assert.Equal(t, "MARKED_READY", last(w).Reason)
	assert.Equal(t, []int{7}, gh.ready)
	assert.Nil(t, w.Claim)
	require.NotNil(t, w.Gate)
	assert.Equal(t, ledger.GateSourceDod, w.Gate.Source)
	assert.Equal(t, ledger.GatePass, w.Gate.Verdict)
	assert.Equal(t, head1, w.Gate.HeadSHA)
	v, err := dod.ParseVerdict(l.verdicts[w.Gate.LaunchID])
	require.NoError(t, err)
	assert.Equal(t, v.NotCovered, w.Gate.NotCovered)
	assert.Contains(t, w.Gate.NotCovered, "verify-attribution")
	assert.Equal(t, &ledger.Review{Number: 7, Author: "ack-bot", WouldMerge: ledger.WouldMergeYes, ReadyAt: testEnv(gh, l, true).ts, LastActivity: testEnv(gh, l, true).ts}, w.Review)
	assertLints(t, items)
}

func TestGatePassWithWritesOffStaysDraft(t *testing.T) {
	w, gh, l := bumpPassed(t)
	gate(context.Background(), ledgerOf(w), testEnv(gh, l, false))
	assert.Equal(t, ledger.HumanReview, w.State)
	assert.Equal(t, "READY_PENDING", last(w).Reason)
	assert.Empty(t, gh.ready)
}

func TestGatePassKeepsAServerDefaultBlockDraft(t *testing.T) {
	for name, block := range map[string]func(gh *fakeGH){
		"label": func(gh *fakeGH) {
			pr := gh.prs[7]
			pr.Labels = []string{LabelBlockedServerDefault}
			gh.prs[7] = pr
		},
		"failing status": func(gh *fakeGH) { gh.statuses[head1] = "failure" },
	} {
		t.Run(name, func(t *testing.T) {
			w, gh, l := bumpPassed(t)
			block(gh)
			gate(context.Background(), ledgerOf(w), testEnv(gh, l, true))
			assert.Equal(t, ledger.HumanReview, w.State)
			assert.Equal(t, "READY_PENDING", last(w).Reason)
			assert.Empty(t, gh.ready)
		})
	}
}

func TestGateOutcomes(t *testing.T) {
	for name, tc := range map[string]struct {
		status     dod.Status
		reclassify string
		reasons    []string
		state      ledger.State
		reason     string
	}{
		"reclassify escalates": {dod.StatusFail, "hand-written-code", []string{"path-allowlist:PATH_NOT_ALLOWED"}, ledger.Escalated, "GATE_RECLASSIFY_HAND_WRITTEN_CODE"},
		"env retries":          {dod.StatusFail, "", []string{"regen-clean:REGEN_FAILED"}, ledger.RetryEnv, "GATE_ENV"},
		// A pod that cannot sandbox the build never passes.
		"no sandbox env retries": {dod.StatusFail, "", []string{"build:BUILD_SANDBOX_FAILED"}, ledger.RetryEnv, "GATE_ENV"},
		"product fail retries":   {dod.StatusFail, "", []string{"build:BUILD_FAILED"}, ledger.Queued, "RETRY GATE_FAILED"},
	} {
		t.Run(name, func(t *testing.T) {
			w, gh, l := bumpGating(t, tc.status, tc.reclassify, tc.reasons...)
			items := ledgerOf(w)
			assert.Empty(t, gate(context.Background(), items, testEnv(gh, l, true)))
			assert.Equal(t, tc.state, w.State)
			if tc.reason != "" {
				assert.Equal(t, tc.reason, last(w).Reason)
			}
			assert.Empty(t, gh.ready, "a failed gate leaves the PR draft")
			assertLints(t, items)
		})
	}
}

func TestGateEnvFailureLaunchesADodJob(t *testing.T) {
	w, gh, l := bumpGating(t, dod.StatusFail, "", "regen-clean:REGEN_FAILED")
	items := ledgerOf(w)
	e := testEnv(gh, l, true)
	gate(context.Background(), items, e)
	assert.Equal(t, ledger.RetryEnv, w.State)
	assert.Empty(t, l.launched, "the first env retry waits 1h")
	e = at(e, e.now.Add(59*time.Minute))
	gate(context.Background(), items, e)
	assert.Empty(t, l.launched)
	e = at(e, e.now.Add(time.Minute))
	gate(context.Background(), items, e)
	require.Len(t, l.launched, 2)
	req, exec := l.launched[0], l.launched[1]
	assert.Equal(t, dodWorkflow, req.Workflow)
	assert.Equal(t, "autopilot-"+w.KeyHash[7:]+"-g1-d1", req.LaunchID)
	assert.Equal(t, dodExecWorkflow, exec.Workflow)
	assert.Equal(t, "autopilot-"+w.KeyHash[7:]+"-g1-x1", exec.LaunchID)
	args := map[string]string{
		"service": "s3", "pr": "7", "head-sha": head1, "base-sha": base1, "pr-author": "ack-bot",
		"work-item": w.KeyHash, "change-class": "SDK-bump",
	}
	assert.Equal(t, args, exec.Args)
	args["delegated-ref"] = exec.LaunchID + "@" + head1
	assert.Equal(t, args, req.Args)
	assert.Equal(t, dodTimeout, req.Timeout)
	assert.Equal(t, dodTimeout, exec.Timeout)
	assert.Equal(t, exec.LaunchID, w.Gate.ExecLaunchID)
	assert.Equal(t, []string{req.LaunchID, exec.LaunchID}, w.Links.ProwJobs[len(w.Links.ProwJobs)-2:])
	assert.Equal(t, []ledger.State{ledger.RetryEnv, ledger.Gating}, states(w)[len(w.History)-2:])
	assert.Equal(t, req.LaunchID, w.Claim.LaunchID)
	assert.Equal(t, dodWorkflow, w.Claim.Workflow)
	assert.Equal(t, 1, w.Gate.EnvRetries)
	assert.Equal(t, 1, w.Attempts.Runs, "RETRY_ENV charges no attempt")
	assertLints(t, items)
}

// gateEnvFailures are the ways a dod gate fails for the environment: a
// static verdict whose only failure is the SDK model it could not fetch, an
// exec job Prow errored or aborted, and a dod job Prow errored.
var gateEnvFailures = map[string]func(t *testing.T, l gateLauncher, w *ledger.WorkItem){
	"model fetch": func(t *testing.T, l gateLauncher, w *ledger.WorkItem) {
		finishGate(t, l, w, dod.StatusFail, JobSucceeded, "sensitive-field:SDK_MODEL_MISSING")
	},
	"exec errored": func(t *testing.T, l gateLauncher, w *ledger.WorkItem) {
		finishGate(t, l, w, dod.StatusPending, JobErrored)
	},
	"exec aborted": func(t *testing.T, l gateLauncher, w *ledger.WorkItem) {
		finishGate(t, l, w, dod.StatusPending, JobAborted)
	},
	"dod errored": func(t *testing.T, l gateLauncher, w *ledger.WorkItem) {
		finishGate(t, l, w, dod.StatusPending, JobSucceeded)
		l.statuses[w.Claim.LaunchID] = Status{Phase: PhaseFinished, Job: JobErrored}
	},
}

func TestGateEnvRetriesAreCapped(t *testing.T) {
	for _, reason := range []string{"regen-clean:REGEN_FAILED", "build:BUILD_SANDBOX_FAILED"} {
		for name, fail := range gateEnvFailures {
			t.Run(reason+" then "+name, func(t *testing.T) { testGateEnvRetriesAreCapped(t, reason, fail) })
		}
	}
}

// testGateEnvRetriesAreCapped: two env retries per head, 1h then 4h after
// the failure, then three long back-offs (1d, 3d, 7d) with one dod gate
// after each, and only then GATE_ENV_EXHAUSTED (applied to the gate: the
// agent never runs again). The 24h stall clock does not run during a wait.
// A PR a person changed escalates after the short retries. sdk-bump's own
// verdict fails first with reason; each dod gate then fails as fail does.
func testGateEnvRetriesAreCapped(t *testing.T, reason string, fail func(*testing.T, gateLauncher, *ledger.WorkItem)) {
	for _, pinned := range []bool{false, true} {
		w, gh, l := bumpGating(t, dod.StatusFail, "", reason)
		if pinned {
			w.Review = &ledger.Review{Number: 7, Author: "ack-bot", PinnedHumanMerge: true, WouldMerge: ledger.WouldMergeNo, HumanCommits: 1}
		}
		e := testEnv(gh, l, true)
		items := ledgerOf(w)
		gate(context.Background(), items, e) // RETRY_ENV
		waits := []time.Duration{time.Hour, 4 * time.Hour, 24 * time.Hour, 72 * time.Hour, 168 * time.Hour}
		if pinned {
			waits = waits[:2]
		}
		for i, wait := range waits {
			require.Equal(t, ledger.RetryEnv, w.State, "before dod job %d", i+1)
			e = at(e, e.now.Add(wait-time.Minute))
			assert.Empty(t, gate(context.Background(), items, e))
			require.Equal(t, ledger.RetryEnv, w.State, "waits %s, not stalled", wait)
			require.Len(t, dodLaunches(l.fakeLauncher), i, "waits %s", wait)
			e = at(e, e.now.Add(time.Minute))
			gate(context.Background(), items, e) // d<i+1>, x<i+1>
			require.Len(t, dodLaunches(l.fakeLauncher), i+1)
			require.Len(t, l.launched, 2*(i+1))
			assertLints(t, items)
			fail(t, l, w)
			gate(context.Background(), items, e)
			require.Equal(t, ledger.Gating, states(w)[len(w.History)-2], "the gate failed for the environment")
			if i >= 1 && !pinned && i < len(waits)-1 {
				assert.Contains(t, last(w).Reason, "GATE_ENV_BACKOFF")
				assert.Equal(t, i, w.Gate.EnvRounds)
			}
		}
		assert.Equal(t, ledger.Escalated, w.State)
		assert.Equal(t, "GATE_ENV_EXHAUSTED", last(w).Reason)
		assert.Nil(t, w.Claim)
		assert.Equal(t, 1, w.Attempts.Runs, "the agent never ran again")
		assertLints(t, items)
	}
}

// at is e at time t.
func at(e prEnv, t time.Time) prEnv {
	e.now = t.UTC()
	e.ts = e.now.Format(time.RFC3339)
	return e
}

func TestGateAddFieldLaunchesDodThenPasses(t *testing.T) {
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	items := ledgerOf(w)
	e := testEnv(gh, l, true)

	gate(context.Background(), items, e)
	require.Len(t, l.launched, 2)
	id, x := l.launched[0].LaunchID, l.launched[1].LaunchID
	assert.Equal(t, ledger.Gating, w.State)
	assert.Equal(t, ledger.GateSourceDod, w.Gate.Source)
	assert.Equal(t, x, w.Gate.ExecLaunchID)
	assert.Equal(t, 1, w.Gate.Gates)
	assertLints(t, items)

	// Still running: nothing changes.
	l.statuses[id] = Status{Phase: PhaseRunning}
	l.statuses[x] = Status{Phase: PhaseRunning}
	gate(context.Background(), items, e)
	assert.Equal(t, ledger.Gating, w.State)

	// The static job is done (pending, a Prow success), the exec job not yet.
	finishGate(t, l, w, dod.StatusPending, "")
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, ledger.Gating, w.State)
	assert.Empty(t, w.Gate.Verdict)

	l.statuses[x] = Status{Phase: PhaseFinished, Job: JobSucceeded}
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, ledger.HumanReview, w.State)
	assert.Equal(t, ledger.GatePass, w.Gate.Verdict)
	assert.Equal(t, ledger.GateExecSucceeded, w.Gate.Exec)
	assert.Equal(t, dod.Digest(l.verdicts[id]), w.Gate.Digest)
	assert.Equal(t, []int{7}, gh.ready)
	assert.Empty(t, l.aborted)
	assertLints(t, items)
}

func TestGateNewResourceStaysDraft(t *testing.T) {
	w := item("api-change|s3|Widget|new-resource", "new-resource", ledger.Queued)
	w.AutonomyLevel = "draft"
	w = gating(running(w, "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	e := testEnv(gh, l, true)
	gate(context.Background(), ledgerOf(w), e)
	passGateJobs(t, l, w)
	gate(context.Background(), ledgerOf(w), e)
	assert.Equal(t, ledger.HumanReview, w.State)
	assert.Equal(t, "DRAFT_LEVEL", last(w).Reason)
	assert.Empty(t, gh.ready, "new-resource PRs stay draft for their API review")
}

// setSubject replaces the item's verdict with one naming base and tree, and
// points the PR body's trailer at it.
func setSubject(t *testing.T, w *ledger.WorkItem, gh *fakeGH, l gateLauncher, base, tree string) {
	t.Helper()
	editVerdict(t, w, gh, l, func(v *dod.Verdict) { v.Subject.BaseSHA, v.Subject.HeadTree = base, tree })
}

// editVerdict edits w's sdk-bump verdict and its Gate-Verdict trailer.
func editVerdict(t *testing.T, w *ledger.WorkItem, gh *fakeGH, l gateLauncher, edit func(v *dod.Verdict)) {
	t.Helper()
	b := reVerdict(t, l.verdicts[w.Claim.LaunchID], edit)
	l.verdicts[w.Claim.LaunchID] = b
	p := gh.prs[7]
	p.Body = "card\n\nWork-Item: " + w.KeyHash + "\n" + dod.Trailer(b)
	gh.prs[7] = p
}

func TestGateRejectsWhatItCannotTrust(t *testing.T) {
	for name, tc := range map[string]struct {
		edit  func(w *ledger.WorkItem, gh *fakeGH, l gateLauncher)
		state ledger.State
		why   string
	}{
		"another author": {func(_ *ledger.WorkItem, gh *fakeGH, _ gateLauncher) {
			p := gh.prs[7]
			p.Author = "mallory"
			gh.prs[7] = p
		}, ledger.Escalated, "PR_AUTHOR_MISMATCH"},
		// links.pr comes from a result file anyone with bucket write
		// could forge; the PR itself must be the lane's for this item.
		"another head branch": {func(_ *ledger.WorkItem, gh *fakeGH, _ gateLauncher) {
			p := gh.prs[7]
			p.HeadRef = "autopilot/iam/sdk-bump"
			gh.prs[7] = p
		}, ledger.Escalated, "PR_IDENTITY_MISMATCH"},
		"no Work-Item trailer": {func(_ *ledger.WorkItem, gh *fakeGH, l gateLauncher) {
			p := gh.prs[7]
			p.Body = strings.Replace(p.Body, "Work-Item:", "Work-Item-Was:", 1)
			gh.prs[7] = p
		}, ledger.Escalated, "PR_IDENTITY_MISMATCH"},
		"another item's Work-Item": {func(_ *ledger.WorkItem, gh *fakeGH, _ gateLauncher) {
			p := gh.prs[7]
			p.Body = "card\n\nWork-Item: " + ledger.KeyHash(fieldKey) + "\n"
			gh.prs[7] = p
		}, ledger.Escalated, "PR_IDENTITY_MISMATCH"},
		"trailer for other bytes": {func(w *ledger.WorkItem, gh *fakeGH, _ gateLauncher) {
			p := gh.prs[7]
			p.Body = "card\n\nWork-Item: " + w.KeyHash + "\nGate-Verdict: sha256:0000"
			gh.prs[7] = p
		}, ledger.RetryEnv, "GATE_VERIFY_FAILED"},
		"no trailer": {func(w *ledger.WorkItem, gh *fakeGH, _ gateLauncher) {
			p := gh.prs[7]
			p.Body = "card\n\nWork-Item: " + w.KeyHash
			gh.prs[7] = p
		}, ledger.RetryEnv, "GATE_TRAILER_MISSING"},
		"head has another tree": {func(_ *ledger.WorkItem, gh *fakeGH, _ gateLauncher) {
			gh.trees[head1] = tree2
		}, ledger.RetryEnv, "GATE_VERIFY_FAILED"},
		"no verdict": {func(w *ledger.WorkItem, _ *fakeGH, l gateLauncher) {
			delete(l.verdicts, w.Claim.LaunchID)
		}, ledger.RetryEnv, "GATE_NO_VERDICT"},
		// A subject that is not 40 lowercase hex.
		"base is not a SHA": {func(w *ledger.WorkItem, gh *fakeGH, l gateLauncher) {
			setSubject(t, w, gh, l, "main", tree1)
		}, ledger.RetryEnv, "GATE_VERDICT_INVALID"},
		"head tree is not lowercase hex": {func(w *ledger.WorkItem, gh *fakeGH, l gateLauncher) {
			upper := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
			gh.trees[head1] = upper
			setSubject(t, w, gh, l, base1, upper)
		}, ledger.RetryEnv, "GATE_VERDICT_INVALID"},
		// The tree matches, but sdk-bump's verdict is for another
		// commit; that head gets its own dod gate.
		"verdict names another head": {func(w *ledger.WorkItem, gh *fakeGH, l gateLauncher) {
			editVerdict(t, w, gh, l, func(v *dod.Verdict) { v.Subject.HeadSHA = head2 })
		}, ledger.Gating, "GATE_HEAD_MOVED"},
		// A tool built from no commit or a modified checkout.
		"tool revision unknown": {func(w *ledger.WorkItem, gh *fakeGH, l gateLauncher) {
			editVerdict(t, w, gh, l, func(v *dod.Verdict) { v.Tool.Revision = "unknown" })
		}, ledger.Escalated, "GATE_TOOL_UNPINNED"},
		"tool revision dirty": {func(w *ledger.WorkItem, gh *fakeGH, l gateLauncher) {
			editVerdict(t, w, gh, l, func(v *dod.Verdict) { v.Tool.Revision += "-dirty" })
		}, ledger.Escalated, "GATE_TOOL_UNPINNED"},
		"tool revision empty": {func(w *ledger.WorkItem, gh *fakeGH, l gateLauncher) {
			editVerdict(t, w, gh, l, func(v *dod.Verdict) { v.Tool.Revision = "" })
		}, ledger.Escalated, "GATE_TOOL_UNPINNED"},
		"verdict for another item": {func(w *ledger.WorkItem, gh *fakeGH, l gateLauncher) {
			other := item(fieldKey, "SDK-bump", ledger.Queued)
			v := verdictFor(t, other, dod.StatusPass, "")
			l.verdicts[w.Claim.LaunchID] = v
			p := gh.prs[7]
			p.Body = "card\n\nWork-Item: " + w.KeyHash + "\n" + dod.Trailer(v)
			gh.prs[7] = p
		}, ledger.Escalated, "GATE_VERDICT_FOR_OTHER_ITEM"},
	} {
		t.Run(name, func(t *testing.T) {
			w, gh, l := bumpGating(t, dod.StatusPass, "")
			tc.edit(w, gh, l)
			items := ledgerOf(w)
			assert.Empty(t, gate(context.Background(), items, testEnv(gh, l, true)))
			assert.Equal(t, tc.state, w.State)
			assert.Contains(t, reasons(w), tc.why)
			assert.Empty(t, gh.ready)
			assertLints(t, items)
		})
	}
}

func TestGateRegatesWhenTheHeadMovedDuringTheJob(t *testing.T) {
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	e := testEnv(gh, l, true)
	gate(context.Background(), ledgerOf(w), e)
	passGateJobs(t, l, w)
	p := gh.prs[7]
	p.HeadSHA = head2
	gh.prs[7] = p
	gate(context.Background(), ledgerOf(w), e)
	require.Len(t, l.launched, 4)
	assert.Equal(t, head2, l.launched[2].Args["head-sha"])
	assert.Equal(t, head2, l.launched[3].Args["head-sha"])
	assert.Equal(t, 2, w.Gate.Gates)
	assert.Contains(t, last(w).Reason, "GATE_HEAD_MOVED")
}

// A head move while the gate's jobs still run stops both at once and gates
// the new head, with no env retry charged.
func TestGateHeadMoveAbortsTheRunningPair(t *testing.T) {
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	e := testEnv(gh, l, true)
	items := ledgerOf(w)
	gate(context.Background(), items, e)
	d1, x1 := w.Claim.LaunchID, w.Gate.ExecLaunchID
	l.statuses[d1] = Status{Phase: PhaseRunning}
	l.statuses[x1] = Status{Phase: PhaseRunning}
	p := gh.prs[7]
	p.HeadSHA = head2
	gh.prs[7] = p
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, []string{d1, x1}, l.aborted)
	require.Len(t, l.launched, 4)
	assert.Equal(t, head2, w.Gate.HeadSHA)
	assert.Equal(t, head2, l.launched[3].Args["head-sha"])
	assert.Equal(t, execID(w.Claim.LaunchID)+"@"+head2, l.launched[2].Args["delegated-ref"])
	assert.True(t, strings.HasSuffix(w.Claim.LaunchID, "-d2"), w.Claim.LaunchID)
	assert.Zero(t, w.Gate.EnvRetries)
	assert.Contains(t, last(w).Reason, "GATE_HEAD_MOVED")
	assertLints(t, items)
}

func TestGateShadowLauncherChangesNothing(t *testing.T) {
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	before := len(w.History)
	gate(context.Background(), ledgerOf(w), testEnv(gh, &ShadowLauncher{}, true))
	assert.Equal(t, ledger.Gating, w.State)
	assert.Len(t, w.History, before)
	assert.Nil(t, w.Gate)
}

// reasons joins every history reason of w.
func reasons(w *ledger.WorkItem) string {
	s := ""
	for _, h := range w.History {
		s += h.Reason + "\n"
	}
	return s
}

func TestGateLaunchesWaitWhilePaused(t *testing.T) {
	for name, edit := range map[string]func(e *prEnv){
		"paused":              func(e *prEnv) { e.sw.Paused = true },
		"abort_inflight":      func(e *prEnv) { e.sw.AbortInflight = true },
		"repo paused":         func(e *prEnv) { e.sw.PausedRepos = []string{"aws-controllers-k8s/s3-controller"} },
		"service not enabled": func(e *prEnv) { e.sw.Services = nil },
	} {
		t.Run(name, func(t *testing.T) {
			w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
			gh := newFakeGH()
			gh.prs[7] = openPR(w, "ack-agent")
			l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}}
			e := testEnv(gh, l, true)
			edit(&e)
			gate(context.Background(), ledgerOf(w), e)
			assert.Empty(t, l.launched)
			assert.Equal(t, ledger.Gating, w.State)
		})
	}
}

// erringVerdicts is a gateLauncher whose verdict read always fails.
type erringVerdicts struct{ gateLauncher }

func (erringVerdicts) Verdict(context.Context, string) ([]byte, []byte, error) {
	return nil, nil, errors.New("s3: throttled")
}

// TestGateStalledEscalates: an item that has been
// GATING for longer than GateTimeout escalates GATE_STALLED, even while its
// verdict or its PR cannot be read.
func TestGateStalledEscalates(t *testing.T) {
	for _, prDown := range []bool{false, true} {
		w, gh, l := bumpGating(t, dod.StatusPass, "")
		el := erringVerdicts{l}
		e := testEnv(gh, el, true)
		assert.NotEmpty(t, gate(context.Background(), ledgerOf(w), e), "the read error is a problem")
		assert.Equal(t, ledger.Gating, w.State)

		if prDown {
			gh.err = errors.New("github: 502")
		}
		e.now = mustTime("2026-11-13T08:46:00Z")
		e.ts = e.now.Format(time.RFC3339)
		items := ledgerOf(w)
		assert.Empty(t, gate(context.Background(), items, e))
		assert.Equal(t, ledger.Escalated, w.State)
		assert.Equal(t, "GATE_STALLED", last(w).Reason)
		assert.Equal(t, &ledger.Verdict{Outcome: OutcomeFailed, Reason: "GATE_STALLED"}, w.Verdict)
		assert.Nil(t, w.Claim)
		assertLints(t, items)
	}
}

// TestGateStallClockStopsWhileHeld: a switch that holds the
// gate launch stops the stall clock, and the clock starts again on the first
// tick after it lifts.
func TestGateStallClockStopsWhileHeld(t *testing.T) {
	for name, hold := range map[string]func(*policy.Switches){
		"paused":           func(s *policy.Switches) { s.Paused = true },
		"repo paused":      func(s *policy.Switches) { s.PausedRepos = []string{"aws-controllers-k8s/s3-controller"} },
		"service disabled": func(s *policy.Switches) { s.Services = []string{"iam"} },
	} {
		t.Run(name, func(t *testing.T) {
			w := gating(running(early(item(fieldKey, "config-only", ledger.Queued)), "2026-11-12T07:00:00Z", 1, 3))
			gh := newFakeGH()
			gh.prs[7] = openPR(w, "ack-agent")
			l := &fakeLauncher{}
			e := testEnv(gh, l, true)
			on := e.sw
			hold(&e.sw)
			at := func(ts string) {
				e.now = mustTime(ts)
				e.ts = e.now.Format(time.RFC3339)
			}

			at("2026-11-12T09:00:00Z")
			assert.Empty(t, gate(context.Background(), ledgerOf(w), e))
			at("2026-11-14T09:00:00Z") // held for two days
			assert.Empty(t, gate(context.Background(), ledgerOf(w), e))
			assert.Equal(t, ledger.Gating, w.State)
			assert.Empty(t, l.launched)
			assert.Equal(t, "GATE_HELD", last(w).Reason)
			held := 0
			for _, h := range w.History {
				if h.Reason == "GATE_HELD" {
					held++
				}
			}
			assert.Equal(t, 1, held, "recorded once per hold")

			// Resumed, but GitHub is down: the clock starts now, so the
			// item waits instead of escalating.
			e.sw = on
			gh.err = errors.New("github: 502")
			at("2026-11-14T09:15:00Z")
			assert.NotEmpty(t, gate(context.Background(), ledgerOf(w), e))
			assert.Equal(t, ledger.Gating, w.State)
			assert.Equal(t, "GATE_RESUMED", last(w).Reason)

			gh.err = nil
			at("2026-11-14T09:30:00Z")
			items := ledgerOf(w)
			assert.Empty(t, gate(context.Background(), items, e))
			require.Len(t, l.launched, 2)
			assert.Equal(t, ledger.Gating, w.State)

			// Still stalls 24h after the resume.
			gh.err = errors.New("github: 502")
			at("2026-11-15T09:31:00Z")
			gate(context.Background(), items, e)
			assert.Equal(t, ledger.Escalated, w.State)
			assert.Equal(t, "GATE_STALLED", last(w).Reason)
			assertLints(t, items)
		})
	}
}

// TestGateHoldKeepsTheEnvBackoff: a RETRY_ENV item that a switch holds and
// then releases keeps the back-off due time of its move into RETRY_ENV; the
// hold and resume entries stay in its history but do not restart the wait.
func TestGateHoldKeepsTheEnvBackoff(t *testing.T) {
	w, gh, l := bumpGating(t, dod.StatusFail, "", "regen-clean:REGEN_FAILED")
	e := testEnv(gh, l, true)
	items := ledgerOf(w)
	gate(context.Background(), items, e)
	require.Equal(t, ledger.RetryEnv, w.State)
	entered := e.now
	const wait = time.Hour // the first env retry

	on := e.sw
	e.sw.Paused = true
	e = at(e, entered.Add(10*time.Minute))
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, ReasonGateHeld, last(w).Reason)
	assert.Equal(t, ledger.RetryEnv, last(w).To)

	e.sw = on
	e = at(e, entered.Add(30*time.Minute))
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, ReasonGateResumed, last(w).Reason)
	assert.Equal(t, ledger.RetryEnv, w.State)
	assert.Empty(t, dodLaunches(l.fakeLauncher), "the back-off has not passed")

	e = at(e, entered.Add(wait-time.Minute))
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Empty(t, dodLaunches(l.fakeLauncher))

	// Due at entered+wait, not wait after the resume.
	e = at(e, entered.Add(wait))
	assert.Empty(t, gate(context.Background(), items, e))
	require.Len(t, dodLaunches(l.fakeLauncher), 1)
	assert.Equal(t, ledger.Gating, w.State)
	var reasons []string
	for _, h := range w.History {
		if IsHoldReason(h.Reason) {
			reasons = append(reasons, h.Reason)
		}
	}
	assert.Equal(t, []string{ReasonGateHeld, ReasonGateResumed}, reasons, "the audit trail keeps both")
	assertLints(t, items)
}

func TestIsHoldReason(t *testing.T) {
	assert.True(t, IsHoldReason("GATE_HELD"))
	assert.True(t, IsHoldReason("GATE_RESUMED"))
	for _, r := range []string{"", "GATE_ENV", "GATE_STALLED", "GATE_ENV_BACKOFF"} {
		assert.False(t, IsHoldReason(r), r)
	}
}

// TestGateBurnsATakenDodID: a dod id held by a job made for
// another head (its ledger push was lost) is burned, and the next tick
// launches the next id instead of failing on the same one until the gate
// stalls.
func TestGateBurnsATakenDodID(t *testing.T) {
	w := gating(running(early(item(fieldKey, "config-only", ledger.Queued)), "2026-11-12T07:00:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := &fakeLauncher{launchErr: fmt.Errorf("ProwJob x exists: %w", ErrLaunchIDTaken)}
	e := testEnv(gh, l, true)
	taken, _ := nextDodID(w)

	items := ledgerOf(w)
	problems := gate(context.Background(), items, e)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "launch id taken")
	assert.Equal(t, ledger.Gating, w.State)
	assert.Equal(t, []string{taken, execID(taken)}, w.Links.ProwJobs[len(w.Links.ProwJobs)-2:], "the pair is burned")
	assertLints(t, items)

	l.launchErr = nil
	assert.Empty(t, gate(context.Background(), items, e))
	require.Len(t, l.launched, 2)
	assert.NotEqual(t, taken, l.launched[0].LaunchID)
	assert.True(t, strings.HasSuffix(l.launched[0].LaunchID, "-d2"), l.launched[0].LaunchID)
	assert.True(t, strings.HasSuffix(l.launched[1].LaunchID, "-x2"), l.launched[1].LaunchID)
	assert.Equal(t, l.launched[0].LaunchID, w.Claim.LaunchID)
	assertLints(t, items)

	// Any other launch error burns nothing.
	l.launchErr = errors.New("forbidden")
	w.State = ledger.RetryEnv
	before := len(w.Links.ProwJobs)
	assert.NotEmpty(t, gate(context.Background(), items, e))
	assert.Len(t, w.Links.ProwJobs, before)
}

// TestGateMarkReadyRacesAPush: if the head moved by the
// time MarkReady landed, the PR goes back to draft and is not ready.
func TestGateMarkReadyRacesAPush(t *testing.T) {
	w, gh, l := bumpPassed(t)
	gh.afterReady = func(f *fakeGH, n int) {
		p := f.prs[n]
		p.HeadSHA = head2
		f.prs[n] = p
	}
	items := ledgerOf(w)
	assert.Empty(t, gate(context.Background(), items, testEnv(gh, l, true)))
	assert.Equal(t, ledger.HumanReview, w.State)
	assert.Equal(t, "READY_PENDING", last(w).Reason)
	assert.Equal(t, []int{7}, gh.drafted)
	assert.Empty(t, w.Review.ReadyAt)
	assertLints(t, items)
}

// TestGateMarkReadyErrorIsAProblem: the item still
// reaches HUMAN_REVIEW (READY_PENDING), and the error is reported.
func TestGateMarkReadyErrorIsAProblem(t *testing.T) {
	w, gh, l := bumpPassed(t)
	gh.readyErr = errors.New("graphql: forbidden")
	problems := gate(context.Background(), ledgerOf(w), testEnv(gh, l, true))
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "forbidden")
	assert.Equal(t, ledger.HumanReview, w.State)
	assert.Equal(t, "READY_PENDING", last(w).Reason)
	assert.Empty(t, w.Review.ReadyAt)
}

// TestGatePassOnAReadyPRSaysAlreadyReady: MARKED_READY
// only when the Dispatcher called MarkReady.
func TestGatePassOnAReadyPRSaysAlreadyReady(t *testing.T) {
	w, gh, l := bumpPassed(t)
	p := gh.prs[7]
	p.Draft = false
	gh.prs[7] = p
	gate(context.Background(), ledgerOf(w), testEnv(gh, l, true))
	assert.Equal(t, ledger.HumanReview, w.State)
	assert.Equal(t, "ALREADY_READY", last(w).Reason)
	assert.Empty(t, gh.ready)
}

// TestGateHeadMovedBeforeTheVerdictChargesNoEnvRetry: a
// dod job that finished with no verdict (exit 2: the head moved) re-gates
// the new head without charging it an env retry.
func TestGateHeadMovedBeforeTheVerdictChargesNoEnvRetry(t *testing.T) {
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	e := testEnv(gh, l, true)
	gate(context.Background(), ledgerOf(w), e)
	d1 := w.Claim.LaunchID
	l.statuses[d1] = Status{Phase: PhaseFinished, Job: JobFailed}
	l.statuses[execID(d1)] = Status{Phase: PhaseFinished, Job: JobFailed}
	p := gh.prs[7]
	p.HeadSHA = head2
	gh.prs[7] = p
	items := ledgerOf(w)
	assert.Empty(t, gate(context.Background(), items, e))
	require.Len(t, l.launched, 4)
	assert.Equal(t, head2, l.launched[2].Args["head-sha"])
	assert.Equal(t, ledger.Gating, w.State)
	assert.Equal(t, head2, w.Gate.HeadSHA)
	assert.Zero(t, w.Gate.EnvRetries)
	assert.NotContains(t, states(w), ledger.RetryEnv)
	assertLints(t, items)
}

// dodGating is an add-field item whose dod job finished on head1 with a
// passing verdict and no signature yet.
func dodGating(t *testing.T) (*ledger.WorkItem, *fakeGH, gateLauncher, prEnv, string) {
	t.Helper()
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	e := testEnv(gh, l, true)
	gate(context.Background(), ledgerOf(w), e)
	id := w.Claim.LaunchID
	passGateJobs(t, l, w)
	delete(l.sigs, id)
	return w, gh, l, e, id
}

// TestGateDodVerdictMustBeSigned: presubmits can write the
// logs bucket, so a dod verdict without a valid signature from the dod key
// is tampering: the item escalates GATE_VERDICT_UNSIGNED, never retried.
func TestGateDodVerdictMustBeSigned(t *testing.T) {
	for name, sig := range map[string]func(t *testing.T, v []byte) []byte{
		"unsigned":                   func(*testing.T, []byte) []byte { return nil },
		"empty":                      func(*testing.T, []byte) []byte { return []byte("\n") },
		"signature over other bytes": func(t *testing.T, v []byte) []byte { return signFor(t, append([]byte(" "), v...)) },
		"not base64":                 func(*testing.T, []byte) []byte { return []byte("not a signature!\n") },
		"another key": func(_ *testing.T, v []byte) []byte {
			other := ed25519.NewKeyFromSeed(bytes.Repeat([]byte{7}, ed25519.SeedSize))
			return dod.Sign(other, v)
		},
	} {
		t.Run(name, func(t *testing.T) {
			w, gh, l, e, id := dodGating(t)
			if b := sig(t, l.verdicts[id]); b != nil {
				l.sigs[id] = b
			}
			items := ledgerOf(w)
			assert.Empty(t, gate(context.Background(), items, e))
			assert.Equal(t, ledger.Escalated, w.State)
			assert.Equal(t, "GATE_VERDICT_UNSIGNED", last(w).Reason)
			assert.Equal(t, []string{id, execID(id)}, l.aborted, "abortClaim stops the pair")
			assert.Nil(t, w.Claim)
			assert.Empty(t, gh.ready)
			assert.Len(t, l.launched, 2, "never retried")
			assertLints(t, items)
		})
	}
}

// TestGateDodWithoutAKeyWaits: with no dod public key no dod verdict can be
// trusted; the item waits (a problem line) until GateTimeout escalates it.
func TestGateDodWithoutAKeyWaits(t *testing.T) {
	w, gh, l, e, id := dodGating(t)
	l.sigs[id] = signFor(t, l.verdicts[id])
	e.dodKey = nil
	n := len(w.History)
	problems := gate(context.Background(), ledgerOf(w), e)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "no dod public key: dod verdicts cannot be trusted")
	assert.Equal(t, ledger.Gating, w.State)
	assert.Len(t, w.History, n)
	assert.Equal(t, id, w.Claim.LaunchID)
	assert.Empty(t, gh.ready)

	e.now = now.Add(GateTimeout + time.Hour)
	gate(context.Background(), ledgerOf(w), e)
	assert.Equal(t, ledger.Escalated, w.State)
	assert.Equal(t, "GATE_STALLED", last(w).Reason)
}

// TestGateSDKBumpNeedsNoSignature: sdk-bump's verdict is bound to the PR
// body's trailer; it needs no signature or dod key to launch the dod job.
func TestGateSDKBumpNeedsNoSignature(t *testing.T) {
	w, gh, l := bumpGating(t, dod.StatusPass, "")
	e := testEnv(gh, l, true)
	e.dodKey = nil
	assert.Empty(t, gate(context.Background(), ledgerOf(w), e))
	assert.Equal(t, ledger.Gating, w.State)
	assert.Equal(t, dodWorkflow, w.Claim.Workflow, "its pass launches the dod job")
	assert.Empty(t, gh.ready)
}

// TestGateDodVerdictForAnotherHead: a dod job checks out the head
// it was given, so a signed verdict naming another commit is a verify
// failure, retried as an environment one.
func TestGateDodVerdictForAnotherHead(t *testing.T) {
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	e := testEnv(gh, l, true)
	items := ledgerOf(w)
	gate(context.Background(), items, e)
	d1 := w.Claim.LaunchID
	passGateJobs(t, l, w)
	l.verdicts[d1] = reVerdict(t, l.verdicts[d1], func(v *dod.Verdict) { v.Subject.HeadSHA = head2 })
	l.sigs[d1] = signFor(t, l.verdicts[d1])
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, ledger.RetryEnv, w.State)
	assert.Equal(t, "GATE_VERIFY_FAILED", last(w).Reason)
	assert.Len(t, l.launched, 2)
	assert.Empty(t, gh.ready)
	assertLints(t, items)
}

// TestGatePassNeedingJudgementIsNotWouldMerge: a pass whose
// verdict leaves a CRD change for a person to judge is marked ready, but is
// not one Autopilot would have merged.
func TestGatePassNeedingJudgementIsNotWouldMerge(t *testing.T) {
	for name, tc := range map[string]struct {
		judgement bool
		want      string
	}{
		"clean pass":      {false, ledger.WouldMergeYes},
		"needs judgement": {true, ledger.WouldMergeNo},
	} {
		t.Run(name, func(t *testing.T) {
			w, gh, l := bumpPassed(t)
			if tc.judgement {
				d := w.Claim.LaunchID
				l.verdicts[d] = reVerdict(t, l.verdicts[d], func(v *dod.Verdict) {
					for i := range v.Checks {
						if v.Checks[i].ID == dod.CheckCRDDiff {
							v.Checks[i].Findings = append(v.Checks[i].Findings,
								dod.Finding{Signature: "CRD_NEEDS_JUDGEMENT", File: "config/crd/bases/s3.yaml"})
						}
					}
				})
				l.sigs[d] = signFor(t, l.verdicts[d])
			}
			items := ledgerOf(w)
			assert.Empty(t, gate(context.Background(), items, testEnv(gh, l, true)))
			assert.Equal(t, ledger.HumanReview, w.State)
			assert.Equal(t, "MARKED_READY", last(w).Reason)
			assert.Equal(t, tc.want, w.Review.WouldMerge)
			assertLints(t, items)
		})
	}
}

// TestGateEscalatesAnInvalidDodLaunch: a dod request the launcher calls
// invalid (#1233's ErrLaunchInvalid) escalates INVALID_LAUNCH_ARGS at once
// instead of failing the same way every tick until the gate stalls.
func TestGateEscalatesAnInvalidDodLaunch(t *testing.T) {
	w := gating(running(early(item(fieldKey, "config-only", ledger.Queued)), "2026-11-12T07:00:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := &fakeLauncher{launchErr: fmt.Errorf("arg head-sha: %w", ErrLaunchInvalid)}
	e := testEnv(gh, l, true)
	items := ledgerOf(w)
	problems := gate(context.Background(), items, e)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "escalated "+ReasonInvalidLaunchArgs)
	assert.Equal(t, ledger.Escalated, w.State)
	assert.Equal(t, ReasonInvalidLaunchArgs, last(w).Reason)
	assertLints(t, items)
}

// TestLaneBranch: the head branches prow-job.sh and sdk-bump push.
func TestLaneBranch(t *testing.T) {
	f := item(fieldKey, "config-only", ledger.Queued)
	f.Resource, f.FieldPath = "Bucket", "Logging.Prefix"
	r := item("api-change|s3|Widget|new-resource", "new-resource", ledger.Queued)
	r.Resource = "Widget"
	assert.Equal(t, "s3-add-Bucket-Logging.Prefix", laneBranch(f))
	assert.Equal(t, "s3-add-Widget", laneBranch(r))
	assert.Equal(t, "autopilot/s3/sdk-bump", laneBranch(item(bumpKey, "SDK-bump", ledger.Queued)))
	assert.Empty(t, laneBranch(item(fieldKey, "observe-only", ledger.Queued)))

	pr := openPR(f, "ack-agent")
	assert.True(t, prIdentity(f, pr))
	pr.Body = "Work-Item: " + f.KeyHash + "x\n"
	assert.False(t, prIdentity(f, pr), "the whole line must match")
}
