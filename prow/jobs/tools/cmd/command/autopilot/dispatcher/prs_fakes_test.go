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
	"crypto/ed25519"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/policy"
)

const (
	head1 = "1111111111111111111111111111111111111111"
	head2 = "3333333333333333333333333333333333333333"
	base1 = "2222222222222222222222222222222222222222"
	tree1 = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	tree2 = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	s3PR  = "https://github.com/aws-controllers-k8s/s3-controller/pull/7"
)

// fakeGH is a PRClient and PRWriter over one repo's PRs.
type fakeGH struct {
	prs     map[int]PR
	commits map[int][]PRCommit
	reviews map[int][]PRReview
	trees   map[string]string
	open    map[string][]PR
	// drafter is each PR's last convert_to_draft actor.
	drafter map[int]string
	// drafterReads counts LastDraftActor calls.
	drafterReads int
	// statuses is each commit's autopilot/server-default state.
	statuses map[string]string
	// statusErr fails CommitStatus.
	statusErr error
	err       error
	ready     []int
	drafted   []int
	// readyErr fails MarkReady; afterReady runs after a successful one (a
	// push racing the write).
	readyErr   error
	afterReady func(f *fakeGH, n int)
	draftErr   error
}

func newFakeGH() *fakeGH {
	return &fakeGH{prs: map[int]PR{}, commits: map[int][]PRCommit{}, reviews: map[int][]PRReview{},
		trees: map[string]string{head1: tree1, head2: tree2}, open: map[string][]PR{}, drafter: map[int]string{},
		statuses: map[string]string{}}
}

func (f *fakeGH) PR(_ context.Context, _ string, n int) (PR, error) {
	if f.err != nil {
		return PR{}, f.err
	}
	p, ok := f.prs[n]
	if !ok {
		return PR{}, fmt.Errorf("no PR %d", n)
	}
	return p, nil
}

func (f *fakeGH) Commits(_ context.Context, _ string, n int) ([]PRCommit, error) {
	return f.commits[n], nil
}

func (f *fakeGH) Reviews(_ context.Context, _ string, n int) ([]PRReview, error) {
	return f.reviews[n], nil
}

func (f *fakeGH) TreeSHA(_ context.Context, _, c string) (string, error) { return f.trees[c], nil }

func (f *fakeGH) IsAncestor(_ context.Context, _, base, _ string) (bool, error) {
	return base == base1, nil
}

func (f *fakeGH) OpenPRs(_ context.Context, repo string) ([]PR, error) { return f.open[repo], nil }

func (f *fakeGH) LastDraftActor(_ context.Context, _ string, n int) (string, error) {
	f.drafterReads++
	if f.err != nil {
		return "", f.err
	}
	return f.drafter[n], nil
}

func (f *fakeGH) CommitStatus(_ context.Context, _, commit, statusContext string) (string, error) {
	if f.statusErr != nil {
		return "", f.statusErr
	}
	if statusContext != ContextServerDefault {
		return "", nil
	}
	return f.statuses[commit], nil
}

func (f *fakeGH) MarkReady(_ context.Context, _ string, n int) error {
	if f.readyErr != nil {
		return f.readyErr
	}
	f.ready = append(f.ready, n)
	p := f.prs[n]
	p.Draft = false
	f.prs[n] = p
	if f.afterReady != nil {
		f.afterReady(f, n)
	}
	return nil
}

func (f *fakeGH) MarkDraft(_ context.Context, _ string, n int) error {
	if f.draftErr != nil {
		return f.draftErr
	}
	f.drafted = append(f.drafted, n)
	p := f.prs[n]
	p.Draft = true
	f.prs[n] = p
	return nil
}

// gateLauncher is a fakeLauncher that reads verdicts and sees feedback jobs.
type gateLauncher struct {
	*fakeLauncher
	verdicts map[string][]byte
	// sigs are the dod jobs' verdict.sig files; a missing one is nil.
	sigs     map[string][]byte
	feedback bool
	// feedbackDone is when an address-feedback job last finished; zero is
	// never.
	feedbackDone time.Time
}

