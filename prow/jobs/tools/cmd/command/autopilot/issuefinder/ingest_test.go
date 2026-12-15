package issuefinder

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/apichanges/findingsblock"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

var cfg = Config{BotLogin: "ack-bot", Team: map[string]bool{"maintainer": true}, Now: "2026-11-11T08:30:00Z"}

func issueWith(t *testing.T, n int, open bool, h findingsblock.Header, lines ...findingsblock.Line) Issue {
	block, omitted := findingsblock.Format(h, lines, 1<<16)
	require.Zero(t, omitted)
	return Issue{
		Number: n, URL: fmt.Sprintf("https://github.com/aws-controllers-k8s/ack-private/issues/%d", n),
		Open: open, Author: "ack-bot",
		Labels: []string{"ack/api-change-detected", "kind/api-change", "service/s3"},
		Body:   "<!-- ack-api-change-begin -->\nprose\n" + block + "<!-- ack-api-change-end -->\n",
	}
}

// truncate marks an issue's block as having dropped one line.
func truncate(t *testing.T, is Issue) Issue {
	t.Helper()
	require.Contains(t, is.Body, "omitted=0")
	is.Body = strings.Replace(is.Body, "omitted=0", "omitted=1", 1)
	return is
}

// bumpKey is declared in classify_test.go.
const modeKey = "api-change|s3|Bucket|spec:Mode|needs-config"

var regenZeta = findingsblock.Line{Class: "spec-field", Kind: "Bucket", Subject: "Zeta", Bucket: findingsblock.BucketRegen}

func TestIngestCreatesItems(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	res := Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField, newTable, quoteRes)}, items)

	assert.ElementsMatch(t, []string{
		bumpKey, modeKey, "api-change|s3|Table|new-resource", "api-change|s3|Quote|transient:Quote|manual-review",
	}, res.Changed)
	assert.Empty(t, res.Skipped)
	for _, w := range items {
		assert.Equal(t, ledger.Detected, w.State)
		assert.Equal(t, []ledger.Transition{{TS: cfg.Now, To: ledger.Detected, By: "issue-finder", Reason: "issue #27"}}, w.History)
	}
	assert.Equal(t, []string{bumpKey}, items[modeKey].DependsOn)
}

// historyLen counts every history entry across items.
func historyLen(items map[string]*ledger.WorkItem) int {
	n := 0
	for _, w := range items {
		n += len(w.History)
	}
	return n
}

func TestIngestIsIdempotent(t *testing.T) {
	later := cfg
	later.Now = "2026-11-11T20:30:00Z"
	listed := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	gone := issueWith(t, 27, true, s3Header, regenABAC)
	closed := issueWith(t, 27, false, s3Header, regenABAC, modeField)
	completed := closed
	completed.StateReason = "completed"
	wontfix := listed
	wontfix.Comments = []Comment{{Author: "maintainer", Body: "/autopilot wontfix " + ledger.KeyHash(modeKey)}}
	hidden := listed
	hidden.Comments = []Comment{{Author: "maintainer", Body: "<!--\n/autopilot wontfix " + ledger.KeyHash(modeKey) + "\n-->"}}
	dispatch := func(items map[string]*ledger.WorkItem) {
		w := items[modeKey]
		w.State = ledger.Running
		w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.Running, By: "dispatcher"})
	}
	for _, tc := range []struct {
		name string
		// steps run after the seed; the last is repeated and must be a no-op.
		steps [][]Issue
		edit  func(map[string]*ledger.WorkItem)
	}{
		{name: "refresh", steps: [][]Issue{{listed}}},
		{name: "supersede", steps: [][]Issue{{gone}}},
		{name: "close", steps: [][]Issue{{closed}}},
		{name: "close as completed", steps: [][]Issue{{completed}}},
		{name: "wontfix", steps: [][]Issue{{wontfix}}},
		{name: "hidden wontfix", steps: [][]Issue{{hidden}}},
		{name: "revive", steps: [][]Issue{{gone}, {listed}}},
		{name: "revive on another issue", steps: [][]Issue{{gone}, {gone, issueWith(t, 40, true, s3Header, regenABAC, modeField)}}},
		{name: "reopen", steps: [][]Issue{{closed}, {listed}}},
		{name: "wontfix of a dispatched item", steps: [][]Issue{{wontfix}}, edit: dispatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := map[string]*ledger.WorkItem{}
			Ingest(cfg, []Issue{listed}, items)
			if tc.edit != nil {
				tc.edit(items)
			}
			for _, issues := range tc.steps {
				Ingest(cfg, issues, items)
			}
			n := historyLen(items)
			res := Ingest(later, tc.steps[len(tc.steps)-1], items)
			assert.Empty(t, res.Changed)
			assert.Equal(t, n, historyLen(items), "new history entries")
		})
	}
}

func TestIngestCountsTrustedIssues(t *testing.T) {
	stranger := issueWith(t, 1, true, s3Header, modeField)
	stranger.Author = "someone"
	noBlock := issueWith(t, 2, true, s3Header, modeField)
	noBlock.Body = "no region"
	closed := issueWith(t, 3, false, s3Header, modeField)
	res := Ingest(cfg, []Issue{stranger, noBlock, closed}, map[string]*ledger.WorkItem{})
	// The unreadable body and the closed issue still count: their author and
	// labels check out.
	assert.Equal(t, 2, res.Trusted)
}

