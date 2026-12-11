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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/issuefinder"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

func TestTickTriagesThenAMaintainerDecides(t *testing.T) {
	ctx := context.Background()
	bump := item(bumpKey, "SDK-bump", ledger.Detected)
	field := needsConfig(fieldKey, "config-only", "create-only")
	items := ledgerOf(bump, field)
	p := withTriage(t)
	f := &fakeLauncher{statuses: map[string]Status{}}
	id := ledger.TriageLaunchID(field, 1)

	res := Tick(ctx, Config{Now: now, Policy: &p, Launcher: f}, items)
	assert.Empty(t, res.Problems)
	assert.False(t, res.TriageOff)
	assert.Contains(t, res.Launched, Launch{Key: fieldKey, KeyHash: field.KeyHash, Workflow: triageWorkflow, LaunchID: id})
	var req LaunchRequest
	for _, r := range f.launched {
		if r.Workflow == triageWorkflow {
			req = r
		}
	}
	assert.Equal(t, 30*time.Minute, req.Timeout)
	assert.Equal(t, field.KeyHash, req.Args["work-item"])
	assert.NotContains(t, req.Args, "model", "no policy model: the job's default")
	assert.Equal(t, ledger.Detected, field.State)
	require.NotNil(t, field.Triage.Claim)
	assertLints(t, items)

	f.statuses[id] = triageDone(verdictJSON(field.KeyHash, "field-config", "config-only", "op:CreateBucket"))
	res = Tick(ctx, Config{Now: now.Add(30 * time.Minute), Policy: &p, Launcher: f}, items)
	assert.Equal(t, ledger.Triaged, field.State)
	assert.Equal(t, 1, res.Held[HoldAwaitingTriageReview])
	assertLints(t, items)

	// No reply: nothing moves, tick after tick. Phase 1 never auto-accepts.
	for i := 2; i <= 4; i++ {
		Tick(ctx, Config{Now: now.Add(time.Duration(i) * 30 * time.Minute), Policy: &p, Launcher: f}, items)
		assert.Equal(t, ledger.Triaged, field.State)
		assert.True(t, field.Triage.Pending())
		assert.Equal(t, "config-only", field.ChangeClass)
	}

	accept := issuefinder.TriageCommand{Issue: 27, IssueURL: viewIssue, CommentID: 7, Author: "maintainer", Verb: "accept", LaunchID: id, CreatedAt: now.Add(2 * time.Hour)}
	res = Tick(ctx, Config{Now: now.Add(3 * time.Hour), Policy: &p, Launcher: f, TriageCommands: []issuefinder.TriageCommand{accept}}, items)
	assert.Empty(t, res.Skipped)
	assert.Equal(t, ledger.Blocked, field.State, "accepted: it waits on its SDK bump")
	assert.Equal(t, []TriageStat{{Mode: "api", Work: "create-only", Decision: "field-config", Proposed: 1, Accepted: 1}}, res.TriageStats)
	assertLints(t, items)
}

// policy/triage.yaml's model reaches the triage launch as the model arg.
func TestTickTriagePassesThePolicyModel(t *testing.T) {
	field := needsConfig(fieldKey, "config-only", "create-only")
	p := withTriage(t)
	p.Triage.Model = "us.anthropic.claude-sonnet-4-5"
	f := &fakeLauncher{}
	Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, ledgerOf(field))
	require.Len(t, f.launched, 1)
	assert.Equal(t, "us.anthropic.claude-sonnet-4-5", f.launched[0].Args["model"])
}

