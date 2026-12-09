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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dod"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
)

// TestTickLifecycle is the whole PR lifecycle in one ledger: an SDK bump's
// run opens its PR, gates, is marked ready, is merged by a person, and its
// BLOCKED config-only dependent is launched.
func TestTickLifecycle(t *testing.T) {
	p := testPolicy(t)
	bump := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	field := item(fieldKey, "config-only", ledger.Blocked)
	field.Resource, field.FieldPath, field.PriorityBand = "Bucket", "Mode", 4
	field.DependsOn = []string{bumpKey}
	field.History = append(field.History, ledger.Transition{TS: t0, To: ledger.Blocked, By: actor, Reason: "DEPENDS_ON x"})
	items := ledgerOf(bump, field)

	v := verdictFor(t, bump, dod.StatusPass, "")
	gh := newFakeGH()
	pr := openPR(bump, "ack-bot")
	pr.Body = "card\n\nWork-Item: " + bump.KeyHash + "\n" + dod.Trailer(v)
	gh.prs[7] = pr
	run := bump.Claim.LaunchID
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{
		run: *finishedAs(JobSucceeded, "pr_opened", "", s3PR),
	}}, verdicts: map[string][]byte{run: v}}
	cfg := Config{Now: now, Policy: &p, Launcher: l, GitHub: gh, PRWriter: gh, Team: map[string]bool{"alice": true},
		PRAuthors: map[string]string{"sdk-bump": "ack-bot", "add-field": "ack-agent"}, BotLogins: []string{"ack-bot", "ack-agent"}}

	// sdk-bump's own pass only launches the Dispatcher's
	// dod job.
	res := Tick(context.Background(), cfg, items)
	assert.Empty(t, res.Problems)
	assert.Equal(t, ledger.Gating, bump.State)
	require.Equal(t, dodWorkflow, bump.Claim.Workflow)
	assert.Empty(t, gh.ready)
	d := bump.Claim.LaunchID
	l.statuses[d] = Status{Phase: PhaseFinished, Job: JobSucceeded}
	l.verdicts[d] = verdictFor(t, bump, dod.StatusPass, "")
	l.sigs = map[string][]byte{d: signFor(t, l.verdicts[d])}
	cfg.Launcher = l
	cfg.DodPublicKey = testDodPub()
	cfg.Now = now.Add(time.Hour)

	res = Tick(context.Background(), cfg, items)
	assert.Empty(t, res.Problems)
	assert.Equal(t, ledger.HumanReview, bump.State)
	assert.Equal(t, []ledger.State{ledger.Gating, ledger.PRReady, ledger.HumanReview}, states(bump)[len(bump.History)-3:])
	assert.Equal(t, []int{7}, gh.ready)
	assert.Equal(t, ledger.Blocked, field.State)
	assertLints(t, items)

	pr = gh.prs[7]
	pr.State, pr.Merged, pr.MergedAt, pr.MergeSHA = "closed", true, "2026-11-12T10:00:00Z", head2
	gh.prs[7] = pr
	cfg.Now = now.Add(2 * time.Hour)
	res = Tick(context.Background(), cfg, items)
	assert.Empty(t, res.Problems)
	assert.Equal(t, ledger.Done, bump.State)
	assert.Equal(t, ledger.Running, field.State, "the merged bump unblocks and launches its dependent")
	require.Len(t, l.launched, 2)
	assert.Equal(t, "add-field", l.launched[1].Workflow)
	assertLints(t, items)
}

func TestTickDryRunMarksNothingReady(t *testing.T) {
	p := testPolicy(t)
	bump := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	v := verdictFor(t, bump, dod.StatusPass, "")
	gh := newFakeGH()
	pr := openPR(bump, "ack-bot")
	pr.Body = "card\n\nWork-Item: " + bump.KeyHash + "\n" + dod.Trailer(v)
	gh.prs[7] = pr
	run := bump.Claim.LaunchID
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{
		run: *finishedAs(JobSucceeded, "pr_opened", "", s3PR),
	}}, verdicts: map[string][]byte{run: v}}
	cfg := Config{Now: now, Policy: &p, Launcher: l, DryRun: true, GitHub: gh, PRWriter: gh,
		PRAuthors: map[string]string{"sdk-bump": "ack-bot"}, BotLogins: []string{"ack-bot"}}
	Tick(context.Background(), cfg, ledgerOf(bump))
	assert.Equal(t, ledger.Gating, bump.State, "a dry run reads the verdict through the real launcher, and launches no dod job")
	assert.Empty(t, l.launched)
	assert.Empty(t, gh.ready, "a dry run never writes to a PR")
}

