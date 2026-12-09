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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/spf13/cobra"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dispatcher"
)

// The Dispatcher's CloudWatch metrics, one PutMetricData call per
// tick in --metrics-namespace (ACK/Autopilot in the periodic), unit Count. The
// names and dimensions are a contract with the alarms: do not rename them or change their dimensions; add new ones at the
// end. Each comment says which statistic to alarm on. A dry run publishes
// only RunSucceeded, WorkItemsReapedToday and TickProblems: its counts were
// never saved, so the next tick would count them again.
const (
	// MetricRunSucceeded is 1 when the job succeeded and 0 when it failed,
	// with dimension Job=autopilot-dispatch: autopilot-dispatch.sh publishes
	// it from its exit trap with the job's exit status, so a failed push or
	// post-status is 0 too. A job that never ends publishes nothing.
	// Statistic: Minimum, and alarm on missing data.
	MetricRunSucceeded = "RunSucceeded"
	// MetricWorkItemsReapedToday is a gauge: dispatcher.ReapedToday, a
	// rolling 24 h count. Statistic: Maximum, never Sum (every tick
	// publishes it again).
	MetricWorkItemsReapedToday = "WorkItemsReapedToday"
	// The next count what this tick did (dispatcher.Counts); 0 is published.
	// Statistic: Sum. GateFirstPassRate is metric math over the sums:
	// GateFirstPass / (GateFirstPass + GateFirstFail). RunsFailedInfra and
	// ItemsEscalatedInfra are the parts of RunsFailed and ItemsEscalated the
	// infrastructure caused (dispatcher.InfraFailure), so an alarm can tell
	// an outage from the agents' work.
	MetricGateFirstPass       = "GateFirstPass"
	MetricGateFirstFail       = "GateFirstFail"
	MetricRunsCompleted       = "RunsCompleted"
	MetricRunsFailed          = "RunsFailed"
	MetricItemsEscalated      = "ItemsEscalated"
	MetricRunsFailedInfra     = "RunsFailedInfra"
	MetricItemsEscalatedInfra = "ItemsEscalatedInfra"
	// MetricTickProblems is the number of problem lines the tick printed
	// (unreadable run status, launch and abort errors, an unreadable
	// inventory). Problems never fail the tick: they are
	// retried next tick, so this metric is how a lasting one is seen. A
	// lasting problem repeats every tick. Statistic: Minimum over N periods
	// (a problem in every tick), or Maximum.
	MetricTickProblems = "TickProblems"
	// MetricRunsStarted counts the runs the tick started (not shadow
	// launches): lane runs, sdk-bump refreshes, dod gates and triage runs.
	// It is published once without dimensions (the total) and once per lane
	// with dimension Lane (the workflow: add-field, add-resource, sdk-bump,
	// dod, dod-exec, triage). A dod gate is two jobs, its dod job and its
	// dod-exec job: Lane=dod counts gates, Lane=dod-exec their exec jobs,
	// and the total counts each gate once (the dod job). Statistic: Sum; a
	// runaway lane shows here before it shows as failures.
	MetricRunsStarted = "RunsStarted"
	// MetricTokensSpent and MetricE2ERuns are what the runs reconciled this
	// tick spent (the growth of the items' usage.tokens and usage.e2e_runs).
	// Statistic: Sum over a day. The spend caps are these alarms' thresholds,
	// not policy budgets.
	MetricTokensSpent = "TokensSpent"
	MetricE2ERuns     = "E2ERuns"
	// MetricRunsOverdue is a gauge: the runs in flight past their deadline
	// after the tick (dispatcher.RunsOverdue), before the reaper ends them.
	// Statistic: Maximum.
	MetricRunsOverdue = "RunsOverdue"

	runSucceededJobDimension = "Job"
	dispatchJobName          = "autopilot-dispatch"
	laneDimension            = "Lane"
)

// startLanes are the Lane values RunsStarted is always published for, 0
// included, so each lane's metric exists before its first run.
var startLanes = []string{"add-field", "add-resource", "sdk-bump", "dod", execLane, "triage"}

// execLane is the dod gate's exec job: a second job of the same gate,
// counted under its own Lane and left out of RunsStarted's total.
const execLane = "dod-exec"

