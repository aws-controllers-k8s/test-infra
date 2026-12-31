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
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

// inReview is w in HUMAN_REVIEW on PR 7 after a passing gate at head1.
func inReview(w *ledger.WorkItem, author string) *ledger.WorkItem {
	w = running(early(w), "2026-11-12T07:00:00Z", 1, 3)
	id := w.Claim.LaunchID
	w.Claim = nil
	w.Links.PR = s3PR
	w.State = ledger.HumanReview
	w.History = append(w.History, ledger.Transition{TS: "2026-11-12T08:00:00Z", To: ledger.HumanReview, By: actor, Reason: "MARKED_READY"})
	w.Gate = &ledger.Gate{Source: ledger.GateSourceSDKBump, LaunchID: id, HeadSHA: head1, BaseSHA: base1,
		Verdict: ledger.GatePass, Digest: "sha256:x", Gates: 1, TS: "2026-11-12T08:00:00Z"}
	w.Review = &ledger.Review{Number: 7, Author: author, WouldMerge: ledger.WouldMergeYes, ReadyAt: "2026-11-12T08:00:00Z",
		LastActivity: "2026-11-12T08:00:00Z"}
	return w
}

func readyPR(w *ledger.WorkItem, author string) PR {
	p := openPR(w, author)
	p.Draft = false
	return p
}

func trackEnv(gh *fakeGH, l Launcher) prEnv { return testEnv(gh, l, true) }

func TestTrackMergedPRIsDoneAndUnblocksDependents(t *testing.T) {
	bump := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot")
	field := item(fieldKey, "config-only", ledger.Blocked)
	field.DependsOn = []string{bumpKey}
	field.History = append(field.History, ledger.Transition{TS: t0, To: ledger.Blocked, By: actor, Reason: "DEPENDS_ON x"})
	gh := newFakeGH()
	p := readyPR(bump, "ack-bot")
	p.State, p.Merged, p.MergedAt, p.MergeSHA = "closed", true, "2026-11-12T08:50:00Z", head2
	gh.prs[7] = p
	gh.commits[7] = []PRCommit{{SHA: head1, Author: "ack-bot", Date: "2026-11-12T07:30:00Z"}}
	items := ledgerOf(bump, field)

	assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
	assert.Equal(t, ledger.Done, bump.State)
	assert.Equal(t, []ledger.State{ledger.Merged, ledger.Done}, states(bump)[len(bump.History)-2:])
	assert.Equal(t, "2026-11-12T08:50:00Z", bump.Review.MergedAt)
	assert.Equal(t, head2, bump.Review.MergeSHA)
	assert.Equal(t, ledger.WouldMergeYes, bump.Review.WouldMerge)

	route(items, "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Queued, field.State, "the merged bump unblocks its dependent")
	assertLints(t, items)
}

func TestTrackMergedFreesTheReviewSlot(t *testing.T) {
	p := testPolicy(t)
	var ws []*ledger.WorkItem
	gh := newFakeGH()
	for i := 0; i < p.Budgets.MaxPRsAwaitingReview; i++ {
		w := inReview(item("sdk-bump|svc"+string(rune('a'+i))+"|*|v1", "SDK-bump", ledger.Queued), "ack-bot")
		ws = append(ws, w)
	}
	queued := item("sdk-bump|s3|*|service/s3/v9.0.0", "SDK-bump", ledger.Queued)
	// Band 2 skips the per-class caps (the six runs above were launched
	// today); review backpressure applies to every band.
	queued.PriorityBand = 2
	items := ledgerOf(append(ws, queued)...)
	_, waits := schedule(items, p, now)
	require.Len(t, waits, 1)
	assert.Equal(t, CapReview, waits[0].cap)

	merged := readyPR(ws[0], "ack-bot")
	merged.State, merged.Merged, merged.MergedAt = "closed", true, "2026-11-12T08:50:00Z"
	gh.prs[7] = merged
	// Only the first item's PR is 7 in its repo; the others' repos differ, but
	// the fake serves PR 7 to every repo: all merge.
	trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{}))
	picks, _ := schedule(items, p, now)
	assert.Len(t, picks, 1, "merged PRs no longer count against max_prs_awaiting_review")
}

