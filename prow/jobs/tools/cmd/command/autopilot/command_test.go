package autopilot

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v63/github"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/apichanges/findingsblock"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/apichanges/issueregion"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dispatcher"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/issuefinder"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/viewstatus"
)

const (
	now     = "2026-11-11T08:30:00Z"
	modeKey = "api-change|s3|Bucket|spec:Mode|needs-config"
	bumpKey = "sdk-bump|s3|*|service/s3/v1.97.3"
)

// issueBody is a detector issue body: prose outside the generated region and
// a findings block inside it, as issuefinder/ingest_test.go builds them.
func issueBody(t *testing.T) string {
	t.Helper()
	block, omitted := findingsblock.Format(
		findingsblock.Header{Service: "s3", From: "v1.41.5", To: "service/s3/v1.97.3"},
		[]findingsblock.Line{{Class: "spec-field", Kind: "Bucket", Subject: "Mode", Bucket: findingsblock.BucketNeedsConfig, Work: "create-only"}},
		1<<16)
	require.Zero(t, omitted)
	return "maintainer note\n" + issueregion.Begin + "\nprose\n" + block + issueregion.End + "\n"
}

func newClient(t *testing.T, h http.Handler) *github.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c := github.NewClient(nil)
	base, err := url.Parse(srv.URL + "/")
	require.NoError(t, err)
	c.BaseURL = base
	return c
}

// fakeGitHub serves one bot issue (#27) and one stranger's issue (#28) that
// Ingest must skip.
func fakeGitHub(t *testing.T) *github.Client {
	body, err := json.Marshal(issueBody(t))
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/ack-private/issues", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method)
		fmt.Fprintf(w, `[{"number":27,"html_url":"https://x/27","state":"open","user":{"login":"ack-bot"},
		  "labels":[{"name":"ack/api-change-detected"},{"name":"service/s3"}],"body":%s},
		  {"number":28,"html_url":"https://x/28","state":"open","user":{"login":"someone"},
		  "labels":[{"name":"ack/api-change-detected"},{"name":"service/s3"}],"body":%s}]`, body, body)
	})
	for _, n := range []int{27, 28} {
		mux.HandleFunc(fmt.Sprintf("/repos/o/ack-private/issues/%d/comments", n), func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, `[]`)
		})
	}
	mux.HandleFunc("/orgs/o/teams/ack-admin/members", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	return newClient(t, mux)
}

func opts(dir string) ingestOptions {
	return ingestOptions{Owner: "o", Repo: "ack-private", BotLogin: "ack-bot", TeamSlug: "ack-admin", LedgerDir: dir}
}

func TestIngestDryRunWritesNothing(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	o := opts(dir)
	o.DryRun = true
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), o, now, &out))
	assert.Contains(t, out.String(), "changed "+ledger.KeyHash(modeKey)+" DETECTED "+modeKey+" (new)\n")
	assert.Contains(t, out.String(), "changed "+ledger.KeyHash(bumpKey)+" DETECTED "+bumpKey+" (new)\n")
	assert.Contains(t, out.String(), `skipped #28: author "someone" is not "ack-bot"`)
	assert.Contains(t, out.String(), "2 issue(s) read, 1 skipped, 2 item(s) changed")
	assert.Contains(t, out.String(), "dry run")
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Empty(t, entries)
}

func TestIngestWritesLintCleanLedger(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), opts(dir), now, &out))
	assert.NotContains(t, out.String(), "dry run")
	files, err := filepath.Glob(filepath.Join(dir, "workitems", "open", "*.json"))
	require.NoError(t, err)
	assert.Len(t, files, 2)
	assert.Empty(t, ledger.Lint(dir))

	// A second run changes nothing.
	out.Reset()
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), opts(dir), "2026-11-11T20:30:00Z", &out))
	assert.Contains(t, out.String(), "2 issue(s) read, 1 skipped, 0 item(s) changed")
}

func TestIngestFailsWhenNoIssueIsTrusted(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dry run %v", dryRun), func(t *testing.T) {
			dir := t.TempDir()
			o := opts(dir)
			o.BotLogin, o.DryRun = "ack-bot-typo", dryRun
			var out bytes.Buffer
			err := ingest(context.Background(), fakeGitHub(t), o, now, &out)
			require.Error(t, err)
			assert.Contains(t, err.Error(), `2 issue(s) read but none trusted`)
			assert.Contains(t, err.Error(), `--bot-login "ack-bot-typo"`)
			// The skips are still printed, to show why.
			assert.Contains(t, out.String(), `skipped #27: author "ack-bot" is not "ack-bot-typo"`)
			entries, err := os.ReadDir(dir)
			require.NoError(t, err)
			assert.Empty(t, entries, "nothing written")
		})
	}
}

func TestIngestNoIssuesIsNotAnError(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/ack-private/issues", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[]`) })
	mux.HandleFunc("/orgs/o/teams/ack-admin/members", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `[]`) })
	o := opts(t.TempDir())
	o.DryRun = true
	var out bytes.Buffer
	require.NoError(t, ingest(context.Background(), newClient(t, mux), o, now, &out))
	assert.Contains(t, out.String(), "0 issue(s) read, 0 skipped, 0 item(s) changed")
}

