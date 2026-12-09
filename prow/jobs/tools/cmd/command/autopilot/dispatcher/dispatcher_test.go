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
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

func marshalAll(t *testing.T, items map[string]*ledger.WorkItem) map[string]string {
	out := map[string]string{}
	for k, w := range items {
		b, err := ledger.Marshal(w)
		require.NoError(t, err)
		out[k] = string(b)
	}
	return out
}

func TestTickShadowChangesNoItemForLaunch(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Detected)
	field := item(fieldKey, "config-only", ledger.Detected)
	items := ledgerOf(bump, field)
	p := testPolicy(t)
	l := &ShadowLauncher{}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: l}, items)

	assert.Empty(t, res.Problems)
	assert.Equal(t, map[string]int{HoldAwaitingTriage: 1}, res.Held)
	require.Len(t, res.Launched, 1)
	assert.Equal(t, Launch{Key: bumpKey, KeyHash: bump.KeyHash, Workflow: "sdk-bump", LaunchID: launchID(bump, 1), Shadow: true}, res.Launched[0])
	assert.Equal(t, ledger.Queued, bump.State, "shadow launch leaves it QUEUED")
	assert.Nil(t, bump.Claim)
	assert.False(t, bump.EverDispatched())
	require.Len(t, l.Requests, 1)
	assert.Equal(t, p.Budgets.JobTimeout(), l.Requests[0].Timeout)

	before := marshalAll(t, items)
	again := Tick(context.Background(), Config{Now: now.Add(30 * time.Minute), Policy: &p, Launcher: &ShadowLauncher{}}, items)
	assert.Equal(t, before, marshalAll(t, items), "a second shadow tick changes nothing")
	assert.Len(t, again.Launched, 1)
}

func TestTickRealLaunchClaims(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Queued)
	items := ledgerOf(bump)
	p := testPolicy(t)
	f := &fakeLauncher{}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, items)
	require.Len(t, res.Launched, 1)
	assert.False(t, res.Launched[0].Shadow)
	assert.Equal(t, ledger.Running, bump.State)
	assert.Equal(t, &ledger.Attempts{Runs: 1, MaxRuns: 3}, bump.Attempts)
	assert.Equal(t, &ledger.Claim{LaunchID: launchID(bump, 1), Workflow: "sdk-bump",
		TS: "2026-11-12T09:00:00Z", Deadline: "2026-11-12T14:00:00Z"}, bump.Claim)
	assert.Equal(t, []string{launchID(bump, 1)}, bump.Links.ProwJobs)

	root := t.TempDir()
	require.NoError(t, ledger.Save(root, items))
	assert.Empty(t, ledger.Lint(root))

	// The run fails; the next tick requeues it and launches run 2.
	f.statuses = map[string]Status{launchID(bump, 1): *finished("failed", "BUILD_FAILED", "")}
	res = Tick(context.Background(), Config{Now: now.Add(30 * time.Minute), Policy: &p, Launcher: f}, items)
	require.Len(t, res.Launched, 1)
	assert.Equal(t, launchID(bump, 2), res.Launched[0].LaunchID)
	assert.Equal(t, 2, bump.Attempts.Runs)
}

func TestTickLaunchErrorLeavesQueued(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Queued)
	p := testPolicy(t)
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: &fakeLauncher{launchErr: errors.New("denied")}}, ledgerOf(bump))
	assert.Empty(t, res.Launched)
	require.Len(t, res.Problems, 1)
	assert.Contains(t, res.Problems[0], "denied")
	assert.Equal(t, ledger.Queued, bump.State)
}