func TestTrackClosedPRIsEscalated(t *testing.T) {
	w := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot")
	gh := newFakeGH()
	p := readyPR(w, "ack-bot")
	p.State, p.ClosedAt = "closed", "2026-11-12T08:55:00Z"
	gh.prs[7] = p
	items := ledgerOf(w)
	trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{}))
	assert.Equal(t, ledger.Escalated, w.State)
	assert.Equal(t, &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "PR_CLOSED_UNMERGED"}, w.Verdict)
	assert.Equal(t, "2026-11-12T08:55:00Z", w.Review.ClosedAt)
	assertLints(t, items)
}

func TestTrackMergeWhileGatingAbortsTheDodJob(t *testing.T) {
	w := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	gate(context.Background(), ledgerOf(w), testEnv(gh, l, true))
	dod := w.Claim.LaunchID
	p := gh.prs[7]
	p.State, p.Merged, p.MergedAt = "closed", true, "2026-11-12T08:59:00Z"
	gh.prs[7] = p
	trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, l))
	assert.Equal(t, ledger.Done, w.State)
	assert.Equal(t, []string{dod, execID(dod)}, l.aborted, "both gate jobs")
	assert.Nil(t, w.Claim)
	assert.Empty(t, w.Review.WouldMerge, "merged before any gate passed: no verdict to agree with")
}

func TestTrackReviewRoundMovesToFeedbackAndPins(t *testing.T) {
	w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
	gh := newFakeGH()
	gh.prs[7] = readyPR(w, "ack-agent")
	gh.reviews[7] = []PRReview{
		{ID: 1, Author: "alice", State: "APPROVED", SubmittedAt: "2026-11-12T08:10:00Z"},
		{ID: 2, Author: "mallory", State: "CHANGES_REQUESTED", SubmittedAt: "2026-11-12T08:20:00Z"},
		{ID: 3, Author: "alice", State: "CHANGES_REQUESTED", SubmittedAt: "2026-11-12T08:30:00Z"},
	}
	items := ledgerOf(w)
	trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{}))
	assert.Equal(t, ledger.Feedback, w.State)
	assert.Equal(t, "CHANGES_REQUESTED", last(w).Reason)
	assert.Equal(t, 1, w.Review.ReviewRounds, "only team members' non-approval reviews count")
	assert.Equal(t, 1, w.Review.FeedbackRounds)
	assert.Equal(t, int64(3), w.Review.LastReviewID)
	assert.True(t, w.Review.PinnedHumanMerge)
	assert.Equal(t, ledger.WouldMergeNo, w.Review.WouldMerge)
	assertLints(t, items)

	// The same reviews again change nothing.
	n := len(w.History)
	trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{}))
	assert.Len(t, w.History, n)
	assert.Equal(t, 1, w.Review.ReviewRounds)
}

func TestTrackHeadMoveRegates(t *testing.T) {
	w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
	gh := newFakeGH()
	p := readyPR(w, "ack-agent")
	p.HeadSHA = head2
	gh.prs[7] = p
	gh.commits[7] = []PRCommit{
		{SHA: head1, Author: "ack-agent", Date: "2026-11-12T07:30:00Z"},
		{SHA: head2, Author: "alice", Date: "2026-11-12T08:40:00Z"},
	}
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	items := ledgerOf(w)
	trackPRs(context.Background(), items, trackEnv(gh, l))
	assert.Equal(t, ledger.Gating, w.State)
	require.Len(t, l.launched, 2)
	assert.Equal(t, head2, l.launched[0].Args["head-sha"])
	assert.Equal(t, head2, l.launched[1].Args["head-sha"])
	assert.Equal(t, 1, w.Review.HumanCommits)
	assert.True(t, w.Review.PinnedHumanMerge)
	assert.Equal(t, 2, w.Gate.Gates)
	assertLints(t, items)
}

