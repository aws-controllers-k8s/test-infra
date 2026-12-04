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

// Package ledger is the ACK Autopilot work-item ledger: one JSON file per work
// item under <root>/workitems/<dir>/<hash>.json, in the ack-private repo. Only
// autopilot jobs write it; people change policy files by pull request.
package ledger

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"regexp"
	"strings"
)

const Schema = "ack.autopilot.workitem/v1"

// ControllerOrg owns every ACK controller repo. It is not where the issues and
// the ledger live (that can be a sandbox while testing): controllers are always
// here.
const ControllerOrg = "aws-controllers-k8s"

// serviceRE is the form of an ACK service name (jobs_config.yaml aws_services).
// The name becomes part of a repo name and a branch, so nothing else is let in.
var serviceRE = regexp.MustCompile(`^[a-z0-9]+$`)

// ValidService reports whether s is a well-formed ACK service name.
func ValidService(s string) bool { return serviceRE.MatchString(s) }

// ControllerRepo is the "<org>/<repo>" of a service's controller.
func ControllerRepo(service string) string {
	return ControllerOrg + "/" + service + "-controller"
}

type State string

const (
	Detected State = "DETECTED"
	Triaged  State = "TRIAGED"
	Queued   State = "QUEUED"
	Blocked  State = "BLOCKED"
	// PlanPending is no longer entered (no plan gate since 2026-11-17); it
	// stays so ledgers that hold it still load, and route moves such an item
	// on to TRIAGED.
	PlanPending State = "PLAN_PENDING"
	Running     State = "RUNNING"
	Gating      State = "GATING"
	RetryEnv    State = "RETRY_ENV"
	PRReady     State = "PR_READY"
	HumanReview State = "HUMAN_REVIEW"
	Feedback    State = "FEEDBACK"
	MergeSoak   State = "MERGE_SOAK"
	Stale       State = "STALE"
	Merged      State = "MERGED"
	Released    State = "RELEASED"
	Verified    State = "VERIFIED"
	Done        State = "DONE"
	Superseded  State = "SUPERSEDED"
	WontFix     State = "WONT_FIX"
	Escalated   State = "ESCALATED"
)

var stateDir = map[State]string{
	Detected: "open", Triaged: "open", Queued: "open", Blocked: "open", PlanPending: "open",
	Running: "inflight", Gating: "inflight", RetryEnv: "inflight", PRReady: "inflight",
	HumanReview: "inflight", Feedback: "inflight", MergeSoak: "inflight", Stale: "inflight",
	Merged: "inflight", Released: "inflight", Verified: "inflight",
	Done: "done", Superseded: "done", WontFix: "wontfix", Escalated: "escalated",
}

// Dir is the workitems/ subdirectory an item in this state lives in.
func (s State) Dir() (string, bool) {
	d, ok := stateDir[s]
	return d, ok
}

// PreDispatch reports whether no workflow has picked the item up yet, so a
// finder may still change or close it.
func (s State) PreDispatch() bool {
	switch s {
	case Detected, Triaged, Queued, Blocked, PlanPending:
		return true
	}
	return false
}

// Terminal reports whether the item is finished. The issue finder reopens
// only an item it closed itself and that was never dispatched.
func (s State) Terminal() bool {
	return s == Done || s == Superseded || s == WontFix
}

// ActiveRun reports whether a workflow run is working on the item, so the item
// holds a Claim.
func (s State) ActiveRun() bool {
	return s == Running || s == Gating || s == RetryEnv
}

// OpenPR reports whether the item has a pull request that is not merged yet.
// It deliberately excludes GATING: a gating run's PR counts through ActiveRun.
// ESCALATED is neither OpenPR nor Landed.
func (s State) OpenPR() bool {
	switch s {
	case PRReady, HumanReview, Feedback, MergeSoak, Stale:
		return true
	}
	return false
}

// Landed reports whether the item's change is on main (or needed no change),
// so items that depend on it may start. ESCALATED is not Landed.
func (s State) Landed() bool {
	switch s {
	case Merged, Released, Verified, Done:
		return true
	}
	return false
}

// EverDispatched reports whether any history entry moved the item into an
// in-flight state (one whose Dir is "inflight"). In the state machine the only edge
// into in-flight is QUEUED->RUNNING, so this means a workflow picked the item
// up. An item can later return to BLOCKED or QUEUED (env retry, requeue), so
// the current state alone cannot tell whether a workflow has ever touched it.
// Going by directory rather than by RUNNING alone is robust to edited history
// and to future in-flight states. ESCALATED, DONE, SUPERSEDED and WONT_FIX do
// not count: they can be reached directly from pre-dispatch.
func (w WorkItem) EverDispatched() bool {
	for _, h := range w.History {
		if dir, _ := h.To.Dir(); dir == "inflight" {
			return true
		}
	}
	return false
}

// FinderOwned reports whether the issue finder may still change or close the
// item: it is in a pre-dispatch state and was never dispatched.
func (w WorkItem) FinderOwned() bool { return w.State.PreDispatch() && !w.EverDispatched() }

type Evidence struct {
	SDKFrom string `json:"sdk_from,omitempty"`
	SDKTo   string `json:"sdk_to,omitempty"`
	// Findings lists Kind.Subject for a batched SDK-bump item.
	Findings []string `json:"findings,omitempty"`
}

