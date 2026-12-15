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

package healthreport

import (
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/policy"
)

var update = flag.Bool("update", false, "rewrite testdata/report-2026-11-18.md")

// entry is "<ts> <STATE> [reason...]".
func entry(s string) ledger.Transition {
	f := strings.SplitN(s, " ", 3)
	t := ledger.Transition{TS: f[0], To: ledger.State(f[1]), By: "autopilot/dispatcher"}
	if len(f) == 3 {
		t.Reason = f[2]
	}
	return t
}

func fixtureItem(key string, history ...string) *ledger.WorkItem {
	svc := strings.Split(key, "|")[1]
	w := &ledger.WorkItem{
		Schema: ledger.Schema, Key: key, KeyHash: ledger.KeyHash(key), Generation: 1,
		Source: "api-change", Service: svc, Repo: "aws-controllers-k8s/" + svc + "-controller",
		ChangeClass: "SDK-bump", AutonomyLevel: "human-merge", PriorityBand: 3,
		Links: ledger.Links{ViewIssue: "https://github.com/aws-controllers-k8s/ack-private/issues/" + map[string]string{
			"s3": "11", "iam": "12", "rds": "13", "ec2": "14", "eks": "15"}[svc]},
	}
	for _, h := range history {
		w.History = append(w.History, entry(h))
	}
	w.State = w.History[len(w.History)-1].To
	return w
}

