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
	"fmt"
	"sort"
	"strings"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

// Hold reasons: why route left an item where it is.
const (
	HoldObserve          = "observe"
	HoldAwaitingTriage   = "awaiting-triage"
	HoldAwaitingWorkflow = "awaiting-workflow"
	HoldBlockedOther     = "blocked-other"
	// HoldBlockedMissingDependency: a depends_on key is not in the ledger.
	HoldBlockedMissingDependency = "blocked-missing-dependency"
)

// route moves pre-dispatch items along DETECTED -> TRIAGED -> QUEUED or
// BLOCKED. Needs-config items wait in DETECTED for a triage run
// and in TRIAGED for a maintainer's decision (triageHold). Items of a class no workflow handles are held as
// "awaiting-workflow" in TRIAGED; route escalates only items whose dependency
// is dead, and routes them again once no dependency is dead. It returns how many items it held, by reason. It writes a history entry only
// when an item's state changes.
func route(items map[string]*ledger.WorkItem, ts string) map[string]int {
	held, _ := routeAll(items, ts)
	return held
}

// routeAll is route that also returns dedupeNewResources' supersede lines.
func routeAll(items map[string]*ledger.WorkItem, ts string) (map[string]int, []string) {
	held := map[string]int{}
	superseded := dedupeNewResources(items, ts)
	for _, k := range sortedKeys(items) {
		w := items[k]
		if w.State == ledger.Escalated && escalatedForDeadDependency(w) {
			// The dependency came back (the issue finder revives an item
			// whose finding returned or whose issue reopened): route the
			// item again from TRIAGED.
			if _, dead, _ := unmetDependency(w, items); !dead {
				w.Verdict = nil
				transition(w, ledger.Triaged, ts, "DEPENDENCY_REVIVED")
			}
		}
		if !w.State.PreDispatch() {
			continue
		}
		switch {
		case w.AutonomyLevel == "observe":
			held[HoldObserve]++
			continue
		case w.State == ledger.PlanPending:
			// No plan gate since 2026-11-17 (option A); an item an older
			// Dispatcher left here goes on as triaged.
			transition(w, ledger.Triaged, ts, "PLAN_GATE_REMOVED")
		case isTriageItem(w):
			// Mode-api triage: held until a maintainer's reply
			// decides; a decided item moves on below.
			if hold := triageHold(w, ts); hold != "" {
				held[hold]++
				continue
			}
		case w.State == ledger.Detected && !skipsTriage[w.ChangeClass]:
			held[HoldAwaitingTriage]++
			continue
		case w.State == ledger.Detected:
			transition(w, ledger.Triaged, ts, "NO_TRIAGE_NEEDED")
		}
		// TRIAGED, QUEUED or BLOCKED from here.
		if _, ok := lanes[w.ChangeClass]; !ok {
			// No workflow yet: keep the item with the issue finder, out of
			// schedule's reach.
			held[HoldAwaitingWorkflow]++
			if w.State != ledger.Triaged {
				transition(w, ledger.Triaged, ts, "NO_WORKFLOW")
			}
			continue
		}
		why, dead, missing := unmetDependency(w, items)
		if dead {
			w.Verdict = &ledger.Verdict{Outcome: "needs_human", Reason: "DEPENDENCY_DEAD"}
			transition(w, ledger.Escalated, ts, "DEPENDENCY_DEAD "+why)
			continue
		}
		if why != "" {
			if missing {
				held[HoldBlockedMissingDependency]++
			}
			if w.State != ledger.Blocked {
				transition(w, ledger.Blocked, ts, "DEPENDS_ON "+why)
			}
			continue
		}
		switch w.State {
		case ledger.Blocked:
			if !blockedByDependency(w) {
				held[HoldBlockedOther]++
				continue
			}
			transition(w, ledger.Queued, ts, "DEPENDENCIES_MET")
		case ledger.Triaged:
			transition(w, ledger.Queued, ts, "READY")
		}
	}
	return held, superseded
}

