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
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/tabwriter"
	"time"
)

// Options configure a run. The zero value is not usable; the command fills it.
type Options struct {
	Mode Mode
	// ApplyServices selects the accounts that may be deleted from. An account is
	// applied only when every one of its services is listed.
	ApplyServices map[string]bool
	// MaxRemove is the largest number of tier 1 resources one account may lose
	// in one run. Apply is refused for an account whose scan exceeds it.
	MaxRemove      int
	Workers        int
	Regions        []string
	Blocklist      []string
	ArtifactsDir   string
	NukeBin        string
	MaxWaitRetries int
	RunSleepDelay  time.Duration
	// RoundTimeout bounds one aws-nuke apply round. Credentials chained from a
	// role last at most an hour, so rounds restart with fresh ones.
	RoundTimeout   time.Duration
	MaxRounds      int
	SessionSeconds int
	MinAge         string
	PresetsDir     string
	ProtectedNames map[string][]string
	BypassAlias    []string
	Includes       Includes
}

// Deps are the interfaces the sweeper uses to reach the outside world.
type Deps struct {
	Assumer   Assumer
	Identity  IdentityChecker
	Network   NetworkReader
	Keyspaces KeyspacesAPI
	Runner    Runner
	Guard     Guard
	Sleep     func(time.Duration)
}

// Status is the outcome for one account.
type Status string

const (
	StatusOK      Status = "ok"
	StatusFailed  Status = "failed"
	StatusSkipped Status = "skipped"
)

// Result is the per-account summary.
type Result struct {
	Account Account
	Status  Status
	Reason  string
	// Infra marks failures of the sweeper's own plumbing: role assumption,
	// identity mismatch, an unreadable job list, a timeout. Only these make the
	// job exit non-zero unless strict exit is requested.
	Infra   bool
	Applied bool
	// Found is every item the scan listed; Filtered the protected ones.
	Found, Filtered int
	// Removable is the tier 1 items the scan would remove.
	Removable int
	Removed   int
	Failed    int
	// ExpectedResidual are in-flight deletions a post-apply scan still lists.
	ExpectedResidual int
	KeyspacesFound   int
	KeyspacesRemoved int
}

// Sweeper runs the per-account flow.
type Sweeper struct {
	Opts Options
	Deps Deps

	// The generated aws-nuke configs contain account IDs, so they are written
	// under a private temp directory (never the artifacts directory) and
	// removed when the account is done.
	tmpOnce sync.Once
	tmpRoot string
	tmpErr  error
}

var errInfra = errors.New("infrastructure failure")

func infra(format string, a ...any) error {
	return fmt.Errorf("%w: %s", errInfra, fmt.Sprintf(format, a...))
}

// Sweep processes every account with a bounded worker pool. One failing
// account never stops the others. Results are returned in input order.
func (s *Sweeper) Sweep(ctx context.Context, accounts []Account) []Result {
	results := make([]Result, len(accounts))
	workers := s.Opts.Workers
	if workers < 1 {
		workers = 1
	}
	idx := make(chan int)
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				results[i] = s.sweepAccount(ctx, accounts[i])
			}
		}()
	}
	for i := range accounts {
		idx <- i
	}
	close(idx)
	wg.Wait()
	if s.tmpRoot != "" {
		_ = os.RemoveAll(s.tmpRoot)
	}
	return results
}

func (s *Sweeper) shouldApply(a Account) bool {
	if s.Opts.Mode != ModeApply || s.Opts.MaxRemove <= 0 || len(a.Services) == 0 {
		return false
	}
	for _, svc := range a.Services {
		if !s.Opts.ApplyServices[svc] {
			return false
		}
	}
	return true
}

func (s *Sweeper) sweepAccount(ctx context.Context, a Account) Result {
	res := Result{Account: a, Status: StatusOK}
	defer s.removeTemp(a)
	err := s.runAccount(ctx, a, &res)
	switch {
	case err == nil:
	case errors.Is(err, errSkipped):
		res.Status, res.Reason = StatusSkipped, RedactIDs(strings.TrimPrefix(err.Error(), errSkipped.Error()+": "))
	default:
		res.Status, res.Reason = StatusFailed, RedactIDs(err.Error())
		res.Infra = errors.Is(err, errInfra) || errors.Is(err, context.DeadlineExceeded)
	}
	return res
}

var errSkipped = errors.New("skipped")

// credsFor assumes the account's test role with the mode's session policy and
// confirms the credentials belong to the expected account.
func (s *Sweeper) credsFor(ctx context.Context, a Account, mode Mode) (Creds, error) {
	policy, err := SessionPolicy(mode)
	if err != nil {
		return Creds{}, infra("%v", err)
	}
	c, err := s.Deps.Assumer.Assume(ctx, a.RoleARN, policy, s.Opts.SessionSeconds)
	if err != nil {
		return Creds{}, infra("assume role for %s: %v", a.Label(), err)
	}
	got, err := s.Deps.Identity.AccountID(ctx, c)
	if err != nil {
		return Creds{}, infra("identity check for %s: %v", a.Label(), err)
	}
	if got != a.ID {
		return Creds{}, infra("identity mismatch: the credentials for %s belong to a different account", a.Label())
	}
	return c, nil
}