func TestIngestDryRunChecksIdempotency(t *testing.T) {
	// An Ingest that changes an item on every call.
	calls := 0
	ingestFunc = func(cfg issuefinder.Config, issues []issuefinder.Issue, items map[string]*ledger.WorkItem) issuefinder.Result {
		res := issuefinder.Ingest(cfg, issues, items)
		calls++
		if calls > 1 {
			items[modeKey].PriorityBand++
			res.Changed = []string{modeKey}
		}
		return res
	}
	t.Cleanup(func() { ingestFunc = issuefinder.Ingest })

	o := opts(t.TempDir())
	o.DryRun = true
	var out bytes.Buffer
	err := ingest(context.Background(), fakeGitHub(t), o, now, &out)
	require.Error(t, err)
	assert.Equal(t, "ingest is not idempotent: a second run would change "+modeKey, err.Error())
	assert.Equal(t, 2, calls)
	assert.NotContains(t, out.String(), "dry run: ledger not written")
}

func TestIngestDryRunIdempotencyCheckUsesACopy(t *testing.T) {
	// The second run must not touch the items the first one reported on, and
	// a real Ingest passes the check.
	var seen []map[string]*ledger.WorkItem
	ingestFunc = func(cfg issuefinder.Config, issues []issuefinder.Issue, items map[string]*ledger.WorkItem) issuefinder.Result {
		seen = append(seen, items)
		return issuefinder.Ingest(cfg, issues, items)
	}
	t.Cleanup(func() { ingestFunc = issuefinder.Ingest })

	o := opts(t.TempDir())
	o.DryRun = true
	var out bytes.Buffer
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), o, now, &out))
	require.Len(t, seen, 2)
	require.Contains(t, seen[0], modeKey)
	assert.NotSame(t, seen[0][modeKey], seen[1][modeKey])
	assert.Equal(t, seen[0][modeKey], seen[1][modeKey])
}

func TestIngestFailsWhenLintFails(t *testing.T) {
	// An item Load accepts but Lint rejects: its schema is wrong.
	dir := t.TempDir()
	bad := &ledger.WorkItem{
		Schema: "bogus", Key: "api-change|s3|Other|new-resource", Source: "api-change", Service: "s3",
		History: []ledger.Transition{{TS: now, To: ledger.Detected, By: "test"}}, State: ledger.Detected,
	}
	bad.KeyHash = ledger.KeyHash(bad.Key)
	require.NoError(t, ledger.Save(dir, map[string]*ledger.WorkItem{bad.Key: bad}))

	var out bytes.Buffer
	err := ingest(context.Background(), fakeGitHub(t), opts(dir), now, &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "does not lint clean")
	assert.Contains(t, err.Error(), "schema")
}

func TestIngestRejectsMissingOptions(t *testing.T) {
	// No request may be made before the options are checked.
	client := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	}))
	for name, mutate := range map[string]func(*ingestOptions){
		"bot-login":    func(o *ingestOptions) { o.BotLogin = "" },
		"team-slug":    func(o *ingestOptions) { o.TeamSlug = " " },
		"ledger-dir":   func(o *ingestOptions) { o.LedgerDir = "" },
		"issues-owner": func(o *ingestOptions) { o.Owner = "" },
		"issues-repo":  func(o *ingestOptions) { o.Repo = "" },
	} {
		t.Run(name, func(t *testing.T) {
			o := opts(t.TempDir())
			mutate(&o)
			err := ingest(context.Background(), client, o, now, &bytes.Buffer{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--"+name)
		})
	}
}

func TestIngestRequiresToken(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "")
	Command.SetArgs([]string{"ingest-issues", "--bot-login", "ack-bot", "--team-slug", "t", "--ledger-dir", t.TempDir()})
	Command.SetOut(&bytes.Buffer{})
	Command.SetErr(&bytes.Buffer{})
	err := Command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "GITHUB_TOKEN")
}

func TestIngestCommandRejectsEmptyBotLogin(t *testing.T) {
	// The flag is given, so MarkFlagRequired is satisfied; it is still empty.
	t.Setenv("GITHUB_TOKEN", "unused")
	Command.SetArgs([]string{"ingest-issues", "--bot-login", "", "--team-slug", "t", "--ledger-dir", t.TempDir()})
	Command.SetOut(&bytes.Buffer{})
	Command.SetErr(&bytes.Buffer{})
	err := Command.Execute()
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--bot-login must not be empty")
}

func TestLintLedgerCommand(t *testing.T) {
	run := func(dir string) (string, error) {
		var stderr bytes.Buffer
		Command.SetArgs([]string{"lint-ledger", "--ledger-dir", dir})
		Command.SetOut(&bytes.Buffer{})
		Command.SetErr(&stderr)
		err := Command.Execute()
		return stderr.String(), err
	}

	dir := t.TempDir()
	copyPolicy(t, dir) // lint-ledger now lints policy too
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), opts(dir), now, &bytes.Buffer{}))
	_, err := run(dir)
	assert.NoError(t, err)

	stray := filepath.Join(dir, "workitems", "open", "notes.txt")
	require.NoError(t, os.WriteFile(stray, []byte("x"), 0o644))
	stderr, err := run(dir)
	require.Error(t, err)
	assert.Contains(t, stderr, stray)
}