func TestIngestIsOrderIndependent(t *testing.T) {
	// The maintainer closed #27; the detector then filed #40 re-listing the
	// same findings.
	seed := func() map[string]*ledger.WorkItem {
		items := map[string]*ledger.WorkItem{}
		Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
		return items
	}
	closed := issueWith(t, 27, false, s3Header, regenABAC, modeField)
	open := issueWith(t, 40, true, s3Header, regenABAC, modeField)

	a, b := seed(), seed()
	resA := Ingest(cfg, []Issue{closed, open}, a)
	resB := Ingest(cfg, []Issue{open, closed}, b)
	assert.Equal(t, resA, resB)
	for k := range a {
		wa, err := ledger.Marshal(a[k])
		require.NoError(t, err)
		wb, err := ledger.Marshal(b[k])
		require.NoError(t, err)
		assert.Equal(t, string(wa), string(wb), k)
	}
	assert.Len(t, b, len(a))
}

func TestIngestClosedIssueWinsOverNewerOpenIssue(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	res := Ingest(cfg, []Issue{issueWith(t, 40, true, s3Header, regenABAC, modeField), issueWith(t, 27, false, s3Header)}, items)
	for _, k := range []string{bumpKey, modeKey} {
		assert.Equal(t, ledger.WontFix, items[k].State, k)
		assert.Equal(t, &ledger.Verdict{Outcome: "wont_fix:product_decision", Reason: "ISSUE_CLOSED"}, items[k].Verdict, k)
	}
	// WONT_FIX is a deliberate dismissal: its reappearance is not reported.
	assert.Empty(t, res.Skipped)
}

func TestIngestNewestOpenIssueOwnsSharedKeys(t *testing.T) {
	older := issueWith(t, 30, true, s3Header, regenABAC, modeField)
	newer := issueWith(t, 40, true, s3Header, regenABAC, modeField)
	for _, order := range [][]Issue{{older, newer}, {newer, older}} {
		items := map[string]*ledger.WorkItem{}
		Ingest(cfg, order, items)
		assert.Equal(t, newer.URL, items[modeKey].Links.ViewIssue)
		assert.Equal(t, newer.URL, items[bumpKey].Links.ViewIssue)

		// Swapping the input order on the next run changes nothing.
		res := Ingest(cfg, []Issue{order[1], order[0]}, items)
		assert.Empty(t, res.Changed)
	}
}

func TestIngestRefreshUpdatesClassification(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, modeField)}, items)
	require.Equal(t, "config-only", items[modeKey].ChangeClass)

	hook := modeField
	hook.Work = "custom-hook"
	res := Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, hook)}, items)
	assert.Equal(t, []string{modeKey}, res.Changed)
	w := items[modeKey]
	assert.Equal(t, "hand-written-code", w.ChangeClass)
	assert.Equal(t, "custom-hook", w.DetectorWork)
	assert.Equal(t, findingsblock.BucketNeedsConfig, w.GapClass)
	assert.Equal(t, "human-merge", w.AutonomyLevel)
	assert.Equal(t, 4, w.PriorityBand)
	assert.Equal(t, "Bucket", w.Resource)
	assert.Equal(t, "Mode", w.FieldPath)
	assert.Equal(t, ledger.Detected, w.State)
}

func TestIngestRefreshKeepsTriagedClassification(t *testing.T) {
	is := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{is}, items)
	// The Dispatcher's verdict may only make the class or level stricter.
	w := items[modeKey]
	require.Equal(t, "config-only", w.ChangeClass)
	w.State = ledger.Triaged
	w.ChangeClass, w.GapClass, w.AutonomyLevel, w.PriorityBand = "hand-written-code", "triaged-gap", "human-merge", 1
	w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.Triaged, By: "dispatcher"})
	want, err := ledger.Marshal(w)
	require.NoError(t, err)

	// The block still says config-only work.
	res := Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, res.Changed)
	got, err := ledger.Marshal(items[modeKey])
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))

	// Evidence still refreshes on a triaged item; the triage verdict stays.
	rebased := s3Header
	rebased.From = "v1.50.0"
	res = Ingest(cfg, []Issue{issueWith(t, 27, true, rebased, regenABAC, modeField)}, items)
	assert.Contains(t, res.Changed, modeKey)
	w = items[modeKey]
	assert.Equal(t, "v1.50.0", w.Evidence.SDKFrom)
	assert.Equal(t, "hand-written-code", w.ChangeClass)
	assert.Equal(t, "triaged-gap", w.GapClass)
	assert.Equal(t, "human-merge", w.AutonomyLevel)
	assert.Equal(t, 1, w.PriorityBand)
	assert.Equal(t, ledger.Triaged, w.State)
}

// Items ingested before FieldPath was cleared for resource classes still carry
// the Subject there. Refreshing clears it without reclassifying or re-keying.
func TestIngestClearsStaleFieldPathOnResourceManualReview(t *testing.T) {
	const quoteKey = "api-change|s3|Quote|transient:Quote|manual-review"
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, quoteRes)}, items)
	w := items[quoteKey]
	require.NotNil(t, w)
	w.FieldPath = "Quote"
	w.State = ledger.Triaged
	w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.Triaged, By: "dispatcher"})

	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, quoteRes)}, items)
	w = items[quoteKey]
	require.NotNil(t, w, "the key still uses Subject")
	assert.Empty(t, w.FieldPath)
	assert.Equal(t, "transient-resource", w.DetectorWork)
	assert.Equal(t, ledger.Triaged, w.State, "DetectorWork is unchanged, so no reclassification")
}

func TestIngestRetriagesWhenDetectorReclassifies(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
	w := items[modeKey]
	require.Equal(t, "config-only", w.ChangeClass)
	require.Equal(t, "create-only", w.DetectorWork)
	w.State = ledger.Triaged
	w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.Triaged, By: "dispatcher"})

	// The detector now says the same key needs a hook.
	hooked := modeField
	hooked.Work = "hook"
	is := issueWith(t, 27, true, s3Header, regenABAC, hooked)
	res := Ingest(cfg, []Issue{is}, items)
	assert.Contains(t, res.Changed, modeKey)
	w = items[modeKey]
	assert.Equal(t, ledger.Detected, w.State)
	assert.Equal(t, "hook", w.DetectorWork)
	assert.Equal(t, "hand-written-code", w.ChangeClass)
	assert.Equal(t, "human-merge", w.AutonomyLevel)
	last := w.History[len(w.History)-1]
	assert.Equal(t, ledger.Detected, last.To)
	assert.Equal(t, "DETECTOR_RECLASSIFIED", last.Reason)
	assert.Equal(t, cfg.Now, last.TS)

	res = Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, res.Changed)
}