func (s *Sweeper) guard(ctx context.Context, a Account) error {
	snap, err := s.Deps.Guard.NewSnapshot(ctx)
	if err != nil {
		return infra("%v", err)
	}
	if d := snap.Check(a); d.Skip {
		return fmt.Errorf("%w: %s", errSkipped, d.Reason)
	}
	return nil
}

func (s *Sweeper) configFor(a Account, withTier2 bool, vpcObjects map[string][]string) ([]byte, error) {
	filters, err := LoadAccountFilters(s.Opts.PresetsDir, a.ID)
	if err != nil {
		return nil, err
	}
	return GenerateConfig(ConfigInput{
		Account: a, Blocklist: s.Opts.Blocklist, Regions: s.Opts.Regions, Includes: s.Opts.Includes,
		WithTier2: withTier2, MinAge: s.Opts.MinAge, DefaultVPCObjects: vpcObjects,
		ProtectedNames: s.Opts.ProtectedNames, AccountFilters: filters, BypassAliasAccounts: s.Opts.BypassAlias,
	})
}

func (s *Sweeper) nukeArgs(config string, apply bool) []string {
	args := []string{
		"run", "--config", config, "--no-prompt", "--json",
		"--max-wait-retries", fmt.Sprint(s.Opts.MaxWaitRetries),
		"--run-sleep-delay", s.Opts.RunSleepDelay.String(),
	}
	if apply {
		args = append(args, "--no-dry-run")
	}
	return args
}

// writeArtifact stores a file under the account's artifact directory, named by
// the account's services. The content is redacted: artifacts can be public.
func (s *Sweeper) writeArtifact(a Account, name string, data []byte) (string, error) {
	dir := filepath.Join(s.Opts.ArtifactsDir, a.Label())
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	return p, os.WriteFile(p, RedactBytes(data), 0o644)
}

// writeTemp stores a file that may contain account IDs (the aws-nuke config)
// in a private directory outside the artifacts. removeTemp deletes it.
func (s *Sweeper) writeTemp(a Account, name string, data []byte) (string, error) {
	s.tmpOnce.Do(func() { s.tmpRoot, s.tmpErr = os.MkdirTemp("", "leak-sweeper-") })
	if s.tmpErr != nil {
		return "", s.tmpErr
	}
	dir := filepath.Join(s.tmpRoot, a.Label())
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	p := filepath.Join(dir, name)
	return p, os.WriteFile(p, data, 0o600)
}

func (s *Sweeper) removeTemp(a Account) {
	if s.tmpRoot != "" {
		_ = os.RemoveAll(filepath.Join(s.tmpRoot, a.Label()))
	}
}

// scan runs a dry-run aws-nuke with read-only credentials and the given config.
func (s *Sweeper) scan(ctx context.Context, a Account, c Creds, withTier2 bool, vpc map[string][]string, name string) (ScanSummary, error) {
	cfg, err := s.configFor(a, withTier2, vpc)
	if err != nil {
		return ScanSummary{}, err
	}
	path, err := s.writeTemp(a, name+"-config.yaml", cfg)
	if err != nil {
		return ScanSummary{}, err
	}
	out, runErr := s.Deps.Runner.Run(ctx, c.Env(), s.Opts.NukeBin, s.nukeArgs(path, false)...)
	if _, werr := s.writeArtifact(a, name+".log", out); werr != nil {
		return ScanSummary{}, werr
	}
	sum := ParseNukeOutput(out)
	if runErr != nil {
		if ctx.Err() != nil {
			return sum, infra("aws-nuke scan timed out: %v", ctx.Err())
		}
		return sum, fmt.Errorf("aws-nuke scan failed: %v: %s", runErr, tail(out))
	}
	if !sum.HaveScan {
		return sum, fmt.Errorf("aws-nuke scan printed no summary line: %s", tail(out))
	}
	return sum, nil
}

func tail(b []byte) string {
	s := strings.TrimSpace(RedactIDs(string(b)))
	if len(s) > 300 {
		s = "..." + s[len(s)-300:]
	}
	return s
}

func (s *Sweeper) removable(sum ScanSummary) int {
	tier2 := map[string]bool{}
	for _, t := range s.Opts.Includes.Tier2 {
		tier2[t] = true
	}
	n := 0
	for t, c := range sum.WouldRemoveByType {
		if !tier2[t] {
			n += c
		}
	}
	return n
}

