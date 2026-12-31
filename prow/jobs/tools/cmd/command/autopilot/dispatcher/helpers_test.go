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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/policy"
)

const t0 = "2026-11-12T08:00:00Z"

var now = time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)

// item builds a work item for the service named in key's second segment.
func item(key, class string, state ledger.State) *ledger.WorkItem {
	svc := strings.Split(key, "|")[1]
	return &ledger.WorkItem{
		Schema: ledger.Schema, Key: key, KeyHash: ledger.KeyHash(key), Generation: 1,
		Source: "api-change", Service: svc, Repo: "aws-controllers-k8s/" + svc + "-controller",
		ChangeClass: class, AutonomyLevel: "human-merge", PriorityBand: 3, State: state,
		Evidence: ledger.Evidence{SDKTo: "service/" + svc + "/v1.2.0"},
		History:  []ledger.Transition{{TS: t0, To: state, By: "test"}},
	}
}

// early dates w's first history entry before the earliest time these tests
// run it at, so the ledger's timestamp order holds.
func early(w *ledger.WorkItem) *ledger.WorkItem {
	w.History[0].TS = "2026-11-12T00:00:00Z"
	return w
}

// serverDefaultDep is a BLOCKED needs-config item with the server-default
// mark that depends on bump.
func serverDefaultDep(key, bump string) *ledger.WorkItem {
	w := item(key, "config-only", ledger.Blocked)
	w.GapClass, w.DetectorWork, w.ServerDefault = "needs-config", "server-default", true
	w.DependsOn = []string{bump}
	return w
}

// running makes w an active run launched at ts with the given attempts.
func running(w *ledger.WorkItem, ts string, runs, max int) *ledger.WorkItem {
	ln, ok := lanes[w.ChangeClass]
	if !ok {
		panic("running: no lane for change class " + w.ChangeClass)
	}
	if runs < 1 {
		panic("running: runs must be at least 1")
	}
	ts = mustTime(ts).UTC().Format(time.RFC3339)
	id := launchID(w, runs)
	w.State = ledger.Running
	w.Attempts = &ledger.Attempts{Runs: runs, MaxRuns: max}
	w.Claim = &ledger.Claim{LaunchID: id, Workflow: ln.Workflow, TS: ts,
		Deadline: mustTime(ts).Add(5 * time.Hour).Format(time.RFC3339)}
	w.Links.ProwJobs = append(w.Links.ProwJobs, id)
	w.History = append(w.History, ledger.Transition{TS: ts, To: ledger.Running, By: actor, Reason: id})
	return w
}

func mustTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		panic(err)
	}
	return t
}

func ledgerOf(ws ...*ledger.WorkItem) map[string]*ledger.WorkItem {
	out := map[string]*ledger.WorkItem{}
	for _, w := range ws {
		out[w.Key] = w
	}
	return out
}

func testPolicy(t *testing.T) policy.Policy {
	t.Helper()
	p, err := policy.Load("../policy/testdata")
	require.NoError(t, err)
	return p
}

// fakeLauncher is a non-shadow launcher with canned statuses.
type fakeLauncher struct {
	statuses  map[string]Status
	statusErr map[string]error
	launchErr error
	// launchErrFor fails the launch of one launch id.
	launchErrFor map[string]error
	launched     []LaunchRequest
	abortErr     error
	aborted      []string
	// active, when set, makes the fake an Inventory.
	active    []ActiveJob
	activeErr error
}

func (f *fakeLauncher) Abort(_ context.Context, id string) error {
	if f.abortErr != nil {
		return f.abortErr
	}
	f.aborted = append(f.aborted, id)
	return nil
}

// inventoryLauncher is a fakeLauncher that also lists its active runs.
type inventoryLauncher struct{ *fakeLauncher }

func (f inventoryLauncher) Active(context.Context) ([]ActiveJob, error) {
	return f.active, f.activeErr
}

func (f *fakeLauncher) Launch(_ context.Context, r LaunchRequest) error {
	if f.launchErr != nil {
		return f.launchErr
	}
	if err := f.launchErrFor[r.LaunchID]; err != nil {
		return err
	}
	f.launched = append(f.launched, r)
	return nil
}

func (f *fakeLauncher) Status(_ context.Context, id string) (Status, error) {
	if err := f.statusErr[id]; err != nil {
		return Status{}, err
	}
	if s, ok := f.statuses[id]; ok {
		return s, nil
	}
	return Status{Phase: PhaseUnknown}, nil
}

func (f *fakeLauncher) Shadow() bool { return false }