// TestTickEscalatesInvalidLaunchArgs: a request the launcher can never accept
// escalates its item at once and frees its slot, so the next config-only item
// launches in the same tick; any other launch error leaves the item QUEUED.
func TestTickEscalatesInvalidLaunchArgs(t *testing.T) {
	a := item("api-change|s3|Bucket|spec:A|needs-config", "config-only", ledger.Queued)
	b := item("api-change|iam|Role|spec:A|needs-config", "config-only", ledger.Queued)
	c := item("api-change|rds|DBInstance|spec:A|needs-config", "config-only", ledger.Queued)
	d := item("api-change|eks|Cluster|spec:A|needs-config", "config-only", ledger.Queued)
	for i, w := range []*ledger.WorkItem{a, b, c, d} {
		// Launch order a, b, c, d.
		w.History[0].TS = now.Add(time.Duration(i-10) * time.Minute).UTC().Format(time.RFC3339)
	}
	items := ledgerOf(a, b, c, d)
	p := testPolicy(t)
	p.Budgets.MaxConcurrentLLMRuns = 5
	f := &fakeLauncher{launchErrFor: map[string]error{
		launchID(a, 1): fmt.Errorf("add-field: arg %q has a value of the wrong shape: %w", "field", ErrLaunchInvalid),
		launchID(b, 1): fmt.Errorf("add-field: %w", ErrLaunchInvalid),
		launchID(c, 1): errors.New("connection refused"),
	}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, items)

	for _, w := range []*ledger.WorkItem{a, b} {
		assert.Equal(t, ledger.Escalated, w.State, w.Key)
		assert.Equal(t, ReasonInvalidLaunchArgs, last(w).Reason)
		assert.Equal(t, &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: ReasonInvalidLaunchArgs}, w.Verdict)
		assert.Nil(t, w.Claim)
	}
	assert.Equal(t, ledger.Queued, c.State, "a transient error is retried next tick")
	require.Len(t, res.Launched, 1, "c keeps its slot this tick; d takes the other")
	assert.Equal(t, launchID(d, 1), res.Launched[0].LaunchID)
	assert.Equal(t, ledger.Running, d.State)
	require.Len(t, res.Problems, 3)
	assert.Contains(t, res.Problems[0], "escalated INVALID_LAUNCH_ARGS")
	assert.Contains(t, res.Problems[2], "connection refused")
	assertLints(t, items)

	// A shadow launcher never escalates.
	e := item(fieldKey, "config-only", ledger.Queued)
	Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: &ShadowLauncher{}, DryRun: true}, ledgerOf(e))
	assert.Equal(t, ledger.Queued, e.State)
}

func TestTickWithoutPolicyRoutesOnly(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Detected)
	res := Tick(context.Background(), Config{Now: now, PolicyErr: errors.New("no policy/autopilot.yaml")}, ledgerOf(bump))
	assert.Equal(t, ledger.Queued, bump.State)
	assert.Empty(t, res.Launched)
	require.Len(t, res.Problems, 1)
	assert.Contains(t, res.Problems[0], "no policy/autopilot.yaml")
}

func TestTickReportsWaiting(t *testing.T) {
	bump := item("sdk-bump|sqs|*|v1", "SDK-bump", ledger.Queued)
	p := testPolicy(t)
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: &ShadowLauncher{}}, ledgerOf(bump))
	assert.Equal(t, []Wait{{Key: bump.Key, KeyHash: bump.KeyHash, Cap: CapServiceNotEnabled}}, res.Waiting)
}

func TestTickNilPolicyLeavesRunningItemUntouched(t *testing.T) {
	w := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	claim, hist := *w.Claim, len(w.History)
	res := Tick(context.Background(), Config{Now: now}, ledgerOf(w))
	assert.Equal(t, ledger.Running, w.State)
	assert.Equal(t, claim, *w.Claim)
	assert.Len(t, w.History, hist)
	require.Len(t, res.Problems, 1)
	assert.Contains(t, res.Problems[0], "policy or launcher unavailable")
	assert.NotContains(t, res.Problems[0], "<nil>")
}

func TestTickNilLauncherRoutesOnly(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Detected)
	p := testPolicy(t)
	res := Tick(context.Background(), Config{Now: now, Policy: &p}, ledgerOf(bump))
	assert.Equal(t, ledger.Queued, bump.State)
	assert.Empty(t, res.Launched)
	require.Len(t, res.Problems, 1)
	assert.Contains(t, res.Problems[0], "policy or launcher unavailable")
}