// A triage run that failed for an infrastructure reason shows as a
// RETRY_BACKOFF waiting line with its time, and launches again after it.
func TestTickTriageInfraFailureWaits(t *testing.T) {
	ctx := context.Background()
	field := needsConfig(fieldKey, "config-only", "create-only")
	items := ledgerOf(field)
	p := withTriage(t)
	f := &fakeLauncher{statuses: map[string]Status{}}
	Tick(ctx, Config{Now: now, Policy: &p, Launcher: f}, items)
	f.statuses[ledger.TriageLaunchID(field, 1)] = Status{Phase: PhaseFinished, Job: JobErrored}

	res := Tick(ctx, Config{Now: now.Add(30 * time.Minute), Policy: &p, Launcher: f}, items)
	until := now.Add(90 * time.Minute).UTC().Format(time.RFC3339)
	assert.Contains(t, res.Waiting, Wait{Key: fieldKey, KeyHash: field.KeyHash, Cap: CapRetryBackoff, Until: until})
	assert.Empty(t, res.Launched)
	assertLints(t, items)

	res = Tick(ctx, Config{Now: now.Add(90 * time.Minute), Policy: &p, Launcher: f}, items)
	assert.Contains(t, res.Launched, Launch{Key: fieldKey, KeyHash: field.KeyHash, Workflow: triageWorkflow, LaunchID: ledger.TriageLaunchID(field, 2)})
	assert.Empty(t, field.Triage.NotBefore)
	assertLints(t, items)
}

// A triage request the launcher calls invalid ends that item's triage (a
// person decides) and frees the triage slot for the next item in this tick.
func TestTickTriageInvalidLaunchArgsFailsTheItem(t *testing.T) {
	ctx := context.Background()
	a := needsConfig("api-change|s3|Bucket|spec:Eta|needs-config", "config-only", "create-only")
	b := needsConfig(fieldKey, "config-only", "create-only")
	a.History[0].TS = now.Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	b.History[0].TS = now.Add(-10 * time.Minute).UTC().Format(time.RFC3339)
	items := ledgerOf(a, b)
	p := withTriage(t)
	f := &fakeLauncher{launchErrFor: map[string]error{
		ledger.TriageLaunchID(a, 1): fmt.Errorf("triage: %w", ErrLaunchInvalid),
	}}
	res := Tick(ctx, Config{Now: now, Policy: &p, Launcher: f}, items)
	require.Len(t, res.Problems, 1)
	assert.Contains(t, res.Problems[0], "triage failed INVALID_LAUNCH_ARGS")
	assert.Equal(t, ledger.Detected, a.State)
	assert.Equal(t, ReasonInvalidLaunchArgs, a.Triage.Failed)
	assert.Nil(t, a.Triage.Claim)
	assert.Zero(t, a.Triage.Launches)
	assert.Equal(t, "TRIAGE_FAILED INVALID_LAUNCH_ARGS", last(a).Reason)
	assert.Equal(t, []Launch{{Key: b.Key, KeyHash: b.KeyHash, Workflow: triageWorkflow, LaunchID: ledger.TriageLaunchID(b, 1)}}, res.Launched)
	assertLints(t, items)

	// A shadow launcher never fails an item.
	c := needsConfig(fieldKey, "config-only", "create-only")
	Tick(ctx, Config{Now: now, Policy: &p, Launcher: &ShadowLauncher{}, DryRun: true}, ledgerOf(c))
	assert.Nil(t, c.Triage)
}

func TestTickTriageShadowAndDryRunChangeNothing(t *testing.T) {
	ctx := context.Background()
	field := needsConfig(fieldKey, "config-only", "create-only")
	items := ledgerOf(field)
	p := withTriage(t)
	before := marshalAll(t, items)

	res := Tick(ctx, Config{Now: now, Policy: &p, Launcher: &ShadowLauncher{}}, items)
	require.Len(t, res.Launched, 1)
	assert.Equal(t, Launch{Key: fieldKey, KeyHash: field.KeyHash, Workflow: triageWorkflow, LaunchID: ledger.TriageLaunchID(field, 1), Shadow: true}, res.Launched[0])
	assert.Equal(t, before, marshalAll(t, items))

	f := &fakeLauncher{}
	res = Tick(ctx, Config{Now: now, Policy: &p, Launcher: f, DryRun: true}, items)
	assert.Empty(t, f.launched)
	assert.True(t, res.Launched[0].Shadow)
	assert.Equal(t, before, marshalAll(t, items))
}

