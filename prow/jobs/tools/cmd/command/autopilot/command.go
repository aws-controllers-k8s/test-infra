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

// Package autopilot holds the ACK Autopilot subcommands of ack-build-tools.
package autopilot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/google/go-github/v63/github"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dispatcher"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/issuefinder"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/ledger"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/policy"
	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/viewstatus"
)

const (
	githubTimeout  = 10 * time.Minute
	requestTimeout = 60 * time.Second
)

// Command groups the autopilot subcommands; the command package registers it.
var Command = &cobra.Command{
	Use:   "autopilot",
	Short: "autopilot - ACK Autopilot ledger tools",
}

type ingestOptions struct {
	Owner, Repo, BotLogin, TeamSlug, LedgerDir string
	// TeamOwner is the org that owns TeamSlug. Empty means Owner.
	TeamOwner string
	DryRun    bool
	// TestInfraDir is the test-infra checkout the prow launcher reads
	// (dispatch only).
	TestInfraDir string
}

// teamOwner is the org to ask for the team's members: --team-owner, or
// --issues-owner when that is not set. A sandbox repo owned by a user needs the
// two to differ, because only an org has teams.
func (o ingestOptions) teamOwner() string {
	if strings.TrimSpace(o.TeamOwner) == "" {
		return o.Owner
	}
	return o.TeamOwner
}

// validate rejects empty values. MarkFlagRequired only checks that a flag was
// given, so --bot-login "" would otherwise get through, and an empty bot login
// must never be what decides which issues are trusted.
func (o ingestOptions) validate() error {
	for _, f := range []struct{ name, value string }{
		{"issues-owner", o.Owner},
		{"issues-repo", o.Repo},
		{"bot-login", o.BotLogin},
		{"team-slug", o.TeamSlug},
		{"ledger-dir", o.LedgerDir},
	} {
		if strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("--%s must not be empty", f.name)
		}
	}
	return nil
}

// requireDir fails unless dir exists and is a directory. It does not look
// inside: an empty ledger holding only a README is valid.
func requireDir(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("--ledger-dir: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("--ledger-dir %q is not a directory", dir)
	}
	return nil
}

var (
	ingestOpts ingestOptions
	lintDir    string
)