func TestTickLaunchesInScheduleOrder(t *testing.T) {
	iam := item("sdk-bump|iam|*|v1", "SDK-bump", ledger.Queued)
	iam.PriorityBand = 3
	s3 := item("sdk-bump|s3|*|v1", "SDK-bump", ledger.Queued)
	s3.PriorityBand = 1
	sqs := item("sdk-bump|sqs|*|v1", "SDK-bump", ledger.Queued)
	sns := item("sdk-bump|sns|*|v1", "SDK-bump", ledger.Queued)
	p := testPolicy(t)
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: &ShadowLauncher{}}, ledgerOf(iam, s3, sqs, sns))
	require.Len(t, res.Launched, 2)
	assert.Equal(t, []string{s3.Key, iam.Key}, []string{res.Launched[0].Key, res.Launched[1].Key})
	assert.Equal(t, []Wait{
		{Key: sns.Key, KeyHash: sns.KeyHash, Cap: CapServiceNotEnabled},
		{Key: sqs.Key, KeyHash: sqs.KeyHash, Cap: CapServiceNotEnabled},
	}, res.Waiting)
}

func TestTickReconcileStatusErrorSurfaces(t *testing.T) {
	w := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	p := testPolicy(t)
	f := &fakeLauncher{statusErr: map[string]error{w.Claim.LaunchID: errors.New("api down")}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, ledgerOf(w))
	require.Len(t, res.Problems, 1)
	assert.Contains(t, res.Problems[0], "api down")
	assert.Equal(t, ledger.Running, w.State)
}

func TestTickDryRunNeverLaunches(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Queued)
	p := testPolicy(t)
	f := &fakeLauncher{}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f, DryRun: true}, ledgerOf(bump))
	assert.Empty(t, f.launched)
	require.Len(t, res.Launched, 1)
	assert.True(t, res.Launched[0].Shadow)
	assert.Equal(t, ledger.Queued, bump.State)
}

func TestTickInfraFailureNotRelaunchedUntilBackoff(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Queued)
	items := ledgerOf(bump)
	p := testPolicy(t)
	f := &fakeLauncher{}
	require.Len(t, Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, items).Launched, 1)

	// The job errors (no verdict): the same tick requeues it but does not
	// relaunch it, and says why.
	f.statuses = map[string]Status{launchID(bump, 1): {Phase: PhaseFinished}}
	at := now.Add(30 * time.Minute)
	res := Tick(context.Background(), Config{Now: at, Policy: &p, Launcher: f}, items)
	assert.Empty(t, res.Launched)
	assert.Equal(t, []Wait{{Key: bumpKey, KeyHash: bump.KeyHash, Cap: CapRetryBackoff, Until: "2026-11-12T10:30:00Z"}}, res.Waiting)
	assert.Equal(t, ledger.Queued, bump.State)

	// An hour later run 2 starts, and the claim clears the not-before time.
	res = Tick(context.Background(), Config{Now: at.Add(time.Hour), Policy: &p, Launcher: f}, items)
	require.Len(t, res.Launched, 1)
	assert.Equal(t, launchID(bump, 2), res.Launched[0].LaunchID)
	assert.Empty(t, bump.NotBefore)
	root := t.TempDir()
	require.NoError(t, ledger.Save(root, items))
	assert.Empty(t, ledger.Lint(root))
}

func TestTickDailyCapHoldsAcrossTicks(t *testing.T) {
	// Seven bumps in seven repos; max_sdk_bump_launches_per_day is 5. Each
	// run finishes by the next tick, so only the rolling 24h cap limits them.
	items := map[string]*ledger.WorkItem{}
	for _, svc := range []string{"s3", "iam", "rds", "ec2", "eks", "sns", "sqs"} {
		w := item("sdk-bump|"+svc+"|*|service/"+svc+"/v1.2.0", "SDK-bump", ledger.Queued)
		items[w.Key] = w
	}
	p := testPolicy(t)
	p.Switches.Services = append(p.Switches.Services, "sns", "sqs")
	p.Budgets.ExpensiveServices = nil
	f := &fakeLauncher{statuses: map[string]Status{}}
	tick := func(at time.Time) Result {
		res := Tick(context.Background(), Config{Now: at, Policy: &p, Launcher: f}, items)
		for _, l := range res.Launched {
			f.statuses[l.LaunchID] = *finished("completed_no_change", "ALREADY_AT_TARGET", "")
		}
		root := t.TempDir()
		require.NoError(t, ledger.Save(root, items))
		require.Empty(t, ledger.Lint(root))
		return res
	}
	launched := 0
	for i, at := range []time.Time{now, now.Add(30 * time.Minute), now.Add(12 * time.Hour), now.Add(23*time.Hour + 59*time.Minute)} {
		res := tick(at)
		launched += len(res.Launched)
		assert.Equal(t, 5, launched, "tick %d", i)
		if i > 0 {
			require.Len(t, res.Waiting, 2, "tick %d", i)
			assert.Equal(t, CapSDKBumpDaily, res.Waiting[0].Cap)
		}
	}
	// A day after the first launches the last two start.
	res := tick(now.Add(24*time.Hour + time.Minute))
	assert.Len(t, res.Launched, 2)
	assert.Len(t, f.launched, 7)
}

