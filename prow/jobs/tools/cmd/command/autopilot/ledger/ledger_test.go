package ledger

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestKeyHash(t *testing.T) {
	// sha256("a") = ca978112ca1bbdca…
	assert.Equal(t, "sha256:ca978112ca1bbdca", KeyHash("a"))
}

func TestStateDirs(t *testing.T) {
	for s, want := range map[State]string{
		Detected: "open", Running: "inflight", Done: "done",
		Superseded: "done", WontFix: "wontfix", Escalated: "escalated",
	} {
		got, ok := s.Dir()
		assert.True(t, ok, s)
		assert.Equal(t, want, got, s)
	}
	_, ok := State("BOGUS").Dir()
	assert.False(t, ok)
	assert.True(t, Detected.PreDispatch())
	assert.False(t, Running.PreDispatch())
	assert.True(t, WontFix.Terminal())
	assert.False(t, Detected.Terminal())
}

func sampleItem(key string) *WorkItem {
	return &WorkItem{
		Schema: Schema, Key: key, KeyHash: KeyHash(key), Generation: 1,
		Source: "api-change", Service: "s3", Repo: "aws-controllers-k8s/s3-controller",
		GapClass: "needs-config", ChangeClass: "config-only", AutonomyLevel: "human-merge",
		PriorityBand: 4, State: Detected,
		History: []Transition{{TS: "2026-11-11T08:30:00Z", To: Detected, By: "issue-finder"}},
	}
}

func TestMarshalIsDeterministicAndReadable(t *testing.T) {
	w := sampleItem("api-change|s3|Bucket|A->B|needs-config")
	a, err := Marshal(w)
	require.NoError(t, err)
	b, err := Marshal(w)
	require.NoError(t, err)
	assert.Equal(t, a, b)
	assert.Contains(t, string(a), `"key": "api-change|s3|Bucket|A->B|needs-config"`)
	assert.True(t, strings.HasSuffix(string(a), "}\n"))
}

func TestSaveLoadAndMove(t *testing.T) {
	root := t.TempDir()
	w := sampleItem("api-change|s3|Bucket|Mode|needs-config")
	require.NoError(t, Save(root, map[string]*WorkItem{w.Key: w}))
	assert.FileExists(t, filepath.Join(root, "workitems", "open", w.FileName()))

	w.State = WontFix
	w.History = append(w.History, Transition{TS: "2026-11-12T08:30:00Z", To: WontFix, By: "issue-finder"})
	require.NoError(t, Save(root, map[string]*WorkItem{w.Key: w}))
	assert.NoFileExists(t, filepath.Join(root, "workitems", "open", w.FileName()))
	assert.FileExists(t, filepath.Join(root, "workitems", "wontfix", w.FileName()))

	got, err := Load(root)
	require.NoError(t, err)
	assert.Equal(t, map[string]*WorkItem{w.Key: w}, got)
	assert.Empty(t, Lint(root))
}

func TestLoadEmptyLedger(t *testing.T) {
	got, err := Load(t.TempDir())
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestLoadRejectsUnknownFields(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "workitems", "open")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "x.json"), []byte(`{"surprise": 1}`), 0o644))
	_, err := Load(root)
	assert.ErrorContains(t, err, "surprise")
}

func TestLintFindsProblems(t *testing.T) {
	root := t.TempDir()
	write := func(dir, name string, w *WorkItem) {
		b, err := Marshal(w)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "workitems", dir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "workitems", dir, name), b, 0o644))
	}
	wrongDir := sampleItem("k1")
	write("done", wrongDir.FileName(), wrongDir)
	wrongHash := sampleItem("k2")
	wrongHash.KeyHash = "sha256:0000000000000000"
	write("open", wrongHash.FileName(), wrongHash)
	wrongHistory := sampleItem("k3")
	wrongHistory.State = Queued
	write("open", wrongHistory.FileName(), wrongHistory)

	errs := Lint(root)
	require.Len(t, errs, 3)
	joined := errors.Join(errs...).Error()
	for _, want := range []string{"belongs in workitems/open", "key_hash", "last history entry"} {
		assert.Equal(t, 1, strings.Count(joined, want), want)
	}
}