// fixture is a ledger with one item for each thing the report covers, on
// and around 2026-11-18.
func fixture() map[string]*ledger.WorkItem {
	pr := func(w *ledger.WorkItem, n string) *ledger.WorkItem {
		w.Links.PR = "https://github.com/" + w.Repo + "/pull/" + n
		return w
	}
	gated := pr(fixtureItem("sdk-bump|s3|*|service/s3/v1.2.0",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-17T08:00:00Z QUEUED NO_TRIAGE_NEEDED",
		"2026-11-18T01:00:00Z RUNNING autopilot-a-g1-r1", "2026-11-18T03:00:00Z GATING PR_OPENED",
		"2026-11-18T05:00:00Z PR_READY GATE_PASSED", "2026-11-18T05:00:00Z HUMAN_REVIEW MARKED_READY"), "7")
	gated.Usage = &ledger.Usage{Tokens: 1000, E2ERuns: 0}
	noChange := fixtureItem("sdk-bump|iam|*|service/iam/v1.3.0",
		"2026-11-18T00:00:00Z DETECTED", "2026-11-18T00:00:00Z QUEUED NO_TRIAGE_NEEDED",
		"2026-11-18T02:00:00Z RUNNING autopilot-b-g1-r1", "2026-11-18T04:00:00Z DONE COMPLETED_NO_CHANGE")
	noChange.Verdict = &ledger.Verdict{Outcome: "completed_no_change", Reason: "COMPLETED_NO_CHANGE"}
	escalated := fixtureItem("api-change|rds|DBInstance|spec:Mode|needs-config",
		"2026-11-16T08:00:00Z DETECTED", "2026-11-17T08:00:00Z QUEUED TRIAGE_ACCEPTED",
		"2026-11-17T20:00:00Z RUNNING autopilot-c-g1-r1", "2026-11-18T02:00:00Z QUEUED RETRY INFRA_NO_VERDICT",
		"2026-11-18T03:00:00Z RUNNING autopilot-c-g1-r2", "2026-11-18T09:00:00Z ESCALATED AMBIGUOUS_SPEC")
	escalated.ChangeClass = "config-only"
	escalated.Usage = &ledger.Usage{Tokens: 250000, E2ERuns: 2}
	escalated.Verdict = &ledger.Verdict{Outcome: "needs_human", Reason: "AMBIGUOUS_SPEC"}
	gateFailed := pr(fixtureItem("api-change|ec2|Vpc|spec:Ipv6|needs-config",
		"2026-11-15T08:00:00Z DETECTED", "2026-11-16T08:00:00Z QUEUED TRIAGE_ACCEPTED",
		"2026-11-17T08:00:00Z RUNNING autopilot-d-g1-r1", "2026-11-17T12:00:00Z GATING PR_OPENED",
		"2026-11-17T12:00:00Z GATING autopilot-d-g1-d1", "2026-11-18T06:00:00Z QUEUED RETRY GATE_FAILED"), "40")
	gateFailed.ChangeClass = "config-only"
	wontFix := fixtureItem("sdk-bump|eks|*|service/eks/v1.9.0",
		"2026-11-18T06:00:00Z DETECTED", "2026-11-18T06:00:00Z QUEUED NO_TRIAGE_NEEDED",
		"2026-11-18T07:00:00Z RUNNING autopilot-e-g1-r1", "2026-11-18T08:00:00Z WONT_FIX WONT_FIX_NOT_REAL")
	stalled := pr(fixtureItem("sdk-bump|s3|*|service/s3/v1.1.0",
		"2026-11-10T08:00:00Z DETECTED", "2026-11-10T08:00:00Z QUEUED NO_TRIAGE_NEEDED",
		"2026-11-16T08:00:00Z RUNNING autopilot-f-g1-r1", "2026-11-17T08:00:00Z GATING PR_OPENED",
		"2026-11-18T10:00:00Z ESCALATED GATE_STALLED"), "5")
	blocked := fixtureItem("api-change|s3|Bucket|spec:Mode|needs-config",
		"2026-11-10T08:00:00Z DETECTED", "2026-11-10T08:00:00Z TRIAGED NO_TRIAGE_NEEDED",
		"2026-11-10T08:00:00Z BLOCKED DEPENDS_ON sdk-bump|s3|*|service/s3/v1.2.0",
		"2026-11-12T08:00:00Z BLOCKED DEPENDS_ON sdk-bump|s3|*|service/s3/v1.2.0")
	queued := fixtureItem("sdk-bump|iam|*|service/iam/v1.4.0",
		"2026-11-15T08:00:00Z DETECTED", "2026-11-15T08:00:00Z QUEUED NO_TRIAGE_NEEDED")
	fresh := fixtureItem("sdk-bump|rds|*|service/rds/v2.0.0", "2026-11-18T12:00:00Z DETECTED")
	// Moved after the window: the report sees it QUEUED.
	later := fixtureItem("sdk-bump|ec2|*|service/ec2/v1.5.0",
		"2026-11-14T08:00:00Z DETECTED", "2026-11-14T08:00:00Z QUEUED NO_TRIAGE_NEEDED",
		"2026-11-19T01:00:00Z RUNNING autopilot-g-g1-r1")
	// A gate failure that exhausted attempts, earlier in the week.
	exhausted := pr(fixtureItem("sdk-bump|eks|*|service/eks/v1.8.0",
		"2026-11-12T08:00:00Z DETECTED", "2026-11-12T08:00:00Z QUEUED NO_TRIAGE_NEEDED",
		"2026-11-13T08:00:00Z RUNNING autopilot-h-g1-r3", "2026-11-14T01:00:00Z GATING PR_OPENED",
		"2026-11-14T02:00:00Z ESCALATED ATTEMPTS_EXHAUSTED"), "9")
	exhausted.Verdict = &ledger.Verdict{Outcome: "failed", Reason: "GATE_FAILED"}
	// Reaped with no attempts left.
	reaped := fixtureItem("sdk-bump|rds|*|service/rds/v1.9.0",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-17T08:00:00Z QUEUED NO_TRIAGE_NEEDED",
		"2026-11-18T05:00:00Z RUNNING autopilot-i-g1-r3", "2026-11-18T11:00:00Z ESCALATED ATTEMPTS_EXHAUSTED")
	reaped.Verdict = &ledger.Verdict{Outcome: "failed", Reason: "INFRA_NO_VERDICT"}
	// Text from outside: a key that tries to break out of its code span, and
	// links that are not GitHub's.
	hostile := fixtureItem("api-change|iam|Role|spec:`x`\n# heading|needs-config", "2026-11-18T13:00:00Z DETECTED")
	hostile.Links.ViewIssue = "javascript:alert(1)"
	hostile.Links.PR = "https://example.com/pull/1"
	// Closed as completed with its issue: not a dismissal.
	closed := fixtureItem("api-change|s3|Bucket|spec:Tags|needs-config",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-18T14:00:00Z WONT_FIX ISSUE_CLOSED:completed")
	closed.Verdict = &ledger.Verdict{Outcome: "wont_fix:issue_closed_completed", Reason: "ISSUE_CLOSED:completed"}
	// Its finding came back, then a triage run hit a model outage and the
	// item waits in its second triage round.
	revived := fixtureItem("api-change|iam|User|spec:Mode|needs-config",
		"2026-11-16T08:00:00Z DETECTED", "2026-11-17T08:00:00Z SUPERSEDED FINDING_GONE",
		"2026-11-18T15:00:00Z DETECTED FINDING_RETURNED", "2026-11-18T15:30:00Z DETECTED TRIAGE_FAILED MODEL_CALL_FAILED")
	revived.DetectorWork = "create-only"
	revived.Triage = &ledger.Triage{Mode: "propose", Rounds: 1, NotBefore: "2026-11-19T15:30:00Z", Log: []ledger.TriageEvent{
		{TS: "2026-11-16T09:00:00Z", Event: ledger.TriageProposed, LaunchID: "autopilot-m-g1-t1", Decision: ledger.DecisionFieldConfig},
		{TS: "2026-11-16T10:00:00Z", Event: ledger.ReviewRejected, LaunchID: "autopilot-m-g1-t1", Decision: ledger.DecisionFieldConfig, Override: ledger.DecisionFieldHook},
		{TS: "2026-11-18T15:10:00Z", Event: ledger.TriageRetried, LaunchID: "autopilot-m-g1-t2", By: "alice"},
	}}
	// An LLM lane's wont_fix goes to a person: a WONT_FIX run, escalated.
	llmWontFix := fixtureItem("api-change|ec2|Subnet|spec:Ipv6|needs-config",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-17T08:00:00Z QUEUED TRIAGE_ACCEPTED",
		"2026-11-18T16:00:00Z RUNNING autopilot-j-g1-r1", "2026-11-18T17:00:00Z ESCALATED NOT_IN_SDK")
	llmWontFix.ChangeClass = "config-only"
	llmWontFix.Verdict = &ledger.Verdict{Outcome: "wont_fix:aws_api_blocker", Reason: "NOT_IN_SDK"}
	// Infrastructure failures used up a generation: generation 2 waits a day.
	backoff := fixtureItem("sdk-bump|eks|*|service/eks/v1.10.0",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-17T08:00:00Z QUEUED NO_TRIAGE_NEEDED",
		"2026-11-18T18:00:00Z RUNNING autopilot-k-g1-r3", "2026-11-18T19:00:00Z QUEUED NEW_GENERATION 2 INFRA_JOB_ERROR")
	backoff.Generation, backoff.NotBefore = 2, "2026-11-19T19:00:00Z"
	// The gate's environment keeps failing: two short retries, then a long one.
	envRetry := pr(fixtureItem("api-change|rds|DBCluster|spec:Mode|needs-config",
		"2026-11-16T08:00:00Z DETECTED", "2026-11-16T08:00:00Z QUEUED TRIAGE_ACCEPTED",
		"2026-11-17T08:00:00Z RUNNING autopilot-l-g1-r1", "2026-11-17T10:00:00Z GATING PR_OPENED",
		"2026-11-17T10:00:00Z GATING autopilot-l-g1-d1", "2026-11-18T01:00:00Z RETRY_ENV GATE_ENV",
		"2026-11-18T02:00:00Z GATING autopilot-l-g1-d2", "2026-11-18T03:00:00Z RETRY_ENV GATE_NO_VERDICT",
		"2026-11-18T07:00:00Z GATING autopilot-l-g1-d3", "2026-11-18T20:00:00Z RETRY_ENV GATE_NO_VERDICT GATE_ENV_BACKOFF"), "41")
	envRetry.ChangeClass = "config-only"
	envRetry.Gate = &ledger.Gate{Source: ledger.GateSourceDod, LaunchID: "autopilot-l-g1-d3", EnvRetries: 2, EnvRounds: 1, Gates: 3}
	out := map[string]*ledger.WorkItem{}
	for _, w := range []*ledger.WorkItem{gated, noChange, escalated, gateFailed, wontFix, stalled, blocked, queued, fresh, later, exhausted, reaped, hostile,
		closed, revived, llmWontFix, backoff, envRetry} {
		out[w.Key] = w
	}
	return out
}

var reportDate = time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)