func TestTickDryRunNeverLaunchesOrAborts(t *testing.T) {
	overdue := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T02:00:00Z", 1, 3)
	q := item("sdk-bump|iam|*|v1", "SDK-bump", ledger.Queued)
	f := &fakeLauncher{statuses: map[string]Status{overdue.Claim.LaunchID: {Phase: PhaseRunning}}}
	p := testPolicy(t)
	res := Tick(context.Background(), Config{Now: now.Add(2 * time.Hour), Policy: &p, Launcher: f, DryRun: true}, ledgerOf(overdue, q))
	assert.Empty(t, f.launched)
	assert.Empty(t, f.aborted)
	require.Len(t, res.Launched, 1)
	assert.True(t, res.Launched[0].Shadow)
	assert.Equal(t, ledger.Escalated, overdue.State, "the dry run still shows what reconcile would do")
}

func TestTickAbortInflight(t *testing.T) {
	r := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	q := item("sdk-bump|iam|*|v1", "SDK-bump", ledger.Queued)
	p := testPolicy(t)
	p.Switches.AbortInflight = true
	id := r.Claim.LaunchID
	f := &fakeLauncher{statuses: map[string]Status{id: {Phase: PhaseRunning}}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, ledgerOf(r, q))
	assert.Equal(t, []string{id}, f.aborted)
	assert.Equal(t, ledger.Escalated, r.State)
	assert.Equal(t, &ledger.Verdict{Outcome: "needs_human", Reason: "ABORTED_BY_POLICY"}, r.Verdict)
	assert.Empty(t, res.Launched)
	assert.Equal(t, []Wait{{Key: q.Key, KeyHash: q.KeyHash, Cap: CapAborting}}, res.Waiting)
	assertLints(t, ledgerOf(r, q))

	// The shadow launcher aborts nothing and changes no item.
	r2 := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	res = Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: &ShadowLauncher{}}, ledgerOf(r2))
	assert.Equal(t, ledger.Running, r2.State)
	assert.Contains(t, res.Problems, "abort_inflight: 1 run(s) in flight; this launcher aborts nothing")
}

func TestTickOrphansCountAndAdoptionIsNotAnOrphan(t *testing.T) {
	a := item("api-change|s3|Bucket|spec:A|needs-config", "config-only", ledger.Queued)
	b := item("api-change|iam|Role|spec:A|needs-config", "config-only", ledger.Queued)
	p := testPolicy(t)
	f := inventoryLauncher{&fakeLauncher{active: []ActiveJob{
		// a's next launch: a lost ledger push. Launch adopts it.
		{LaunchID: launchID(a, 1), Workflow: "add-field", Service: "s3"},
		{LaunchID: "autopilot-1111111111111111-g1-r1", Workflow: "add-field", Service: "rds"},
		{LaunchID: "autopilot-2222222222222222-g1-f0123abcd", Workflow: "sdk-bump", Service: "eks", Refresh: true},
	}}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, ledgerOf(a, b))
	assert.Contains(t, res.Problems, "orphan run autopilot-1111111111111111-g1-r1 (add-field) is in flight and no item claims it; it counts against the caps")
	require.Len(t, res.Launched, 1, "the orphan takes one of the two LLM slots")
	assert.Equal(t, launchID(a, 1), res.Launched[0].LaunchID)
	assert.Equal(t, []Wait{{Key: b.Key, KeyHash: b.KeyHash, Cap: CapLLM}}, res.Waiting)

	f.activeErr = errors.New("forbidden")
	res = Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, ledgerOf(item("sdk-bump|eks|*|v1", "SDK-bump", ledger.Queued)))
	assert.Empty(t, res.Launched)
	assert.Contains(t, res.Problems, "inventory: forbidden; nothing launched")
}