func TestEverDispatchedAndFinderOwned(t *testing.T) {
	at := func(to State) Transition { return Transition{TS: "2026-11-11T08:30:00Z", To: to, By: "t"} }
	cases := []struct {
		name       string
		state      State
		history    []Transition
		dispatched bool
		owned      bool
	}{
		{"fresh", Detected, []Transition{at(Detected)}, false, true},
		{"queued never run", Queued, []Transition{at(Detected), at(Queued)}, false, true},
		{"plan pending", PlanPending, []Transition{at(Detected), at(PlanPending)}, false, true},
		{"running", Running, []Transition{at(Queued), at(Running)}, true, false},
		{"back to blocked after run", Blocked, []Transition{at(Queued), at(Running), at(RetryEnv), at(Blocked)}, true, false},
		{"requeued after run", Queued, []Transition{at(Running), at(Queued)}, true, false},
		{"wontfix never run", WontFix, []Transition{at(Detected), at(WontFix)}, false, false},
		{"no history", Detected, nil, false, true},
		{"gating after queued", Gating, []Transition{at(Queued), at(Gating)}, true, false},
		{"escalated from pre-dispatch", Escalated, []Transition{at(Detected), at(Escalated)}, false, false},
		{"done from pre-dispatch", Done, []Transition{at(Detected), at(Done)}, false, false},
		{"superseded from pre-dispatch", Superseded, []Transition{at(Queued), at(Superseded)}, false, false},
	}
	for _, c := range cases {
		w := WorkItem{State: c.state, History: c.history}
		assert.Equal(t, c.dispatched, w.EverDispatched(), c.name)
		assert.Equal(t, c.owned, w.FinderOwned(), c.name)
	}
}

func TestSaveRejectsFileNameCollision(t *testing.T) {
	root := t.TempDir()
	a, b := sampleItem("k1"), sampleItem("k2")
	b.KeyHash = a.KeyHash // simulated collision; the hash no longer matches b's key
	err := Save(root, map[string]*WorkItem{a.Key: a, b.Key: b})
	assert.ErrorContains(t, err, "key_hash")
	assert.NoDirExists(t, filepath.Join(root, "workitems"))
}

func TestLintKeyValidation(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "workitems", "open")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	// empty key
	empty := sampleItem("")
	b, err := Marshal(empty)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, empty.FileName()), b, 0o644))
	// key with a raw invalid UTF-8 byte
	bad := sampleItem("k\x00")
	b, err = Marshal(bad)
	require.NoError(t, err)
	b = []byte(strings.Replace(string(b), `"key": "k\u0000"`, "\"key\": \"k\xff\"", 1))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad.json"), b, 0o644))

	joined := errors.Join(Lint(root)...).Error()
	assert.Contains(t, joined, "key is empty")
	assert.Contains(t, joined, "key is not valid UTF-8")
}

func TestEveryStateConstant(t *testing.T) {
	cases := []struct {
		state    State
		dir      string
		pre, end bool
	}{
		{Detected, "open", true, false},
		{Triaged, "open", true, false},
		{Queued, "open", true, false},
		{Blocked, "open", true, false},
		{PlanPending, "open", true, false},
		{Running, "inflight", false, false},
		{Gating, "inflight", false, false},
		{RetryEnv, "inflight", false, false},
		{PRReady, "inflight", false, false},
		{HumanReview, "inflight", false, false},
		{Feedback, "inflight", false, false},
		{MergeSoak, "inflight", false, false},
		{Stale, "inflight", false, false},
		{Merged, "inflight", false, false},
		{Released, "inflight", false, false},
		{Verified, "inflight", false, false},
		{Done, "done", false, true},
		{Superseded, "done", false, true},
		{WontFix, "wontfix", false, true},
		{Escalated, "escalated", false, false},
	}
	// Every state in the table, and no other, has a directory.
	assert.Len(t, stateDir, len(cases))
	for _, c := range cases {
		dir, ok := c.state.Dir()
		assert.True(t, ok, c.state)
		assert.Equal(t, c.dir, dir, c.state)
		assert.Equal(t, c.pre, c.state.PreDispatch(), "PreDispatch %s", c.state)
		assert.Equal(t, c.end, c.state.Terminal(), "Terminal %s", c.state)
	}
}

