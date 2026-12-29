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

package leaksweeper

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	"github.com/spf13/cobra"
)

// Command is the leak-sweeper subcommand; the command package registers it.
var Command = &cobra.Command{
	Use:   "leak-sweeper",
	Short: "leak-sweeper - removes leaked AWS resources from the ACK test accounts with aws-nuke",
	Long: "leak-sweeper derives the test accounts from jobs_config.yaml and SSM, skips accounts " +
		"where a Prow job is running, and runs aws-nuke in each one. It scans only (dry-run) unless " +
		"--mode=apply and the account's services are all in --apply-services.",
	RunE: runLeakSweeper,
}

var (
	optJobsConfigPath    string
	optMode              string
	optApplyServices     []string
	optOnlyServices      []string
	optMaxRemove         int
	optWorkers           int
	optBlocklist         []string
	optAgentE2EParam     string
	optBlocklistParams   []string
	optSSMRegion         string
	optProwURL           string
	optArtifactsDir      string
	optNukeBin           string
	optRegions           []string
	optDiscovery         bool
	optMaxWaitRetries    int
	optRunSleepDelay     time.Duration
	optRoundTimeout      time.Duration
	optMaxRounds         int
	optRunTimeout        time.Duration
	optMinAge            string
	optPresetsDir        string
	optProtectedNames    string
	optBypassAlias       []string
	optStrictExit        bool
	optPrintAccountsOnly bool
)

func init() {
	f := Command.Flags()
	f.StringVar(&optJobsConfigPath, "jobs-config-path", "jobs_config.yaml", "path to jobs_config.yaml; aws_services is the sweep set")
	f.StringVar(&optMode, "mode", string(ModeDryRun), "dry-run or apply")
	f.StringSliceVar(&optApplyServices, "apply-services", nil, "services whose accounts may be deleted from in apply mode; an account needs all of its services listed")
	f.StringSliceVar(&optOnlyServices, "only-services", nil, "sweep only the accounts of these services (for hand-triggered runs)")
	f.IntVar(&optMaxRemove, "max-remove-per-account", 0, "apply mode: refuse an account whose scan would remove more resources than this; 0 refuses every apply")
	f.IntVar(&optWorkers, "workers", 4, "accounts swept in parallel")
	f.StringSliceVar(&optBlocklist, "blocklist-account", nil, "account ID that must never be swept (repeatable); this or --blocklist-ssm-param is required")
	f.StringSliceVar(&optBlocklistParams, "blocklist-ssm-param", nil, "SSM parameter holding a comma-separated list of account IDs that must never be swept (repeatable); the run fails if it is missing, malformed or empty")
	f.StringVar(&optAgentE2EParam, "agent-e2e-role-param", "/ack/prow/agent-e2e-role", "SSM parameter naming the role agent workflow e2e runs use; its account is blocklisted")
	f.StringVar(&optSSMRegion, "ssm-region", "us-west-2", "region of the SSM parameters")
	f.StringVar(&optProwURL, "prow-url", os.Getenv("PROW_URL"), "base URL of Prow's Deck, for the run-in-progress guard (env PROW_URL)")
	f.StringVar(&optArtifactsDir, "artifacts-dir", os.Getenv("ARTIFACTS"), "directory for generated configs, aws-nuke logs and the summary (env ARTIFACTS)")
	f.StringVar(&optNukeBin, "aws-nuke-bin", "aws-nuke", "aws-nuke executable")
	f.StringSliceVar(&optRegions, "regions", []string{"global", "us-west-2"}, "regions aws-nuke scans")
	f.BoolVar(&optDiscovery, "discovery", false, "scan every enabled region (overrides --regions); dry-run only")
	f.IntVar(&optMaxWaitRetries, "max-wait-retries", 600, "aws-nuke --max-wait-retries; passes, not time")
	f.DurationVar(&optRunSleepDelay, "run-sleep-delay", 5*time.Second, "aws-nuke --run-sleep-delay")
	f.DurationVar(&optRoundTimeout, "round-timeout", 55*time.Minute, "longest single aws-nuke apply round; credentials chained from a role last one hour")
	f.IntVar(&optMaxRounds, "max-rounds", 3, "apply rounds per account before it is reported as unfinished")
	f.DurationVar(&optRunTimeout, "run-timeout", 6*time.Hour, "whole-run deadline; set below the ProwJob timeout")
	f.StringVar(&optMinAge, "min-age", "24h", "protect resources younger than this on types that expose a date")
	f.StringVar(&optPresetsDir, "presets-dir", "", "directory of <account-id>.yaml filter files for accounts that need extra protection")
	f.StringVar(&optProtectedNames, "protected-names-file", "", "YAML map of resource type to name globs to protect, supplied at run time")
	f.StringSliceVar(&optBypassAlias, "bypass-alias-check-account", nil, "account ID allowed to skip the alias check (repeatable); empty by default")
	f.BoolVar(&optStrictExit, "strict-exit", false, "exit non-zero when any account fails, not only on infrastructure failures")
	f.BoolVar(&optPrintAccountsOnly, "list-accounts", false, "print the derived sweep set and exit; reads SSM only")
}

