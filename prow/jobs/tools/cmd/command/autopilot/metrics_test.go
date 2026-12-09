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

package autopilot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dispatcher"
)

type fakeMetricPutter struct {
	calls []*cloudwatch.PutMetricDataInput
	err   error
}

func (f *fakeMetricPutter) PutMetricData(
	_ context.Context, in *cloudwatch.PutMetricDataInput, _ ...func(*cloudwatch.Options),
) (*cloudwatch.PutMetricDataOutput, error) {
	f.calls = append(f.calls, in)
	return &cloudwatch.PutMetricDataOutput{}, f.err
}

// putterFor hands out fake; regions records each region asked for.
func putterFor(fake *fakeMetricPutter, regions *[]string) func(context.Context, string) (metricPutter, error) {
	return func(_ context.Context, region string) (metricPutter, error) {
		*regions = append(*regions, region)
		return fake, nil
	}
}

type datum struct {
	Name  string
	Value float64
	Dims  map[string]string
}

func data(in *cloudwatch.PutMetricDataInput) []datum {
	var out []datum
	for _, d := range in.MetricData {
		dims := map[string]string{}
		for _, dm := range d.Dimensions {
			dims[aws.ToString(dm.Name)] = aws.ToString(dm.Value)
		}
		out = append(out, datum{aws.ToString(d.MetricName), aws.ToFloat64(d.Value), dims})
	}
	return out
}

// TestTickMetricsContract pins the names and dimensions the alarms use.
func TestTickMetricsContract(t *testing.T) {
	res := &dispatcher.Result{Reaped: 3, Overdue: 1, Counts: dispatcher.Counts{
		GateFirstPass: 1, GateFirstFail: 2, RunsCompleted: 4, RunsFailed: 5, ItemsEscalated: 6,
		RunsFailedInfra: 2, ItemsEscalatedInfra: 1, TokensSpent: 1500, E2ERuns: 2},
		Problems: []string{"status of x: timeout", "launch y: denied"},
		Launched: []dispatcher.Launch{{Workflow: "add-field"}, {Workflow: "dod"}, {Workflow: "dod-exec"}, {Workflow: "dod"},
			{Workflow: "dod-exec"}, {Workflow: "triage", Shadow: true}, {Workflow: "next-lane"}}}
	fake := &fakeMetricPutter{}
	var regions []string
	var out strings.Builder
	publishTickMetrics(metricsOptions{Namespace: "ACK/Autopilot", Region: "us-west-2"}, res, nil, false, tickTime, &out, putterFor(fake, &regions))
	require.Len(t, fake.calls, 1, "one PutMetricData call per tick")
	assert.Equal(t, []string{"us-west-2"}, regions)
	in := fake.calls[0]
	assert.Equal(t, "ACK/Autopilot", aws.ToString(in.Namespace))
	none := map[string]string{}
	lane := func(l string) map[string]string { return map[string]string{"Lane": l} }
	assert.Equal(t, []datum{
		{"RunSucceeded", 1, map[string]string{"Job": "autopilot-dispatch"}},
		{"WorkItemsReapedToday", 3, none},
		{"GateFirstPass", 1, none},
		{"GateFirstFail", 2, none},
		{"RunsCompleted", 4, none},
		{"RunsFailed", 5, none},
		{"ItemsEscalated", 6, none},
		{"RunsFailedInfra", 2, none},
		{"ItemsEscalatedInfra", 1, none},
		{"TickProblems", 2, none},
		{"RunsStarted", 4, none},
		{"RunsStarted", 1, lane("add-field")},
		{"RunsStarted", 0, lane("add-resource")},
		{"RunsStarted", 0, lane("sdk-bump")},
		{"RunsStarted", 2, lane("dod")},
		{"RunsStarted", 2, lane("dod-exec")},
		{"RunsStarted", 0, lane("triage")},
		{"RunsStarted", 1, lane("next-lane")},
		{"TokensSpent", 1500, none},
		{"E2ERuns", 2, none},
		{"RunsOverdue", 1, none},
	}, data(in))
	for _, d := range in.MetricData {
		assert.Equal(t, cwtypes.StandardUnitCount, d.Unit)
		assert.Equal(t, tickTime, aws.ToTime(d.Timestamp))
	}
	assert.Equal(t, "metrics RunSucceeded=1 WorkItemsReapedToday=3 GateFirstPass=1 GateFirstFail=2 RunsCompleted=4 RunsFailed=5 ItemsEscalated=6 RunsFailedInfra=2 ItemsEscalatedInfra=1 TickProblems=2 "+
		"RunsStarted=4 RunsStarted{Lane=add-field}=1 RunsStarted{Lane=add-resource}=0 RunsStarted{Lane=sdk-bump}=0 RunsStarted{Lane=dod}=2 RunsStarted{Lane=dod-exec}=2 RunsStarted{Lane=triage}=0 RunsStarted{Lane=next-lane}=1 "+
		"TokensSpent=1500 E2ERuns=2 RunsOverdue=1 (published to ACK/Autopilot)\n", out.String())
}