func TestMarshalGolden(t *testing.T) {
	w := &WorkItem{
		Schema: Schema, Key: "api-change|s3|Bucket|A->B|needs-config", KeyHash: "sha256:0123456789abcdef",
		Generation: 2, Source: "api-change", Service: "s3", Repo: "aws-controllers-k8s/s3-controller",
		Resource: "Bucket", FieldPath: "Spec.Mode", GapClass: "needs-config", ChangeClass: "config-only",
		AutonomyLevel: "human-merge", PriorityBand: 4, DetectorWork: "create-only",
		Evidence:  Evidence{SDKFrom: "v1.0.0", SDKTo: "v1.1.0", Findings: []string{"Bucket.Mode"}},
		DependsOn: []string{"sha256:fedcba9876543210"},
		State:     Blocked,
		Links:     Links{ViewIssue: "https://github.com/aws-controllers-k8s/ack-private/issues/27"},
		Verdict:   &Verdict{Outcome: "wontfix", Reason: "a<b & c"},
		History: []Transition{
			{TS: "2026-11-11T08:30:00Z", To: Detected, By: "issue-finder"},
			{TS: "2026-11-11T09:00:00Z", To: Blocked, By: "triage", Reason: "needs <config>"},
		},
	}
	got, err := Marshal(w)
	require.NoError(t, err)
	assert.Equal(t, goldenFull, string(got))

	// Zero values: nil slices and verdict marshal as null, omitempty fields vanish.
	min, err := Marshal(&WorkItem{})
	require.NoError(t, err)
	assert.Equal(t, goldenMin, string(min))

	// A non-nil empty slice is [] rather than null.
	empty, err := Marshal(&WorkItem{History: []Transition{}})
	require.NoError(t, err)
	assert.Equal(t, strings.Replace(goldenMin, `"history": null`, `"history": []`, 1), string(empty))
}

const goldenFull = `{
  "schema": "ack.autopilot.workitem/v1",
  "key": "api-change|s3|Bucket|A->B|needs-config",
  "key_hash": "sha256:0123456789abcdef",
  "generation": 2,
  "source": "api-change",
  "service": "s3",
  "repo": "aws-controllers-k8s/s3-controller",
  "resource": "Bucket",
  "field_path": "Spec.Mode",
  "gap_class": "needs-config",
  "change_class": "config-only",
  "autonomy_level": "human-merge",
  "priority_band": 4,
  "detector_work": "create-only",
  "evidence": {
    "sdk_from": "v1.0.0",
    "sdk_to": "v1.1.0",
    "findings": [
      "Bucket.Mode"
    ]
  },
  "depends_on": [
    "sha256:fedcba9876543210"
  ],
  "state": "BLOCKED",
  "links": {
    "view_issue": "https://github.com/aws-controllers-k8s/ack-private/issues/27"
  },
  "verdict": {
    "outcome": "wontfix",
    "reason": "a<b & c"
  },
  "history": [
    {
      "ts": "2026-11-11T08:30:00Z",
      "to": "DETECTED",
      "by": "issue-finder"
    },
    {
      "ts": "2026-11-11T09:00:00Z",
      "to": "BLOCKED",
      "by": "triage",
      "reason": "needs <config>"
    }
  ]
}
`
const goldenMin = `{
  "schema": "",
  "key": "",
  "key_hash": "",
  "generation": 0,
  "source": "",
  "service": "",
  "repo": "",
  "gap_class": "",
  "change_class": "",
  "autonomy_level": "",
  "priority_band": 0,
  "evidence": {},
  "state": "",
  "links": {},
  "verdict": null,
  "history": null
}
`

func writeRaw(t *testing.T, root, dir, name string, b []byte) string {
	t.Helper()
	d := filepath.Join(root, "workitems", dir)
	require.NoError(t, os.MkdirAll(d, 0o755))
	p := filepath.Join(d, name)
	require.NoError(t, os.WriteFile(p, b, 0o644))
	return p
}