func (g gateLauncher) Verdict(_ context.Context, id string) ([]byte, []byte, error) {
	if b, ok := g.verdicts[id]; ok {
		return b, g.sigs[id], nil
	}
	return nil, nil, ErrNoVerdict
}

func (g gateLauncher) FeedbackActive(context.Context, string, int) (bool, error) {
	return g.feedback, nil
}

func (g gateLauncher) FeedbackFinished(_ context.Context, _ string, _ int, since time.Time) (bool, error) {
	return !g.feedbackDone.IsZero() && !g.feedbackDone.Before(since), nil
}

// openPR is PR 7 of s3-controller at head1, a draft by author from w's
// lane branch with w's Work-Item trailer (prIdentity).
func openPR(w *ledger.WorkItem, author string) PR {
	return PR{Number: 7, State: "open", Draft: true, Author: author, HeadSHA: head1, HeadRef: laneBranch(w), BaseSHA: base1,
		Body: "Work-Item: " + w.KeyHash + "\n", CreatedAt: "2026-11-12T08:40:00Z"}
}

// verdictFor is a canonical verdict for w at head1 (tree1), one dod's
// decide could have written (dod.Consistent): reasons are
// "<check>:<signature>" failing findings, and reclassify is asked by the
// first failing check. status must be what the checks give. It is an all
// verdict, as sdk-bump's in-process gate writes.
func verdictFor(t *testing.T, w *ledger.WorkItem, status dod.Status, reclassify string, reasons ...string) []byte {
	t.Helper()
	return buildVerdict(t, w, status, reclassify, "", reasons...)
}

// staticVerdictFor is verdictFor for the dod gate's static job: ExecChecks
// delegated to execID at head1, so a verdict whose checks pass is pending.
func staticVerdictFor(t *testing.T, w *ledger.WorkItem, status dod.Status, execID, reclassify string, reasons ...string) []byte {
	t.Helper()
	require.NotEmpty(t, execID)
	return buildVerdict(t, w, status, reclassify, execID+"@"+head1, reasons...)
}

func buildVerdict(t *testing.T, w *ledger.WorkItem, status dod.Status, reclassify, delegatedRef string, reasons ...string) []byte {
	t.Helper()
	fails := map[string][]string{}
	for _, r := range reasons {
		id, sig, ok := strings.Cut(r, ":")
		require.True(t, ok, r)
		fails[id] = append(fails[id], sig)
	}
	var checks []dod.Check
	for _, id := range dod.CheckOrder {
		if delegatedRef != "" && slices.Contains(dod.ExecChecks, id) {
			checks = append(checks, dod.DelegatedCheck(id))
			continue
		}
		var fs []dod.Finding
		for _, sig := range fails[id] {
			fs = append(fs, dod.Finding{Signature: sig, Fails: true})
		}
		c := dod.Check{ID: id, Status: dod.StatusPass, Reasons: []string{}, Findings: []dod.Finding{}}
		if len(fs) > 0 {
			c.Status, c.Findings = dod.StatusFail, fs
			for _, f := range fs {
				c.Reasons = append(c.Reasons, f.Signature)
			}
			sort.Strings(c.Reasons)
			c.Reclassify, reclassify = reclassify, ""
		}
		checks = append(checks, c)
	}
	v := dod.Decide(w.ChangeClass, true, checks)
	require.Equal(t, status, v.Verdict, "the checks give another verdict")
	v.DelegatedRef = delegatedRef
	v.Tool = dod.Tool{Name: dod.ToolName, Revision: "0123456789abcdef0123456789abcdef01234567"}
	v.Subject = dod.Subject{Repo: w.Repo, Service: w.Service, BaseSHA: base1, HeadSHA: head1, HeadTree: tree1}
	v.Inputs = dod.Inputs{ChangeClass: w.ChangeClass, WorkItem: w.KeyHash}
	require.NoError(t, dod.Consistent(&v))
	b, err := dod.Marshal(&v)
	require.NoError(t, err)
	return b
}