func TestTickMetricsZerosArePublished(t *testing.T) {
	fake := &fakeMetricPutter{}
	var regions []string
	publishTickMetrics(metricsOptions{Namespace: "ns", Region: "r"}, &dispatcher.Result{}, nil, false, tickTime, &strings.Builder{}, putterFor(fake, &regions))
	require.Len(t, fake.calls, 1)
	got := data(fake.calls[0])
	require.Len(t, got, 20)
	assert.Equal(t, 1.0, got[0].Value)
	for _, d := range got[1:] {
		assert.Equal(t, 0.0, d.Value, d.Name)
	}
}

// TestTickMetricsDryRunPublishesStateOnly: a dry run's
// counts were never saved, so the next tick would count them again; it
// publishes the job's outcome and the two state signals, and prints all.
func TestTickMetricsDryRunPublishesStateOnly(t *testing.T) {
	res := &dispatcher.Result{Reaped: 2, Counts: dispatcher.Counts{RunsFailed: 3}, Problems: []string{"p"}}
	fake := &fakeMetricPutter{}
	var regions []string
	var out strings.Builder
	publishTickMetrics(metricsOptions{Namespace: "ns", Region: "r"}, res, nil, true, tickTime, &out, putterFor(fake, &regions))
	require.Len(t, fake.calls, 1)
	assert.Equal(t, []datum{
		{"RunSucceeded", 1, map[string]string{"Job": "autopilot-dispatch"}},
		{"WorkItemsReapedToday", 2, map[string]string{}},
		{"TickProblems", 1, map[string]string{}},
	}, data(fake.calls[0]))
	assert.Contains(t, out.String(), " RunsFailed=3 ")
	assert.Contains(t, out.String(), "(dry run: only RunSucceeded, WorkItemsReapedToday and TickProblems are published) (published to ns)\n")
}

// TestTickMetricsOnError: a failed tick publishes RunSucceeded=0 alone, and
// a failed publish is only printed.
func TestTickMetricsOnError(t *testing.T) {
	fake := &fakeMetricPutter{err: errors.New("AccessDenied")}
	var regions []string
	var out strings.Builder
	res := &dispatcher.Result{Counts: dispatcher.Counts{RunsFailed: 1}}
	publishTickMetrics(metricsOptions{Namespace: "ACK/Autopilot", Region: "us-west-2"}, res, errors.New("save failed"), false, tickTime, &out, putterFor(fake, &regions))
	require.Len(t, fake.calls, 1)
	assert.Equal(t, []datum{{"RunSucceeded", 0, map[string]string{"Job": "autopilot-dispatch"}}}, data(fake.calls[0]))
	assert.Equal(t, "metrics RunSucceeded=0 (WARNING unable to publish to ACK/Autopilot: AccessDenied)\n", out.String())

	out.Reset()
	publishTickMetrics(metricsOptions{Namespace: "ns", Region: "r"}, nil, errors.New("github"), true, tickTime, &out,
		func(context.Context, string) (metricPutter, error) { return nil, errors.New("no credentials") })
	assert.Equal(t, "metrics RunSucceeded=0 (WARNING unable to publish to ns: no credentials)\n", out.String())
}