func TestTrackWaitsWhileAddressFeedbackRuns(t *testing.T) {
	w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
	gh := newFakeGH()
	p := readyPR(w, "ack-agent")
	p.HeadSHA = head2
	gh.prs[7] = p
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, feedback: true}
	trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, l))
	assert.Equal(t, ledger.Feedback, w.State)
	assert.Equal(t, "FEEDBACK_RUNNING", last(w).Reason)
	assert.Empty(t, l.launched)
}

func TestTrackStaleRequeuesOnceThenEscalates(t *testing.T) {
	w := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot")
	gh := newFakeGH()
	gh.prs[7] = readyPR(w, "ack-bot")
	e := trackEnv(gh, &fakeLauncher{})
	e.now = now.Add(15 * 24 * time.Hour)
	e.ts = e.now.Format(time.RFC3339)
	items := ledgerOf(w)
	trackPRs(context.Background(), items, e)
	assert.Equal(t, ledger.Queued, w.State)
	assert.Equal(t, []ledger.State{ledger.Stale, ledger.Queued}, states(w)[len(w.History)-2:])
	assert.Equal(t, "RETRY STALE_REQUEUE", last(w).Reason)
	assert.Equal(t, 1, w.Review.StaleRequeues)
	assertLints(t, items)

	// Its next run reuses the PR and passes again; stale a second time.
	w.State = ledger.HumanReview
	w.History = append(w.History, ledger.Transition{TS: e.ts, To: ledger.HumanReview, By: actor})
	e.now = e.now.Add(15 * 24 * time.Hour)
	e.ts = e.now.Format(time.RFC3339)
	trackPRs(context.Background(), items, e)
	assert.Equal(t, ledger.Escalated, w.State)
	assert.Equal(t, "STALE_TWICE", w.Verdict.Reason)
}

func TestTrackStaleAfterReviewEscalates(t *testing.T) {
	w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
	w.Review.PinnedHumanMerge, w.Review.WouldMerge = true, ledger.WouldMergeNo
	gh := newFakeGH()
	gh.prs[7] = readyPR(w, "ack-agent")
	e := trackEnv(gh, &fakeLauncher{})
	e.now = now.Add(15 * 24 * time.Hour)
	e.ts = e.now.Format(time.RFC3339)
	trackPRs(context.Background(), ledgerOf(w), e)
	assert.Equal(t, ledger.Escalated, w.State)
	assert.Equal(t, "STALE_AFTER_REVIEW", w.Verdict.Reason)
}

func TestTrackMarksReadyOnceTheBlockLifts(t *testing.T) {
	w := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot")
	w.Review.ReadyAt = ""
	gh := newFakeGH()
	p := openPR(w, "ack-bot")
	p.Labels = []string{LabelBlockedServerDefault}
	gh.prs[7] = p
	trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, &fakeLauncher{}))
	assert.Empty(t, gh.ready)

	p.Labels = nil
	gh.prs[7] = p
	trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, &fakeLauncher{}))
	assert.Equal(t, []int{7}, gh.ready)
	assert.NotEmpty(t, w.Review.ReadyAt)

	// A person who turns it back into a draft is not overruled.
	p = gh.prs[7]
	p.Draft = true
	gh.prs[7] = p
	gh.drafter[7] = "alice"
	trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, &fakeLauncher{}))
	assert.Equal(t, []int{7}, gh.ready)
}