func writeItem(t *testing.T, root, dir, name string, w *WorkItem) string {
	t.Helper()
	b, err := Marshal(w)
	require.NoError(t, err)
	return writeRaw(t, root, dir, name, b)
}

const evilHash = "sha256:../../../../victim"

func TestLoadRejectsCraftedKeyHash(t *testing.T) {
	root := t.TempDir()
	w := sampleItem("k1")
	w.KeyHash = evilHash
	writeItem(t, root, "open", "x.json", w)
	_, err := Load(root)
	assert.ErrorContains(t, err, "key_hash")
}

func TestSaveRejectsCraftedKeyHash(t *testing.T) {
	root := t.TempDir()
	victim := filepath.Join(root, "victim.json")
	require.NoError(t, os.WriteFile(victim, []byte("keep"), 0o644))
	ledgerRoot := filepath.Join(root, "a", "b", "c", "d")
	w := sampleItem("k1")
	w.KeyHash = evilHash
	err := Save(ledgerRoot, map[string]*WorkItem{w.Key: w})
	assert.ErrorContains(t, err, "key_hash")
	assert.NoDirExists(t, filepath.Join(ledgerRoot, "workitems"))
	b, err := os.ReadFile(victim)
	require.NoError(t, err)
	assert.Equal(t, "keep", string(b))
	// FileName never reflects the stored hash.
	assert.Equal(t, strings.TrimPrefix(KeyHash("k1"), "sha256:")+".json", w.FileName())
}

func TestSaveValidatesBeforeMoving(t *testing.T) {
	root := t.TempDir()
	a, b := sampleItem("a"), sampleItem("b")
	require.NoError(t, Save(root, map[string]*WorkItem{a.Key: a, b.Key: b}))

	a.State = WontFix
	a.History = append(a.History, Transition{TS: "2026-11-12T08:30:00Z", To: WontFix, By: "t"})
	b.State = State("BOGUS")
	err := Save(root, map[string]*WorkItem{a.Key: a, b.Key: b})
	assert.ErrorContains(t, err, "unknown state")
	assert.FileExists(t, filepath.Join(root, "workitems", "open", a.FileName()))
	assert.NoFileExists(t, filepath.Join(root, "workitems", "wontfix", a.FileName()))
	assert.FileExists(t, filepath.Join(root, "workitems", "open", b.FileName()))
}

