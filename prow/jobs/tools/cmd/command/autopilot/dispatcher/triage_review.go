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
	"strings"
	"time"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/issuefinder"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

// applyTriageCommands applies maintainers' replies to pending proposals,
// oldest comment first ("a maintainer accepts or rejects them").
// A reply must name the launch id of the item's current proposal, be on the
// item's view issue and be posted after the proposal was made. The first deciding reply (accept, or reject with a
// decision) wins; a bare reject is recorded and leaves the item for a later
// deciding reply. There is no other way for a proposal to apply: Phase 1 has
// no auto-accept. A retry reply names a failed triage instead (retryTriage). It returns one line per reply ignored for a reason a
// maintainer should see; replies already applied, replies to a past
// proposal and replies on finished items are ignored silently.
func applyTriageCommands(items map[string]*ledger.WorkItem, cmds []issuefinder.TriageCommand, ts string) []string {
	current := map[string]*ledger.WorkItem{}
	past := map[string]bool{}
	failed, pastFailed := map[string]*ledger.WorkItem{}, map[string]bool{}
	for _, k := range sortedKeys(items) {
		t := items[k].Triage
		if t == nil {
			continue
		}
		if t.Proposal != nil {
			current[t.Proposal.LaunchID] = items[k]
		}
		if e, ok := t.LastFailed(); ok {
			failed[e.LaunchID] = items[k]
		}
		for _, e := range t.Log {
			switch e.Event {
			case ledger.TriageProposed:
				past[e.LaunchID] = true
			case ledger.TriageFailed:
				pastFailed[e.LaunchID] = true
			}
		}
	}
	var skipped []string
	for _, c := range cmds {
		skip := func(why string) {
			skipped = append(skipped, fmt.Sprintf("#%d: /autopilot triage %s %s by %s: %s", c.Issue, c.Verb, c.LaunchID, c.Author, why))
		}
		if c.Verb == "retry" {
			if !pastFailed[c.LaunchID] {
				skip("matches no failed triage run")
			} else if why := retryTriage(failed[c.LaunchID], c, ts); why != "" {
				skip(why)
			}
			continue
		}
		w, ok := current[c.LaunchID]
		if !ok {
			if !past[c.LaunchID] {
				skip("matches no triage proposal")
			}
			continue
		}
		if w.Links.ViewIssue != c.IssueURL {
			skip("the proposal belongs to another issue")
			continue
		}
		t := w.Triage
		deciding := c.Verb == "accept" || c.Decision != ""
		if r := t.Review; r != nil && (r.Decision != "" || !deciding || c.CommentID <= r.CommentID) {
			continue
		}
		if w.State.Terminal() {
			continue
		}
		if w.State != ledger.Triaged {
			skip("the item is " + string(w.State))
			continue
		}
		// Launch ids are predictable, so a reply posted before the proposal
		// existed (or with no creation time) was not a reply to it.
		if proposed, err := time.Parse(time.RFC3339, t.Proposal.TS); err != nil || c.CreatedAt.IsZero() || c.CreatedAt.Before(proposed) {
			skip("the reply is older than the proposal")
			continue
		}
		decision := c.Decision
		switch c.Verb {
		case "accept":
			if c.Decision != "" {
				skip("accept takes no decision; reply reject <launch id> <decision>")
				continue
			}
			if t.Proposal.Decision == ledger.DecisionUndecided {
				skip("an undecided proposal cannot be accepted; reply reject <launch id> <decision>")
				continue
			}
			decision = t.Proposal.Decision
		case "reject":
		default:
			skip("unknown verb")
			continue
		}
		if decision == ledger.DecisionNotWorthModelling && w.ServerDefault {
			skip("a server-default item takes field-config, or /autopilot wontfix when there is no server default")
			continue
		}
		review(w, c, decision, ts)
	}
	return skipped
}

// retryTriage applies /autopilot triage retry to w, the item whose triage
// failed for good with c's launch id as its last failed run: its runs and
// rounds start over (ledger.Triage.Retry) and it is triaged again. The reply
// must be newer than that failure, so a reply that retried it once never
// retries a later failure of the same id (a launch the launcher refused is
// retried with the same id); such a reply, and one for a triage no longer
// failed, is ignored silently. It returns why else the reply did not apply.
func retryTriage(w *ledger.WorkItem, c issuefinder.TriageCommand, ts string) string {
	if w == nil {
		return ""
	}
	if w.Links.ViewIssue != c.IssueURL {
		return "the item belongs to another issue"
	}
	if w.State != ledger.Detected {
		return "the item is " + string(w.State)
	}
	e, _ := w.Triage.LastFailed()
	if at, err := time.Parse(time.RFC3339, e.TS); err != nil || c.CreatedAt.IsZero() || c.CreatedAt.Before(at) {
		return ""
	}
	w.Triage.Retry(c.LaunchID, c.Author, ts)
	transition(w, ledger.Detected, ts, "TRIAGE_RETRY by "+c.Author)
	return ""
}

// review records a maintainer's reply and applies its decision: a class
// (accept: the proposal's, which already applies the stricter-only rule;
// reject: the maintainer's own), WONT_FIX for not-worth-modelling, or
// nothing for a bare reject.
func review(w *ledger.WorkItem, c issuefinder.TriageCommand, decision, ts string) {
	t, p := w.Triage, w.Triage.Proposal
	outcome := ledger.ReviewAccepted
	if c.Verb == "reject" {
		outcome = ledger.ReviewRejected
	}
	t.Review = &ledger.TriageReview{LaunchID: p.LaunchID, Outcome: outcome, Decision: decision, By: c.Author, CommentID: c.CommentID, TS: ts}
	e := ledger.TriageEvent{TS: ts, Event: outcome, LaunchID: p.LaunchID, Decision: p.Decision, By: c.Author}
	if outcome == ledger.ReviewRejected {
		e.Override = decision
	}
	t.AppendLog(e)
	by := " by " + c.Author
	switch decision {
	case "":
		transition(w, ledger.Triaged, ts, "TRIAGE_REJECTED"+by)
	case ledger.DecisionNotWorthModelling:
		w.Verdict = &ledger.Verdict{Outcome: "wont_fix:product_decision", Reason: "TRIAGE_NOT_WORTH_MODELLING"}
		transition(w, ledger.WontFix, ts, "TRIAGE_NOT_WORTH_MODELLING"+by)
	default:
		class := ledger.DecisionClass[decision]
		if outcome == ledger.ReviewAccepted {
			class = p.Class
		}
		setTriagedClass(w, class)
		transition(w, ledger.Triaged, ts, fmt.Sprintf("TRIAGE_%s %s%s", strings.ToUpper(outcome), decision, by))
	}
}

// setTriagedClass gives w a decided class, with the level and band
// issuefinder.Classify gives that class.
func setTriagedClass(w *ledger.WorkItem, class string) {
	w.ChangeClass = class
	if class == "new-resource" {
		w.AutonomyLevel, w.PriorityBand = "draft", 6
		return
	}
	w.AutonomyLevel, w.PriorityBand = "human-merge", 4
}