// TestTrackReReadiesABotDraft: a PR the Dispatcher marked
// ready that a bot turns back into a draft (an sdk-bump refresh, with or
// without its merge block) is marked ready again once nothing blocks it. A
// person's draft is left alone.
func TestTrackReReadiesABotDraft(t *testing.T) {
	for name, tc := range map[string]struct {
		drafter string
		label   bool
		ready   bool
	}{
		"bot, block then lifted": {"ack-bot", true, true},
		"bot, no block":          {"ack-bot", false, true},
		"bot, other case":        {"ACK-Bot", false, true},
		"person":                 {"alice", true, false},
		"nobody":                 {"", false, false},
	} {
		t.Run(name, func(t *testing.T) {
			w := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot") // ReadyAt set
			gh := newFakeGH()
			gh.prs[7] = readyPR(w, "ack-bot")
			items := ledgerOf(w)
			assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
			assert.Zero(t, gh.drafterReads, "a ready PR needs no events")

			p := gh.prs[7]
			p.Draft = true
			gh.drafter[7] = tc.drafter
			if tc.label {
				p.Labels = []string{LabelBlockedServerDefault}
				gh.prs[7] = p
				assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
				assert.Empty(t, gh.ready, "the block holds it draft")
				assert.Zero(t, gh.drafterReads, "no events read while blocked")
				p.Labels = nil
			}
			gh.prs[7] = p
			for i := 0; i < 2; i++ {
				assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
			}
			assert.Equal(t, ledger.HumanReview, w.State)
			if tc.ready {
				assert.Equal(t, []int{7}, gh.ready)
				assert.False(t, gh.prs[7].Draft)
				assert.NotEmpty(t, w.Review.ReadyAt)
			} else {
				assert.Empty(t, gh.ready)
				assert.Equal(t, "2026-11-12T08:00:00Z", w.Review.ReadyAt)
			}
			assertLints(t, items)
		})
	}
}

// TestTrackBotDraftWaitsForTheServerDefaultStatus (#1232 adaptation): sdk-bump
// and the Dispatcher may share a bot login, so a PR that bot turned back into
// a draft for its merge block is marked ready only once the head's
// autopilot/server-default status is success, even with the label gone.
func TestTrackBotDraftWaitsForTheServerDefaultStatus(t *testing.T) {
	w := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot")
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-bot") // a draft again
	gh.drafter[7] = "ack-bot"
	items := ledgerOf(w)
	for _, state := range []string{"failure", "pending", "error"} {
		gh.statuses[head1] = state
		assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
		assert.Empty(t, gh.ready, "the %s status holds it draft", state)
	}
	gh.statusErr = errors.New("statuses: 502")
	problems := trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{}))
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], ContextServerDefault)
	assert.Empty(t, gh.ready, "an unreadable status holds it draft")
	gh.statusErr = nil
	gh.statuses[head1] = "success"
	assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
	assert.Equal(t, []int{7}, gh.ready)
	assertLints(t, items)
}

// TestTrackDraftActorErrorIsAProblem: the PR stays draft.
func TestTrackDraftActorErrorIsAProblem(t *testing.T) {
	w := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot")
	gh := newFakeGH()
	gh.prs[7] = openPR(w, "ack-bot")
	events := failingDrafter{gh}
	e := trackEnv(gh, &fakeLauncher{})
	e.gh = events
	problems := trackPRs(context.Background(), ledgerOf(w), e)
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "last draft actor")
	assert.Empty(t, gh.ready)
	assert.NotEmpty(t, w.Review.ReadyAt)
}

// failingDrafter fails LastDraftActor only.
type failingDrafter struct{ *fakeGH }

func (failingDrafter) LastDraftActor(context.Context, string, int) (string, error) {
	return "", errors.New("events: 502")
}

func TestTrackReadsOnlyLinkedPRs(t *testing.T) {
	w := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot")
	w.Links.PR = "https://github.com/someone/else/pull/7"
	w.Review = nil
	items := ledgerOf(w)
	trackPRs(context.Background(), items, trackEnv(newFakeGH(), &fakeLauncher{}))
	assert.Equal(t, ledger.Escalated, w.State)
	assert.Equal(t, "INVALID_PR_LINK", w.Verdict.Reason)
}