func TestTickTriageOff(t *testing.T) {
	field := needsConfig(fieldKey, "config-only", "create-only")
	p := testPolicy(t)
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: &fakeLauncher{}}, ledgerOf(field))
	assert.True(t, res.TriageOff)
	assert.Empty(t, res.Launched)
	assert.Equal(t, map[string]int{HoldAwaitingTriage: 1}, res.Held)
}

// The kill switch stops triage runs too, and launches no new one.
func TestTickAbortInflightStopsTriageRuns(t *testing.T) {
	ctx := context.Background()
	running := triaging(needsConfig("api-change|s3|Bucket|spec:Eta|needs-config", "config-only", "create-only"))
	id := running.Triage.Claim.LaunchID
	waiting := needsConfig(fieldKey, "config-only", "create-only")
	p := withTriage(t)
	p.Switches.AbortInflight = true
	f := &fakeLauncher{statuses: map[string]Status{id: {Phase: PhaseRunning}}}
	res := Tick(ctx, Config{Now: now, Policy: &p, Launcher: f}, ledgerOf(running, waiting))
	assert.Equal(t, []string{id}, f.aborted)
	assert.Nil(t, running.Triage.Claim)
	assert.Equal(t, ledger.Detected, running.State)
	assert.Equal(t, "TRIAGE_FAILED ABORTED_BY_POLICY", last(running).Reason)
	assert.Empty(t, running.Triage.Failed, "triaged again once the switch is off")
	assert.Equal(t, 0, running.Triage.Runs, "a policy abort gives the run back")
	assert.Equal(t, 1, running.Triage.Launches, "the launch id is not reused")
	assert.Empty(t, res.Launched)
	assert.Contains(t, res.Waiting, Wait{Key: waiting.Key, KeyHash: waiting.KeyHash, Cap: CapAborting})
	assertLints(t, ledgerOf(running, waiting))

	// Even the last run is given back: the item is not held triage-failed.
	last2 := triaging(needsConfig("api-change|s3|Bucket|spec:Iota|needs-config", "config-only", "create-only"))
	last2.Triage.Runs = 2
	f.statuses[last2.Triage.Claim.LaunchID] = Status{Phase: PhaseRunning}
	Tick(ctx, Config{Now: now, Policy: &p, Launcher: f}, ledgerOf(last2))
	assert.Empty(t, last2.Triage.Failed)
	assert.Equal(t, 1, last2.Triage.Runs)

	// The shadow launcher stops nothing and changes no item.
	again := triaging(needsConfig("api-change|s3|Bucket|spec:Eta|needs-config", "config-only", "create-only"))
	res = Tick(ctx, Config{Now: now, Policy: &p, Launcher: &ShadowLauncher{}}, ledgerOf(again))
	assert.NotNil(t, again.Triage.Claim)
	assert.Contains(t, res.Problems, "abort_inflight: 1 triage run(s) in flight; this launcher aborts nothing")
}

// The launcher's inventory: a run a triage claim holds is not an orphan, a triage
// candidate's lost-push run is adopted, and a real triage orphan fills a
// triage slot without making its service busy for workflow runs.
func TestTickTriageRunsAreNotOrphans(t *testing.T) {
	inFlight := triaging(needsConfig("api-change|s3|Bucket|spec:Eta|needs-config", "config-only", "create-only"))
	claimed := inFlight.Triage.Claim.LaunchID
	lost := needsConfig(fieldKey, "config-only", "create-only")
	lostID := nextTriageLaunchID(lost)
	bump := item(bumpKey, "SDK-bump", ledger.Queued)
	foreign := "autopilot-1111111111111111-g1-t1"
	p := withTriage(t)
	f := inventoryLauncher{&fakeLauncher{
		statuses: map[string]Status{claimed: {Phase: PhaseRunning}},
		active: []ActiveJob{
			{LaunchID: claimed, Workflow: triageWorkflow, Service: "s3"},
			{LaunchID: lostID, Workflow: triageWorkflow, Service: "s3"},
			{LaunchID: foreign, Workflow: triageWorkflow, Service: "s3"},
		},
	}}
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, ledgerOf(inFlight, lost, bump))
	assert.Contains(t, res.Problems, "orphan run "+foreign+" (triage) is in flight and no item claims it; it counts against the caps")
	for _, pr := range res.Problems {
		assert.NotContains(t, pr, claimed)
		assert.NotContains(t, pr, lostID)
	}
	ids := map[string]bool{}
	for _, l := range res.Launched {
		ids[l.LaunchID] = true
	}
	assert.True(t, ids[lostID], "the lost push's run is adopted whatever the triage cap")
	assert.True(t, ids[launchID(bump, 1)], "a triage orphan does not make s3 busy for workflow runs")
	require.NotNil(t, lost.Triage.Claim)
}