var ingestCmd = &cobra.Command{
	Use:   "ingest-issues",
	Short: "record the findings in detect-api-changes issues as ledger work items",
	Long: `Reads every detect-api-changes issue (read-only), turns the findings block in
each trusted issue's generated region into work items, and writes them to the
ledger, then lints it. With --dry-run it prints what would change, checks that
a second run would change nothing, and writes nothing. It fails when issues
were read but none came from --bot-login. The GitHub token is read from
GITHUB_TOKEN.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := ingestOpts.validate(); err != nil {
			return err
		}
		client, err := githubClient()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), githubTimeout)
		defer cancel()
		return ingest(ctx, client, ingestOpts, time.Now().UTC().Format(time.RFC3339), cmd.OutOrStdout())
	},
}

var lintCmd = &cobra.Command{
	Use:   "lint-ledger",
	Short: "check every work item file and the policy files in a ledger",
	RunE: func(cmd *cobra.Command, _ []string) error {
		if err := requireDir(lintDir); err != nil {
			return err
		}
		errs := append(ledger.Lint(lintDir), policy.Lint(lintDir)...)
		for _, err := range errs {
			fmt.Fprintln(cmd.ErrOrStderr(), err)
		}
		if len(errs) > 0 {
			return fmt.Errorf("%d ledger problem(s)", len(errs))
		}
		return nil
	},
}

// bindIngestFlags registers the flags ingest-issues and dispatch share.
func bindIngestFlags(fs *pflag.FlagSet, o *ingestOptions, dryRunHelp string) {
	fs.StringVar(&o.Owner, "issues-owner", "aws-controllers-k8s", "owner of the issues repo (and of the team, unless --team-owner is set)")
	fs.StringVar(&o.Repo, "issues-repo", "ack-private", "repo where detect-api-changes files issues")
	fs.StringVar(&o.BotLogin, "bot-login", "", "account detect-api-changes files issues as; other authors are ignored")
	fs.StringVar(&o.TeamSlug, "team-slug", "", "team whose members' /autopilot commands count")
	fs.StringVar(&o.TeamOwner, "team-owner", "", "org that owns --team-slug (default: the value of --issues-owner)")
	fs.StringVar(&o.LedgerDir, "ledger-dir", "", "the autopilot/ directory of an ack-private checkout")
	fs.BoolVar(&o.DryRun, "dry-run", false, dryRunHelp)
}

func init() {
	bindIngestFlags(ingestCmd.Flags(), &ingestOpts, "report changes without writing the ledger")
	for _, name := range []string{"bot-login", "team-slug", "ledger-dir"} {
		_ = ingestCmd.MarkFlagRequired(name)
	}
	lintCmd.Flags().StringVar(&lintDir, "ledger-dir", "", "the autopilot/ directory of an ack-private checkout")
	_ = lintCmd.MarkFlagRequired("ledger-dir")
	Command.AddCommand(ingestCmd, lintCmd)

	bindIngestFlags(dispatchCmd.Flags(), &dispatchOpts, "report the tick without writing the ledger or starting any run")
	dispatchCmd.Flags().StringVar(&dispatchMetrics.Namespace, "metrics-namespace", "",
		"CloudWatch namespace for the tick's metrics (ACK/Autopilot); empty publishes nothing")
	dispatchCmd.Flags().StringVar(&dispatchMetrics.Region, "metrics-region", "",
		"AWS region for the tick's metrics; required with --metrics-namespace")
	dispatchCmd.Flags().StringVar(&dispatchMetricsOut, "metrics-out", "",
		"save the tick's metrics to this file instead of publishing them (publish-metrics publishes it)")
	for _, name := range []string{"bot-login", "team-slug", "ledger-dir"} {
		_ = dispatchCmd.MarkFlagRequired(name)
	}
	s := postStatusCmd.Flags()
	s.StringVar(&statusOpts.Owner, "issues-owner", "aws-controllers-k8s", "owner of the issues repo")
	s.StringVar(&statusOpts.Repo, "issues-repo", "ack-private", "repo with the api-change issues")
	s.StringVar(&statusOpts.LedgerDir, "ledger-dir", "", "the autopilot/ directory of an ack-private checkout")
	s.StringVar(&statusOpts.BotLogin, "bot-login", "", "account detect-api-changes files issues as; other authors' issues get no status comment")
	s.StringVar(&statusOpts.CommentLogin, "comment-login", "", "account the token comments as; only its marked comments are edited")
	s.BoolVar(&statusOpts.DryRun, "dry-run", false, "print the planned comment edits without making them")
	for _, name := range []string{"ledger-dir", "comment-login", "bot-login"} {
		_ = postStatusCmd.MarkFlagRequired(name)
	}
	Command.AddCommand(dispatchCmd, postStatusCmd)

	readResultCmd.Flags().StringVar(&resultFile, "file", "", "path of an agent-result.json")
	readResultCmd.Flags().StringVar(&resultWorkItem, "work-item", "", "key hash the result must be for (empty: any)")
	_ = readResultCmd.MarkFlagRequired("file")
	Command.AddCommand(readResultCmd)
}

// ingestFunc is issuefinder.Ingest; tests replace it.
var ingestFunc = issuefinder.Ingest

// cloneItems deep-copies items through the ledger encoding.
func cloneItems(items map[string]*ledger.WorkItem) (map[string]*ledger.WorkItem, error) {
	out := make(map[string]*ledger.WorkItem, len(items))
	for k, w := range items {
		b, err := ledger.Marshal(w)
		if err != nil {
			return nil, fmt.Errorf("item %q: %w", k, err)
		}
		var c ledger.WorkItem
		if err := json.Unmarshal(b, &c); err != nil {
			return nil, fmt.Errorf("item %q: %w", k, err)
		}
		out[k] = &c
	}
	return out, nil
}

// checkIngest runs after Ingest returned res for items. It fails when issues
// were read but none was trusted: FetchIssues lists only the detector's label,
// so that means the bot login is wrong, not that there is nothing to do. In a
// dry run it also fails if a second Ingest, over a copy of items, would change
// anything. A dry run starts from the real ledger only once writes are on, so
// this checks on the real issue bodies that a second run is a no-op: a
// non-idempotent ingest would rewrite the ledger every run.
func checkIngest(cfg issuefinder.Config, issues []issuefinder.Issue, items map[string]*ledger.WorkItem, res issuefinder.Result, o ingestOptions) error {
	if len(issues) > 0 && res.Trusted == 0 {
		return fmt.Errorf("%d issue(s) read but none trusted: is --bot-login %q the account detect-api-changes files issues as?", len(issues), o.BotLogin)
	}
	if !o.DryRun {
		return nil
	}
	again, err := cloneItems(items)
	if err != nil {
		return err
	}
	if res2 := ingestFunc(cfg, issues, again); len(res2.Changed) > 0 {
		return fmt.Errorf("ingest is not idempotent: a second run would change %s", strings.Join(res2.Changed, ", "))
	}
	return nil
}

// ingest reads issues and the team from GitHub, reconciles the ledger at
// o.LedgerDir and reports to out. It fails when issues were read but none
// was trusted. Without o.DryRun it saves the ledger and fails if the result
// does not lint clean; with it, it fails if a second ingest would change
// anything.
func ingest(ctx context.Context, client *github.Client, o ingestOptions, now string, out io.Writer) error {
	if err := o.validate(); err != nil {
		return err
	}
	if !o.DryRun {
		// A mistyped path must not read as an empty ledger. A dry run is exempt:
		// the periodic runs before the directory is bootstrapped.
		if err := requireDir(o.LedgerDir); err != nil {
			return err
		}
	}
	team, err := issuefinder.FetchTeam(ctx, client, o.teamOwner(), o.TeamSlug)
	if err != nil {
		return err
	}
	issues, err := issuefinder.FetchIssues(ctx, client, o.Owner, o.Repo)
	if err != nil {
		return err
	}
	items, err := ledger.Load(o.LedgerDir)
	if err != nil {
		return err
	}
	existed := make(map[string]bool, len(items))
	for k := range items {
		existed[k] = true
	}
	cfg := issuefinder.Config{BotLogin: o.BotLogin, Team: team, Now: now}
	res := ingestFunc(cfg, issues, items)
	for _, s := range res.Skipped {
		fmt.Fprintf(out, "skipped %s\n", s)
	}
	for _, k := range res.Changed {
		// The line format "changed <key_hash> <state> <key> (new|updated)" is a
		// stable contract: scripts read field 4 as the key. new-or-updated is
		// a fifth field so it cannot shift the first four.
		kind := "new"
		if existed[k] {
			kind = "updated"
		}
		fmt.Fprintf(out, "changed %s %s %s (%s)\n", items[k].KeyHash, items[k].State, k, kind)
	}
	fmt.Fprintf(out, "%d issue(s) read, %d skipped, %d item(s) changed\n", len(issues), len(res.Skipped), len(res.Changed))
	if err := checkIngest(cfg, issues, items, res, o); err != nil {
		return err
	}
	if o.DryRun {
		fmt.Fprintln(out, "dry run: ledger not written")
		return nil
	}
	if err := ledger.Save(o.LedgerDir, items); err != nil {
		return err
	}
	if errs := ledger.Lint(o.LedgerDir); len(errs) > 0 {
		return fmt.Errorf("ledger written but does not lint clean: %w", errors.Join(errs...))
	}
	return nil
}

type statusOptions struct {
	Owner, Repo, LedgerDir, CommentLogin, BotLogin string
	DryRun                                         bool
}

func (o statusOptions) validate() error {
	for _, f := range []struct{ name, value string }{
		{"issues-owner", o.Owner}, {"issues-repo", o.Repo},
		{"ledger-dir", o.LedgerDir}, {"comment-login", o.CommentLogin},
		{"bot-login", o.BotLogin},
	} {
		if strings.TrimSpace(f.value) == "" {
			return fmt.Errorf("--%s must not be empty", f.name)
		}
	}
	return nil
}

var (
	dispatchOpts       ingestOptions
	dispatchMetrics    metricsOptions
	dispatchMetricsOut string
	statusOpts         statusOptions
)

// teamClientFor is the client that lists the team whose members' commands
// count. The ledger token is a separate classic PAT (scope repo) of ack-bot for
// now, later of ack-autopilot, an outside collaborator on ack-private that
// cannot see the org's teams, so in write mode autopilot-dispatch.sh passes
// the shared token here as AUTOPILOT_TEAM_GITHUB_TOKEN; it is only used for
// that read. Unset, the tick's own client is used.
func teamClientFor(getenv func(string) string, client *github.Client) *github.Client {
	token := getenv("AUTOPILOT_TEAM_GITHUB_TOKEN")
	if token == "" {
		return client
	}
	c := github.NewClient(&http.Client{Timeout: requestTimeout}).WithAuthToken(token)
	c.BaseURL = client.BaseURL
	return c
}

func githubClient() (*github.Client, error) {
	token := os.Getenv("GITHUB_TOKEN")
	if token == "" {
		return nil, errors.New("environment variable GITHUB_TOKEN is not provided")
	}
	return github.NewClient(&http.Client{Timeout: requestTimeout}).WithAuthToken(token), nil
}

var dispatchCmd = &cobra.Command{
	Use:   "dispatch",
	Short: "run one Dispatcher tick: ingest api-change issues, then reconcile, route and launch work items",
	Long: `Ingests detect-api-changes issues (read-only, as ingest-issues does), then
reconciles finished runs, routes items through the state machine, applies the
caps in policy/budgets.yaml and launches with the launcher policy/autopilot.yaml
names: "shadow" starts nothing; "prow" creates ProwJobs, and only when
AUTOPILOT_LAUNCHER_ENABLED=true and --test-infra-dir is given. --dry-run never
starts or aborts a run. It also launches triage runs for needs-config items
(policy/triage.yaml) and applies maintainers' /autopilot triage replies; nothing
a triage run proposes applies without a reply. It follows the PR each item's
links.pr names: GATING launches its own gate on the PR head, autopilot-dod
(static checks, a signed verdict) and autopilot-dod-exec (build and
regen-clean), and passes a PR only on a valid signed pending verdict for that
head whose exec job's ProwJob succeeded (sdk-bump's in-pod verdict can only
fail it); merged PRs move to DONE, closed ones are escalated,
reviews and human commits are recorded. It marks a gated draft ready only when
AUTOPILOT_PR_WRITE=true, with AUTOPILOT_PR_GITHUB_TOKEN. Saves and lints the
ledger unless --dry-run. Like ingest-issues, it fails when issues were read but
none came from --bot-login, and a dry run fails if a second ingest would change
anything. Tick problems (unreadable run status, launch errors) are printed and
counted but do not fail the command; a dry run fails when the ledger has a
policy/ directory but the policy or its launcher cannot be used (a missing one,
before the bootstrap, is a problem only). The GitHub token is read from
GITHUB_TOKEN. It always prints the tick's metrics on a "metrics" line
(RunSucceeded, WorkItemsReapedToday, GateFirstPass, GateFirstFail,
RunsCompleted, RunsFailed, ItemsEscalated, RunsFailedInfra,
ItemsEscalatedInfra, TickProblems, RunsStarted in total and by Lane,
TokensSpent, E2ERuns, RunsOverdue). With --metrics-out it saves them for
publish-metrics; with --metrics-namespace and --metrics-region it publishes
them to CloudWatch itself. A dry run publishes only RunSucceeded,
WorkItemsReapedToday and TickProblems: its counts were never saved.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		client, err := githubClient()
		if err != nil {
			return err
		}
		if err := dispatchMetrics.validate(); err != nil {
			return err
		}
		if dispatchMetricsOut != "" && dispatchMetrics.Namespace != "" {
			return errors.New("--metrics-out and --metrics-namespace are exclusive")
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), githubTimeout)
		defer cancel()
		now := time.Now().UTC()
		res, err := runDispatch(ctx, client, dispatchOpts, now, cmd.OutOrStdout())
		if dispatchMetricsOut != "" {
			saveTickMetrics(dispatchMetricsOut, res, err, dispatchOpts.DryRun, cmd.OutOrStdout())
		} else {
			publishTickMetrics(dispatchMetrics, res, err, dispatchOpts.DryRun, now, cmd.OutOrStdout(), newMetricPutter)
		}
		return err
	},
}