func TestChangedLinesKeepPlanFieldPositions(t *testing.T) {
	// Scripts run awk '/^changed/{print $4}', so $4 must be the key, for new
	// and for updated items alike.
	dir := t.TempDir()
	o := opts(dir)
	o.DryRun = true
	keys := func(out string) (got []string) {
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) > 0 && f[0] == "changed" {
				require.GreaterOrEqual(t, len(f), 5, line)
				assert.Equal(t, ledger.KeyHash(f[3]), f[1], line)
				assert.Equal(t, "DETECTED", f[2], line)
				got = append(got, f[3])
			}
		}
		return got
	}
	var out bytes.Buffer
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), o, now, &out))
	assert.ElementsMatch(t, []string{modeKey, bumpKey}, keys(out.String()))
	assert.Contains(t, out.String(), " (new)\n")

	// Written, then the issue changes: the item is "updated", $4 still the key.
	o.DryRun = false
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), o, now, &bytes.Buffer{}))
	items, err := ledger.Load(dir)
	require.NoError(t, err)
	items[modeKey].Evidence = ledger.Evidence{}
	items[bumpKey].Evidence = ledger.Evidence{}
	require.NoError(t, ledger.Save(dir, items))
	out.Reset()
	o.DryRun = true
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), o, "2026-11-11T20:30:00Z", &out))
	t.Log("\n" + out.String())
	for _, k := range keys(out.String()) {
		assert.Contains(t, out.String(), " "+k+" (updated)\n")
	}
}

func TestIngestRequiresLedgerDirWhenWriting(t *testing.T) {
	// Nothing may be fetched before the directory is checked.
	client := newClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request %s", r.URL)
	}))
	file := filepath.Join(t.TempDir(), "afile")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	for name, dir := range map[string]string{
		"missing":   filepath.Join(t.TempDir(), "typo"),
		"not-a-dir": file,
	} {
		t.Run(name, func(t *testing.T) {
			err := ingest(context.Background(), client, opts(dir), now, &bytes.Buffer{})
			require.Error(t, err)
			assert.Contains(t, err.Error(), "--ledger-dir")
		})
	}
}

func TestIngestDryRunAllowsMissingLedgerDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "not-bootstrapped-yet")
	o := opts(dir)
	o.DryRun = true
	var out bytes.Buffer
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), o, now, &out))
	assert.Contains(t, out.String(), "2 item(s) changed")
	_, err := os.Stat(dir)
	assert.True(t, os.IsNotExist(err), "dry run must not create the directory")
}

func TestLintLedgerRequiresDir(t *testing.T) {
	run := func(dir string) error {
		Command.SetArgs([]string{"lint-ledger", "--ledger-dir", dir})
		Command.SetOut(&bytes.Buffer{})
		Command.SetErr(&bytes.Buffer{})
		return Command.Execute()
	}
	err := run(filepath.Join(t.TempDir(), "typo"))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "--ledger-dir")

	file := filepath.Join(t.TempDir(), "afile")
	require.NoError(t, os.WriteFile(file, []byte("x"), 0o644))
	err = run(file)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not a directory")

	// An empty ledger (README and policy) lints clean; workitems/ is not required.
	empty := t.TempDir()
	copyPolicy(t, empty)
	require.NoError(t, os.WriteFile(filepath.Join(empty, "README.md"), []byte("x"), 0o644))
	assert.NoError(t, run(empty))
}

// teamRecorder serves the fakeGitHub issues but answers the team request only
// on teamPath, and records the paths of all team requests.
func teamRecorder(t *testing.T, teamPath string, seen *[]string) *github.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/ack-private/issues", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/teams/") {
			*seen = append(*seen, r.URL.Path)
		}
		if r.URL.Path == teamPath {
			fmt.Fprint(w, `[]`)
			return
		}
		http.NotFound(w, r)
	})
	return newClient(t, mux)
}

func TestIngestTeamOwnerDefaultsToIssuesOwner(t *testing.T) {
	var seen []string
	o := opts(t.TempDir())
	o.DryRun = true
	require.NoError(t, ingest(context.Background(), teamRecorder(t, "/orgs/o/teams/ack-admin/members", &seen), o, now, &bytes.Buffer{}))
	assert.Equal(t, []string{"/orgs/o/teams/ack-admin/members"}, seen)
}

func TestIngestUsesExplicitTeamOwnerForTeamRequest(t *testing.T) {
	var seen []string
	o := opts(t.TempDir())
	o.DryRun = true
	o.TeamOwner = "aws-controllers-k8s"
	require.NoError(t, ingest(context.Background(),
		teamRecorder(t, "/orgs/aws-controllers-k8s/teams/ack-admin/members", &seen), o, now, &bytes.Buffer{}))
	// The issues owner "o" is never asked for the team.
	assert.Equal(t, []string{"/orgs/aws-controllers-k8s/teams/ack-admin/members"}, seen)
}