func validateOptions() (Mode, error) {
	mode := Mode(optMode)
	if mode != ModeDryRun && mode != ModeApply {
		return "", fmt.Errorf("--mode must be %s or %s, got %q", ModeDryRun, ModeApply, optMode)
	}
	if optDiscovery && mode == ModeApply {
		return "", fmt.Errorf("--discovery is dry-run only")
	}
	if len(optBlocklist) == 0 && len(optBlocklistParams) == 0 {
		return "", fmt.Errorf("at least one --blocklist-account or --blocklist-ssm-param is required")
	}
	for _, id := range append(append([]string(nil), optBlocklist...), optBypassAlias...) {
		if !accountIDPattern.MatchString(id) {
			return "", fmt.Errorf("an account ID flag value is not a 12-digit number")
		}
	}
	if optProwURL == "" {
		return "", fmt.Errorf("--prow-url (or PROW_URL) is required: the run-in-progress guard cannot be skipped")
	}
	if optArtifactsDir == "" {
		return "", fmt.Errorf("--artifacts-dir (or ARTIFACTS) is required")
	}
	if mode == ModeApply && optMaxRemove <= 0 {
		return "", fmt.Errorf("--max-remove-per-account must be positive in apply mode")
	}
	return mode, nil
}

// runLeakSweeper wraps the command so that no error text carries an account ID.
func runLeakSweeper(cmd *cobra.Command, args []string) error {
	if err := runLeakSweeperInner(cmd, args); err != nil {
		return errors.New(RedactIDs(err.Error()))
	}
	return nil
}

func runLeakSweeperInner(cmd *cobra.Command, args []string) error {
	log.SetPrefix("leak-sweeper: ")
	log.SetOutput(redactWriter{os.Stderr})
	mode, err := validateOptions()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(optArtifactsDir, 0o755); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, optRunTimeout)
	defer cancel()

	cli := CLI{Runner: ExecRunner{}, SSMRegion: optSSMRegion}
	inc, err := DefaultIncludes()
	if err != nil {
		return err
	}
	protected, err := LoadProtectedNames(optProtectedNames)
	if err != nil {
		return err
	}
	services, err := LoadServices(optJobsConfigPath)
	if err != nil {
		return err
	}

	blocked := map[string]string{}
	for _, id := range optBlocklist {
		blocked[id] = "on the blocklist"
	}
	ssmBlocked, err := ReadBlocklist(ctx, cli, optBlocklistParams)
	if err != nil {
		return err
	}
	for _, id := range ssmBlocked {
		blocked[id] = "on the blocklist"
	}
	agentAccount := ""
	if v, err := cli.GetParameter(ctx, optAgentE2EParam); err != nil {
		if mode == ModeApply {
			return fmt.Errorf("apply needs the agent e2e account: %w", err)
		}
		log.Printf("warning: %v; any active agent workflow will block every account", err)
	} else if id, _, err := ParseRoleARN(v); err != nil {
		return fmt.Errorf("%s: %w", optAgentE2EParam, err)
	} else {
		agentAccount = id
		blocked[id] = "the agent e2e account"
	}

	d := DeriveAccounts(ctx, services, cli, blocked)
	unresolved := logDerivation(d)
	accounts := filterAccounts(d.Accounts, optOnlyServices)
	log.Printf("%d services -> %d accounts to sweep, %d refused, %d unresolved", len(services), len(accounts), len(d.Refused), len(unresolved))
	if optPrintAccountsOnly {
		for _, a := range accounts {
			fmt.Println(a.Label())
		}
		return nil
	}

	regions := optRegions
	if optDiscovery {
		regions = []string{"all"}
	}
	blockIDs := make([]string, 0, len(blocked))
	for id := range blocked {
		blockIDs = append(blockIDs, id)
	}
	sort.Strings(blockIDs)
	apply := map[string]bool{}
	for _, s := range optApplyServices {
		apply[s] = true
	}
	sw := &Sweeper{
		Opts: Options{
			Mode: mode, ApplyServices: apply, MaxRemove: optMaxRemove, Workers: optWorkers, Regions: regions,
			Blocklist: blockIDs, ArtifactsDir: optArtifactsDir, NukeBin: optNukeBin, MaxWaitRetries: optMaxWaitRetries,
			RunSleepDelay: optRunSleepDelay, RoundTimeout: optRoundTimeout, MaxRounds: optMaxRounds,
			SessionSeconds: int(optRoundTimeout.Seconds()) + 300, MinAge: optMinAge, PresetsDir: optPresetsDir,
			ProtectedNames: protected, BypassAlias: optBypassAlias, Includes: inc,
		},
		Deps: Deps{
			Assumer: cli, Identity: cli, Network: cli, Keyspaces: cli, Runner: ExecRunner{}, Sleep: time.Sleep,
			Guard: Guard{Lister: DeckJobLister{BaseURL: optProwURL}, AgentE2EAccount: agentAccount},
		},
	}
	results := sw.Sweep(ctx, accounts)
	WriteSummary(redactWriter{os.Stdout}, results)
	if f, err := os.Create(filepath.Join(optArtifactsDir, "summary.txt")); err == nil {
		WriteSummary(redactWriter{f}, results)
		f.Close()
	}
	if len(unresolved) > 0 {
		// A service whose role could not be read was not swept; that is an infrastructure failure.
		return fmt.Errorf("%d service(s) could not be resolved: %v", len(unresolved), unresolved)
	}
	return ExitError(results, optStrictExit)
}

// logDerivation logs what the derivation refused or could not resolve and
// returns the unresolved services. Job logs can be public, so refused accounts
// are only counted: no ID and no service name is logged for them.
func logDerivation(d Derivation) []string {
	if len(d.Refused) > 0 {
		log.Printf("%d accounts refused by blocklist", len(d.Refused))
	}
	unresolved := make([]string, 0, len(d.Unresolved))
	for svc, err := range d.Unresolved {
		unresolved = append(unresolved, svc)
		log.Printf("service %s unresolved: %v", svc, err)
	}
	sort.Strings(unresolved)
	return unresolved
}

func filterAccounts(accounts []Account, only []string) []Account {
	if len(only) == 0 {
		return accounts
	}
	var out []Account
	for _, a := range accounts {
		for _, s := range only {
			if a.hasService(s) {
				out = append(out, a)
				break
			}
		}
	}
	return out
}
