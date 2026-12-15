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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

const (
	bumpKey  = "sdk-bump|s3|*|service/s3/v1.2.0"
	fieldKey = "api-change|s3|Bucket|spec:Mode|needs-config"
)

func states(w *ledger.WorkItem) []ledger.State {
	var out []ledger.State
	for _, h := range w.History {
		out = append(out, h.To)
	}
	return out
}

func TestRouteQueuesSDKBump(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Detected)
	items := ledgerOf(bump)
	held := route(items, "2026-11-12T09:00:00Z")
	assert.Empty(t, held)
	assert.Equal(t, ledger.Queued, bump.State)
	assert.Equal(t, []ledger.State{ledger.Detected, ledger.Triaged, ledger.Queued}, states(bump))
	assert.Equal(t, "NO_TRIAGE_NEEDED", bump.History[1].Reason)
	assert.Equal(t, actor, bump.History[2].By)

	// Steady state: no new history.
	route(items, "2026-11-12T09:30:00Z")
	assert.Len(t, bump.History, 3)
}

func TestRouteHolds(t *testing.T) {
	field := item(fieldKey, "config-only", ledger.Detected)
	manual := item("api-change|s3|Quote|transient:Quote|manual-review", "unclassified", ledger.Detected)
	manual.AutonomyLevel = "observe"
	held := route(ledgerOf(field, manual), "2026-11-12T09:00:00Z")
	assert.Equal(t, map[string]int{HoldAwaitingTriage: 1, HoldObserve: 1}, held)
	for _, w := range []*ledger.WorkItem{field, manual} {
		assert.Len(t, w.History, 1, w.Key)
	}
}

// newResource is the detector's new-resource item for Kind in s3.
func newResource(kind string, state ledger.State) *ledger.WorkItem {
	w := item("api-change|s3|"+kind+"|new-resource", "new-resource", state)
	w.Resource, w.AutonomyLevel, w.PriorityBand = kind, "draft", 6
	return w
}

func TestRouteQueuesNewResources(t *testing.T) {
	// Option A (2026-11-17): no plan gate. A detector new-resource item
	// needs no triage, and an item an older Dispatcher left in PLAN_PENDING
	// goes on as triaged.
	res := newResource("Table", ledger.Detected)
	plan := newResource("Index", ledger.PlanPending)
	held := route(ledgerOf(res, plan), "2026-11-12T09:00:00Z")
	assert.Empty(t, held)
	assert.Equal(t, []ledger.State{ledger.Detected, ledger.Triaged, ledger.Queued}, states(res))
	assert.Equal(t, []ledger.State{ledger.PlanPending, ledger.Triaged, ledger.Queued}, states(plan))
	assert.Equal(t, "PLAN_GATE_REMOVED", plan.History[1].Reason)
	assertLints(t, ledgerOf(res, plan))
}