func TestTickRefreshesBumpWhenDependentsChange(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.HumanReview)
	bump.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/9"
	dep := serverDefaultDep(fieldKey, bumpKey)
	items := ledgerOf(bump, dep)
	p := testPolicy(t)
	f := &fakeLauncher{}

	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, items)
	require.Len(t, f.launched, 1)
	first := f.launched[0]
	assert.Equal(t, "sdk-bump", first.Workflow)
	assert.Equal(t, "refresh", first.Args["mode"])
	assert.Equal(t, bump.KeyHash, first.Args["work-item"])
	assert.Regexp(t, `^autopilot-[0-9a-f]{16}-g1-f[0-9a-f]{8}$`, first.LaunchID)
	assert.Contains(t, bump.Links.ProwJobs, first.LaunchID)
	assert.Equal(t, ledger.HumanReview, bump.State, "a refresh takes no claim")
	assert.Nil(t, bump.Attempts)
	require.Len(t, res.Launched, 1)
	assertLints(t, items)

	// Same states: no second refresh.
	Tick(context.Background(), Config{Now: now.Add(30 * time.Minute), Policy: &p, Launcher: f}, items)
	assert.Len(t, f.launched, 1)

	// The dependent is decided (wontfix): one new refresh.
	dep.State = ledger.WontFix
	dep.History = append(dep.History, ledger.Transition{TS: "2026-11-12T10:00:00Z", To: ledger.WontFix, By: "issuefinder"})
	Tick(context.Background(), Config{Now: now.Add(time.Hour), Policy: &p, Launcher: f}, items)
	require.Len(t, f.launched, 2)
	assert.NotEqual(t, first.LaunchID, f.launched[1].LaunchID)
}

// TestTickRefreshFollowsTheServerDefaultMark: a bump's dependents are the
// items with the server-default mark, whatever their detector work.
func TestTickRefreshFollowsTheServerDefaultMark(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.HumanReview)
	bump.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/9"
	marked := serverDefaultDep(fieldKey, bumpKey)
	marked.DetectorWork = "create-only"
	unmarked := item("api-change|s3|Bucket|spec:Other|needs-config", "config-only", ledger.Blocked)
	unmarked.GapClass, unmarked.DetectorWork, unmarked.DependsOn = "needs-config", "not-generated", []string{bumpKey}
	items := ledgerOf(bump, marked, unmarked)
	p := testPolicy(t)
	f := &fakeLauncher{}
	Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, items)
	require.Len(t, f.launched, 1)
	assertLints(t, items)

	// Only the marked item's state is in the refresh id.
	unmarked.State = ledger.WontFix
	unmarked.History = append(unmarked.History, ledger.Transition{TS: "2026-11-12T10:00:00Z", To: ledger.WontFix, By: "issuefinder"})
	Tick(context.Background(), Config{Now: now.Add(time.Hour), Policy: &p, Launcher: f}, items)
	assert.Len(t, f.launched, 1)

	// Without the mark its state changes launch nothing either.
	marked.ServerDefault = false
	marked.State = ledger.WontFix
	marked.History = append(marked.History, ledger.Transition{TS: "2026-11-12T11:00:00Z", To: ledger.WontFix, By: "issuefinder"})
	Tick(context.Background(), Config{Now: now.Add(2 * time.Hour), Policy: &p, Launcher: f}, items)
	assert.Len(t, f.launched, 1, "no marked dependents: no refresh")
	assertLints(t, items)
}