func TestTickMetricsOffByDefault(t *testing.T) {
	var out strings.Builder
	publishTickMetrics(metricsOptions{}, &dispatcher.Result{}, nil, false, tickTime, &out,
		func(context.Context, string) (metricPutter, error) {
			t.Fatal("no namespace: no AWS client")
			return nil, nil
		})
	assert.Contains(t, out.String(), "(not published: --metrics-namespace is empty)")
}

func TestMetricsOptionsValidate(t *testing.T) {
	assert.NoError(t, metricsOptions{}.validate())
	assert.NoError(t, metricsOptions{Namespace: "ACK/Autopilot", Region: "us-west-2"}.validate())
	assert.ErrorContains(t, metricsOptions{Namespace: "ACK/Autopilot"}.validate(), "--metrics-region is required")
}

func TestDispatchMetricsFlagsAreRegistered(t *testing.T) {
	for _, name := range []string{"metrics-namespace", "metrics-region", "metrics-out"} {
		f := dispatchCmd.Flags().Lookup(name)
		require.NotNil(t, f, name)
		assert.Equal(t, "", f.DefValue, "publishing is off by default")
	}
}

// TestDispatchDryRunComputesMetrics: a dry-run tick returns its result, so
// its counts are printed; with the flags empty nothing is published.
func TestDispatchDryRunComputesMetrics(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	o := opts(dir)
	o.DryRun = true
	var out strings.Builder
	res, err := runDispatch(context.Background(), fakeGitHub(t), o, tickTime, &out)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Equal(t, dispatcher.Counts{}, res.Counts)
	out.Reset()
	publishTickMetrics(metricsOptions{}, res, err, true, tickTime, &out, func(context.Context, string) (metricPutter, error) {
		t.Fatal("flags empty: nothing is published")
		return nil, nil
	})
	assert.Equal(t, "metrics RunSucceeded=1 WorkItemsReapedToday=0 GateFirstPass=0 GateFirstFail=0 RunsCompleted=0 RunsFailed=0 ItemsEscalated=0 RunsFailedInfra=0 ItemsEscalatedInfra=0 TickProblems=0 "+
		"RunsStarted=0 RunsStarted{Lane=add-field}=0 RunsStarted{Lane=add-resource}=0 RunsStarted{Lane=sdk-bump}=0 RunsStarted{Lane=dod}=0 RunsStarted{Lane=dod-exec}=0 RunsStarted{Lane=triage}=0 "+
		"TokensSpent=0 E2ERuns=0 RunsOverdue=0 (dry run: only RunSucceeded, WorkItemsReapedToday and TickProblems are published) (not published: --metrics-namespace is empty)\n", out.String())

	// A tick that fails before Tick runs has no result.
	o.Owner = ""
	res, err = runDispatch(context.Background(), fakeGitHub(t), o, tickTime, &out)
	assert.Error(t, err)
	assert.Nil(t, res)
}

// TestDispatchDryRunBrokenPolicyFails: a policy that is there
// but unusable fails a dry run as it fails a write, so RunSucceeded is 0; a
// missing one (before the bootstrap) stays a counted problem.
func TestDispatchDryRunBrokenPolicyFails(t *testing.T) {
	dir := t.TempDir()
	copyPolicy(t, dir)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "policy", "budgets.yaml"), []byte("not: [valid\n"), 0o644))
	o := opts(dir)
	o.DryRun = true
	var out strings.Builder
	res, err := runDispatch(context.Background(), fakeGitHub(t), o, tickTime, &out)
	require.ErrorContains(t, err, "policy: ")
	require.NotNil(t, res)
	out.Reset()
	publishTickMetrics(metricsOptions{}, res, err, true, tickTime, &out, nil)
	assert.Equal(t, "metrics RunSucceeded=0 (not published: --metrics-namespace is empty)\n", out.String())

	// The prow launcher in a job that has not enabled it: unusable too.
	copyPolicy(t, dir)
	sw := filepath.Join(dir, "policy", "autopilot.yaml")
	b, err := os.ReadFile(sw)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(sw, []byte(strings.Replace(string(b), "launcher: shadow", "launcher: prow", 1)), 0o644))
	_, err = runDispatch(context.Background(), fakeGitHub(t), o, tickTime, &out)
	require.ErrorContains(t, err, "AUTOPILOT_LAUNCHER_ENABLED")

	// No policy directory at all: a problem, not an error.
	empty := opts(t.TempDir())
	empty.DryRun = true
	res, err = runDispatch(context.Background(), fakeGitHub(t), empty, tickTime, &out)
	require.NoError(t, err)
	require.Len(t, res.Problems, 1)
	assert.Contains(t, res.Problems[0], "nothing reconciled or launched")
	out.Reset()
	publishTickMetrics(metricsOptions{}, res, err, true, tickTime, &out, nil)
	assert.Contains(t, out.String(), "metrics RunSucceeded=1 ")
	assert.Contains(t, out.String(), " TickProblems=1 ")
}