func TestTeamOwnerFlagIsRegistered(t *testing.T) {
	f := ingestCmd.Flags().Lookup("team-owner")
	require.NotNil(t, f)
	assert.Equal(t, "", f.DefValue)
}

// copyPolicy puts the Phase 1 policy files into a ledger dir.
func copyPolicy(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "policy"), 0o755))
	for _, f := range []string{"autopilot.yaml", "budgets.yaml"} {
		b, err := os.ReadFile(filepath.Join("policy", "testdata", "policy", f))
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "policy", f), b, 0o644))
	}
}

var tickTime = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

func TestDispatchQueuesBumpAndShadowLaunches(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	var out strings.Builder
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, &out))
	got := out.String()
	bumpHash := ledger.KeyHash(bumpKey)
	assert.Contains(t, got, "changed "+bumpHash+" QUEUED "+bumpKey+" (new)\n")
	assert.Contains(t, got, "changed "+ledger.KeyHash(modeKey)+" DETECTED "+modeKey+" (new)\n")
	assert.Contains(t, got, "launch "+bumpHash+" sdk-bump autopilot-"+bumpHash[len("sha256:"):]+"-g1-r1 "+bumpKey+" (shadow)\n")
	assert.Contains(t, got, "held awaiting-triage 1\n")
	assert.Contains(t, got, "2 issue(s) read, 1 skipped, 2 item(s) changed, 1 launch(es), 0 waiting, 1 held, 0 problem(s)\n")

	items, err := ledger.Load(dir)
	require.NoError(t, err)
	assert.Equal(t, ledger.Queued, items[bumpKey].State)
	assert.Nil(t, items[bumpKey].Claim)

	// Second tick: nothing changes, the shadow launch repeats.
	out.Reset()
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime.Add(30*time.Minute), &out))
	assert.Contains(t, out.String(), " 0 item(s) changed, 1 launch(es)")
}

func TestDispatchWithoutPolicyStillRoutes(t *testing.T) {
	dir := t.TempDir()
	o := opts(dir)
	o.DryRun = true
	var out strings.Builder
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), o, tickTime, &out))
	assert.Contains(t, out.String(), "problem policy: ")
	assert.Contains(t, out.String(), "changed "+ledger.KeyHash(bumpKey)+" QUEUED ")
	assert.NotContains(t, out.String(), "\nlaunch ")
	assert.Contains(t, out.String(), "dry run: ledger not written\n")
	entries, _ := os.ReadDir(dir)
	assert.Empty(t, entries, "dry run writes nothing")
}

func TestDispatchFailsWhenWrittenPolicyIsMissing(t *testing.T) {
	// Writing a ledger without policy must fail before anything is written.
	dir := t.TempDir()
	var out strings.Builder
	err := dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, &out)
	assert.ErrorContains(t, err, "ledger not written")
	assert.Contains(t, out.String(), "problem policy: ")
	entries, _ := os.ReadDir(dir)
	assert.Empty(t, entries)
}

// readTree returns every file under dir, by relative path.
func readTree(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := map[string]string{}
	require.NoError(t, filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, rerr := os.ReadFile(p)
		require.NoError(t, rerr)
		rel, _ := filepath.Rel(dir, p)
		out[rel] = string(b)
		return nil
	}))
	return out
}

func TestDispatchDryRunLeavesLedgerByteIdentical(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, io.Discard))
	before := readTree(t, dir)
	require.NotEmpty(t, before)

	o := opts(dir)
	o.DryRun = true
	var out strings.Builder
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), o, tickTime.Add(time.Hour), &out))
	assert.Contains(t, out.String(), "(shadow)")
	assert.Equal(t, before, readTree(t, dir))
}

func TestDispatchReportsUpdatedItem(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	// Ingest alone leaves the bump item DETECTED; dispatch then queues it.
	require.NoError(t, ingest(context.Background(), fakeGitHub(t), opts(dir), now, io.Discard))
	var out strings.Builder
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, &out))
	assert.Contains(t, out.String(), "changed "+ledger.KeyHash(bumpKey)+" QUEUED "+bumpKey+" (updated)\n")
}

func TestDispatchReportsWaiting(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	f := filepath.Join(dir, "policy", "autopilot.yaml")
	b, err := os.ReadFile(f)
	require.NoError(t, err)
	edited := strings.Replace(string(b), "services: [s3, iam, rds, ec2, eks]", "services: [iam, rds, ec2, eks]", 1)
	require.NotEqual(t, string(b), edited)
	require.NoError(t, os.WriteFile(f, []byte(edited), 0o644))

	var out strings.Builder
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, &out))
	assert.Contains(t, out.String(), "waiting "+ledger.KeyHash(bumpKey)+" "+dispatcher.CapServiceNotEnabled+" "+bumpKey+"\n")
	assert.NotContains(t, out.String(), "\nlaunch ")
}