// finishGate ends w's dod gate (the pair its claim and gate name): the dod
// job finished with a signed static verdict of status (the script exits 0
// on a pending verdict, a Prow success, and 1 on a failure), and the exec
// job ended as exec ("" leaves it alone).
func finishGate(t *testing.T, l gateLauncher, w *ledger.WorkItem, status dod.Status, exec JobState, reasons ...string) {
	t.Helper()
	require.NotNil(t, w.Claim)
	require.Equal(t, dodWorkflow, w.Claim.Workflow)
	require.NotNil(t, w.Gate)
	d, x := w.Claim.LaunchID, w.Gate.ExecLaunchID
	require.Equal(t, execID(d), x)
	l.statuses[d] = Status{Phase: PhaseFinished, Job: JobSucceeded}
	if status == dod.StatusFail {
		l.statuses[d] = Status{Phase: PhaseFinished, Job: JobFailed}
	}
	l.verdicts[d] = staticVerdictFor(t, w, status, x, "", reasons...)
	l.sigs[d] = signFor(t, l.verdicts[d])
	if exec != "" {
		l.statuses[x] = Status{Phase: PhaseFinished, Job: exec}
	}
}

// passGateJobs is finishGate with a pending static verdict and an exec job
// that succeeded: a gate that passes.
func passGateJobs(t *testing.T, l gateLauncher, w *ledger.WorkItem) {
	t.Helper()
	finishGate(t, l, w, dod.StatusPending, JobSucceeded)
}

// dodLaunches are the dod jobs among l's launches (each comes with its
// dod-exec job).
func dodLaunches(l *fakeLauncher) []LaunchRequest {
	var out []LaunchRequest
	for _, r := range l.launched {
		if r.Workflow == dodWorkflow {
			out = append(out, r)
		}
	}
	return out
}

// reVerdict returns verdict b with edit applied, re-marshalled.
func reVerdict(t *testing.T, b []byte, edit func(v *dod.Verdict)) []byte {
	t.Helper()
	v, err := dod.ParseVerdict(b)
	require.NoError(t, err)
	edit(v)
	out, err := dod.Marshal(v)
	require.NoError(t, err)
	return out
}

// gating puts w in GATING on PR 7, holding its run's claim (as reconcile
// leaves it after pr_opened).
func gating(w *ledger.WorkItem) *ledger.WorkItem {
	w.Links.PR = s3PR
	w.State = ledger.Gating
	w.History = append(w.History, ledger.Transition{TS: "2026-11-12T08:45:00Z", To: ledger.Gating, By: actor, Reason: "PR_OPENED"})
	return w
}

// testDodKey signs the dod verdicts in these tests; testEnv
// trusts its public half.
var testDodKey = ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))

func testDodPub() ed25519.PublicKey { return testDodKey.Public().(ed25519.PublicKey) }

// signFor is the verdict.sig a dod job leaves for verdict v.
func signFor(t *testing.T, v []byte) []byte {
	t.Helper()
	require.NotEmpty(t, v)
	return dod.Sign(testDodKey, v)
}

func testEnv(gh *fakeGH, l Launcher, writes bool) prEnv {
	e := prEnv{gh: gh, l: l, team: map[string]bool{"alice": true}, dodKey: testDodPub(),
		authors: map[string]string{"sdk-bump": "ack-bot", "add-field": "ack-agent", "add-resource": "ack-agent"},
		bots:    []string{"ack-bot", "ack-agent"}, sw: policy.Switches{Launcher: policy.LauncherProw, Services: []string{"s3", "iam"}},
		grace: 30 * time.Minute, now: now, ts: now.UTC().Format(time.RFC3339)}
	if writes {
		e.pw = gh
	}
	return e
}