func TestSaveRepairsWrongDir(t *testing.T) {
	root := t.TempDir()
	w := sampleItem("k1") // DETECTED belongs in open
	writeItem(t, root, "done", w.FileName(), w)
	require.NoError(t, Save(root, map[string]*WorkItem{w.Key: w}))
	assert.FileExists(t, filepath.Join(root, "workitems", "open", w.FileName()))
	assert.NoFileExists(t, filepath.Join(root, "workitems", "done", w.FileName()))
	assert.Empty(t, Lint(root))
	// No temp files left behind.
	entries, err := os.ReadDir(filepath.Join(root, "workitems", "open"))
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestLoadRejectsTrailingData(t *testing.T) {
	root := t.TempDir()
	b, err := Marshal(sampleItem("k1"))
	require.NoError(t, err)
	writeRaw(t, root, "open", "x.json", append(b, []byte("<<<<<<< HEAD\n")...))
	_, err = Load(root)
	assert.Error(t, err)
	writeRaw(t, root, "open", "x.json", append(b, b...))
	_, err = Load(root)
	assert.Error(t, err)
	assert.NotEmpty(t, Lint(root))
}

func TestLoadRejectsDuplicateKeyAcrossDirs(t *testing.T) {
	root := t.TempDir()
	w := sampleItem("k1")
	writeItem(t, root, "open", w.FileName(), w)
	writeItem(t, root, "done", w.FileName(), w)
	_, err := Load(root)
	assert.ErrorContains(t, err, "duplicate key")
}

func TestLintMessages(t *testing.T) {
	root := t.TempDir()
	unknown := sampleItem("k1")
	unknown.State = State("BOGUS")
	writeItem(t, root, "open", unknown.FileName(), unknown)
	misnamed := sampleItem("k2")
	writeItem(t, root, "open", "wrong.json", misnamed)
	dup := sampleItem("k3")
	writeItem(t, root, "open", dup.FileName(), dup)
	writeItem(t, root, "done", dup.FileName(), dup)

	joined := errors.Join(Lint(root)...).Error()
	assert.Contains(t, joined, `unknown state "BOGUS"`)
	assert.Contains(t, joined, "file name should be "+misnamed.FileName())
	assert.Contains(t, joined, `duplicate key "k3"`)
}

func TestLintServiceAndRepo(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*WorkItem)
		want string
	}{
		{"no repo", func(w *WorkItem) { w.Repo = "" }, "service, source and repo are required"},
		{"no service", func(w *WorkItem) { w.Service = "" }, "service, source and repo are required"},
		{"bad service", func(w *WorkItem) { w.Service, w.Repo = "x/../y", "aws-controllers-k8s/x/../y-controller" }, `service "x/../y" is not a service name`},
		{"upper-case service", func(w *WorkItem) { w.Service, w.Repo = "S3", "aws-controllers-k8s/S3-controller" }, `service "S3" is not a service name`},
		{"repo of another service", func(w *WorkItem) { w.Repo = "aws-controllers-k8s/iam-controller" }, `repo "aws-controllers-k8s/iam-controller" is not "aws-controllers-k8s/s3-controller"`},
		{"repo in another org", func(w *WorkItem) { w.Repo = "someone/s3-controller" }, `repo "someone/s3-controller" is not`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			w := sampleItem("k")
			tc.edit(w)
			writeItem(t, root, "open", w.FileName(), w)
			errs := Lint(root)
			require.Len(t, errs, 1)
			assert.ErrorContains(t, errs[0], tc.want)
		})
	}

	// Repo is built from Service only for the issue finder's items.
	root := t.TempDir()
	w := sampleItem("k")
	w.Source, w.Repo = "other", "aws-controllers-k8s/runtime"
	writeItem(t, root, "open", w.FileName(), w)
	assert.Empty(t, Lint(root))
}

func TestLintGenerationAndHistory(t *testing.T) {
	at := func(ts string, to State) Transition { return Transition{TS: ts, To: to, By: "t"} }
	for _, tc := range []struct {
		name string
		edit func(*WorkItem)
		want string
	}{
		{"generation 0", func(w *WorkItem) { w.Generation = 0 }, "generation 0, want 1 or more"},
		{"unknown state in history", func(w *WorkItem) {
			w.History = []Transition{at("2026-11-11T08:30:00Z", "BOGUS"), at("2026-11-11T08:30:00Z", Detected)}
		}, `history[0] moves to unknown state "BOGUS"`},
		{"ts not RFC 3339", func(w *WorkItem) {
			w.History = []Transition{at("yesterday", Detected)}
		}, `history[0] ts "yesterday" is not RFC 3339`},
		{"ts goes backwards", func(w *WorkItem) {
			w.History = []Transition{at("2026-11-11T08:30:00Z", Detected), at("2026-11-11T08:00:00Z", Detected)}
		}, "history[1] ts 2026-11-11T08:00:00Z is before the entry above it"},
		// Only UTC is accepted, so an offset cannot hide a step backwards.
		{"offset is not UTC", func(w *WorkItem) {
			w.History = []Transition{at("2026-11-11T08:30:00Z", Detected), at("2026-11-11T09:00:00+01:00", Detected)}
		}, `history[1] ts "2026-11-11T09:00:00+01:00" is not RFC 3339 UTC`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			w := sampleItem("k")
			tc.edit(w)
			writeItem(t, root, "open", w.FileName(), w)
			errs := Lint(root)
			require.Len(t, errs, 1)
			assert.ErrorContains(t, errs[0], tc.want)
		})
	}

	// Equal timestamps are fine: one run stamps every entry it adds alike.
	root := t.TempDir()
	w := sampleItem("k")
	w.Generation = 2
	w.History = []Transition{at("2026-11-11T08:30:00Z", Detected), at("2026-11-11T08:30:00Z", Queued), at("2026-11-12T08:30:00Z", Detected)}
	writeItem(t, root, "open", w.FileName(), w)
	assert.Empty(t, Lint(root))
}