func TestDispatchFailsWhenNoIssueIsTrusted(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		t.Run(fmt.Sprintf("dry run %v", dryRun), func(t *testing.T) {
			dir := t.TempDir()
			copyPolicy(t, dir)
			before := readTree(t, dir)
			o := opts(dir)
			o.BotLogin, o.DryRun = "ack-bot-typo", dryRun
			var out strings.Builder
			err := dispatch(context.Background(), fakeGitHub(t), o, tickTime, &out)
			assert.ErrorContains(t, err, `2 issue(s) read but none trusted`)
			assert.Contains(t, out.String(), `skipped #27: author "ack-bot" is not "ack-bot-typo"`)
			assert.NotContains(t, out.String(), "\nlaunch ")
			assert.Equal(t, before, readTree(t, dir), "nothing written")
		})
	}
}

func TestDispatchDryRunChecksIdempotency(t *testing.T) {
	calls := 0
	ingestFunc = func(cfg issuefinder.Config, issues []issuefinder.Issue, items map[string]*ledger.WorkItem) issuefinder.Result {
		res := issuefinder.Ingest(cfg, issues, items)
		calls++
		if calls > 1 {
			items[modeKey].PriorityBand++
			res.Changed = []string{modeKey}
		}
		return res
	}
	t.Cleanup(func() { ingestFunc = issuefinder.Ingest })

	dir := t.TempDir()
	copyPolicy(t, dir)
	o := opts(dir)
	o.DryRun = true
	var out strings.Builder
	err := dispatch(context.Background(), fakeGitHub(t), o, tickTime, &out)
	require.Error(t, err)
	assert.Equal(t, "ingest is not idempotent: a second run would change "+modeKey, err.Error())
	assert.Equal(t, 2, calls)
	assert.NotContains(t, out.String(), "\nlaunch ")

	// Writes are checked by lint instead; the second ingest is a dry-run check.
	calls = 0
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, io.Discard))
	assert.Equal(t, 1, calls)
}

func TestDispatchReportsBackoffUntil(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, io.Discard))
	items, err := ledger.Load(dir)
	require.NoError(t, err)
	items[bumpKey].NotBefore = "2026-11-12T11:00:00Z"
	require.NoError(t, ledger.Save(dir, items))

	var out strings.Builder
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime.Add(time.Hour), &out))
	assert.Contains(t, out.String(), "waiting "+ledger.KeyHash(bumpKey)+" RETRY_BACKOFF "+bumpKey+" (until 2026-11-12T11:00:00Z)\n")
}

func TestDispatchAndPostStatusFlagsAreRequired(t *testing.T) {
	for _, c := range []struct {
		cmd   *cobra.Command
		flags []string
	}{
		{dispatchCmd, []string{"bot-login", "team-slug", "ledger-dir"}},
		{postStatusCmd, []string{"ledger-dir", "comment-login", "bot-login"}},
	} {
		for _, name := range c.flags {
			f := c.cmd.Flags().Lookup(name)
			require.NotNil(t, f, "%s --%s", c.cmd.Name(), name)
			assert.Equal(t, []string{"true"}, f.Annotations[cobra.BashCompOneRequiredFlag], "%s --%s", c.cmd.Name(), name)
		}
	}
	assert.NotNil(t, dispatchCmd.Flags().Lookup("team-owner"))
	assert.NotNil(t, dispatchCmd.Flags().Lookup("dry-run"))
}

func TestPostStatusRejectsEmptyBotLogin(t *testing.T) {
	so := statusOptions{Owner: "o", Repo: "r", CommentLogin: "c", LedgerDir: t.TempDir()}
	assert.ErrorContains(t, postStatus(context.Background(), nil, so, io.Discard), "--bot-login must not be empty")
}