// dryRunMetrics are the metrics a dry run publishes: the job's outcome and
// two signals read from the ledger's state, not from changes the dry run
// discards.
var dryRunMetrics = map[string]bool{MetricRunSucceeded: true, MetricWorkItemsReapedToday: true, MetricTickProblems: true}

// metricTimeout bounds the publish. It runs on a fresh context, since the
// tick's may be cancelled, and must fit in the job's grace period.
const metricTimeout = 30 * time.Second

type metricsOptions struct {
	Namespace, Region string
}

func (m metricsOptions) validate() error {
	if m.Namespace != "" && m.Region == "" {
		return errors.New("--metrics-region is required with --metrics-namespace")
	}
	return nil
}

// metricPutter is the part of the CloudWatch client the publisher uses.
type metricPutter interface {
	PutMetricData(ctx context.Context, in *cloudwatch.PutMetricDataInput, optFns ...func(*cloudwatch.Options)) (*cloudwatch.PutMetricDataOutput, error)
}

func newMetricPutter(ctx context.Context, region string) (metricPutter, error) {
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(region))
	if err != nil {
		return nil, fmt.Errorf("unable to load AWS config: %w", err)
	}
	return cloudwatch.NewFromConfig(cfg), nil
}

type metricValue struct {
	Name string `json:"name"`
	// Lane is RunsStarted's dimension; empty for every other metric.
	Lane  string  `json:"lane,omitempty"`
	Value float64 `json:"value"`
}

func (v metricValue) String() string {
	if v.Lane != "" {
		return fmt.Sprintf("%s{Lane=%s}=%v", v.Name, v.Lane, v.Value)
	}
	return fmt.Sprintf("%s=%v", v.Name, v.Value)
}

// tickMetrics are the values of a tick, in a fixed order. A tick that
// returned an error has RunSucceeded=0 alone: whatever it counted was not
// saved, and the next tick does it again. Its problems are printed anyway,
// and RunSucceeded=0 already alarms.
func tickMetrics(res *dispatcher.Result, runErr error) []metricValue {
	if runErr != nil || res == nil {
		return []metricValue{{Name: MetricRunSucceeded, Value: 0}}
	}
	c := res.Counts
	out := []metricValue{
		{Name: MetricRunSucceeded, Value: 1},
		{Name: MetricWorkItemsReapedToday, Value: float64(res.Reaped)},
		{Name: MetricGateFirstPass, Value: float64(c.GateFirstPass)},
		{Name: MetricGateFirstFail, Value: float64(c.GateFirstFail)},
		{Name: MetricRunsCompleted, Value: float64(c.RunsCompleted)},
		{Name: MetricRunsFailed, Value: float64(c.RunsFailed)},
		{Name: MetricItemsEscalated, Value: float64(c.ItemsEscalated)},
		{Name: MetricRunsFailedInfra, Value: float64(c.RunsFailedInfra)},
		{Name: MetricItemsEscalatedInfra, Value: float64(c.ItemsEscalatedInfra)},
		{Name: MetricTickProblems, Value: float64(len(res.Problems))},
	}
	byLane := map[string]int{}
	total := 0
	for _, l := range res.Launched {
		if l.Shadow {
			continue
		}
		byLane[l.Workflow]++
		if l.Workflow != execLane {
			total++
		}
	}
	lanes := append([]string{}, startLanes...)
	var other []string
	for l := range byLane {
		if !slices.Contains(lanes, l) {
			other = append(other, l)
		}
	}
	slices.Sort(other)
	out = append(out, metricValue{Name: MetricRunsStarted, Value: float64(total)})
	for _, l := range append(lanes, other...) {
		out = append(out, metricValue{Name: MetricRunsStarted, Lane: l, Value: float64(byLane[l])})
	}
	return append(out,
		metricValue{Name: MetricTokensSpent, Value: float64(c.TokensSpent)},
		metricValue{Name: MetricE2ERuns, Value: float64(c.E2ERuns)},
		metricValue{Name: MetricRunsOverdue, Value: float64(res.Overdue)},
	)
}