// TestTickReportsDodLaunches: a tick that gates an
// add-field PR reports its dod launch like any other.
func TestTickReportsDodLaunches(t *testing.T) {
	p := testPolicy(t)
	field := running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
	field.Resource, field.FieldPath = "Bucket", "Mode"
	gh := newFakeGH()
	gh.prs[7] = openPR(field, "ack-agent")
	run := field.Claim.LaunchID
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{
		run: *finishedAs(JobSucceeded, "pr_opened", "", s3PR),
	}}, verdicts: map[string][]byte{}}
	cfg := Config{Now: now, Policy: &p, Launcher: l, GitHub: gh, Team: map[string]bool{"alice": true},
		PRAuthors: map[string]string{"sdk-bump": "ack-bot", "add-field": "ack-agent"}, BotLogins: []string{"ack-bot", "ack-agent"}}
	res := Tick(context.Background(), cfg, ledgerOf(field))
	assert.Empty(t, res.Problems)
	require.Equal(t, ledger.Gating, field.State)
	assert.Equal(t, []Launch{{Key: field.Key, KeyHash: field.KeyHash, Workflow: "dod", LaunchID: field.Claim.LaunchID}}, res.Launched)
}

// TestTickTrustsTheConfiguredDodKey: Config.DodPublicKey is
// the key gate checks dod verdicts with; without it the item waits.
func TestTickTrustsTheConfiguredDodKey(t *testing.T) {
	p := testPolicy(t)
	field := gating(running(item(fieldKey, "config-only", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3))
	field.Resource, field.FieldPath = "Bucket", "Mode"
	gh := newFakeGH()
	gh.prs[7] = openPR(field, "ack-agent")
	l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{}}, verdicts: map[string][]byte{}, sigs: map[string][]byte{}}
	cfg := Config{Now: now, Policy: &p, Launcher: l, GitHub: gh, PRWriter: gh, Team: map[string]bool{"alice": true},
		PRAuthors: map[string]string{"sdk-bump": "ack-bot", "add-field": "ack-agent"}, BotLogins: []string{"ack-bot", "ack-agent"}}
	items := ledgerOf(field)
	res := Tick(context.Background(), cfg, items)
	assert.Empty(t, res.Problems)
	require.Equal(t, dodWorkflow, field.Claim.Workflow)
	id := field.Claim.LaunchID
	l.statuses[id] = Status{Phase: PhaseFinished, Job: JobSucceeded}
	l.verdicts[id] = verdictFor(t, field, dod.StatusPass, "")
	l.sigs[id] = signFor(t, l.verdicts[id])

	res = Tick(context.Background(), cfg, items)
	require.Len(t, res.Problems, 1)
	assert.Contains(t, res.Problems[0], "no dod public key")
	assert.Equal(t, ledger.Gating, field.State)

	cfg.DodPublicKey = testDodPub()
	res = Tick(context.Background(), cfg, items)
	assert.Empty(t, res.Problems)
	assert.Equal(t, ledger.HumanReview, field.State)
	assertLints(t, items)
}

// TestTickUnlinkedBumpNoChangeChecksTheBranch: a first sdk-bump run that
// says it changed nothing goes to DONE only when no PR is open from
// autopilot/<svc>/sdk-bump; with one, a person looks (NO_CHANGE_PR_OPEN).
func TestTickUnlinkedBumpNoChangeChecksTheBranch(t *testing.T) {
	for name, tc := range map[string]struct {
		open   []PR
		reason string
		state  ledger.State
	}{
		"no PR open":            {nil, "ALREADY_AT_TARGET", ledger.Done},
		"another branch":        {[]PR{{Number: 3, HeadRef: "ack-bot/rt-v0.68.0"}}, "ALREADY_AT_TARGET", ledger.Done},
		"the bump's branch":     {[]PR{{Number: 3, HeadRef: "autopilot/s3/sdk-bump"}}, "ALREADY_AT_TARGET", ledger.Escalated},
		"a newer bump names it": {[]PR{{Number: 3, HeadRef: "autopilot/s3/sdk-bump"}}, "NEWER_BUMP_OPEN", ledger.Done},
	} {
		t.Run(name, func(t *testing.T) {
			p := testPolicy(t)
			bump := running(item(bumpKey, "SDK-bump", ledger.Queued), "2026-11-12T08:30:00Z", 1, 3)
			gh := newFakeGH()
			gh.open[bump.Repo] = tc.open
			l := gateLauncher{fakeLauncher: &fakeLauncher{statuses: map[string]Status{
				bump.Claim.LaunchID: *finishedAs(JobSucceeded, "completed_no_change", tc.reason, ""),
			}}, verdicts: map[string][]byte{}}
			cfg := Config{Now: now, Policy: &p, Launcher: l, GitHub: gh,
				PRAuthors: map[string]string{"sdk-bump": "ack-bot"}, BotLogins: []string{"ack-bot"}}
			items := ledgerOf(bump)
			Tick(context.Background(), cfg, items)
			assert.Equal(t, tc.state, bump.State)
			if tc.state == ledger.Escalated {
				assert.Equal(t, "NO_CHANGE_PR_OPEN", last(bump).Reason)
			}
			assertLints(t, items)
		})
	}
}