// TestTrackMarksReadyAgainAfterANewGate: ReadyAt holds
// only within one gate pass. A PR marked ready, back to draft while a new
// head re-gates, is marked ready again when that head passes.
func TestTrackMarksReadyAgainAfterANewGate(t *testing.T) {
	w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
	gh := newFakeGH()
	gh.trees[head2] = tree1
	p := openPR(w, "ack-agent")
	p.HeadSHA = head2
	gh.prs[7] = p
	gh.commits[7] = []PRCommit{
		{SHA: head1, Author: "ack-agent", Date: "2026-11-12T07:30:00Z"},
		{SHA: head2, Author: "ack-agent", Date: "2026-11-12T08:40:00Z"},
	}
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	e := trackEnv(gh, l)
	items := ledgerOf(w)
	trackPRs(context.Background(), items, e)
	require.Equal(t, ledger.Gating, w.State)
	id := w.Claim.LaunchID
	passGateJobs(t, l, w)
	l.verdicts[id] = reVerdict(t, l.verdicts[id], func(v *dod.Verdict) {
		v.Subject.HeadSHA, v.DelegatedRef = head2, execID(id)+"@"+head2
	})
	l.sigs[id] = signFor(t, l.verdicts[id])
	assert.Empty(t, gate(context.Background(), items, e))
	assert.Equal(t, ledger.HumanReview, w.State)
	assert.Equal(t, "MARKED_READY", last(w).Reason)
	assert.Equal(t, []int{7}, gh.ready)
	assertLints(t, items)
}

// TestTrackHeadMoveTurnsAReadyPRBackToDraft: a PR the
// Dispatcher marked ready goes back to draft while its new head re-gates, on
// both head-move paths; a MarkDraft error is a problem, and the item moves
// anyway.
func TestTrackHeadMoveTurnsAReadyPRBackToDraft(t *testing.T) {
	for name, tc := range map[string]struct {
		feedback bool
		draftErr error
		state    ledger.State
	}{
		"re-gate":          {false, nil, ledger.Gating},
		"feedback running": {true, nil, ledger.Feedback},
		"draft fails":      {false, errors.New("graphql: forbidden"), ledger.Gating},
	} {
		t.Run(name, func(t *testing.T) {
			w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
			gh := newFakeGH()
			gh.draftErr = tc.draftErr
			p := readyPR(w, "ack-agent")
			p.HeadSHA = head2
			gh.prs[7] = p
			l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, feedback: tc.feedback}
			problems := trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, l))
			assert.Equal(t, tc.state, w.State)
			assert.Empty(t, w.Review.ReadyAt)
			if tc.draftErr != nil {
				require.Len(t, problems, 1)
				assert.Contains(t, problems[0], "forbidden")
				return
			}
			assert.Empty(t, problems)
			assert.Equal(t, []int{7}, gh.drafted)
		})
	}

	// Writes off, or a PR a person marked ready (no ReadyAt): left alone.
	w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
	w.Review.ReadyAt = ""
	gh := newFakeGH()
	p := readyPR(w, "ack-agent")
	p.HeadSHA = head2
	gh.prs[7] = p
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, l))
	assert.Empty(t, gh.drafted)
}

// TestTrackBotPushRegatesWithoutPinning: only human
// commits or team reviews pin a PR; the bot's own push re-gates it as is.
func TestTrackBotPushRegatesWithoutPinning(t *testing.T) {
	w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
	gh := newFakeGH()
	p := readyPR(w, "ack-agent")
	p.HeadSHA = head2
	gh.prs[7] = p
	gh.commits[7] = []PRCommit{
		{SHA: head1, Author: "ack-agent", Date: "2026-11-12T07:30:00Z"},
		{SHA: head2, Author: "ack-bot", Date: "2026-11-12T08:40:00Z"},
	}
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	items := ledgerOf(w)
	trackPRs(context.Background(), items, trackEnv(gh, l))
	assert.Equal(t, ledger.Gating, w.State)
	require.Len(t, l.launched, 2)
	assert.False(t, w.Review.PinnedHumanMerge)
	assert.Equal(t, ledger.WouldMergeYes, w.Review.WouldMerge)
	assertLints(t, items)
}