// A changed server-default mark changes what triage must decide, so a triaged
// item goes back to DETECTED even when its Work is the same.
func TestIngestRetriagesWhenServerDefaultMarkChanges(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
	w := items[modeKey]
	require.False(t, w.ServerDefault)
	w.State = ledger.Triaged
	w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.Triaged, By: "dispatcher"})

	marked := modeField
	marked.ServerDefault = true
	is := issueWith(t, 27, true, s3Header, regenABAC, marked)
	res := Ingest(cfg, []Issue{is}, items)
	assert.Contains(t, res.Changed, modeKey)
	w = items[modeKey]
	assert.Equal(t, ledger.Detected, w.State)
	assert.True(t, w.ServerDefault)
	assert.Equal(t, "create-only", w.DetectorWork)
	assert.Equal(t, "DETECTOR_RECLASSIFIED", w.History[len(w.History)-1].Reason)

	res = Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, res.Changed)
}

// TestIngestRegenLineBecomesServerDefault: the fingerprint ignores bucket and
// work, so a detector change can move a field already ingested as regeneration
// into needs-config under the same issue text. It becomes a new item that
// depends on the bump, and a finder-owned bump drops it from its evidence. A
// bump already dispatched is left alone: its PR regenerates every field, and
// the server-default gate decides when it may merge.
func TestIngestRegenLineBecomesServerDefault(t *testing.T) {
	const bump = "sdk-bump|s3|*|service/s3/v1.97.3"
	colorRegen := findingsblock.Line{Class: "spec-field", Kind: "Bucket", Subject: "Color", Bucket: findingsblock.BucketRegen}
	colorSD := findingsblock.Line{Class: "spec-field", Kind: "Bucket", Subject: "Color",
		Bucket: findingsblock.BucketNeedsConfig, Work: "server-default", ServerDefault: true}
	const colorKey = "api-change|s3|Bucket|spec:Color|needs-config"

	for _, dispatched := range []bool{false, true} {
		items := map[string]*ledger.WorkItem{}
		Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, colorRegen)}, items)
		require.Equal(t, []string{"Bucket.ABAC", "Bucket.Color"}, items[bump].Evidence.Findings)
		if dispatched {
			b := items[bump]
			b.State = ledger.PRReady
			b.Links.PR = "https://github.com/aws-controllers-k8s/s3-controller/pull/9"
			b.History = append(b.History, ledger.Transition{TS: cfg.Now, To: ledger.PRReady, By: "dispatcher"})
		}

		res := Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, colorSD)}, items)
		assert.Contains(t, res.Changed, colorKey)
		w := items[colorKey]
		require.NotNil(t, w)
		assert.Equal(t, ledger.Detected, w.State)
		assert.Equal(t, "server-default", w.DetectorWork)
		assert.True(t, w.ServerDefault)
		assert.Equal(t, "config-only", w.ChangeClass)
		assert.Equal(t, []string{bump}, w.DependsOn)
		if dispatched {
			assert.Equal(t, ledger.PRReady, items[bump].State)
			assert.Equal(t, []string{"Bucket.ABAC", "Bucket.Color"}, items[bump].Evidence.Findings,
				"a dispatched bump is not refreshed")
		} else {
			assert.Equal(t, []string{"Bucket.ABAC"}, items[bump].Evidence.Findings)
		}
	}
}

func TestIngestDoesNotSupersedeKeyListedByAnotherOpenIssue(t *testing.T) {
	seed := func() map[string]*ledger.WorkItem {
		items := map[string]*ledger.WorkItem{}
		Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
		require.Equal(t, issueWith(t, 27, true, s3Header).URL, items[modeKey].Links.ViewIssue)
		return items
	}
	// #27's complete block drops the key; open #40 still lists it.
	dropped := issueWith(t, 27, true, s3Header, regenABAC)
	lister := issueWith(t, 40, true, s3Header, regenABAC, modeField)

	a, b := seed(), seed()
	resA := Ingest(cfg, []Issue{dropped, lister}, a)
	resB := Ingest(cfg, []Issue{lister, dropped}, b)
	assert.Equal(t, resA, resB)
	for _, items := range []map[string]*ledger.WorkItem{a, b} {
		w := items[modeKey]
		assert.False(t, w.State.Terminal(), w.State)
		assert.Equal(t, ledger.Detected, w.State)
		assert.Nil(t, w.Verdict)
		assert.Equal(t, lister.URL, w.Links.ViewIssue)
	}
	for k := range a {
		wa, err := ledger.Marshal(a[k])
		require.NoError(t, err)
		wb, err := ledger.Marshal(b[k])
		require.NoError(t, err)
		assert.Equal(t, string(wa), string(wb), k)
	}
	assert.Len(t, b, len(a))
}

// dispatcherSupersede marks an item as superseded by the Dispatcher, which the
// finder must never undo.
func dispatcherSupersede(w *ledger.WorkItem) {
	w.State = ledger.Superseded
	w.Verdict = &ledger.Verdict{Outcome: "superseded", Reason: "DUPLICATE_OF other"}
	w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.Superseded, By: "dispatcher", Reason: "DUPLICATE_OF other"})
}