func testPolicy(t *testing.T) *policy.Policy {
	t.Helper()
	p, err := policy.Load("../policy/testdata")
	require.NoError(t, err)
	return &p
}

func TestRenderGolden(t *testing.T) {
	got, sum := Render(fixture(), testPolicy(t), nil, reportDate)
	golden := filepath.Join("testdata", "report-2026-11-18.md")
	if *update {
		require.NoError(t, os.WriteFile(golden, []byte(got), 0o644))
	}
	want, err := os.ReadFile(golden)
	require.NoError(t, err)
	assert.Equal(t, string(want), got)
	assert.Equal(t, Summary{Date: "2026-11-18", Items: 18, RunsCompleted: 2, RunsFailed: 4, Escalated: 4, GateFirstPass: 1, GateFirstFail: 1}, sum)
}

// TestRenderIsDeterministic: map order, later history and the wall clock
// do not change the report.
func TestRenderIsDeterministic(t *testing.T) {
	first, _ := Render(fixture(), testPolicy(t), nil, reportDate)
	for i := 0; i < 20; i++ {
		again, _ := Render(fixture(), testPolicy(t), nil, reportDate.Add(13*time.Hour))
		require.Equal(t, first, again)
	}
	// ESCALATED is final for the Dispatcher (an ATTEMPTS_EXHAUSTED
	// escalation is read with the item's verdict); every other item moves on.
	items := fixture()
	for _, w := range items {
		if w.State != ledger.Escalated {
			w.History = append(w.History, entry("2026-11-20T00:00:00Z ESCALATED LATER"))
		}
	}
	again, _ := Render(items, testPolicy(t), nil, reportDate)
	assert.Equal(t, first, again, "entries after the window change nothing")
}