// published keeps the values a run publishes: all of them, or a dry run's.
func published(values []metricValue, dryRun bool) []metricValue {
	if !dryRun {
		return values
	}
	var out []metricValue
	for _, v := range values {
		if dryRunMetrics[v.Name] {
			out = append(out, v)
		}
	}
	return out
}

func metricsLine(values []metricValue) string {
	parts := make([]string, 0, len(values))
	for _, v := range values {
		parts = append(parts, v.String())
	}
	return "metrics " + strings.Join(parts, " ")
}

func metricData(values []metricValue, now time.Time) []cwtypes.MetricDatum {
	out := make([]cwtypes.MetricDatum, 0, len(values))
	for _, v := range values {
		d := cwtypes.MetricDatum{
			MetricName: aws.String(v.Name),
			Value:      aws.Float64(v.Value),
			Unit:       cwtypes.StandardUnitCount,
			Timestamp:  aws.Time(now),
		}
		switch {
		case v.Name == MetricRunSucceeded:
			d.Dimensions = []cwtypes.Dimension{{Name: aws.String(runSucceededJobDimension), Value: aws.String(dispatchJobName)}}
		case v.Lane != "":
			d.Dimensions = []cwtypes.Dimension{{Name: aws.String(laneDimension), Value: aws.String(v.Lane)}}
		}
		out = append(out, d)
	}
	return out
}

// publishTickMetrics prints the tick's metric values and, when m names a
// namespace, publishes them (a dry run's subset) in one PutMetricData call.
// Publishing is best effort, as in detect-api-changes: a failure is printed
// and never changes the tick's exit status, so a CloudWatch outage cannot
// turn a good tick red (and a bad tick stays red). The missing-data alarm
// catches a publisher that keeps failing.
func publishTickMetrics(m metricsOptions, res *dispatcher.Result, runErr error, dryRun bool, now time.Time, out io.Writer,
	newPutter func(context.Context, string) (metricPutter, error)) {
	values := tickMetrics(res, runErr)
	line := metricsLine(values)
	if dryRun && runErr == nil && res != nil {
		line += " (dry run: only RunSucceeded, WorkItemsReapedToday and TickProblems are published)"
	}
	publishMetrics(m, line, published(values, dryRun), now, out, newPutter)
}

// publishMetrics prints line and publishes values to m's namespace, if any.
func publishMetrics(m metricsOptions, line string, values []metricValue, now time.Time, out io.Writer,
	newPutter func(context.Context, string) (metricPutter, error)) {
	if m.Namespace == "" {
		fmt.Fprintln(out, line+" (not published: --metrics-namespace is empty)")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), metricTimeout)
	defer cancel()
	putter, err := newPutter(ctx, m.Region)
	if err == nil {
		_, err = putter.PutMetricData(ctx, &cloudwatch.PutMetricDataInput{
			Namespace:  aws.String(m.Namespace),
			MetricData: metricData(values, now),
		})
	}
	if err != nil {
		fmt.Fprintf(out, "%s (WARNING unable to publish to %s: %v)\n", line, m.Namespace, err)
		return
	}
	fmt.Fprintf(out, "%s (published to %s)\n", line, m.Namespace)
}

// metricNames are the metrics a metrics file may hold.
var metricNames = map[string]bool{
	MetricRunSucceeded: true, MetricWorkItemsReapedToday: true, MetricGateFirstPass: true, MetricGateFirstFail: true,
	MetricRunsCompleted: true, MetricRunsFailed: true, MetricItemsEscalated: true, MetricRunsFailedInfra: true,
	MetricItemsEscalatedInfra: true, MetricTickProblems: true, MetricRunsStarted: true, MetricTokensSpent: true,
	MetricE2ERuns: true, MetricRunsOverdue: true,
}

// metricsFile is what dispatch --metrics-out saves and publish-metrics
// reads: the values the tick would publish.
type metricsFile struct {
	Values []metricValue `json:"values"`
}