// statusServer serves the given issues JSON and per-issue comments JSON, and
// records every non-GET request as "METHOD path".
func statusServer(t *testing.T, issues string, comments map[int]string) (*github.Client, *[]string) {
	t.Helper()
	var writes []string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/ack-private/issues", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, issues)
	})
	for n, c := range comments {
		c := c
		mux.HandleFunc(fmt.Sprintf("/repos/o/ack-private/issues/%d/comments", n), func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				writes = append(writes, r.Method+" "+r.URL.Path)
				fmt.Fprint(w, `{"id":1}`)
				return
			}
			fmt.Fprint(w, c)
		})
	}
	mux.HandleFunc("/repos/o/ack-private/issues/comments/7", func(w http.ResponseWriter, r *http.Request) {
		writes = append(writes, r.Method+" "+r.URL.Path)
		fmt.Fprint(w, `{"id":7}`)
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"login":"ack-bot"}`) })
	return newClient(t, mux), &writes
}

func TestPostStatusSkipsIssuesNotByBot(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, io.Discard))
	// Point an item at #28, which "someone" filed: it still gets no comment.
	items, err := ledger.Load(dir)
	require.NoError(t, err)
	items[bumpKey].Links.ViewIssue = "https://x/28"
	require.NoError(t, ledger.Save(dir, items))

	body, _ := json.Marshal(issueBody(t))
	issues := fmt.Sprintf(`[{"number":28,"html_url":"https://x/28","state":"open","user":{"login":"someone"},
	  "labels":[{"name":"ack/api-change-detected"}],"body":%s}]`, body)
	client, writes := statusServer(t, issues, map[int]string{28: `[]`})
	so := statusOptions{Owner: "o", Repo: "ack-private", CommentLogin: "ack-bot", BotLogin: "ack-bot", LedgerDir: dir}
	var out strings.Builder
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Empty(t, out.String())
	assert.Empty(t, *writes)
}

func TestPostStatusUpdateUnchangedAndClosed(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, io.Discard))
	items, err := ledger.Load(dir)
	require.NoError(t, err)
	var mine []*ledger.WorkItem
	for _, w := range items {
		if w.Links.ViewIssue == "https://x/27" {
			mine = append(mine, w)
		}
	}
	require.NotEmpty(t, mine)
	current, _ := json.Marshal(viewstatus.Render(mine))

	body, _ := json.Marshal(issueBody(t))
	issues := func(state string) string {
		return fmt.Sprintf(`[{"number":27,"html_url":"https://x/27","state":%q,"user":{"login":"ack-bot"},
		  "labels":[{"name":"ack/api-change-detected"}],"body":%s}]`, state, body)
	}
	so := statusOptions{Owner: "o", Repo: "ack-private", CommentLogin: "ack-bot", BotLogin: "ack-bot", LedgerDir: dir}

	client, writes := statusServer(t, issues("open"),
		map[int]string{27: `[{"id":7,"user":{"login":"ack-bot"},"body":"<!-- ack-autopilot-status v1 -->\nstale"}]`})
	var out strings.Builder
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Equal(t, "status #27 update\n", out.String())
	assert.Equal(t, []string{"PATCH /repos/o/ack-private/issues/comments/7"}, *writes)

	client, writes = statusServer(t, issues("open"),
		map[int]string{27: fmt.Sprintf(`[{"id":7,"user":{"login":"ack-bot"},"body":%s}]`, current)})
	out.Reset()
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Equal(t, "status #27 unchanged\n", out.String())
	assert.Empty(t, *writes)

	// Closed: the items changed (at tickTime) within the last day.
	clock = func() time.Time { return tickTime.Add(time.Hour) }
	t.Cleanup(func() { clock = time.Now })
	// A closed issue never gets a new comment, and a final one is left alone.
	client, writes = statusServer(t, issues("closed"), map[int]string{27: `[]`})
	out.Reset()
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Empty(t, out.String())
	assert.Empty(t, *writes)
	client, writes = statusServer(t, issues("closed"),
		map[int]string{27: fmt.Sprintf(`[{"id":7,"user":{"login":"ack-bot"},"body":%s}]`, current)})
	out.Reset()
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Empty(t, out.String())
	assert.Empty(t, *writes)

	// But a stale comment on a closed issue gets one last update.
	client, writes = statusServer(t, issues("closed"),
		map[int]string{27: `[{"id":7,"user":{"login":"ack-bot"},"body":"<!-- ack-autopilot-status v1 -->\nstale"}]`})
	out.Reset()
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Equal(t, "status #27 update\n", out.String())
	assert.Equal(t, []string{"PATCH /repos/o/ack-private/issues/comments/7"}, *writes)

	// A day after the items last changed, a closed issue is not read again.
	clock = func() time.Time { return tickTime.Add(25 * time.Hour) }
	client, writes = statusServer(t, issues("closed"),
		map[int]string{27: `[{"id":7,"user":{"login":"ack-bot"},"body":"<!-- ack-autopilot-status v1 -->\nstale"}]`})
	out.Reset()
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Empty(t, out.String())
	assert.Empty(t, *writes)
}

// manyIssues is a ledger with one item on each of issues 1..n, and the issues
// JSON for them, all by ack-bot and with no comments.
func manyIssues(t *testing.T, n int) (string, string, map[int]string) {
	t.Helper()
	dir := t.TempDir()
	items := map[string]*ledger.WorkItem{}
	var js []string
	comments := map[int]string{}
	for i := 1; i <= n; i++ {
		key := fmt.Sprintf("sdk-bump|s3|*|service/s3/v1.%d.0", i)
		url := fmt.Sprintf("https://x/%d", i)
		items[key] = &ledger.WorkItem{Schema: ledger.Schema, Key: key, KeyHash: ledger.KeyHash(key), Generation: 1,
			Source: "api-change", Service: "s3", Repo: ledger.ControllerRepo("s3"), ChangeClass: "SDK-bump",
			State: ledger.Detected, Links: ledger.Links{ViewIssue: url},
			History: []ledger.Transition{{TS: now, To: ledger.Detected, By: "test"}}}
		js = append(js, fmt.Sprintf(`{"number":%d,"html_url":%q,"state":"open","user":{"login":"ack-bot"},"body":""}`, i, url))
		comments[i] = `[]`
	}
	require.NoError(t, ledger.Save(dir, items))
	return dir, "[" + strings.Join(js, ",") + "]", comments
}

func TestPostStatusCapsCreates(t *testing.T) {
	dir, issues, comments := manyIssues(t, maxStatusCreates+2)
	client, writes := statusServer(t, issues, comments)
	so := statusOptions{Owner: "o", Repo: "ack-private", CommentLogin: "ack-bot", BotLogin: "ack-bot", LedgerDir: dir}
	var out strings.Builder
	err := postStatus(context.Background(), client, so, &out)
	assert.ErrorContains(t, err, "2 comment(s) not created: more than 10 new comments in one run")
	assert.Len(t, *writes, maxStatusCreates)
	assert.Contains(t, out.String(), "status #11 create skipped: cap of 10 new comments per run reached\n")
	assert.Contains(t, out.String(), "status #12 create skipped")

	// A dry run reports the same plan and does not fail.
	so.DryRun = true
	out.Reset()
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Contains(t, out.String(), "status #11 create skipped")
	assert.Len(t, *writes, maxStatusCreates)
}

func TestPostStatusChecksTokenLogin(t *testing.T) {
	dir, issues, comments := manyIssues(t, 1)
	userLogin := "someone-else"
	mux := http.NewServeMux()
	var writes, userCalls int
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) {
		userCalls++
		fmt.Fprintf(w, `{"login":%q}`, userLogin)
	})
	mux.HandleFunc("/repos/o/ack-private/issues", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, issues) })
	mux.HandleFunc("/repos/o/ack-private/issues/1/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes++
			fmt.Fprint(w, `{"id":1}`)
			return
		}
		fmt.Fprint(w, comments[1])
	})
	client := newClient(t, mux)
	so := statusOptions{Owner: "o", Repo: "ack-private", CommentLogin: "ack-bot", BotLogin: "ack-bot", LedgerDir: dir}

	err := postStatus(context.Background(), client, so, io.Discard)
	assert.EqualError(t, err, `the token comments as "someone-else", not --comment-login "ack-bot"`)
	assert.Zero(t, writes)

	// Logins compare case-insensitively.
	userLogin = "ACK-Bot"
	require.NoError(t, postStatus(context.Background(), client, so, io.Discard))
	assert.Equal(t, 1, writes)

	// A GitHub App login cannot be checked with GET /user, and a dry run
	// reads with another token: neither calls it.
	userCalls = 0
	so.CommentLogin = "ack-autopilot[bot]"
	require.NoError(t, postStatus(context.Background(), client, so, io.Discard))
	so.CommentLogin, so.DryRun = "ack-bot", true
	userLogin = "someone-else"
	require.NoError(t, postStatus(context.Background(), client, so, io.Discard))
	assert.Zero(t, userCalls)
}

func TestPostStatus(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, io.Discard))

	var posted []string
	body, err := json.Marshal(issueBody(t))
	require.NoError(t, err)
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/ack-private/issues", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"number":27,"html_url":"https://x/27","state":"open","user":{"login":"ack-bot"},
		  "labels":[{"name":"ack/api-change-detected"},{"name":"service/s3"}],"body":%s},
		  {"number":28,"html_url":"https://x/28","state":"open","user":{"login":"someone"},
		  "labels":[{"name":"ack/api-change-detected"},{"name":"service/s3"}],"body":%s}]`, body, body)
	})
	mux.HandleFunc("/repos/o/ack-private/issues/27/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			b, _ := io.ReadAll(r.Body)
			posted = append(posted, string(b))
			fmt.Fprint(w, `{"id":1}`)
			return
		}
		fmt.Fprint(w, `[]`)
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"login":"ack-bot"}`) })
	mux.HandleFunc("/repos/o/ack-private/issues/28/comments", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodGet, r.Method, "no items name #28, so no comment")
		fmt.Fprint(w, `[]`)
	})
	client := newClient(t, mux)
	so := statusOptions{Owner: "o", Repo: "ack-private", CommentLogin: "ack-bot", BotLogin: "ack-bot", LedgerDir: dir, DryRun: true}

	var out strings.Builder
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Equal(t, "status #27 create\ndry run: no comments written\n", out.String())
	assert.Empty(t, posted)

	so.DryRun = false
	out.Reset()
	require.NoError(t, postStatus(context.Background(), client, so, &out))
	assert.Equal(t, "status #27 create\n", out.String())
	require.Len(t, posted, 1)
	assert.Contains(t, posted[0], `"body":"<!-- ack-autopilot-status v1 -->`)
}