var postStatusCmd = &cobra.Command{
	Use:   "post-status",
	Short: "create or update the Dispatcher's status comment on each open api-change issue",
	Long: `Reads the ledger and the open api-change issues and keeps one comment per issue
(by --comment-login, starting with the status marker) listing that issue's work
items. On a closed issue it only updates an existing comment. It also posts one
comment per pending triage proposal (never edited) with the reply lines a team
member uses to accept or reject it. Never edits the issue body or anyone else's
comment. It fails before writing unless the token is --comment-login (checked
with GET /user; a "[bot]" login is taken as given), and creates at most 10
comments per run, status and triage together. A failed write on one issue does
not stop the others; the command exits non-zero with all the errors. --dry-run
prints the planned edits. The GitHub token is read from GITHUB_TOKEN.`,
	RunE: func(cmd *cobra.Command, _ []string) error {
		client, err := githubClient()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), githubTimeout)
		defer cancel()
		return postStatus(ctx, client, statusOpts, cmd.OutOrStdout())
	},
}

// dispatch is one Dispatcher tick: read GitHub, ingest (failing as ingest
// does when no issue is trusted or, in a dry run, when a second ingest would
// change anything), Tick, then (unless o.DryRun) save and lint the ledger and
// its policy. Tick problems are printed and counted, never an error: they are
// retried next tick, and a dry run before the bootstrap always has one (no
// policy). A policy that is there but unusable, or a launcher that cannot be
// built, is an error in a dry run too, as in write mode.
func dispatch(ctx context.Context, client *github.Client, o ingestOptions, now time.Time, out io.Writer) error {
	_, err := runDispatch(ctx, client, o, now, out)
	return err
}