func TestLintReportsStrayEntries(t *testing.T) {
	good := sampleItem("good")
	cases := map[string]func(t *testing.T, root string){
		"unknown dir": func(t *testing.T, root string) {
			writeItem(t, root, "wont_fix", good.FileName(), good)
		},
		"nested dir": func(t *testing.T, root string) {
			writeItem(t, root, filepath.Join("open", "nested"), good.FileName(), good)
		},
		"upper-case extension": func(t *testing.T, root string) {
			writeItem(t, root, "open", "X.JSON", good)
		},
		"other extension": func(t *testing.T, root string) {
			writeRaw(t, root, "open", "notes.txt", []byte("hi"))
		},
		"file at workitems top": func(t *testing.T, root string) {
			writeRaw(t, root, ".", "x.json", []byte("{}"))
		},
		"symlinked file": func(t *testing.T, root string) {
			target := writeItem(t, root, "open", good.FileName(), good)
			require.NoError(t, os.Symlink(target, filepath.Join(filepath.Dir(target), "link.json")))
		},
		"symlinked known dir": func(t *testing.T, root string) {
			outside := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(root, "workitems"), 0o755))
			require.NoError(t, os.Symlink(outside, filepath.Join(root, "workitems", "open")))
			require.NoError(t, os.WriteFile(filepath.Join(outside, good.FileName()), []byte("{}"), 0o644))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			setup(t, root)
			var stray []error
			for _, err := range Lint(root) {
				if strings.Contains(err.Error(), "not a regular .json file directly inside") {
					stray = append(stray, err)
				}
			}
			assert.NotEmpty(t, stray)
		})
	}
	t.Run("clean ledger has none", func(t *testing.T) {
		root := t.TempDir()
		require.NoError(t, Save(root, map[string]*WorkItem{good.Key: good}))
		assert.Empty(t, Lint(root))
	})
}

func TestNonDirectoryWorkitemsRoot(t *testing.T) {
	good := sampleItem("good")
	cases := map[string]func(t *testing.T, root string){
		"symlink": func(t *testing.T, root string) {
			outside := t.TempDir()
			require.NoError(t, os.Symlink(outside, filepath.Join(root, "workitems")))
		},
		"regular file": func(t *testing.T, root string) {
			require.NoError(t, os.WriteFile(filepath.Join(root, "workitems"), []byte("x"), 0o644))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			setup(t, root)
			_, err := Load(root)
			assert.ErrorContains(t, err, "workitems")
			assert.ErrorContains(t, Save(root, map[string]*WorkItem{good.Key: good}), "workitems")
			assert.NotEmpty(t, Lint(root))
			// Nothing was written through the link or into the file.
			if target, err := os.Readlink(filepath.Join(root, "workitems")); err == nil {
				entries, err := os.ReadDir(target)
				require.NoError(t, err)
				assert.Empty(t, entries)
			}
		})
	}
}

func TestSaveRefusesSymlinkedStateDir(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "workitems"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "workitems", "open")))
	w := sampleItem("k1")
	assert.Error(t, Save(root, map[string]*WorkItem{w.Key: w}))
	entries, err := os.ReadDir(outside)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestLoadRejectsMisnamedFile(t *testing.T) {
	root := t.TempDir()
	w := sampleItem("k1")
	writeItem(t, root, "open", "wrong.json", w)
	_, err := Load(root)
	assert.ErrorContains(t, err, "file name")
}

func runningItem(key string) *WorkItem {
	w := sampleItem(key)
	w.State = Running
	w.Attempts = &Attempts{Runs: 1, MaxRuns: 3}
	w.Claim = &Claim{LaunchID: "autopilot-0123456789abcdef-r1", Workflow: "sdk-bump", TS: "2026-11-12T09:00:00Z", Deadline: "2026-11-12T14:00:00Z"}
	w.Links.ProwJobs = []string{"autopilot-0123456789abcdef-r1"}
	w.History = append(w.History, Transition{TS: "2026-11-12T09:00:00Z", To: Running, By: "dispatcher"})
	return w
}