func TestRenderEmptyLedger(t *testing.T) {
	got, sum := Render(nil, nil, errors.New("policy/autopilot.yaml: no such file"), reportDate)
	assert.Equal(t, Summary{Date: "2026-11-18"}, sum)
	assert.Contains(t, got, "Policy: unreadable (`policy/autopilot.yaml: no such file`).")
	assert.Contains(t, got, "| Runs without a result: failed / (completed + failed) | n/a | n/a |")
	assert.Contains(t, got, "| total | 0 |")
	assert.Contains(t, got, "Root causes: not generated (deterministic report only).")
}

func TestRenderEscapesLedgerText(t *testing.T) {
	got, _ := Render(fixture(), nil, nil, reportDate)
	assert.NotContains(t, got, "javascript:")
	assert.NotContains(t, got, "example.com")
	assert.NotContains(t, got, "\n# heading")
	assert.Contains(t, got, "`api-change|iam|Role|spec:'x''# heading|needs-config`")
}

func TestStateAt(t *testing.T) {
	w := fixtureItem("sdk-bump|s3|*|v", "2026-11-10T00:00:00Z QUEUED", "2026-11-11T00:00:00Z QUEUED again",
		"2026-11-12T00:00:00Z RUNNING", "bad-ts BLOCKED")
	s, since, ok := stateAt(w, time.Date(2026, 11, 11, 12, 0, 0, 0, time.UTC))
	assert.True(t, ok)
	assert.Equal(t, ledger.Queued, s)
	assert.Equal(t, time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC), since, "since the first of consecutive entries")
	_, _, ok = stateAt(w, time.Date(2026, 11, 9, 0, 0, 0, 0, time.UTC))
	assert.False(t, ok)
	s, _, _ = stateAt(w, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))
	assert.Equal(t, ledger.Running, s, "an unreadable time is skipped")
}