func TestRouteDedupesNewResourcesByKind(t *testing.T) {
	detector := newResource("Table", ledger.Queued)
	triaged := item("api-change|s3|Table|transient:Table|manual-review", "new-resource", ledger.Triaged)
	triaged.Resource, triaged.AutonomyLevel = "Table", "draft"
	other := item("api-change|s3|Index|transient:Index|manual-review", "new-resource", ledger.Triaged)
	other.Resource, other.AutonomyLevel = "Index", "draft"
	items := ledgerOf(detector, triaged, other)
	route(items, "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Superseded, triaged.State)
	assert.Equal(t, "DUPLICATE_OF "+detector.KeyHash, last(triaged).Reason)
	assert.Equal(t, ledger.Queued, detector.State)
	assert.Equal(t, ledger.Queued, other.State, "a Kind with one item is kept")
	assertLints(t, items)
}

func TestRouteDedupeKeepsTheRunningItem(t *testing.T) {
	// A Kind already running (or with a PR) keeps its item; a later triage
	// decision for it is superseded, never launched.
	triaged := item("api-change|s3|Table|transient:Table|manual-review", "new-resource", ledger.Running)
	triaged.Resource = "Table"
	detector := newResource("Table", ledger.Detected)
	route(ledgerOf(triaged, detector), "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Running, triaged.State)
	assert.Equal(t, ledger.Superseded, detector.State)
}

// TestRouteDedupeNeverSupersedesAnItemWithAPR: a triage
// item requeued with its PR open (QUEUED, never superseded) is kept over the
// detector's new item for the same Kind.
func TestRouteDedupeNeverSupersedesAnItemWithAPR(t *testing.T) {
	triaged := item("api-change|s3|Table|transient:Table|manual-review", "new-resource", ledger.Queued)
	triaged.Resource, triaged.AutonomyLevel = "Table", "draft"
	triaged.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/7"
	detector := newResource("Table", ledger.Detected)
	items := ledgerOf(triaged, detector)
	route(items, "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Queued, triaged.State)
	assert.Equal(t, ledger.Superseded, detector.State)
	assert.Equal(t, "DUPLICATE_OF "+triaged.KeyHash, last(detector).Reason)
	assertLints(t, items)
}

// TestRouteDedupePrefersAnOpenPR: an ESCALATED item whose PR
// was closed ranks below an item whose PR is open, and every supersede is a
// tick output line.
func TestRouteDedupePrefersAnOpenPR(t *testing.T) {
	closed := item("api-change|s3|Table|a-old|manual-review", "new-resource", ledger.Escalated)
	closed.Resource, closed.AutonomyLevel = "Table", "draft"
	closed.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/5"
	closed.Review = &ledger.Review{Number: 5, Author: "ack-agent", ClosedAt: "2026-11-11T00:00:00Z"}
	closed.Verdict = &ledger.Verdict{Outcome: OutcomeNeedsHuman, Reason: "PR_CLOSED_UNMERGED"}
	open := item("api-change|s3|Table|b|manual-review", "new-resource", ledger.Queued)
	open.Resource, open.AutonomyLevel = "Table", "draft"
	open.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/7"
	detector := newResource("Table", ledger.Detected)
	items := ledgerOf(closed, open, detector)
	_, lines := routeAll(items, "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Superseded, detector.State)
	assert.Equal(t, "DUPLICATE_OF "+open.KeyHash, last(detector).Reason)
	assert.Equal(t, []string{"superseded " + detector.KeyHash + " DUPLICATE_OF " + open.KeyHash + " (QUEUED)"}, lines)
	assert.Equal(t, ledger.Escalated, closed.State)
}

func TestRouteBlocksUntilDependencyLands(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Queued)
	field := item(fieldKey, "config-only", ledger.Triaged)
	field.DependsOn = []string{bumpKey}
	items := ledgerOf(bump, field)

	route(items, "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Blocked, field.State)
	assert.Equal(t, "DEPENDS_ON "+bump.KeyHash+" QUEUED", field.History[1].Reason)

	bump.State = ledger.HumanReview
	route(items, "2026-11-12T09:30:00Z")
	assert.Len(t, field.History, 2, "still blocked: no new entry")

	bump.State = ledger.Merged
	route(items, "2026-11-12T10:00:00Z")
	assert.Equal(t, ledger.Queued, field.State)
	assert.Equal(t, "DEPENDENCIES_MET", field.History[2].Reason)
}

func TestRouteMissingDependency(t *testing.T) {
	field := item(fieldKey, "config-only", ledger.Triaged)
	field.DependsOn = []string{bumpKey}
	route(ledgerOf(field), "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Blocked, field.State)
	assert.Equal(t, "DEPENDS_ON "+ledger.KeyHash(bumpKey)+" missing", field.History[1].Reason)
}

func TestRouteCountsMissingDependencyEveryTick(t *testing.T) {
	for _, state := range []ledger.State{ledger.Triaged, ledger.Blocked} {
		field := item(fieldKey, "config-only", state)
		field.DependsOn = []string{bumpKey}
		items := ledgerOf(field)
		held := route(items, "2026-11-12T09:00:00Z")
		assert.Equal(t, map[string]int{HoldBlockedMissingDependency: 1}, held)
		assert.Equal(t, ledger.Blocked, field.State)
		n := len(field.History)
		held = route(items, "2026-11-12T09:05:00Z")
		assert.Equal(t, map[string]int{HoldBlockedMissingDependency: 1}, held, "counted again on the next tick")
		assert.Len(t, field.History, n, "no new transition once BLOCKED")
	}
}

func TestRouteHoldsClassWithoutLane(t *testing.T) {
	hook := item("api-change|s3|Bucket|spec:Policy|needs-config", "hand-written-code", ledger.Triaged)
	queued := item("api-change|s3|Bucket|spec:Tags|needs-config", "hand-written-code", ledger.Queued)
	held := route(ledgerOf(hook, queued), "2026-11-12T09:00:00Z")
	assert.Equal(t, map[string]int{HoldAwaitingWorkflow: 2}, held)
	assert.Equal(t, ledger.Triaged, hook.State)
	assert.Len(t, hook.History, 1)
	assert.Nil(t, hook.Verdict)
	assert.Equal(t, ledger.Triaged, queued.State)
	assert.Equal(t, "NO_WORKFLOW", queued.History[1].Reason)
}

func TestRouteRegressedDependencyBlocksQueuedItem(t *testing.T) {
	bump := item(bumpKey, "SDK-bump", ledger.Merged)
	field := item(fieldKey, "config-only", ledger.Queued)
	field.DependsOn = []string{bumpKey}
	items := ledgerOf(bump, field)
	route(items, "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Queued, field.State)
	bump.State = ledger.HumanReview
	route(items, "2026-11-12T09:30:00Z")
	assert.Equal(t, ledger.Blocked, field.State)
	assert.Equal(t, "DEPENDS_ON "+bump.KeyHash+" HUMAN_REVIEW", field.History[1].Reason)
}

func TestRouteLeavesEverDispatchedQueuedItem(t *testing.T) {
	w := running(item(bumpKey, "SDK-bump", ledger.Queued), t0, 1, 3)
	w.State = ledger.Queued
	w.Claim = nil
	w.History = append(w.History, ledger.Transition{TS: t0, To: ledger.Queued, By: actor, Reason: "REQUEUE"})
	n := len(w.History)
	route(ledgerOf(w), "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Queued, w.State)
	assert.Len(t, w.History, n)
}

func TestRouteNamesFirstUnmetDependency(t *testing.T) {
	landed := item(bumpKey, "SDK-bump", ledger.Merged)
	other := item("sdk-bump|s3|*|v3", "SDK-bump", ledger.Running)
	field := item(fieldKey, "config-only", ledger.Triaged)
	field.DependsOn = []string{bumpKey, other.Key}
	route(ledgerOf(landed, other, field), "2026-11-12T09:00:00Z")
	assert.Equal(t, "DEPENDS_ON "+other.KeyHash+" RUNNING", field.History[1].Reason)
}

func TestRouteEscalatesDeadDependency(t *testing.T) {
	for _, st := range []ledger.State{ledger.WontFix, ledger.Superseded, ledger.Escalated} {
		dep := item(bumpKey, "SDK-bump", st)
		field := item(fieldKey, "config-only", ledger.Blocked)
		field.DependsOn = []string{bumpKey}
		route(ledgerOf(dep, field), "2026-11-12T09:00:00Z")
		assert.Equal(t, ledger.Escalated, field.State, st)
		assert.Equal(t, &ledger.Verdict{Outcome: "needs_human", Reason: "DEPENDENCY_DEAD"}, field.Verdict, st)
		assert.Equal(t, "DEPENDENCY_DEAD "+dep.KeyHash+" "+string(st), field.History[len(field.History)-1].Reason)
	}
}

func TestRouteReroutesWhenDeadDependencyRevives(t *testing.T) {
	dep := item(bumpKey, "SDK-bump", ledger.Superseded)
	field := item(fieldKey, "config-only", ledger.Triaged)
	field.DependsOn = []string{bumpKey}
	items := ledgerOf(dep, field)
	route(items, "2026-11-12T09:00:00Z")
	require.Equal(t, ledger.Escalated, field.State)

	// Still dead: nothing changes.
	n := len(field.History)
	route(items, "2026-11-12T09:30:00Z")
	assert.Equal(t, ledger.Escalated, field.State)
	assert.Len(t, field.History, n)

	// The issue finder revives the dependency (FINDING_RETURNED).
	dep.State = ledger.Detected
	dep.History = append(dep.History, ledger.Transition{TS: "2026-11-12T10:00:00Z", To: ledger.Detected, By: "issue-finder", Reason: "FINDING_RETURNED"})
	route(items, "2026-11-12T10:00:00Z")
	assert.Equal(t, ledger.Blocked, field.State)
	assert.Nil(t, field.Verdict)
	got := field.History[n:]
	require.Len(t, got, 2)
	assert.Equal(t, ledger.Transition{TS: "2026-11-12T10:00:00Z", To: ledger.Triaged, By: actor, Reason: "DEPENDENCY_REVIVED"}, got[0])
	assert.Equal(t, ledger.Blocked, got[1].To)
	assertLints(t, items)
}

func TestRouteLeavesHandledDeadDependencyEscalation(t *testing.T) {
	// Once anything else happened after the escalation, it is a person's.
	dep := item(bumpKey, "SDK-bump", ledger.Detected)
	field := item(fieldKey, "config-only", ledger.Escalated)
	field.DependsOn = []string{bumpKey}
	field.Verdict = &ledger.Verdict{Outcome: "needs_human", Reason: "RUN_OVERDUE"}
	field.History = append(field.History, ledger.Transition{TS: t0, To: ledger.Escalated, By: actor, Reason: "RUN_OVERDUE"})
	route(ledgerOf(dep, field), "2026-11-12T10:00:00Z")
	assert.Equal(t, ledger.Escalated, field.State)
}

func TestRouteKeepsBlockedForOtherReasons(t *testing.T) {
	field := item(fieldKey, "config-only", ledger.Blocked)
	field.History = append(field.History, ledger.Transition{TS: t0, To: ledger.Blocked, By: "reconciler", Reason: "RETRY_ENV_BACKOFF"})
	held := route(ledgerOf(field), "2026-11-12T09:00:00Z")
	assert.Equal(t, map[string]int{HoldBlockedOther: 1}, held)
	assert.Equal(t, ledger.Blocked, field.State)
	assert.Len(t, field.History, 2)
}

func TestRouteLeavesDispatchedAndTerminalItems(t *testing.T) {
	run := running(item(bumpKey, "SDK-bump", ledger.Queued), t0, 1, 3)
	done := item("sdk-bump|iam|*|v9", "SDK-bump", ledger.Done)
	runLen := len(run.History)
	route(ledgerOf(run, done), "2026-11-12T09:00:00Z")
	assert.Equal(t, ledger.Running, run.State)
	assert.Len(t, run.History, runLen)
	assert.Equal(t, ledger.Done, done.State)
	assert.Len(t, done.History, 1)
}