type Links struct {
	ViewIssue string `json:"view_issue,omitempty"`
	// PR is the pull request a workflow run opened for the item.
	PR string `json:"pr,omitempty"`
	// ProwJobs lists every launch id started for the item, oldest first,
	// and any gate id burned because another request held it.
	ProwJobs []string `json:"prowjobs,omitempty"`
}

// Attempts counts the workflow runs charged to the item.
type Attempts struct {
	Runs    int `json:"runs"`
	MaxRuns int `json:"max_runs"`
}

// Usage is what the item's runs have spent so far, summed from their
// agent-result.json files (tokens_used and aws_e2e_runs_used are
// ledger fields from day 1). Budgets are not enforced yet, and must not be
// enforced from these numbers: the run reports them and can edit them, and a
// run with no readable result adds nothing. Enforcement needs a figure the
// pod cannot write (Bedrock usage per job, or a signed result).
type Usage struct {
	Tokens  int64 `json:"tokens"`
	E2ERuns int   `json:"e2e_runs"`
}

// Claim is the workflow run working on the item now. The Dispatcher sets it
// when it launches a run and clears it when it reconciles the run's result.
// Only an item in an ActiveRun state holds one.
type Claim struct {
	LaunchID string `json:"launch_id"`
	Workflow string `json:"workflow"`
	TS       string `json:"ts"`
	// Deadline is TS plus the job timeout; the reaper acts after Deadline
	// plus the reaper grace.
	Deadline string `json:"deadline"`
}

type Verdict struct {
	Outcome string `json:"outcome"`
	Reason  string `json:"reason"`
}

type Transition struct {
	TS     string `json:"ts"`
	To     State  `json:"to"`
	By     string `json:"by"`
	Reason string `json:"reason,omitempty"`
}

type WorkItem struct {
	Schema        string `json:"schema"`
	Key           string `json:"key"`
	KeyHash       string `json:"key_hash"`
	Generation    int    `json:"generation"`
	Source        string `json:"source"`
	Service       string `json:"service"`
	Repo          string `json:"repo"`
	Resource      string `json:"resource,omitempty"`
	FieldPath     string `json:"field_path,omitempty"`
	GapClass      string `json:"gap_class"`
	ChangeClass   string `json:"change_class"`
	AutonomyLevel string `json:"autonomy_level"`
	PriorityBand  int    `json:"priority_band"`
	// DetectorWork is the detector's Work name for a needs-config item. For a
	// manual-review item, which has no Work, it holds the detector Class.
	DetectorWork string `json:"detector_work,omitempty"`
	// ServerDefault is the detector's server-default mark on a needs-config
	// item (findingsblock.Line.ServerDefault): a new Spec field a read returns,
	// so a value the service fills in when it is unset shows a delta on every
	// existing resource after the SDK bump. It is independent of DetectorWork,
	// which keeps the other work the field needs (create-only, custom-update,
	// ...); DetectorWork "server-default" means the decision is the only work
	// and always comes with the mark. Gates that hold the SDK bump for a
	// server-default decision read this field, not DetectorWork.
	ServerDefault bool      `json:"server_default,omitempty"`
	Evidence      Evidence  `json:"evidence"`
	DependsOn     []string  `json:"depends_on,omitempty"`
	Attempts      *Attempts `json:"attempts,omitempty"`
	Usage         *Usage    `json:"usage,omitempty"`
	State         State     `json:"state"`
	// NotBefore (RFC 3339 UTC) is the earliest time the Dispatcher may launch
	// the item: the back-off after an infrastructure failure. Only a QUEUED
	// item has one.
	NotBefore string   `json:"not_before,omitempty"`
	Links     Links    `json:"links"`
	Claim     *Claim   `json:"claim,omitempty"`
	Verdict   *Verdict `json:"verdict"`
	// Triage is the triage workflow's record; needs-config items only.
	Triage *Triage `json:"triage,omitempty"`
	// Gate is the last GATING pass and Review the PR's human outcome
	// so far. Only items with a PR have them.
	Gate    *Gate        `json:"gate,omitempty"`
	Review  *Review      `json:"review,omitempty"`
	History []Transition `json:"history"`
}

// KeyHash is the short, stable id of a key: "sha256:" and 16 hex digits.
func KeyHash(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "sha256:" + hex.EncodeToString(sum[:])[:16]
}

// FileName is the item's file name inside its state directory.
func (w *WorkItem) FileName() string {
	// Derived from Key, never the stored KeyHash, so a hand-edited hash can
	// not become a path.
	return strings.TrimPrefix(KeyHash(w.Key), "sha256:") + ".json"
}

// Marshal is the one encoding the ledger uses: two-space indent, no HTML
// escaping (keys contain "->"), trailing newline. It is deterministic, so a
// file changes only when the item does.
func Marshal(w *WorkItem) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(w); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

var prNumberRE = regexp.MustCompile(`^[1-9][0-9]{0,9}$`)

// PRInRepo reports whether pr is a pull request URL in repo. An empty repo
// matches nothing.
func PRInRepo(repo, pr string) bool {
	if repo == "" {
		return false
	}
	n, ok := strings.CutPrefix(pr, "https://github.com/"+repo+"/pull/")
	return ok && prNumberRE.MatchString(n)
}