func TestSignature(t *testing.T) {
	w := fixtureItem("sdk-bump|s3|*|v", "2026-11-10T00:00:00Z RUNNING", "2026-11-10T01:00:00Z QUEUED RETRY BUILD_FAILED",
		"2026-11-10T02:00:00Z ESCALATED DEPENDENCY_DEAD sdk-bump|x", "2026-11-10T03:00:00Z ESCALATED lower case")
	assert.Equal(t, "BUILD_FAILED", signature(w, 1))
	assert.Equal(t, "DEPENDENCY_DEAD", signature(w, 2))
	assert.Equal(t, "INVALID_REASON", signature(w, 3))
	assert.Equal(t, "NO_REASON", token(""))

	w = fixtureItem("sdk-bump|s3|*|v", "2026-11-10T00:00:00Z RUNNING",
		"2026-11-10T01:00:00Z QUEUED NEW_GENERATION 2 INFRA_JOB_ERROR",
		"2026-11-10T02:00:00Z DETECTED TRIAGE_FAILED MODEL_CALL_FAILED",
		"2026-11-10T03:00:00Z RETRY_ENV GATE_NO_VERDICT GATE_ENV_BACKOFF",
		"2026-11-10T04:00:00Z ESCALATED GATE_ENV_EXHAUSTED")
	w.Verdict = &ledger.Verdict{Outcome: "failed", Reason: "GATE_NO_VERDICT"}
	assert.Equal(t, "INFRA_JOB_ERROR", signature(w, 1))
	assert.Equal(t, "TRIAGE:MODEL_CALL_FAILED", signature(w, 2), "triage apart from the runs")
	assert.Equal(t, "GATE_NO_VERDICT", signature(w, 3))
	assert.Equal(t, "GATE_NO_VERDICT", signature(w, 4), "what failed last")
}