func TestIngestReportsTerminalReappearanceOncePerRun(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
	dispatcherSupersede(items[modeKey])
	want, err := ledger.Marshal(items[modeKey])
	require.NoError(t, err)

	// Two open issues bring the finding back in one run.
	res := Ingest(cfg, []Issue{issueWith(t, 30, true, s3Header, regenABAC, modeField), issueWith(t, 40, true, s3Header, regenABAC, modeField)}, items)
	got, err := ledger.Marshal(items[modeKey])
	require.NoError(t, err)
	assert.Equal(t, string(want), string(got))
	assert.NotContains(t, res.Changed, modeKey)
	var hits []string
	for _, s := range res.Skipped {
		if strings.Contains(s, modeKey) {
			hits = append(hits, s)
		}
	}
	assert.Equal(t, []string{"#30: " + modeKey + ": finding reappeared but item is SUPERSEDED; not reopened"}, hits)
}

func TestIngestWontfixReappearanceIsSilent(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	is := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	is.Comments = []Comment{{Author: "maintainer", Body: "/autopilot wontfix " + ledger.KeyHash(modeKey)}}
	Ingest(cfg, []Issue{is}, items)
	require.Equal(t, ledger.WontFix, items[modeKey].State)

	// A different issue lists the dismissed finding, run after run.
	for range 2 {
		res := Ingest(cfg, []Issue{is, issueWith(t, 40, true, s3Header, regenABAC, modeField)}, items)
		assert.Equal(t, ledger.WontFix, items[modeKey].State)
		assert.NotContains(t, res.Changed, modeKey)
		assert.Empty(t, res.Skipped)
	}
}

func TestIngestReportsUnmatchedWontfix(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	is := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	stray := ledger.KeyHash("api-change|s3|Bucket|spec:Nope|needs-config")
	is.Comments = []Comment{
		{Author: "maintainer", Body: "/autopilot wontfix " + stray},
		// Not a team member: ignored, not reported.
		{Author: "someone", Body: "/autopilot wontfix " + stray},
	}
	res := Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, res.Changed)
	require.Len(t, res.Skipped, 1)
	assert.True(t, strings.HasPrefix(res.Skipped[0], "#27: "), res.Skipped[0])
	assert.Contains(t, res.Skipped[0], stray)
	assert.Contains(t, res.Skipped[0], "matches no finder-owned item")
}

func TestIngestAppliedWontfixIsSilentOnLaterRuns(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	is := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	cmd := "/autopilot wontfix " + ledger.KeyHash(modeKey)
	// A duplicate command in the same run is also silent once applied.
	is.Comments = []Comment{{Author: "maintainer", Body: cmd}, {Author: "maintainer", Body: cmd}}
	res := Ingest(cfg, []Issue{is}, items)
	assert.Equal(t, []string{modeKey}, res.Changed)
	assert.Empty(t, res.Skipped)
	require.Equal(t, ledger.WontFix, items[modeKey].State)

	// The issue still lists the finding and still carries the old comment.
	res = Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, res.Changed)
	assert.Empty(t, res.Skipped)
}

func TestIngestWontfixOfTerminalItemIsSilent(t *testing.T) {
	for _, st := range []ledger.State{ledger.Done, ledger.Superseded, ledger.WontFix} {
		t.Run(string(st), func(t *testing.T) {
			items := map[string]*ledger.WorkItem{}
			Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
			w := items[modeKey]
			w.State = st
			w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: st, By: "test"})
			want, err := ledger.Marshal(w)
			require.NoError(t, err)

			// The finding is gone, but the old comment is still on the issue.
			is := issueWith(t, 27, true, s3Header, regenABAC)
			is.Comments = []Comment{{Author: "maintainer", Body: "/autopilot wontfix " + ledger.KeyHash(modeKey)}}
			res := Ingest(cfg, []Issue{is}, items)
			assert.NotContains(t, res.Changed, modeKey)
			assert.Empty(t, res.Skipped)
			got, err := ledger.Marshal(items[modeKey])
			require.NoError(t, err)
			assert.Equal(t, string(want), string(got))
		})
	}
}

func TestIngestRevivesFindingThatCameBack(t *testing.T) {
	later := cfg
	later.Now = "2026-11-12T08:30:00Z"
	for _, n := range []int{27, 40} {
		t.Run(fmt.Sprintf("listed again by #%d", n), func(t *testing.T) {
			items := map[string]*ledger.WorkItem{}
			Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
			Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC)}, items)
			require.Equal(t, ledger.Superseded, items[modeKey].State)

			again := issueWith(t, n, true, s3Header, regenABAC, modeField)
			res := Ingest(later, []Issue{again}, items)
			w := items[modeKey]
			assert.Contains(t, res.Changed, modeKey)
			assert.Empty(t, res.Skipped)
			assert.Equal(t, ledger.Detected, w.State)
			assert.Nil(t, w.Verdict)
			assert.Equal(t, ledger.Transition{TS: later.Now, To: ledger.Detected, By: "issue-finder", Reason: "FINDING_RETURNED"}, w.History[len(w.History)-1])
			assert.Equal(t, 1, w.Generation)
			assert.Equal(t, again.URL, w.Links.ViewIssue)
			assert.Equal(t, []string{bumpKey}, w.DependsOn)

			// Steady state from here on.
			res = Ingest(later, []Issue{again}, items)
			assert.Empty(t, res.Changed)
		})
	}
}