// escalatedForDeadDependency reports whether route's DEPENDENCY_DEAD is the
// last thing that happened to w, so nobody has acted on the escalation.
func escalatedForDeadDependency(w *ledger.WorkItem) bool {
	n := len(w.History)
	return n > 0 && strings.HasPrefix(w.History[n-1].Reason, "DEPENDENCY_DEAD ") && w.History[n-1].By == actor &&
		w.Verdict != nil && w.Verdict.Reason == "DEPENDENCY_DEAD"
}

// blockedByDependency reports whether the transition that last moved w to
// BLOCKED was route's own dependency block. Only route writes BLOCKED today
// (a retry back-off waits in QUEUED with a not-before time), but route must
// not release a BLOCKED that some other writer or a person set.
func blockedByDependency(w *ledger.WorkItem) bool {
	for i := len(w.History) - 1; i >= 0; i-- {
		if w.History[i].To == ledger.Blocked {
			return strings.HasPrefix(w.History[i].Reason, "DEPENDS_ON ")
		}
	}
	return false
}

// unmetDependency describes the first dependency that has not landed, or
// returns "" when all have. dead is true when that dependency can never land:
// it is ESCALATED, SUPERSEDED or WONT_FIX. missing is true when the unmet
// dependency is not in the ledger at all.
func unmetDependency(w *ledger.WorkItem, items map[string]*ledger.WorkItem) (why string, dead, missing bool) {
	for _, d := range w.DependsOn {
		dep, ok := items[d]
		switch {
		case !ok:
			return ledger.KeyHash(d) + " missing", false, true
		case dep.State.Landed():
		default:
			dead = dep.State == ledger.Escalated || dep.State.Terminal()
			return fmt.Sprintf("%s %s", dep.KeyHash, dep.State), dead, false
		}
	}
	return "", false, false
}

// dedupeNewResources keeps one new-resource item per (service, resource): one
// a workflow has picked up or that has a PR (an open one first: an ESCALATED
// item whose PR was closed or merged ranks below the others), else the
// detector's own (key api-change|<svc>|<Kind>|new-resource), else the first
// by key. Every other pre-dispatch new-resource item for the same Kind, such
// as a triage "resource" decision, is SUPERSEDED by it, so one Kind never
// gets two add-resource runs. It returns one line per item it superseded,
// for the tick output.
func dedupeNewResources(items map[string]*ledger.WorkItem, ts string) []string {
	keep := map[string]*ledger.WorkItem{}
	rank := func(w *ledger.WorkItem) int {
		switch {
		case (w.EverDispatched() || w.Links.PR != "") && !(w.State == ledger.Escalated && prClosed(w)):
			// An item with a PR (say requeued after a
			// retry) is kept, never superseded.
			return 0
		case w.EverDispatched() || w.Links.PR != "":
			return 1
		case w.Key == "api-change|"+w.Service+"|"+w.Resource+"|new-resource":
			return 2
		}
		return 3
	}
	for _, k := range sortedKeys(items) {
		w := items[k]
		if w.ChangeClass != "new-resource" || w.Resource == "" || w.State == ledger.Superseded || w.State == ledger.WontFix {
			continue
		}
		id := w.Service + "|" + w.Resource
		if cur, ok := keep[id]; !ok || rank(w) < rank(cur) {
			keep[id] = w
		}
	}
	var lines []string
	for _, k := range sortedKeys(items) {
		w := items[k]
		if w.ChangeClass != "new-resource" || !w.State.PreDispatch() || w.State == ledger.Superseded || w.Links.PR != "" {
			continue
		}
		if kept := keep[w.Service+"|"+w.Resource]; kept != nil && kept != w {
			transition(w, ledger.Superseded, ts, "DUPLICATE_OF "+kept.KeyHash)
			lines = append(lines, fmt.Sprintf("superseded %s DUPLICATE_OF %s (%s)", w.KeyHash, kept.KeyHash, kept.State))
		}
	}
	return lines
}

// transition moves w and clears any not-before time: only infraRetry sets
// one, after its transition to QUEUED.
func transition(w *ledger.WorkItem, to ledger.State, ts, reason string) {
	w.State = to
	w.NotBefore = ""
	w.History = append(w.History, ledger.Transition{TS: ts, To: to, By: actor, Reason: reason})
}

func sortedKeys(items map[string]*ledger.WorkItem) []string {
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