// TestTrackReviewDuringGatingIsCountedInReview: a change
// request that arrives while the item gates is not consumed then; it moves
// the item to FEEDBACK once it is in HUMAN_REVIEW.
func TestTrackReviewDuringGatingIsCountedInReview(t *testing.T) {
	w, gh, l := bumpPassed(t)
	gh.reviews[7] = []PRReview{{ID: 5, Author: "alice", State: "CHANGES_REQUESTED", SubmittedAt: "2026-11-12T08:50:00Z"}}
	items := ledgerOf(w)
	e := trackEnv(gh, l)
	assert.Empty(t, trackPRs(context.Background(), items, e))
	assert.Equal(t, ledger.Gating, w.State)
	assert.Zero(t, w.Review.LastReviewID, "gate owns the item: the review waits")

	assert.Empty(t, gate(context.Background(), items, e))
	require.Equal(t, ledger.HumanReview, w.State)
	assert.Empty(t, trackPRs(context.Background(), items, e))
	assert.Equal(t, ledger.Feedback, w.State)
	assert.Equal(t, "CHANGES_REQUESTED", last(w).Reason)
	assert.Equal(t, 1, w.Review.ReviewRounds)
	assertLints(t, items)
}

// TestTrackParkedItemsPR: the PR of a QUEUED or BLOCKED
// item that already had a tracked PR (a retry or a STALE requeue) is still
// followed, but only for a merge or a close.
func TestTrackParkedItemsPR(t *testing.T) {
	for _, st := range []ledger.State{ledger.Queued, ledger.Blocked} {
		parked := func() *ledger.WorkItem {
			w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
			w.State = st
			w.History = append(w.History, ledger.Transition{TS: "2026-11-12T08:30:00Z", To: st, By: actor, Reason: "RETRY STALE_REQUEUE"})
			return w
		}
		t.Run(string(st), func(t *testing.T) {
			w := parked()
			gh := newFakeGH()
			p := readyPR(w, "ack-agent")
			p.State, p.Merged, p.MergedAt, p.MergeSHA = "closed", true, "2026-11-12T08:50:00Z", head2
			gh.prs[7] = p
			items := ledgerOf(w)
			assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
			assert.Equal(t, ledger.Done, w.State)
			assert.Equal(t, "2026-11-12T08:50:00Z", w.Review.MergedAt)
			assertLints(t, items)

			w = parked()
			p.Merged, p.MergedAt, p.MergeSHA, p.ClosedAt = false, "", "", "2026-11-12T08:55:00Z"
			gh.prs[7] = p
			items = ledgerOf(w)
			assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
			assert.Equal(t, ledger.Escalated, w.State)
			assert.Equal(t, &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "PR_CLOSED_UNMERGED"}, w.Verdict)
			assertLints(t, items)

			// Open, with a new head and a change request: nothing else.
			w = parked()
			p = readyPR(w, "ack-agent")
			p.HeadSHA = head2
			gh.prs[7] = p
			gh.reviews[7] = []PRReview{{ID: 9, Author: "alice", State: "CHANGES_REQUESTED", SubmittedAt: "2026-11-12T08:50:00Z"}}
			l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}}
			before := *w.Review
			assert.Empty(t, trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, l)))
			assert.Equal(t, st, w.State)
			assert.Empty(t, l.launched)
			assert.Equal(t, before, *w.Review)

			// No Review: never tracked.
			w = parked()
			w.Review = nil
			p.State = "closed"
			gh.prs[7] = p
			trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, l))
			assert.Equal(t, st, w.State)
		})
	}
}

// TestTrackIgnoresFutureCommitDates: the committer date
// is the author's to set; one in the future does not keep a PR from STALE.
func TestTrackIgnoresFutureCommitDates(t *testing.T) {
	w := inReview(item(bumpKey, "SDK-bump", ledger.Queued), "ack-bot")
	gh := newFakeGH()
	gh.prs[7] = readyPR(w, "ack-bot")
	gh.commits[7] = []PRCommit{{SHA: head1, Author: "ack-bot", Date: "2030-01-01T00:00:00Z"}}
	e := trackEnv(gh, &fakeLauncher{})
	trackPRs(context.Background(), ledgerOf(w), e)
	assert.Equal(t, "2026-11-12T08:00:00Z", w.Review.LastActivity)

	e.now = now.Add(15 * 24 * time.Hour)
	e.ts = e.now.Format(time.RFC3339)
	trackPRs(context.Background(), ledgerOf(w), e)
	assert.Contains(t, states(w), ledger.Stale)
}