func TestStateHelpers(t *testing.T) {
	set := func(ss ...State) map[State]bool {
		m := map[State]bool{}
		for _, s := range ss {
			m[s] = true
		}
		return m
	}
	activeRun := set(Running, Gating, RetryEnv)
	openPR := set(PRReady, HumanReview, Feedback, MergeSoak, Stale)
	landed := set(Merged, Released, Verified, Done)
	require.NotEmpty(t, stateDir)
	for s := range stateDir {
		assert.Equal(t, activeRun[s], s.ActiveRun(), "ActiveRun %s", s)
		assert.Equal(t, openPR[s], s.OpenPR(), "OpenPR %s", s)
		assert.Equal(t, landed[s], s.Landed(), "Landed %s", s)
	}
}

func TestRunFieldsRoundTripAndLintClean(t *testing.T) {
	root := t.TempDir()
	w := runningItem("sdk-bump|s3|*|v1")
	require.NoError(t, Save(root, map[string]*WorkItem{w.Key: w}))
	assert.FileExists(t, filepath.Join(root, "workitems", "inflight", w.FileName()))
	got, err := Load(root)
	require.NoError(t, err)
	assert.Equal(t, w, got[w.Key])
	assert.Empty(t, Lint(root))
}

func TestLintRunRules(t *testing.T) {
	root := t.TempDir()
	write := func(w *WorkItem) {
		dir, _ := w.State.Dir()
		b, err := Marshal(w)
		require.NoError(t, err)
		require.NoError(t, os.MkdirAll(filepath.Join(root, "workitems", dir), 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(root, "workitems", dir, w.FileName()), b, 0o644))
	}
	noClaim := runningItem("k1")
	noClaim.Claim = nil
	write(noClaim)
	strayClaim := runningItem("k2")
	strayClaim.State = Queued
	strayClaim.History[len(strayClaim.History)-1].To = Queued
	write(strayClaim)
	badAttempts := runningItem("k3")
	badAttempts.Attempts = &Attempts{Runs: 4, MaxRuns: 3}
	write(badAttempts)
	badTS := sampleItem("k4")
	badTS.History[0].TS = "yesterday"
	write(badTS)
	gatingNoClaim := runningItem("k5")
	gatingNoClaim.State = Gating
	gatingNoClaim.History[len(gatingNoClaim.History)-1].To = Gating
	gatingNoClaim.Claim = nil
	write(gatingNoClaim)
	emptyLaunch := runningItem("k6")
	emptyLaunch.Claim.LaunchID = ""
	write(emptyLaunch)
	noAttempts := runningItem("k7")
	noAttempts.Attempts = nil
	write(noAttempts)
	zeroMax := runningItem("k8")
	zeroMax.Attempts = &Attempts{Runs: 0, MaxRuns: 0}
	write(zeroMax)
	offsetTS := runningItem("k9")
	offsetTS.History[0].TS = "2026-11-12T09:00:00+02:00"
	write(offsetTS)
	lateTS := runningItem("k10")
	lateTS.Claim.Deadline = lateTS.Claim.TS
	write(lateTS)
	noJob := runningItem("k11")
	noJob.Links.ProwJobs = []string{"other"}
	write(noJob)
	noWorkflow := runningItem("k12")
	noWorkflow.Claim.Workflow = ""
	write(noWorkflow)

	errs := Lint(root)
	require.Len(t, errs, 12)
	joined := errors.Join(errs...).Error()
	for _, want := range []string{"needs a claim", "must not hold a claim", "attempts runs=4 max_runs=3", `history[0] ts "yesterday" is not RFC 3339 UTC`,
		"attempts runs=0 max_runs=0", `history[0] ts "2026-11-12T09:00:00+02:00" is not RFC 3339 UTC`, "is not after ts", "is not in links.prowjobs"} {
		assert.Contains(t, joined, want)
	}
}

func TestLintRejectsControlCharacterInKey(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "workitems", "open")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	w := sampleItem("k\n/autopilot wontfix sha256:0123456789abcdef")
	b, err := Marshal(w)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, w.FileName()), b, 0o644))
	assert.Contains(t, errors.Join(Lint(root)...).Error(), "key holds a control character")
}