// A revived item is triaged again from scratch: a proposal (and a review of
// it) made before the finding went away no longer applies. The record keeps
// its launch count, so no triage launch id repeats, and its log.
func TestIngestReviveRestartsTheTriageRecord(t *testing.T) {
	later := cfg
	later.Now = "2026-11-12T08:30:00Z"
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
	w := items[modeKey]
	id := ledger.TriageLaunchID(w, 1)
	w.Triage = &ledger.Triage{Mode: ledger.TriageModeAPI, Input: ledger.TriageInput(w), Runs: 1, Launches: 1,
		Proposal: &ledger.TriageProposal{LaunchID: id, Decision: ledger.DecisionFieldConfig, Class: "config-only", TS: cfg.Now},
		Log:      []ledger.TriageEvent{{TS: cfg.Now, Event: ledger.TriageProposed, LaunchID: id, Decision: ledger.DecisionFieldConfig}}}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC)}, items)
	require.Equal(t, ledger.Superseded, w.State)

	Ingest(later, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
	require.Equal(t, ledger.Detected, w.State)
	assert.Nil(t, w.Triage.Proposal)
	assert.Nil(t, w.Triage.Review)
	assert.Zero(t, w.Triage.Runs)
	assert.Equal(t, 1, w.Triage.Launches, "launch ids keep counting")
	assert.Equal(t, ledger.TriageInput(w), w.Triage.Input)
	require.Len(t, w.Triage.Log, 2)
	assert.Equal(t, ledger.TriageEvent{TS: later.Now, Event: ledger.TriageStale}, w.Triage.Log[1])
}

func TestIngestDoesNotReviveOtherTerminalItems(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*ledger.WorkItem)
	}{
		{"dispatcher supersede", dispatcherSupersede},
		{"done", func(w *ledger.WorkItem) {
			w.State = ledger.Done
			w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.Done, By: "dispatcher"})
		}},
		{"finding gone after a run", func(w *ledger.WorkItem) {
			// Hand-edited, but the finder must still not undo it.
			w.History = append(w.History,
				ledger.Transition{TS: cfg.Now, To: ledger.Running, By: "dispatcher"},
				ledger.Transition{TS: cfg.Now, To: ledger.Queued, By: "dispatcher"})
			move(w, ledger.Superseded, cfg.Now, "superseded", "FINDING_GONE")
		}},
		{"maintainer wontfix", func(w *ledger.WorkItem) {
			move(w, ledger.WontFix, cfg.Now, "wont_fix:product_decision", "MAINTAINER_WONTFIX by maintainer")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := map[string]*ledger.WorkItem{}
			Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
			tc.end(items[modeKey])
			want, err := ledger.Marshal(items[modeKey])
			require.NoError(t, err)

			// #27 lists the finding again: same issue, so nothing to report.
			res := Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
			assert.Empty(t, res.Changed)
			assert.Empty(t, res.Skipped)
			got, err := ledger.Marshal(items[modeKey])
			require.NoError(t, err)
			assert.Equal(t, string(want), string(got))
		})
	}
}

func TestIngestReportsWontfixOfDispatchedItem(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
	w := items[modeKey]
	w.State = ledger.Running
	w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.Running, By: "workflow"})

	is := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	is.Comments = []Comment{{Author: "maintainer", Body: "/autopilot wontfix " + ledger.KeyHash(modeKey)}}
	res := Ingest(cfg, []Issue{is}, items)
	assert.Equal(t, ledger.Running, items[modeKey].State)
	assert.Empty(t, res.Changed)
	assert.Equal(t, []string{"#27: /autopilot wontfix " + ledger.KeyHash(modeKey) + " by maintainer: item is RUNNING (already dispatched); not changed"}, res.Skipped)
}

func TestIngestIgnoresWontfixInFencedCode(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	cmd := "/autopilot wontfix " + ledger.KeyHash(modeKey)
	is := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	is.Comments = []Comment{
		{Author: "maintainer", Body: "To dismiss, run:\n```\n" + cmd + "\n```\n"},
		{Author: "maintainer", Body: "Or:\n~~~text\n" + cmd + "\n~~~\n"},
		// A longer opening fence is not closed by a shorter one.
		{Author: "maintainer", Body: "````\n```\n" + cmd + "\n````\n"},
		// An unclosed fence runs to the end of the comment.
		{Author: "maintainer", Body: "```\n" + cmd + "\n"},
	}
	res := Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, res.Changed)
	assert.Equal(t, ledger.Detected, items[modeKey].State)

	// After a closed fence, a command counts again.
	is.Comments = []Comment{{Author: "maintainer", Body: "```\nexample\n```\n" + cmd + "\n"}}
	Ingest(cfg, []Issue{is}, items)
	assert.Equal(t, ledger.WontFix, items[modeKey].State)
}

func TestIngestIgnoresWontfixInHTMLComment(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	cmd := "/autopilot wontfix " + ledger.KeyHash(modeKey)
	is := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	is.Comments = []Comment{
		{Author: "maintainer", Body: "looks fine\n<!-- " + cmd + " -->\n"},
		{Author: "maintainer", Body: "<!--\n" + cmd + "\n-->\n"},
		{Author: "maintainer", Body: "x <!-- a -->\n<!-- b\n" + cmd + "\n-->"},
		// An unclosed comment runs to the end.
		{Author: "maintainer", Body: "<!--\n" + cmd + "\n"},
	}
	res := Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, res.Changed)
	assert.Empty(t, res.Skipped)
	assert.Equal(t, ledger.Detected, items[modeKey].State)

	// After a closed comment, a command counts again.
	is.Comments = []Comment{{Author: "maintainer", Body: "<!-- note\nmore -->\n" + cmd + "\n"}}
	Ingest(cfg, []Issue{is}, items)
	assert.Equal(t, ledger.WontFix, items[modeKey].State)
}

func TestWithoutHTMLComments(t *testing.T) {
	for in, want := range map[string]string{
		"a<!-- x -->b":         "ab",
		"a\n<!--\nx\n-->\nb":   "a\n\n\n\nb",
		"a<!-- x":              "a",
		"a<!-- x -->b<!--y-->": "ab",
		"no comment":           "no comment",
		"a-->b":                "a-->b",
	} {
		assert.Equal(t, want, withoutHTMLComments(in), in)
	}
}