// TestTrackEscalatedItemsPR: a person may still merge or close
// the PR of an ESCALATED item. A merge is MERGED -> DONE; a close only
// records ClosedAt (no second escalation), and the PR is not read again.
func TestTrackEscalatedItemsPR(t *testing.T) {
	escalated := func() *ledger.WorkItem {
		w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
		finish(w, ledger.Escalated, "2026-11-12T08:30:00Z", "STALE_TWICE", &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "STALE_TWICE"})
		return w
	}
	w := escalated()
	gh := newFakeGH()
	p := readyPR(w, "ack-agent")
	p.State, p.Merged, p.MergedAt, p.MergeSHA = "closed", true, "2026-11-12T08:50:00Z", head2
	gh.prs[7] = p
	items := ledgerOf(w)
	assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
	assert.Equal(t, ledger.Done, w.State)
	assert.Equal(t, "2026-11-12T08:50:00Z", w.Review.MergedAt)
	assert.Nil(t, w.Verdict, "the old escalation's verdict is dropped")
	assertLints(t, items)

	w = escalated()
	p.Merged, p.MergedAt, p.MergeSHA, p.ClosedAt = false, "", "", "2026-11-12T08:55:00Z"
	gh.prs[7] = p
	items = ledgerOf(w)
	n := len(w.History)
	assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})))
	assert.Equal(t, ledger.Escalated, w.State)
	assert.Equal(t, "2026-11-12T08:55:00Z", w.Review.ClosedAt)
	assert.Len(t, w.History, n, "no second escalation")
	assert.Equal(t, "STALE_TWICE", w.Verdict.Reason)
	assertLints(t, items)

	gh.err = errors.New("must not be read")
	assert.Empty(t, trackPRs(context.Background(), items, trackEnv(gh, &fakeLauncher{})), "a recorded close is not read again")

	// Still open: nothing changes.
	w = escalated()
	gh.err = nil
	gh.prs[7] = readyPR(w, "ack-agent")
	assert.Empty(t, trackPRs(context.Background(), ledgerOf(w), trackEnv(gh, &fakeLauncher{})))
	assert.Equal(t, ledger.Escalated, w.State)
	assert.Empty(t, w.Review.ClosedAt)
}

// TestTrackFeedbackWithNoPushReturnsToReview: an
// address-feedback job that finished after the item entered FEEDBACK and
// pushed nothing (the head did not move) sends it back to HUMAN_REVIEW. One
// still running, or one that finished before, leaves it in FEEDBACK.
func TestTrackFeedbackWithNoPushReturnsToReview(t *testing.T) {
	for name, tc := range map[string]struct {
		active bool
		done   time.Duration // after the move into FEEDBACK; 0 = none
		want   ledger.State
	}{
		"finished, no push": {false, time.Hour, ledger.HumanReview},
		"still running":     {true, time.Hour, ledger.Feedback},
		"finished before":   {false, -time.Hour, ledger.Feedback},
		"no job":            {false, 0, ledger.Feedback},
	} {
		t.Run(name, func(t *testing.T) {
			w := inReview(item(fieldKey, "config-only", ledger.Queued), "ack-agent")
			gh := newFakeGH()
			gh.prs[7] = readyPR(w, "ack-agent")
			gh.reviews[7] = []PRReview{{ID: 3, Author: "alice", State: "CHANGES_REQUESTED", SubmittedAt: "2026-11-12T08:30:00Z"}}
			l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}}
			items := ledgerOf(w)
			e := trackEnv(gh, l)
			assert.Empty(t, trackPRs(context.Background(), items, e))
			require.Equal(t, ledger.Feedback, w.State)

			l.feedback = tc.active
			if tc.done != 0 {
				l.feedbackDone = e.now.Add(tc.done)
			}
			e = trackEnv(gh, l)
			e.now = e.now.Add(2 * time.Hour)
			e.ts = e.now.UTC().Format(time.RFC3339)
			assert.Empty(t, trackPRs(context.Background(), items, e))
			assert.Equal(t, tc.want, w.State)
			if tc.want == ledger.HumanReview {
				assert.Equal(t, "FEEDBACK_NO_PUSH", last(w).Reason)
			}
			assertLints(t, items)
		})
	}
}