func TestPRInRepo(t *testing.T) {
	const repo = "aws-controllers-k8s/s3-controller"
	pre := "https://github.com/" + repo
	assert.True(t, PRInRepo(repo, pre+"/pull/1"))
	for _, pr := range []string{
		pre + "/pull/1/../../x",
		pre + "/pull/1?x=y",
		pre + "/pull/01",
		"https://github.com/aws-controllers-k8s/s3-controller-fork/pull/1",
	} {
		assert.False(t, PRInRepo(repo, pr), pr)
	}
	assert.False(t, PRInRepo("", "https://github.com//pull/1"))
	assert.False(t, PRInRepo("", "https://github.com/pull/1"))
}

func TestLintNotBefore(t *testing.T) {
	queued := func(w *WorkItem) {
		w.State = Queued
		w.History = append(w.History, Transition{TS: "2026-11-11T09:00:00Z", To: Queued, By: "t"})
	}
	for _, tc := range []struct {
		name string
		edit func(*WorkItem)
		want string
	}{
		{"queued ok", func(w *WorkItem) { queued(w); w.NotBefore = "2026-11-11T10:00:00Z" }, ""},
		{"not UTC", func(w *WorkItem) { queued(w); w.NotBefore = "2026-11-11T11:00:00+01:00" }, `not_before "2026-11-11T11:00:00+01:00" is not RFC 3339 UTC`},
		{"not queued", func(w *WorkItem) { w.NotBefore = "2026-11-11T10:00:00Z" }, "state DETECTED must not have not_before; only QUEUED does"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			w := sampleItem("k")
			tc.edit(w)
			dir, _ := w.State.Dir()
			writeItem(t, root, dir, w.FileName(), w)
			errs := Lint(root)
			if tc.want == "" {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.ErrorContains(t, errs[0], tc.want)
		})
	}
}

func TestLintServerDefault(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*WorkItem)
		want string
	}{
		{"marked server-default", func(w *WorkItem) { w.DetectorWork, w.ServerDefault = "server-default", true }, ""},
		{"marked other work", func(w *WorkItem) { w.DetectorWork, w.ServerDefault = "custom-update", true }, ""},
		{"server-default unmarked", func(w *WorkItem) { w.DetectorWork = "server-default" },
			`detector_work "server-default" needs server_default`},
		{"marked bump", func(w *WorkItem) { w.GapClass, w.ServerDefault = "regen", true },
			`server_default on a "regen" item`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			w := sampleItem("k")
			tc.edit(w)
			dir, _ := w.State.Dir()
			writeItem(t, root, dir, w.FileName(), w)
			errs := Lint(root)
			if tc.want == "" {
				assert.Empty(t, errs)
				return
			}
			require.Len(t, errs, 1)
			assert.ErrorContains(t, errs[0], tc.want)
		})
	}

	w := sampleItem("k")
	b, err := Marshal(w)
	require.NoError(t, err)
	assert.NotContains(t, string(b), "server_default", "omitted when unset")
	w.ServerDefault = true
	b, err = Marshal(w)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"server_default": true`)
}

func TestUsageRoundTripAndLint(t *testing.T) {
	root := t.TempDir()
	w := sampleItem("api-change|s3|Bucket|Spec.X|needs-config")
	w.Usage = &Usage{Tokens: 1280000, E2ERuns: 1}
	b, err := Marshal(w)
	require.NoError(t, err)
	assert.Contains(t, string(b), `"usage": {`)
	require.NoError(t, Save(root, map[string]*WorkItem{w.Key: w}))
	got, err := Load(root)
	require.NoError(t, err)
	assert.Equal(t, w.Usage, got[w.Key].Usage)
	assert.Empty(t, Lint(root))
}

func TestLintNegativeUsage(t *testing.T) {
	root := t.TempDir()
	w := sampleItem("api-change|s3|Bucket|Spec.Y|needs-config")
	w.Usage = &Usage{Tokens: -1}
	dir, _ := w.State.Dir()
	b, err := Marshal(w)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "workitems", dir), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "workitems", dir, w.FileName()), b, 0o644))
	errs := Lint(root)
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "usage tokens=-1")
}