// TestClosedCompletedIsNotADismissal: an issue closed as completed has its
// own row; one closed as not planned is a won't fix.
func TestClosedCompletedIsNotADismissal(t *testing.T) {
	completed := fixtureItem("api-change|s3|Bucket|spec:A|needs-config",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-18T14:00:00Z WONT_FIX ISSUE_CLOSED:completed")
	dismissed := fixtureItem("api-change|s3|Bucket|spec:B|needs-config",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-18T15:00:00Z WONT_FIX ISSUE_CLOSED:not_planned")
	got, _ := Render(map[string]*ledger.WorkItem{completed.Key: completed, dismissed.Key: dismissed}, nil, nil, reportDate)
	assert.Contains(t, got, "| Won't fix | 1 | 1 |")
	assert.Contains(t, got, "| Closed as completed (issue closed, wont_fix:issue_closed_completed) | 1 | 1 |")
}

// TestCodeDropsFormatCharacters: a bidi override or a
// zero-width character cannot reorder what a reader sees, and the cut is on
// a rune boundary.
func TestCodeDropsFormatCharacters(t *testing.T) {
	assert.Equal(t, "`a'b'c'd`", code("a\u202Eb\u200Bc\u2066d"))
	long := strings.Repeat("a", 156) + "é" + strings.Repeat("b", 10)
	got := code(long)
	assert.True(t, utf8.ValidString(got))
	assert.Equal(t, "`"+strings.Repeat("a", 156)+"é...`", got)
	assert.Equal(t, "`x'`", code("x\xff"))
}

// TestRenderListsOldItemsPerState: an item escalated days
// before the window is still listed, with its age, ahead of the queue.
func TestRenderListsOldItemsPerState(t *testing.T) {
	got, _ := Render(fixture(), testPolicy(t), nil, reportDate)
	esc := strings.Index(got, "ESCALATED (5 in total), oldest first:\n\n- 4d 22h since 2026-11-14T02:00:00Z ")
	queued := strings.Index(got, "QUEUED (4 in total), oldest first:")
	require.Positive(t, esc, got)
	assert.Greater(t, queued, esc)
	assert.Contains(t, got, "Not in this report, because the ledger records only what changed:")
	assert.NotContains(t, got, "Oncall reads this daily")
}

// TestRenderHoldIsNoEnvRetry: a switch that holds a RETRY_ENV item and then
// releases it adds two entries into RETRY_ENV, neither an env retry nor a
// failure.
func TestRenderHoldIsNoEnvRetry(t *testing.T) {
	w := fixtureItem("api-change|s3|Bucket|spec:A|needs-config",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-17T08:00:00Z QUEUED TRIAGE_ACCEPTED",
		"2026-11-17T09:00:00Z RUNNING autopilot-a-g1-r1", "2026-11-17T10:00:00Z GATING PR_OPENED",
		"2026-11-17T10:00:00Z GATING autopilot-a-g1-d1", "2026-11-18T01:00:00Z RETRY_ENV GATE_EXEC_JOB_ERRORED",
		"2026-11-18T02:00:00Z RETRY_ENV GATE_HELD", "2026-11-18T03:00:00Z RETRY_ENV GATE_RESUMED")
	got, _ := Render(map[string]*ledger.WorkItem{w.Key: w}, nil, nil, reportDate)
	assert.Contains(t, got, "| Gate environment retries (RETRY_ENV) / of which long back-offs (GATE_ENV_BACKOFF) | 1 / 0 | 1 / 0 |")
	assert.Contains(t, got, "1. `GATE_EXEC_JOB_ERRORED` (infrastructure): 1\n")
	assert.NotContains(t, got, "`GATE_HELD`")
	assert.NotContains(t, got, "`GATE_RESUMED`")
	assert.Contains(t, got, "RETRY_ENV (1 in total), oldest first:\n\n- 23h since 2026-11-18T01:00:00Z ", "a hold does not restart the wait")
}

// TestRenderGatePair: the dod gate's exec job failing on the PR's code is a
// first fail of the work's; an exec job Prow errored is an env retry.
func TestRenderGatePair(t *testing.T) {
	failed := fixtureItem("api-change|s3|Bucket|spec:A|needs-config",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-17T08:00:00Z QUEUED TRIAGE_ACCEPTED",
		"2026-11-18T01:00:00Z RUNNING autopilot-a-g1-r1", "2026-11-18T02:00:00Z GATING PR_OPENED",
		"2026-11-18T02:00:00Z GATING autopilot-a-g1-d1", "2026-11-18T04:00:00Z QUEUED RETRY GATE_EXEC_FAILED")
	errored := fixtureItem("api-change|iam|Role|spec:B|needs-config",
		"2026-11-17T08:00:00Z DETECTED", "2026-11-17T08:00:00Z QUEUED TRIAGE_ACCEPTED",
		"2026-11-18T01:00:00Z RUNNING autopilot-b-g1-r1", "2026-11-18T02:00:00Z GATING PR_OPENED",
		"2026-11-18T02:00:00Z GATING autopilot-b-g1-d1", "2026-11-18T04:00:00Z RETRY_ENV GATE_EXEC_JOB_ERRORED")
	got, sum := Render(map[string]*ledger.WorkItem{failed.Key: failed, errored.Key: errored}, nil, nil, reportDate)
	assert.Equal(t, 0, sum.GateFirstPass)
	assert.Equal(t, 1, sum.GateFirstFail)
	assert.Contains(t, got, "| Gate environment retries (RETRY_ENV) / of which long back-offs (GATE_ENV_BACKOFF) | 1 / 0 | 1 / 0 |")
	assert.Contains(t, got, "`GATE_EXEC_FAILED`: 1\n")
	assert.Contains(t, got, "`GATE_EXEC_JOB_ERRORED` (infrastructure): 1\n")
}
