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
	"time"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

// Counts is what one tick did (for the metrics), read from the history
// entries the tick appended: Tick only ever appends to History.
type Counts struct {
	// GateFirstPass and GateFirstFail count items whose first valid ack-dod
	// verdict (FirstGateVerdict) was recorded this tick. A bump PR gates
	// twice: sdk-bump's in-pod pass is advice and not counted, so its first
	// verdict is an in-pod failure or the Dispatcher's dod job's.
	GateFirstPass, GateFirstFail int
	// RunsCompleted and RunsFailed count workflow runs reconciled this tick
	// (RunEnd); triage and dod runs are not workflow runs. RunsFailedInfra
	// is the part of RunsFailed the infrastructure caused (InfraFailure).
	RunsCompleted, RunsFailed, RunsFailedInfra int
	// ItemsEscalated counts moves into ESCALATED this tick, and
	// ItemsEscalatedInfra the part of them InfraFailure counts (an
	// exhausted back-off, GATE_ENV_EXHAUSTED, STATUS_UNREADABLE, ...).
	ItemsEscalated, ItemsEscalatedInfra int
	// TokensSpent and E2ERuns are what the items' usage (ledger Usage, which
	// reconcile adds each finished run's result to) gained this tick.
	TokensSpent int64
	E2ERuns     int
}

// usages records each item's usage before a tick.
func usages(items map[string]*ledger.WorkItem) map[string]ledger.Usage {
	out := make(map[string]ledger.Usage, len(items))
	for k, w := range items {
		if w.Usage != nil {
			out[k] = *w.Usage
		}
	}
	return out
}

// spent is what the items' usage gained since before. Usage only grows;
// a smaller value (a hand edit) counts nothing.
func spent(before map[string]ledger.Usage, items map[string]*ledger.WorkItem) (tokens int64, e2e int) {
	for k, w := range items {
		if w.Usage == nil {
			continue
		}
		b := before[k]
		if d := w.Usage.Tokens - b.Tokens; d > 0 {
			tokens += d
		}
		if d := w.Usage.E2ERuns - b.E2ERuns; d > 0 {
			e2e += d
		}
	}
	return tokens, e2e
}

// RunsOverdue counts the runs in flight past their deadline after a tick:
// RUNNING items, GATING items waiting on a dod gate (its dod and dod-exec
// jobs share the claim's deadline, so a gate counts once), and triage runs. The
// reaper ends them once the grace has passed too; until then this is the
// signal that one hangs.
func RunsOverdue(items map[string]*ledger.WorkItem, now time.Time) int {
	n := 0
	for _, w := range items {
		if c := w.Claim; c != nil && (w.State == ledger.Running || (w.State == ledger.Gating && c.Workflow == dodWorkflow)) && overdue(c, 0, now) {
			n++
		}
		if t := w.Triage; t != nil && t.Claim != nil && overdue(t.Claim, 0, now) {
			n++
		}
	}
	return n
}

// historyLens records each item's history length before a tick.
func historyLens(items map[string]*ledger.WorkItem) map[string]int {
	out := make(map[string]int, len(items))
	for k, w := range items {
		out[k] = len(w.History)
	}
	return out
}

// countTick counts the entries appended since before (an item missing from
// before is new: all its entries count).
func countTick(before map[string]int, items map[string]*ledger.WorkItem) Counts {
	var c Counts
	for k, w := range items {
		n := before[k]
		if n > len(w.History) {
			// History shrank: not something a tick does. Count nothing.
			continue
		}
		for i := n; i < len(w.History); i++ {
			switch RunEnd(w, i) {
			case RunCompleted:
				c.RunsCompleted++
			case RunFailed:
				c.RunsFailed++
				if InfraFailure(w, i) {
					c.RunsFailedInfra++
				}
			}
			if w.History[i].To == ledger.Escalated {
				c.ItemsEscalated++
				if InfraFailure(w, i) {
					c.ItemsEscalatedInfra++
				}
			}
		}
		if f := FirstGateVerdict(w.History); f >= n {
			if pass, _ := GateVerdictAt(w.History, f); pass {
				c.GateFirstPass++
			} else {
				c.GateFirstFail++
			}
		}
	}
	return c
}