func TestTriageStats(t *testing.T) {
	a := proposed(t, needsConfig("api-change|s3|Bucket|spec:A|needs-config", "config-only", "create-only"), ledger.DecisionFieldConfig)
	b := proposed(t, needsConfig("api-change|s3|Bucket|spec:B|needs-config", "config-only", "not-generated"), ledger.DecisionFieldConfig)
	c := triaging(needsConfig("api-change|s3|Bucket|spec:C|needs-config", "hand-written-code", "from-sibling"))
	f := &fakeLauncher{statuses: map[string]Status{c.Triage.Claim.LaunchID: triageDone([]byte(`{}`))}}
	items := ledgerOf(a, b, c)
	reconcileTriage(context.Background(), items, f, withTriage(t), now)
	applyTriageCommands(items, cmds(
		reply(a, 1, "accept", ""),
		reply(b, 2, "reject", ""),
		reply(b, 3, "reject", ledger.DecisionFieldHook),
	), replyTS)

	assert.Equal(t, []TriageStat{
		{Mode: "api", Work: "create-only", Decision: "field-config", Proposed: 1, Accepted: 1},
		{Mode: "api", Work: "from-sibling", Decision: "undecided", Proposed: 1, Invalid: 1},
		{Mode: "api", Work: "not-generated", Decision: "field-config", Proposed: 1, Rejected: 1, Overridden: 1},
	}, TriageStats(items), "the last reply to a proposal counts once")

	// A retry is neither a proposal nor a reply (#1234).
	stats := TriageStats(items)
	c.Triage.AppendLog(ledger.TriageEvent{TS: "2026-11-12T09:30:00Z", Event: ledger.TriageRetried, LaunchID: "x", By: "alice"})
	assert.Equal(t, stats, TriageStats(items))
	assert.Equal(t, 1, TriageRetries(items, now, now.Add(time.Hour)))
	assert.Equal(t, 0, TriageRetries(items, now.Add(time.Hour), now.Add(2*time.Hour)))
}

// Under abort_inflight nothing is adopted (scheduling launches nothing), so a
// lost push's run, triage or workflow lane, is aborted like an orphan instead
// of running on.
func TestTickAbortInflightAbortsLostPushRuns(t *testing.T) {
	lost := needsConfig(fieldKey, "config-only", "create-only")
	lostID := nextTriageLaunchID(lost)
	bump := item(bumpKey, "SDK-bump", ledger.Queued)
	bumpID := nextLaunchID(bump)
	p := withTriage(t)
	p.Switches.AbortInflight = true
	f := inventoryLauncher{&fakeLauncher{active: []ActiveJob{
		{LaunchID: lostID, Workflow: triageWorkflow, Service: "s3"},
		{LaunchID: bumpID, Workflow: "sdk-bump", Service: "s3"},
	}}}
	items := ledgerOf(lost, bump)
	res := Tick(context.Background(), Config{Now: now, Policy: &p, Launcher: f}, items)
	assert.ElementsMatch(t, []string{lostID, bumpID}, f.aborted)
	assert.Empty(t, res.Launched)
	assert.Nil(t, lost.Triage)
	assert.Nil(t, bump.Claim)
	assert.Contains(t, res.Waiting, Wait{Key: lost.Key, KeyHash: lost.KeyHash, Cap: CapAborting})
	assert.Contains(t, res.Waiting, Wait{Key: bump.Key, KeyHash: bump.KeyHash, Cap: CapAborting})
	assertLints(t, items)
}