// runDispatch is dispatch, also returning the tick's result once Tick ran
// (nil before), for the metrics.
func runDispatch(ctx context.Context, client *github.Client, o ingestOptions, now time.Time, out io.Writer) (*dispatcher.Result, error) {
	if err := o.validate(); err != nil {
		return nil, err
	}
	if err := prOpts.validate(); err != nil {
		return nil, err
	}
	if !o.DryRun {
		if err := requireDir(o.LedgerDir); err != nil {
			return nil, err
		}
	}
	pw, err := prWriterFor(getenv)
	if err != nil {
		return nil, err
	}
	dodKey, err := dodPublicKeyFor(getenv)
	if err != nil {
		return nil, err
	}
	team, err := issuefinder.FetchTeam(ctx, teamClientFor(getenv, client), o.teamOwner(), o.TeamSlug)
	if err != nil {
		return nil, err
	}
	issues, err := issuefinder.FetchIssues(ctx, client, o.Owner, o.Repo)
	if err != nil {
		return nil, err
	}
	items, err := ledger.Load(o.LedgerDir)
	if err != nil {
		return nil, err
	}
	cfg := dispatcher.Config{Now: now, DryRun: o.DryRun, GitHub: prReader(client), PRWriter: pw, Team: team,
		PRAuthors: prOpts.prAuthors(), BotLogins: prOpts.bots(), DodPublicKey: dodKey}
	if pol, perr := policy.Load(o.LedgerDir); perr != nil {
		cfg.PolicyErr = perr
	} else if l, lerr := launcherFor(ctx, pol, o.TestInfraDir, getenv); lerr != nil {
		cfg.PolicyErr = lerr
	} else {
		cfg.Policy, cfg.Launcher = &pol, l
	}

	before, err := snapshot(items)
	if err != nil {
		return nil, err
	}
	icfg := issuefinder.Config{BotLogin: o.BotLogin, Team: team, Now: now.UTC().Format(time.RFC3339)}
	ing := ingestFunc(icfg, issues, items)
	// Triage replies are read with the same trust rules as /autopilot
	// wontfix, then applied by the tick.
	cmds, cmdSkipped := issuefinder.TriageCommands(icfg, issues)
	cfg.TriageCommands = cmds
	skipped := append(append([]string{}, ing.Skipped...), cmdSkipped...)
	for _, s := range skipped {
		fmt.Fprintf(out, "skipped %s\n", s)
	}
	// Before Tick, which changes items further: the checks are about Ingest.
	if err := checkIngest(icfg, issues, items, ing, o); err != nil {
		return nil, err
	}
	tick := dispatcher.Tick(ctx, cfg, items)
	res := &tick
	for _, s := range tick.Skipped {
		fmt.Fprintf(out, "skipped %s\n", s)
	}
	skipped = append(skipped, tick.Skipped...)
	changed, err := changedKeys(before, items)
	if err != nil {
		return res, err
	}
	for _, k := range changed {
		kind := "new"
		if _, ok := before[k]; ok {
			kind = "updated"
		}
		fmt.Fprintf(out, "changed %s %s %s (%s)\n", items[k].KeyHash, items[k].State, k, kind)
	}
	for _, l := range tick.Launched {
		mode := "started"
		if l.Shadow {
			mode = "shadow"
		}
		fmt.Fprintf(out, "launch %s %s %s %s (%s)\n", l.KeyHash, l.Workflow, l.LaunchID, l.Key, mode)
	}
	for _, w := range tick.Waiting {
		if w.Until != "" {
			fmt.Fprintf(out, "waiting %s %s %s (until %s)\n", w.KeyHash, w.Cap, w.Key, w.Until)
			continue
		}
		fmt.Fprintf(out, "waiting %s %s %s\n", w.KeyHash, w.Cap, w.Key)
	}
	reasons := make([]string, 0, len(tick.Held))
	held := 0
	for r, n := range tick.Held {
		reasons = append(reasons, r)
		held += n
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		fmt.Fprintf(out, "held %s %d\n", r, tick.Held[r])
	}
	for _, l := range tick.Superseded {
		fmt.Fprintln(out, l)
	}
	for _, p := range tick.Problems {
		fmt.Fprintf(out, "problem %s\n", p)
	}
	fmt.Fprintf(out, "reaped %d in 24h\n", tick.Reaped)
	if tick.Reaped > dispatcher.ReapedAlarmThreshold {
		fmt.Fprintf(out, "alarm WorkItemsReaped %d > %d in 24h\n", tick.Reaped, dispatcher.ReapedAlarmThreshold)
	}
	if pw == nil {
		fmt.Fprintln(out, "pr writes off: gated drafts stay draft ("+prWriteEnv+" is not \"true\")")
	}
	if tick.TriageOff {
		fmt.Fprintln(out, "triage off: no policy/triage.yaml, or it lists no mode")
	}
	// The TriageAcceptRate inputs, printed and not published:
	// the ledger's triage log is the record (the health report's triage
	// table), and auto-accept, a later phase, reads it there.
	for _, s := range tick.TriageStats {
		fmt.Fprintf(out, "triage-stat %s %s %s proposed=%d invalid=%d accepted=%d rejected=%d overridden=%d\n",
			s.Mode, s.Work, s.Decision, s.Proposed, s.Invalid, s.Accepted, s.Rejected, s.Overridden)
	}
	fmt.Fprintf(out, "%d issue(s) read, %d skipped, %d item(s) changed, %d launch(es), %d waiting, %d held, %d problem(s)\n",
		len(issues), len(skipped), len(changed), len(tick.Launched), len(tick.Waiting), held, len(tick.Problems))
	if o.DryRun {
		fmt.Fprintln(out, "dry run: ledger not written")
		if cfg.PolicyErr != nil && !policyMissing(o.LedgerDir) {
			return res, fmt.Errorf("policy: %w (dry run; seed copies: %s)", cfg.PolicyErr, policySeeds)
		}
		return res, nil
	}
	if cfg.PolicyErr != nil {
		return res, fmt.Errorf("policy: %w; ledger not written (seed copies: %s)", cfg.PolicyErr, policySeeds)
	}
	if err := ledger.Save(o.LedgerDir, items); err != nil {
		return res, err
	}
	if errs := append(ledger.Lint(o.LedgerDir), policy.Lint(o.LedgerDir)...); len(errs) > 0 {
		return res, fmt.Errorf("ledger written but does not lint clean: %w", errors.Join(errs...))
	}
	return res, nil
}