// TestTickSkipsRefreshInFlight: while a bump's refresh is still running, a
// dependent state change launches nothing. The first tick after it ends
// launches one refresh, for the states then.
func TestTickSkipsRefreshInFlight(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.HumanReview)
	bump.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/9"
	dep := serverDefaultDep(fieldKey, bumpKey)
	dep2 := serverDefaultDep("api-change|s3|Bucket|spec:Other|needs-config", bumpKey)
	items := ledgerOf(bump, dep, dep2)
	p := testPolicy(t)
	f := &fakeLauncher{}
	inv := inventoryLauncher{f}

	Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: inv}, items)
	require.Len(t, f.launched, 1)
	f.active = []ActiveJob{{LaunchID: f.launched[0].LaunchID, Workflow: "sdk-bump", Service: "s3", Refresh: true}}

	// Two state changes while the first refresh runs: nothing launched.
	dep.State = ledger.WontFix
	dep.History = append(dep.History, ledger.Transition{TS: "2026-11-12T09:10:00Z", To: ledger.WontFix, By: "issuefinder"})
	res := Tick(context.Background(), Config{Now: now.Add(10 * time.Minute), Policy: &p, Launcher: inv}, items)
	dep2.State = ledger.WontFix
	dep2.History = append(dep2.History, ledger.Transition{TS: "2026-11-12T09:20:00Z", To: ledger.WontFix, By: "issuefinder"})
	Tick(context.Background(), Config{Now: now.Add(20 * time.Minute), Policy: &p, Launcher: inv}, items)
	assert.Len(t, f.launched, 1)
	assert.Empty(t, res.Problems, "an in-flight refresh is not an orphan")

	// The refresh ended: one launch, for the latest states.
	f.active = nil
	Tick(context.Background(), Config{Now: now.Add(30 * time.Minute), Policy: &p, Launcher: inv}, items)
	require.Len(t, f.launched, 2)
	assert.Equal(t, refreshID(bump, []*ledger.WorkItem{dep, dep2}, 0), f.launched[1].LaunchID)
	assert.Len(t, bump.Links.ProwJobs, 2)
	assertLints(t, items)
}

// TestTickRetriesAFailedRefresh: a refresh that failed, errored or was
// aborted is retried for the same states, twice; then each tick reports a
// problem and launches nothing. A succeeded or gone refresh is not retried.
func TestTickRetriesAFailedRefresh(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.HumanReview)
	bump.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/9"
	dep := serverDefaultDep(fieldKey, bumpKey)
	items := ledgerOf(bump, dep)
	p := testPolicy(t)
	f := &fakeLauncher{statuses: map[string]Status{}}
	tick := func(n int) Result {
		return Tick(context.Background(), Config{Now: now.Add(time.Duration(n) * 30 * time.Minute), Policy: &p, Launcher: f}, items)
	}

	tick(0)
	require.Len(t, f.launched, 1)
	ids := []string{f.launched[0].LaunchID}
	for i, job := range []JobState{JobFailed, JobErrored} {
		f.statuses[ids[i]] = Status{Phase: PhaseFinished, Job: job}
		tick(i + 1)
		require.Len(t, f.launched, i+2, job)
		next := f.launched[i+1]
		assert.Equal(t, refreshID(bump, []*ledger.WorkItem{dep}, i+1), next.LaunchID)
		assert.Regexp(t, `^autopilot-[0-9a-f]{16}-g1-f[0-9a-f]{8}$`, next.LaunchID, "the shape the policy allows")
		assert.Equal(t, "refresh", next.Args["mode"])
		ids = append(ids, next.LaunchID)
	}
	assert.Equal(t, ids, bump.Links.ProwJobs)

	f.statuses[ids[2]] = Status{Phase: PhaseFinished, Job: JobAborted}
	res := tick(3)
	assert.Len(t, f.launched, 3, "retries used up")
	assert.Contains(t, res.Problems, fmt.Sprintf("refresh %s for %s ended aborted after 2 retries; not retried until the dependents change", ids[2], bumpKey))
	assertLints(t, items)

	// New states start over; a succeeded refresh is not retried.
	dep.State = ledger.WontFix
	dep.History = append(dep.History, ledger.Transition{TS: "2026-11-12T11:00:00Z", To: ledger.WontFix, By: "issuefinder"})
	tick(4)
	require.Len(t, f.launched, 4)
	f.statuses[f.launched[3].LaunchID] = Status{Phase: PhaseFinished, Job: JobSucceeded}
	res = tick(5)
	assert.Len(t, f.launched, 4)
	assert.Empty(t, res.Problems)

	// A refresh whose job is gone (unknown) or still running is not retried
	// either, and one whose status cannot be read is a problem.
	f.statuses[f.launched[3].LaunchID] = Status{Phase: PhaseUnknown}
	tick(6)
	assert.Len(t, f.launched, 4)
	f.statusErr = map[string]error{f.launched[3].LaunchID: errors.New("forbidden")}
	res = tick(7)
	assert.Len(t, f.launched, 4)
	assert.Contains(t, res.Problems, fmt.Sprintf("refresh %s for %s: forbidden", f.launched[3].LaunchID, bumpKey))
}