// saveTickMetrics is dispatch --metrics-out: it prints the tick's metrics
// and saves the ones to publish to path, for autopilot-dispatch.sh to
// publish once from its exit trap with the job's exit status. A tick that
// failed saves nothing: the trap then publishes RunSucceeded=0 alone. A
// failed save is only printed.
func saveTickMetrics(path string, res *dispatcher.Result, runErr error, dryRun bool, out io.Writer) {
	values := tickMetrics(res, runErr)
	line := metricsLine(values)
	if runErr != nil || res == nil {
		fmt.Fprintln(out, line+" (not saved: the tick failed)")
		return
	}
	b, err := json.Marshal(metricsFile{Values: published(values, dryRun)})
	if err == nil {
		err = os.WriteFile(path, append(b, '\n'), 0o600)
	}
	if err != nil {
		fmt.Fprintf(out, "%s (WARNING unable to save to %s: %v)\n", line, path, err)
		return
	}
	if dryRun {
		line += " (dry run: only RunSucceeded, WorkItemsReapedToday and TickProblems are published)"
	}
	fmt.Fprintf(out, "%s (saved to %s; published when the job ends)\n", line, path)
}

// readMetricsFile reads a metrics file. A missing file is nil, no error.
func readMetricsFile(path string) ([]metricValue, error) {
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f metricsFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		return nil, err
	}
	for _, v := range f.Values {
		if !metricNames[v.Name] || (v.Lane != "" && v.Name != MetricRunsStarted) {
			return nil, fmt.Errorf("unknown metric %q", v.String())
		}
	}
	return f.Values, nil
}

// publishJobMetrics is publish-metrics: it publishes the saved tick's values
// with RunSucceeded set from the job's exit code, or RunSucceeded alone when
// no tick saved any (the job failed before or during its tick, or its push
// failed). Like publishTickMetrics it never fails on a publish error.
func publishJobMetrics(m metricsOptions, in string, exitCode int, now time.Time, out io.Writer,
	newPutter func(context.Context, string) (metricPutter, error)) {
	ok := 0.0
	if exitCode == 0 {
		ok = 1
	}
	values, err := readMetricsFile(in)
	if err != nil {
		fmt.Fprintf(out, "metrics file %s: %v; publishing RunSucceeded alone\n", in, err)
		values = nil
	}
	if i := slices.IndexFunc(values, func(v metricValue) bool { return v.Name == MetricRunSucceeded }); i >= 0 {
		values[i].Value = ok
	} else {
		values = append([]metricValue{{Name: MetricRunSucceeded, Value: ok}}, values...)
	}
	publishMetrics(m, fmt.Sprintf("%s (job exit code %d)", metricsLine(values), exitCode), values, now, out, newPutter)
}

var publishMetricsOpts struct {
	In       string
	ExitCode int
	metricsOptions
}

var publishMetricsCmd = &cobra.Command{
	Use:   "publish-metrics",
	Short: "publish a Dispatcher job's metrics once, with the job's exit code",
	Long: `Reads the metrics a dispatch --metrics-out saved (--in) and publishes them to
CloudWatch with RunSucceeded=1 when --exit-code is 0 and 0 otherwise. With no
file (the tick failed, or its ledger push did) it publishes RunSucceeded alone.
autopilot-dispatch.sh runs it once from its exit trap, so RunSucceeded is the
whole job's result and a retried push publishes one set of counts. Always
prints a "metrics" line; a publish error is printed and never fails it.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := publishMetricsOpts.validate(); err != nil {
			return err
		}
		publishJobMetrics(publishMetricsOpts.metricsOptions, publishMetricsOpts.In, publishMetricsOpts.ExitCode,
			time.Now().UTC(), cmd.OutOrStdout(), newMetricPutter)
		return nil
	},
}

func init() {
	f := publishMetricsCmd.Flags()
	f.StringVar(&publishMetricsOpts.In, "in", "", "metrics file dispatch --metrics-out saved (may be missing)")
	f.IntVar(&publishMetricsOpts.ExitCode, "exit-code", 1, "the job's exit code")
	f.StringVar(&publishMetricsOpts.Namespace, "metrics-namespace", "", "CloudWatch namespace (ACK/Autopilot); empty publishes nothing")
	f.StringVar(&publishMetricsOpts.Region, "metrics-region", "", "AWS region; required with --metrics-namespace")
	_ = publishMetricsCmd.MarkFlagRequired("in")
	_ = publishMetricsCmd.MarkFlagRequired("exit-code")
	Command.AddCommand(publishMetricsCmd)
}