// policyMissing reports whether the ledger has no policy/ directory: before
// the bootstrap, when a dry run's missing policy is a problem, not an error.
func policyMissing(ledgerDir string) bool {
	_, err := os.Lstat(filepath.Join(ledgerDir, "policy"))
	return errors.Is(err, fs.ErrNotExist)
}

// policySeeds holds the policy files to bootstrap a ledger with.
const policySeeds = "prow/jobs/tools/cmd/command/autopilot/policy/testdata/policy/"

// maxStatusCreates caps the new comments (status and triage proposals) one
// post-status run makes. A comment login that does not match the token would
// otherwise add a comment to every issue on every tick.
const maxStatusCreates = 10

// postStatus keeps the status comment on every open issue that some item
// names as its view issue. On a closed issue whose items changed in the last
// finalUpdateWindow it only updates an existing comment, so the last one shows
// the items' final states. Before writing, it
// checks that the token comments as --comment-login.
func postStatus(ctx context.Context, client *github.Client, o statusOptions, out io.Writer) error {
	if err := o.validate(); err != nil {
		return err
	}
	if !o.DryRun {
		if err := requireDir(o.LedgerDir); err != nil {
			return err
		}
	}
	items, err := ledger.Load(o.LedgerDir)
	if err != nil {
		return err
	}
	byIssue := map[string][]*ledger.WorkItem{}
	for _, w := range items {
		if w.Links.ViewIssue != "" {
			byIssue[w.Links.ViewIssue] = append(byIssue[w.Links.ViewIssue], w)
		}
	}
	if !o.DryRun {
		// A dry run reads with a different token, so only a real run checks.
		if err := checkCommentLogin(ctx, client, o.CommentLogin); err != nil {
			return err
		}
	}
	issues, err := issuefinder.FetchIssues(ctx, client, o.Owner, o.Repo)
	if err != nil {
		return err
	}
	sort.Slice(issues, func(i, j int) bool { return issues[i].Number < issues[j].Number })
	creates, overCap := 0, 0
	var errs []error
	for _, is := range issues {
		// GitHub logins are case-insensitive.
		if !strings.EqualFold(is.Author, o.BotLogin) || len(byIssue[is.URL]) == 0 {
			continue
		}
		if !is.Open {
			// FetchIssues reads no comments on closed issues. Read them only
			// while the issue's items changed recently, which covers the
			// tick after the close moved them.
			if !changedSince(byIssue[is.URL], clock().Add(-finalUpdateWindow)) {
				continue
			}
			if is.Comments, err = issuefinder.FetchComments(ctx, client, o.Owner, o.Repo, is.Number); err != nil {
				err = fmt.Errorf("status #%d: %w", is.Number, err)
				fmt.Fprintln(out, err)
				errs = append(errs, err)
				continue
			}
		}
		a := viewstatus.Plan(is, o.CommentLogin, viewstatus.Render(byIssue[is.URL]))
		if !is.Open && a.Kind != viewstatus.Update {
			// Never create a comment on a closed issue, and stay quiet once
			// its comment is final.
			continue
		}
		// capped reports whether a create would pass the cap, and counts it.
		capped := func(what string) bool {
			if creates >= maxStatusCreates {
				overCap++
				fmt.Fprintf(out, "%s #%d create skipped: cap of %d new comments per run reached\n", what, is.Number, maxStatusCreates)
				return true
			}
			creates++
			return false
		}
		if a.Kind == viewstatus.Create && capped("status") {
			continue
		}
		fmt.Fprintf(out, "status #%d %s\n", is.Number, a.Kind)
		for _, id := range a.Duplicates {
			fmt.Fprintf(out, "status #%d duplicate %d\n", is.Number, id)
		}
		actions := []viewstatus.Action{a}
		// One comment per pending triage proposal (draft comments
		// first), on open issues only. Like the status comment, it needs
		// AUTOPILOT_COMMENT=true, and it counts against the same cap.
		if is.Open {
			for _, ta := range viewstatus.PlanTriage(is, o.CommentLogin, byIssue[is.URL]) {
				if capped("triage") {
					continue
				}
				fmt.Fprintf(out, "triage #%d %s %s\n", is.Number, ta.Kind, ta.LaunchID)
				actions = append(actions, ta)
			}
		}
		if o.DryRun {
			continue
		}
		// A failed write (locked issue, missing permission) must not stop the
		// comments for the other issues; the errors are returned at the end.
		for _, act := range actions {
			if err := viewstatus.Apply(ctx, client, o.Owner, o.Repo, act); err != nil {
				err = fmt.Errorf("status #%d: %w", is.Number, err)
				fmt.Fprintln(out, err)
				errs = append(errs, err)
			}
		}
	}
	if o.DryRun {
		fmt.Fprintln(out, "dry run: no comments written")
		return nil
	}
	if overCap > 0 {
		// Updates still ran; the rest are created by later runs.
		errs = append(errs, fmt.Errorf("%d comment(s) not created: more than %d new comments in one run; check that --comment-login %q is the account the token comments as", overCap, maxStatusCreates, o.CommentLogin))
	}
	return errors.Join(errs...)
}