func TestIngestSkipsUntrustedIssues(t *testing.T) {
	stranger := issueWith(t, 1, true, s3Header, modeField)
	stranger.Author = "someone"
	unlabelled := issueWith(t, 2, true, s3Header, modeField)
	unlabelled.Labels = []string{"service/s3"}
	twoServices := issueWith(t, 3, true, s3Header, modeField)
	twoServices.Labels = append(twoServices.Labels, "service/iam")
	noBlock := issueWith(t, 4, true, s3Header, modeField)
	noBlock.Body = "<!-- ack-api-change-begin -->\nprose only\n<!-- ack-api-change-end -->\n"
	wrongService := issueWith(t, 5, true, findingsblock.Header{Service: "iam", From: "a", To: "b"}, modeField)
	// The label service becomes part of a repo name; the block agrees with
	// the label, so only the name check stops these.
	var badNames []Issue
	for i, svc := range []string{"x/../y", "S3", "", "s3-controller", "s 3"} {
		is := issueWith(t, 6+i, true, findingsblock.Header{Service: svc, From: "a", To: "b"}, modeField)
		is.Labels = []string{"ack/api-change-detected", "service/" + svc}
		badNames = append(badNames, is)
	}

	items := map[string]*ledger.WorkItem{}
	res := Ingest(cfg, append([]Issue{wrongService, stranger, unlabelled, twoServices, noBlock}, badNames...), items)
	assert.Empty(t, items)
	want := []string{
		`#1: author "someone" is not "ack-bot"`,
		"#2: missing label ack/api-change-detected",
		"#3: want exactly one service/ label, got 2",
		"#4: no findings block",
		`#5: block service "iam" != label service "s3"`,
		`#6: label service "x/../y" is not a service name`,
		`#7: label service "S3" is not a service name`,
		`#8: label service "" is not a service name`,
		`#9: label service "s3-controller" is not a service name`,
		`#10: label service "s 3" is not a service name`,
	}
	require.Len(t, res.Skipped, len(want))
	for i, w := range want {
		assert.Contains(t, res.Skipped[i], w)
	}
}

func TestIngestSkipsIssueWithoutRegion(t *testing.T) {
	is := issueWith(t, 27, true, s3Header, modeField)
	// The block is there, but outside any generated region.
	is.Body = strings.NewReplacer("<!-- ack-api-change-begin -->\n", "", "<!-- ack-api-change-end -->\n", "").Replace(is.Body)
	require.Contains(t, is.Body, findingsblock.Begin)

	items := map[string]*ledger.WorkItem{}
	res := Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, items)
	require.Len(t, res.Skipped, 1)
	assert.Contains(t, res.Skipped[0], "#27: ")
	assert.Contains(t, res.Skipped[0], "generated region")
}

func TestIngestIgnoresBlockQuotedOutsideRegion(t *testing.T) {
	is := issueWith(t, 27, true, s3Header, modeField)
	// A maintainer's note quoting another block, one that would add a finding
	// and, read as a second block, make the issue unparseable.
	quoted, _ := findingsblock.Format(s3Header, []findingsblock.Line{newTable}, 1<<16)
	is.Body += "\n> Maintainer note, pasted from an old issue:\n" + quoted

	items := map[string]*ledger.WorkItem{}
	res := Ingest(cfg, []Issue{is}, items)
	assert.Empty(t, res.Skipped)
	assert.ElementsMatch(t, []string{bumpKey, modeKey}, res.Changed)
	assert.NotContains(t, items, "api-change|s3|Table|new-resource")
}

func TestIngestSupersedesGoneFindings(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	res := Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC)}, items)
	assert.Equal(t, []string{modeKey}, res.Changed)
	assert.Equal(t, ledger.Superseded, items[modeKey].State)
	assert.Equal(t, &ledger.Verdict{Outcome: "superseded", Reason: "FINDING_GONE"}, items[modeKey].Verdict)
	// The bump no longer has a dependent, but is otherwise unchanged.
	assert.Equal(t, ledger.Detected, items[bumpKey].State)
}

func TestIngestKeepsItemsWhenBlockWasTruncated(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	Ingest(cfg, []Issue{truncate(t, issueWith(t, 27, true, s3Header, regenABAC))}, items)
	assert.Equal(t, ledger.Detected, items[modeKey].State)
}

func TestIngestKeepsItemsWhenClassifySkipped(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	// Classify cannot key a subject holding "|", so the desired set is
	// incomplete and nothing may be superseded.
	bad := modeField
	bad.Subject = "Mo|de"
	res := Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, bad)}, items)
	assert.Equal(t, ledger.Detected, items[modeKey].State)
	assert.Empty(t, res.Changed)
	require.Len(t, res.Skipped, 1)
	assert.True(t, strings.HasPrefix(res.Skipped[0], "#27: finding "), res.Skipped[0])
}

func TestIngestIncompleteBlockKeepsBumpEvidence(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, regenZeta, modeField)}, items)
	require.Equal(t, []string{"Bucket.ABAC", "Bucket.Zeta"}, items[bumpKey].Evidence.Findings)

	// Truncation drops regen lines first; the bump must not shrink.
	res := Ingest(cfg, []Issue{truncate(t, issueWith(t, 27, true, s3Header, regenABAC, modeField))}, items)
	assert.Empty(t, res.Changed)
	assert.Equal(t, []string{"Bucket.ABAC", "Bucket.Zeta"}, items[bumpKey].Evidence.Findings)

	// Every regen line dropped: Classify still emits the bump, with no findings.
	res = Ingest(cfg, []Issue{truncate(t, issueWith(t, 27, true, s3Header, modeField))}, items)
	assert.Empty(t, res.Changed)
	assert.Equal(t, []string{"Bucket.ABAC", "Bucket.Zeta"}, items[bumpKey].Evidence.Findings)

	// A new finding in an incomplete block is added (union).
	regenNew := regenZeta
	regenNew.Subject = "New"
	res = Ingest(cfg, []Issue{truncate(t, issueWith(t, 27, true, s3Header, regenNew, modeField))}, items)
	assert.Equal(t, []string{bumpKey}, res.Changed)
	assert.Equal(t, []string{"Bucket.ABAC", "Bucket.New", "Bucket.Zeta"}, items[bumpKey].Evidence.Findings)

	// A complete block is authoritative and replaces the list.
	res = Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)
	assert.Equal(t, []string{bumpKey}, res.Changed)
	assert.Equal(t, []string{"Bucket.ABAC"}, items[bumpKey].Evidence.Findings)
}