func (s *Sweeper) runAccount(ctx context.Context, a Account, res *Result) error {
	if err := s.guard(ctx, a); err != nil {
		return err
	}
	ro, err := s.credsFor(ctx, a, ModeDryRun)
	if err != nil {
		return err
	}
	vpc, err := s.Deps.Network.DefaultVPCObjects(ctx, ro, s.Opts.Regions)
	if err != nil {
		return fmt.Errorf("reading default VPC objects: %w", err)
	}
	sum, err := s.scan(ctx, a, ro, true, vpc, "scan")
	if err != nil {
		return err
	}
	res.Found, res.Filtered, res.Removable = sum.Total, sum.Filtered, s.removable(sum)
	if problems := CheckScanParentChild(sum); len(problems) > 0 {
		return fmt.Errorf("parent/child check failed: %s", strings.Join(problems, "; "))
	}

	if a.hasService(keyspacesService) {
		ks, kerr := CleanKeyspaces(ctx, s.Deps.Keyspaces, ro, s.keyspacesRegion(), false, s.Deps.Sleep)
		if kerr != nil {
			return fmt.Errorf("keyspaces listing: %w", kerr)
		}
		res.KeyspacesFound = len(ks.Found)
	}
	if !s.shouldApply(a) {
		return nil
	}
	if res.Removable > s.Opts.MaxRemove {
		return fmt.Errorf("scan would remove %d resources, over the cap of %d", res.Removable, s.Opts.MaxRemove)
	}
	return s.apply(ctx, a, vpc, res)
}

func (s *Sweeper) keyspacesRegion() string {
	for _, r := range s.Opts.Regions {
		if r != "global" && r != "all" {
			return r
		}
	}
	return "us-west-2"
}

func (a Account) hasService(svc string) bool {
	for _, x := range a.Services {
		if x == svc {
			return true
		}
	}
	return false
}

// apply deletes in rounds, then verifies with a read-only scan.
func (s *Sweeper) apply(ctx context.Context, a Account, vpc map[string][]string, res *Result) error {
	// Check again right before deleting: a job may have started since the first check.
	if err := s.guard(ctx, a); err != nil {
		return err
	}
	cfg, err := s.configFor(a, false, vpc)
	if err != nil {
		return err
	}
	path, err := s.writeTemp(a, "apply-config.yaml", cfg)
	if err != nil {
		return err
	}
	res.Applied = true
	done := false
	for round := 1; round <= s.Opts.MaxRounds && !done; round++ {
		rw, err := s.credsFor(ctx, a, ModeApply)
		if err != nil {
			return err
		}
		rctx, cancel := context.WithTimeout(ctx, s.Opts.RoundTimeout)
		out, runErr := s.Deps.Runner.Run(rctx, rw.Env(), s.Opts.NukeBin, s.nukeArgs(path, true)...)
		roundTimedOut := rctx.Err() != nil
		cancel()
		if _, werr := s.writeArtifact(a, fmt.Sprintf("apply-round-%d.log", round), out); werr != nil {
			return werr
		}
		sum := ParseNukeOutput(out)
		res.Removed += sum.Finished
		res.Failed = sum.Failed
		switch {
		case runErr == nil:
			done = true
		case ctx.Err() != nil:
			return infra("run deadline reached during apply round %d", round)
		case roundTimedOut:
			// Work remains: the next round starts with fresh credentials.
			continue
		default:
			return fmt.Errorf("aws-nuke apply failed (%d items failed): %s", sum.Failed, tail(out))
		}
	}
	if !done {
		return infra("work remains after %d rounds of %s", s.Opts.MaxRounds, s.Opts.RoundTimeout)
	}

	ro, err := s.credsFor(ctx, a, ModeDryRun)
	if err != nil {
		return err
	}
	if a.hasService(keyspacesService) {
		rw, err := s.credsFor(ctx, a, ModeApply)
		if err != nil {
			return err
		}
		ks, kerr := CleanKeyspaces(ctx, s.Deps.Keyspaces, rw, s.keyspacesRegion(), true, s.Deps.Sleep)
		res.KeyspacesRemoved = ks.Removed
		if kerr != nil {
			return fmt.Errorf("keyspaces cleanup: %w", kerr)
		}
	}
	post, err := s.scan(ctx, a, ro, false, vpc, "post-apply")
	if err != nil {
		return err
	}
	expected, unexpected := SplitResidual(post)
	res.ExpectedResidual = expected
	if unexpected > 0 {
		return fmt.Errorf("post-apply scan still lists %d resources that should be gone", unexpected)
	}
	return nil
}

// ExitError returns the error the command exits with. Only infrastructure
// failures count unless strict is set, in which case any failed account does.
func ExitError(results []Result, strict bool) error {
	var bad []string
	for _, r := range results {
		if r.Status == StatusFailed && (r.Infra || strict) {
			bad = append(bad, r.Account.Label())
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("%d account(s) failed: %s", len(bad), strings.Join(bad, ", "))
	}
	return nil
}

// WriteSummary prints the per-account table.
func WriteSummary(w io.Writer, results []Result) {
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "SERVICES\tSTATUS\tFOUND\tFILTERED\tREMOVED\tFAILED\tSKIPPED/REASON")
	counts := map[Status]int{}
	for _, r := range results {
		counts[r.Status]++
		reason := r.Reason
		if r.Infra {
			reason = "[infra] " + reason
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%d\t%s\n", r.Account.Label(),
			r.Status, r.Found, r.Filtered, r.Removed, r.Failed, reason)
	}
	fmt.Fprintf(tw, "TOTAL\t%d accounts\tok=%d failed=%d skipped=%d\n", len(results), counts[StatusOK], counts[StatusFailed], counts[StatusSkipped])
	tw.Flush()
}