// finalUpdateWindow is how long after its items last changed a closed issue's
// status comment is still kept current.
const finalUpdateWindow = 24 * time.Hour

// clock is time.Now; tests replace it.
var clock = time.Now

// changedSince reports whether any item has a history entry after t.
func changedSince(items []*ledger.WorkItem, t time.Time) bool {
	for _, w := range items {
		if n := len(w.History); n > 0 {
			if ts, err := time.Parse(time.RFC3339, w.History[n-1].TS); err == nil && ts.After(t) {
				return true
			}
		}
	}
	return false
}

// checkCommentLogin fails unless the token comments as login. GET /user
// answers only for a user token, so a GitHub App login ("name[bot]") is
// trusted as given, and the create cap bounds the cost of a wrong one.
func checkCommentLogin(ctx context.Context, client *github.Client, login string) error {
	if strings.HasSuffix(strings.ToLower(login), "[bot]") {
		return nil
	}
	u, _, err := client.Users.Get(ctx, "")
	if err != nil {
		return fmt.Errorf("check --comment-login: %w", err)
	}
	if !strings.EqualFold(u.GetLogin(), login) {
		return fmt.Errorf("the token comments as %q, not --comment-login %q", u.GetLogin(), login)
	}
	return nil
}

func snapshot(items map[string]*ledger.WorkItem) (map[string]string, error) {
	out := make(map[string]string, len(items))
	for k, w := range items {
		b, err := ledger.Marshal(w)
		if err != nil {
			return nil, fmt.Errorf("marshal %s: %w", k, err)
		}
		out[k] = string(b)
	}
	return out, nil
}