func TestIngestNewSDKTargetSupersedesOldBump(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC)}, items)

	newer := s3Header
	newer.To = "service/s3/v1.98.0"
	Ingest(cfg, []Issue{issueWith(t, 27, true, newer, regenABAC)}, items)
	assert.Equal(t, ledger.Superseded, items[bumpKey].State)
	assert.Equal(t, ledger.Detected, items["sdk-bump|s3|*|service/s3/v1.98.0"].State)
}

func TestIngestClosedIssueDismissesItsItems(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

	res := Ingest(cfg, []Issue{issueWith(t, 27, false, s3Header, regenABAC, modeField)}, items)
	assert.ElementsMatch(t, []string{bumpKey, modeKey}, res.Changed)
	for _, w := range items {
		assert.Equal(t, ledger.WontFix, w.State)
		assert.Equal(t, &ledger.Verdict{Outcome: "wont_fix:product_decision", Reason: "ISSUE_CLOSED"}, w.Verdict)
	}
}

func TestIngestCloseVerdictFollowsStateReason(t *testing.T) {
	for _, tc := range []struct {
		stateReason string
		want        ledger.Verdict
	}{
		{"completed", ledger.Verdict{Outcome: "wont_fix:issue_closed_completed", Reason: "ISSUE_CLOSED:completed"}},
		{"not_planned", ledger.Verdict{Outcome: "wont_fix:product_decision", Reason: "ISSUE_CLOSED:not_planned"}},
		{"duplicate", ledger.Verdict{Outcome: "wont_fix:product_decision", Reason: "ISSUE_CLOSED:duplicate"}},
		{"", ledger.Verdict{Outcome: "wont_fix:product_decision", Reason: "ISSUE_CLOSED"}},
	} {
		t.Run(tc.stateReason, func(t *testing.T) {
			items := map[string]*ledger.WorkItem{}
			Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField)}, items)

			closed := issueWith(t, 27, false, s3Header, regenABAC, modeField)
			closed.StateReason = tc.stateReason
			res := Ingest(cfg, []Issue{closed}, items)
			assert.ElementsMatch(t, []string{bumpKey, modeKey}, res.Changed)
			for k, w := range items {
				assert.Equal(t, ledger.WontFix, w.State, k)
				assert.Equal(t, &tc.want, w.Verdict, k)
				assert.Equal(t, tc.want.Reason, w.History[len(w.History)-1].Reason, k)
			}
		})
	}
}

func TestIngestReopenRevivesItemsTheCloseDismissed(t *testing.T) {
	for _, stateReason := range []string{"completed", "not_planned", ""} {
		t.Run(stateReason, func(t *testing.T) {
			later := cfg
			later.Now = "2026-11-12T08:30:00Z"
			items := map[string]*ledger.WorkItem{}
			Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC, modeField, newTable)}, items)
			closed := issueWith(t, 27, false, s3Header, regenABAC, modeField, newTable)
			closed.StateReason = stateReason
			Ingest(cfg, []Issue{closed}, items)
			require.Equal(t, ledger.WontFix, items[modeKey].State)

			// Reopened; the block no longer lists the table.
			reopened := issueWith(t, 27, true, s3Header, regenABAC, modeField)
			reopened.StateReason = "reopened"
			res := Ingest(later, []Issue{reopened}, items)
			assert.ElementsMatch(t, []string{bumpKey, modeKey}, res.Changed)
			assert.Empty(t, res.Skipped)
			for _, k := range []string{bumpKey, modeKey} {
				w := items[k]
				assert.Equal(t, ledger.Detected, w.State, k)
				assert.Nil(t, w.Verdict, k)
				assert.Equal(t, ledger.Transition{TS: later.Now, To: ledger.Detected, By: "issue-finder", Reason: "ISSUE_REOPENED"}, w.History[len(w.History)-1], k)
			}
			// An item the reopened issue no longer lists stays dismissed.
			assert.Equal(t, ledger.WontFix, items["api-change|s3|Table|new-resource"].State)

			res = Ingest(later, []Issue{reopened}, items)
			assert.Empty(t, res.Changed)
		})
	}
}