// TestSaveAndPublishJobMetrics: dispatch --metrics-out saves
// what to publish; publish-metrics publishes it once with the job's exit
// code, so a job that pushed but failed post-status still sends its counts
// with RunSucceeded=0.
func TestSaveAndPublishJobMetrics(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tick.json")
	res := &dispatcher.Result{Reaped: 1, Counts: dispatcher.Counts{RunsCompleted: 2}}
	var out strings.Builder
	saveTickMetrics(path, res, nil, false, &out)
	assert.Contains(t, out.String(), " RunsCompleted=2 ")
	assert.Contains(t, out.String(), "(saved to "+path+"; published when the job ends)\n")
	for _, tc := range []struct {
		code int
		want float64
	}{{0, 1}, {1, 0}} {
		fake := &fakeMetricPutter{}
		var regions []string
		out.Reset()
		publishJobMetrics(metricsOptions{Namespace: "ns", Region: "r"}, path, tc.code, tickTime, &out, putterFor(fake, &regions))
		require.Len(t, fake.calls, 1)
		got := data(fake.calls[0])
		require.Len(t, got, 20)
		assert.Equal(t, datum{"RunSucceeded", tc.want, map[string]string{"Job": "autopilot-dispatch"}}, got[0])
		assert.Equal(t, datum{"RunsCompleted", 2, map[string]string{}}, got[4])
		assert.Contains(t, out.String(), fmt.Sprintf("(job exit code %d) (published to ns)", tc.code))
	}

	// A dry run saves only what it publishes.
	saveTickMetrics(path, res, nil, true, &out)
	vals, err := readMetricsFile(path)
	require.NoError(t, err)
	assert.Equal(t, []metricValue{{Name: "RunSucceeded", Value: 1}, {Name: "WorkItemsReapedToday", Value: 1}, {Name: "TickProblems", Value: 0}}, vals)

	// A failed tick saves nothing.
	other := filepath.Join(t.TempDir(), "tick.json")
	out.Reset()
	saveTickMetrics(other, res, errors.New("boom"), false, &out)
	assert.Equal(t, "metrics RunSucceeded=0 (not saved: the tick failed)\n", out.String())
	assert.NoFileExists(t, other)
}

// TestPublishJobMetricsWithoutATick: no saved tick (the job failed before
// one saved, or its push failed) publishes RunSucceeded alone; so does an
// unreadable file.
func TestPublishJobMetricsWithoutATick(t *testing.T) {
	dir := t.TempDir()
	bad := filepath.Join(dir, "bad.json")
	require.NoError(t, os.WriteFile(bad, []byte(`{"values":[{"name":"Forged","value":1}]}`), 0o600))
	for _, in := range []string{filepath.Join(dir, "missing.json"), bad} {
		fake := &fakeMetricPutter{}
		var regions []string
		var out strings.Builder
		publishJobMetrics(metricsOptions{Namespace: "ns", Region: "r"}, in, 1, tickTime, &out, putterFor(fake, &regions))
		require.Len(t, fake.calls, 1)
		assert.Equal(t, []datum{{"RunSucceeded", 0, map[string]string{"Job": "autopilot-dispatch"}}}, data(fake.calls[0]))
		assert.Contains(t, out.String(), "metrics RunSucceeded=0 (job exit code 1) (published to ns)\n")
	}
	var out strings.Builder
	publishJobMetrics(metricsOptions{}, filepath.Join(dir, "missing.json"), 0, tickTime, &out, nil)
	assert.Equal(t, "metrics RunSucceeded=1 (job exit code 0) (not published: --metrics-namespace is empty)\n", out.String())
}