func TestPostStatusContinuesPastAFailedIssue(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, io.Discard))
	// Move one item to #28 so both issues get a status comment.
	items, err := ledger.Load(dir)
	require.NoError(t, err)
	items[bumpKey].Links.ViewIssue = "https://x/28"
	require.NoError(t, ledger.Save(dir, items))

	body, _ := json.Marshal(issueBody(t))
	var writes []string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/ack-private/issues", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"number":28,"html_url":"https://x/28","state":"open","user":{"login":"ack-bot"},
		  "labels":[{"name":"ack/api-change-detected"}],"body":%s},
		  {"number":27,"html_url":"https://x/27","state":"open","user":{"login":"ack-bot"},
		  "labels":[{"name":"ack/api-change-detected"}],"body":%s}]`, body, body)
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"login":"ack-bot"}`) })
	// #27 is locked: editing its status comment answers 403.
	mux.HandleFunc("/repos/o/ack-private/issues/27/comments", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"id":7,"user":{"login":"ack-bot"},"body":"<!-- ack-autopilot-status v1 -->\nstale"}]`)
	})
	mux.HandleFunc("/repos/o/ack-private/issues/comments/7", func(w http.ResponseWriter, r *http.Request) {
		writes = append(writes, r.Method+" "+r.URL.Path)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"message":"issue is locked"}`)
	})
	mux.HandleFunc("/repos/o/ack-private/issues/28/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes = append(writes, r.Method+" "+r.URL.Path)
			fmt.Fprint(w, `{"id":1}`)
			return
		}
		fmt.Fprint(w, `[]`)
	})
	so := statusOptions{Owner: "o", Repo: "ack-private", CommentLogin: "ack-bot", BotLogin: "ack-bot", LedgerDir: dir}
	var out strings.Builder
	err = postStatus(context.Background(), newClient(t, mux), so, &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "status #27:")
	assert.Contains(t, err.Error(), "403")
	assert.Equal(t, []string{
		"PATCH /repos/o/ack-private/issues/comments/7",
		"POST /repos/o/ack-private/issues/28/comments",
	}, writes, "#28 still gets its comment after #27 fails")
	assert.Contains(t, out.String(), "status #27 update\nstatus #27: ")
	assert.Contains(t, out.String(), "status #28 create\n")
}