func TestIngestReopenKeepsOtherDismissals(t *testing.T) {
	hash := ledger.KeyHash(modeKey)
	open27 := issueWith(t, 27, true, s3Header, regenABAC, modeField)
	closed27 := issueWith(t, 27, false, s3Header, regenABAC, modeField)
	for _, tc := range []struct {
		name string
		end  func(*testing.T, map[string]*ledger.WorkItem)
		// next is the run after the item was dismissed.
		next []Issue
	}{
		{"maintainer wontfix before the close", func(t *testing.T, items map[string]*ledger.WorkItem) {
			is := open27
			is.Comments = []Comment{{Author: "maintainer", Body: "/autopilot wontfix " + hash}}
			Ingest(cfg, []Issue{is}, items)
			Ingest(cfg, []Issue{closed27}, items)
		}, []Issue{open27}},
		{"dispatcher wontfix", func(t *testing.T, items map[string]*ledger.WorkItem) {
			w := items[modeKey]
			w.State = ledger.WontFix
			w.Verdict = &ledger.Verdict{Outcome: "wont_fix:product_decision", Reason: "ISSUE_CLOSED"}
			w.History = append(w.History, ledger.Transition{TS: cfg.Now, To: ledger.WontFix, By: "dispatcher", Reason: "ISSUE_CLOSED"})
		}, []Issue{open27}},
		// #27 stays closed; a newer issue lists the same key.
		{"closed issue, newer open issue", func(t *testing.T, items map[string]*ledger.WorkItem) {
			Ingest(cfg, []Issue{closed27}, items)
		}, []Issue{closed27, issueWith(t, 40, true, s3Header, regenABAC, modeField)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			items := map[string]*ledger.WorkItem{}
			Ingest(cfg, []Issue{open27}, items)
			tc.end(t, items)
			require.Equal(t, ledger.WontFix, items[modeKey].State)
			want, err := ledger.Marshal(items[modeKey])
			require.NoError(t, err)

			res := Ingest(cfg, tc.next, items)
			assert.NotContains(t, res.Changed, modeKey)
			got, err := ledger.Marshal(items[modeKey])
			require.NoError(t, err)
			assert.Equal(t, string(want), string(got))
		})
	}
}

func TestIngestWontfixCommandOnlyFromTeam(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	is := issueWith(t, 27, true, s3Header, modeField)
	Ingest(cfg, []Issue{is}, items)
	hash := ledger.KeyHash(modeKey)

	is.Comments = []Comment{{Author: "someone", Body: "/autopilot wontfix " + hash}}
	Ingest(cfg, []Issue{is}, items)
	assert.Equal(t, ledger.Detected, items[modeKey].State)

	is.Comments = append(is.Comments, Comment{Author: "maintainer", Body: "not needed\n/autopilot wontfix " + hash + "\n"})
	Ingest(cfg, []Issue{is}, items)
	assert.Equal(t, ledger.WontFix, items[modeKey].State)
	assert.Equal(t, "MAINTAINER_WONTFIX by maintainer", items[modeKey].Verdict.Reason)
	assert.Equal(t, ledger.Detected, items[bumpKey].State)
}

func TestIngestLeavesDispatchedItemsAlone(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, modeField)}, items)
	w := items[modeKey]
	w.State = ledger.Running
	w.History = append(w.History,
		ledger.Transition{TS: cfg.Now, To: ledger.Queued, By: "triage"},
		ledger.Transition{TS: cfg.Now, To: ledger.Running, By: "dispatcher"})

	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header)}, items)
	assert.Equal(t, ledger.Running, items[modeKey].State)
	Ingest(cfg, []Issue{issueWith(t, 27, false, s3Header)}, items)
	assert.Equal(t, ledger.Running, items[modeKey].State)
}

func TestIngestLeavesOnceDispatchedItemsAlone(t *testing.T) {
	items := map[string]*ledger.WorkItem{}
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, modeField)}, items)
	// A workflow ran the item and requeued it: pre-dispatch state, but it is
	// no longer the finder's.
	w := items[modeKey]
	w.History = append(w.History,
		ledger.Transition{TS: cfg.Now, To: ledger.Queued, By: "triage"},
		ledger.Transition{TS: cfg.Now, To: ledger.Running, By: "dispatcher"},
		ledger.Transition{TS: cfg.Now, To: ledger.Queued, By: "dispatcher", Reason: "requeue"})
	w.State = ledger.Queued
	require.False(t, w.FinderOwned())
	want, err := ledger.Marshal(w)
	require.NoError(t, err)
	unchanged := func(step string) {
		t.Helper()
		got, err := ledger.Marshal(items[modeKey])
		require.NoError(t, err)
		assert.Equal(t, string(want), string(got), step)
	}

	// Refresh: a new baseline would rewrite Evidence.SDKFrom on an owned item.
	rebased := s3Header
	rebased.From = "v1.50.0"
	res := Ingest(cfg, []Issue{issueWith(t, 27, true, rebased, modeField)}, items)
	unchanged("refresh")
	assert.NotContains(t, res.Changed, modeKey)

	// Wontfix from a team member.
	is := issueWith(t, 27, true, s3Header, modeField)
	is.Comments = []Comment{{Author: "maintainer", Body: "/autopilot wontfix " + ledger.KeyHash(modeKey)}}
	Ingest(cfg, []Issue{is}, items)
	unchanged("wontfix")

	// Finding gone from a complete block.
	Ingest(cfg, []Issue{issueWith(t, 27, true, s3Header, regenABAC)}, items)
	unchanged("finding gone")

	// Issue closed.
	Ingest(cfg, []Issue{issueWith(t, 27, false, s3Header, regenABAC)}, items)
	unchanged("close")
}

func TestIngestEmptyCommentAuthorIsNeverTeam(t *testing.T) {
	// Even a Team map that somehow holds "" must not let an authorless
	// comment (a deleted account, say) act.
	loose := cfg
	loose.Team = map[string]bool{"": true}
	items := map[string]*ledger.WorkItem{}
	is := issueWith(t, 27, true, s3Header, modeField)
	Ingest(loose, []Issue{is}, items)

	is.Comments = []Comment{{Author: "", Body: "/autopilot wontfix " + ledger.KeyHash(modeKey)}}
	Ingest(loose, []Issue{is}, items)
	assert.Equal(t, ledger.Detected, items[modeKey].State)
}

func TestIngestEmptyBotLoginTrustsNothing(t *testing.T) {
	noBot := cfg
	noBot.BotLogin = ""
	is := issueWith(t, 27, true, s3Header, modeField)
	is.Author = ""

	items := map[string]*ledger.WorkItem{}
	res := Ingest(noBot, []Issue{is}, items)
	assert.Empty(t, items)
	assert.Empty(t, res.Changed)
	require.Len(t, res.Skipped, 1)
	assert.Contains(t, res.Skipped[0], "#27: no bot login configured")
}