func TestNextLaunch(t *testing.T) {
	w := item(fieldKey, "config-only", ledger.Queued)
	w.Resource, w.FieldPath, w.DetectorWork = "Bucket", "Mode", "server-default"
	w.GapClass, w.ServerDefault = "needs-config", true
	req, ok := NextLaunch(w, testPolicy(t).Budgets)
	require.True(t, ok)
	assert.Equal(t, launchID(w, 1), req.LaunchID)
	assert.Equal(t, "add-field", req.Workflow)
	assert.Equal(t, "server-default", req.Args["detector-work"])
	assert.Equal(t, 5*time.Hour, req.Timeout)
	_, ok = NextLaunch(item(fieldKey, "hand-written-code", ledger.Queued), testPolicy(t).Budgets)
	assert.False(t, ok)
}

// TestTickNeverRelaunchesAGoneJob: once a launch id is in the ledger (the
// claim, links.prowjobs), no tick launches it again, even when the launcher no
// longer knows the job (Prow's sinker deleted it: PhaseUnknown). The run is
// reaped after deadline plus grace and the next run gets a new id.
func TestTickNeverRelaunchesAGoneJob(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Queued)
	items := ledgerOf(bump)
	p := testPolicy(t)
	f := &fakeLauncher{}                                                     // every Status is PhaseUnknown: the job is gone
	ids := []string{launchID(bump, 1), launchID(bump, 2), launchID(bump, 3)} // generation 1
	at := now
	for i := 0; i < 48; i++ { // 24 hours of ticks
		Tick(context.Background(), Config{Now: at, Policy: &p, Launcher: f}, items)
		at = at.Add(30 * time.Minute)
	}
	seen := map[string]bool{}
	for _, r := range f.launched {
		assert.False(t, seen[r.LaunchID], "launch id %s requested twice", r.LaunchID)
		seen[r.LaunchID] = true
	}
	// Deadline 5h + grace 30m per run, reaped as INFRA_NO_VERDICT, which backs
	// off 1h then 4h: r1 at 09:00 (reaped 15:00), r2 at 16:00 (reaped 22:00),
	// r3 at 02:00 (reaped 08:00); then max runs (3) are spent and generation 2
	// waits a day.
	require.Len(t, f.launched, 3)
	for i, r := range f.launched {
		assert.Equal(t, ids[i], r.LaunchID)
	}
	assert.Equal(t, ids, bump.Links.ProwJobs)
	assert.Equal(t, ledger.Queued, bump.State)
	assert.Equal(t, 2, bump.Generation)
	assertLints(t, items)

	// A refresh id is consumed the same way: recorded in links.prowjobs, never
	// relaunched while the dependents' states are the same, job or no job.
	open := item("sdk-bump|s3|*|v1.2.0", "SDK-bump", ledger.HumanReview)
	open.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/9"
	dep := serverDefaultDep(fieldKey, open.Key)
	items = ledgerOf(open, dep)
	f = &fakeLauncher{}
	for i := 0; i < 10; i++ {
		Tick(context.Background(), Config{Now: now.Add(time.Duration(i) * 30 * time.Minute), Policy: &p, Launcher: f}, items)
	}
	require.Len(t, f.launched, 1)
	assert.Equal(t, "refresh", f.launched[0].Args["mode"])
}