func changedKeys(before map[string]string, items map[string]*ledger.WorkItem) ([]string, error) {
	now, err := snapshot(items)
	if err != nil {
		return nil, err
	}
	var out []string
	for k, v := range now {
		if before[k] != v {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out, nil
}

var (
	resultFile     string
	resultWorkItem string
)

var readResultCmd = &cobra.Command{
	Use:   "read-result",
	Short: "parse a run's agent-result.json as the Dispatcher does and print it",
	RunE: func(cmd *cobra.Command, _ []string) error {
		return readResult(resultFile, resultWorkItem, cmd.OutOrStdout())
	},
}

// readResult prints one result line: what reconcile would be handed.
func readResult(path, workItem string, out io.Writer) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var r dispatcher.RunResult
	if workItem == "" {
		r, err = dispatcher.ParseResultAny(data)
	} else {
		r, err = dispatcher.ParseResult(data, workItem)
	}
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(out, "result outcome=%q reason=%q pr=%q tokens=%d e2e_runs=%d\n", r.Outcome, r.Reason, r.PR, r.Tokens, r.E2ERuns); err != nil {
		return err
	}
	if len(r.Triage) == 0 {
		return nil
	}
	if workItem == "" {
		_, err = fmt.Fprintln(out, "triage verdict present; pass --work-item to check it")
		return err
	}
	v := dispatcher.ParseTriage(r.Triage, workItem)
	_, err = fmt.Fprintf(out, "triage decision=%q class=%q refs=%d invalid=%q\n",
		v.Decision, ledger.DecisionClass[v.Decision], len(v.EvidenceRefs), strings.Join(v.Invalid, ","))
	return err
}