func TestPostStatusReportsDuplicatesWithoutDeleting(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	require.NoError(t, dispatch(context.Background(), fakeGitHub(t), opts(dir), tickTime, io.Discard))

	body, err := json.Marshal(issueBody(t))
	require.NoError(t, err)
	var methods []string
	mux := http.NewServeMux()
	mux.HandleFunc("/repos/o/ack-private/issues", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"number":27,"html_url":"https://x/27","state":"open","user":{"login":"ack-bot"},
		  "labels":[{"name":"ack/api-change-detected"},{"name":"service/s3"}],"body":%s}]`, body)
	})
	mux.HandleFunc("/repos/o/ack-private/issues/27/comments", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			methods = append(methods, r.Method)
		}
		fmt.Fprint(w, `[{"id":5,"user":{"login":"someone"},"body":"<!-- ack-autopilot-status v1 -->\nspoof"},
		  {"id":7,"user":{"login":"ack-bot"},"body":"<!-- ack-autopilot-status v1 -->\nold"},
		  {"id":9,"user":{"login":"ack-bot"},"body":"<!-- ack-autopilot-status v1 -->\ndup"}]`)
	})
	mux.HandleFunc("/user", func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"login":"ack-bot"}`) })
	mux.HandleFunc("/repos/o/ack-private/issues/comments/7", func(w http.ResponseWriter, r *http.Request) {
		methods = append(methods, r.Method)
		fmt.Fprint(w, `{"id":7}`)
	})
	so := statusOptions{Owner: "o", Repo: "ack-private", CommentLogin: "ack-bot", BotLogin: "ack-bot", LedgerDir: dir}
	var out strings.Builder
	require.NoError(t, postStatus(context.Background(), newClient(t, mux), so, &out))
	assert.Equal(t, "status #27 update\nstatus #27 duplicate 9\n", out.String())
	assert.Equal(t, []string{http.MethodPatch}, methods, "only the first of our comments is edited; nothing is deleted")
}

func TestReadResult(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, readResult("dispatcher/testdata/agent-result-v1.json", "sha256:0123456789abcdef", &out))
	assert.Equal(t, "result outcome=\"pr_opened\" reason=\"\" pr=\"https://github.com/aws-controllers-k8s/s3-controller/pull/240\" tokens=1280000 e2e_runs=1\n", out.String())

	err := readResult("dispatcher/testdata/agent-result-v1.json", "sha256:ffffffffffffffff", &out)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "work item")

	// No --work-item: any work item is accepted.
	out.Reset()
	require.NoError(t, readResult("dispatcher/testdata/agent-result-v1.json", "", &out))
	assert.Contains(t, out.String(), `outcome="pr_opened"`)
}

func TestReadResultAcceptsTheSDKBumpGolden(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, readResult("sdkbump/testdata/agent-result-sdk-bump-v1.json", "sha256:0123456789abcdef", &out))
	assert.Contains(t, out.String(), "pr_opened")
}

func TestTeamClientForUsesTheTeamToken(t *testing.T) {
	base := github.NewClient(nil)
	if got := teamClientFor(func(string) string { return "" }, base); got != base {
		t.Fatal("without AUTOPILOT_TEAM_GITHUB_TOKEN the tick's client must be used")
	}
	env := map[string]string{"AUTOPILOT_TEAM_GITHUB_TOKEN": "team-token"}
	got := teamClientFor(func(k string) string { return env[k] }, base)
	if got == base {
		t.Fatal("with AUTOPILOT_TEAM_GITHUB_TOKEN a separate client must be used")
	}
	if got.BaseURL.String() != base.BaseURL.String() {
		t.Fatalf("BaseURL %s, want %s", got.BaseURL, base.BaseURL)
	}
}
