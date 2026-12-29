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
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeAWS struct {
	mu sync.Mutex
	// identity maps the session token to the account it claims to be.
	assumeErr map[string]error
	identity  map[string]string
	policies  []Mode
}

func (f *fakeAWS) Assume(_ context.Context, roleARN, policy string, _ int) (Creds, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	id, _, _ := ParseRoleARN(roleARN)
	if err := f.assumeErr[id]; err != nil {
		return Creds{}, err
	}
	mode := ModeDryRun
	if strings.Contains(policy, `"Action":["*"]`) {
		mode = ModeApply
	}
	f.policies = append(f.policies, mode)
	return Creds{SessionToken: string(mode) + ":" + id}, nil
}

func (f *fakeAWS) AccountID(_ context.Context, c Creds) (string, error) {
	_, id, _ := strings.Cut(c.SessionToken, ":")
	if other, ok := f.identity[id]; ok {
		return other, nil
	}
	return id, nil
}

func (f *fakeAWS) DefaultVPCObjects(context.Context, Creds, []string) (map[string][]string, error) {
	return map[string][]string{"EC2SecurityGroup": {"sg-0default"}}, nil
}

// fakeNuke records invocations and answers with canned output.
type fakeNuke struct {
	mu    sync.Mutex
	calls []nukeCall
	// scan and apply produce the output and error for each call.
	scan  func(account string) ([]byte, error)
	apply func(account string, round int) ([]byte, error)
	round map[string]int
}

type nukeCall struct {
	account string
	apply   bool
	args    []string
	env     []string
	// config is the path of the aws-nuke config and its content when it was run.
	config, configText string
}

func (f *fakeNuke) Run(ctx context.Context, env []string, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	account := ""
	for _, e := range env {
		if v, ok := strings.CutPrefix(e, "AWS_SESSION_TOKEN="); ok {
			_, account, _ = strings.Cut(v, ":")
		}
	}
	apply := false
	for _, a := range args {
		if a == "--no-dry-run" {
			apply = true
		}
	}
	call := nukeCall{account: account, apply: apply, args: args, env: env}
	for i, a := range args {
		if a == "--config" && i+1 < len(args) {
			call.config = args[i+1]
			if b, err := os.ReadFile(call.config); err == nil {
				call.configText = string(b)
			}
		}
	}
	f.calls = append(f.calls, call)
	if !apply {
		return f.scan(account)
	}
	if f.round == nil {
		f.round = map[string]int{}
	}
	f.round[account]++
	return f.apply(account, f.round[account])
}

func scanOut(total, nukeable, filtered int, items ...string) []byte {
	var b strings.Builder
	for _, it := range items {
		b.WriteString(it + "\n")
	}
	fmt.Fprintf(&b, "Scan complete: %d total, %d nukeable, %d filtered\n", total, nukeable, filtered)
	return []byte(b.String())
}

func item(typ, state string) string {
	return fmt.Sprintf(`us-west-2 - %s - id-1 - %s`, typ, state)
}

type fakeKS struct {
	listed   []string
	tables   map[string][]string
	deleted  []string
	tableDel int
}

func (f *fakeKS) ListKeyspaces(context.Context, Creds, string) ([]string, error) {
	return f.listed, nil
}
func (f *fakeKS) ListTables(_ context.Context, _ Creds, _, ks string) ([]string, error) {
	return f.tables[ks], nil
}
func (f *fakeKS) DeleteTable(_ context.Context, _ Creds, _, ks, tbl string) error {
	f.tableDel++
	f.tables[ks] = nil
	return nil
}
func (f *fakeKS) DeleteKeyspace(_ context.Context, _ Creds, _, ks string) error {
	f.deleted = append(f.deleted, ks)
	return nil
}

type env struct {
	aws   *fakeAWS
	nuke  *fakeNuke
	ks    *fakeKS
	jobs  []ProwJob
	jobsE error
	sw    *Sweeper
	dir   string
}

func newEnv(t *testing.T, mode Mode, applyServices ...string) *env {
	t.Helper()
	e := &env{
		aws:  &fakeAWS{assumeErr: map[string]error{}, identity: map[string]string{}},
		nuke: &fakeNuke{},
		ks:   &fakeKS{tables: map[string][]string{}},
		dir:  t.TempDir(),
	}
	// The first scan of an account finds a queue; a scan after an apply finds nothing.
	scans := map[string]int{}
	e.nuke.scan = func(account string) ([]byte, error) {
		scans[account]++
		if scans[account] > 1 {
			return scanOut(9, 0, 9), nil
		}
		return scanOut(10, 3, 7, item("SQSQueue", "would remove")), nil
	}
	e.nuke.apply = func(string, int) ([]byte, error) {
		return []byte("Nuke complete: 0 failed, 0 skipped, 3 finished\n"), nil
	}
	apply := map[string]bool{}
	for _, s := range applyServices {
		apply[s] = true
	}
	inc, err := DefaultIncludes()
	require.NoError(t, err)
	e.sw = &Sweeper{
		Opts: Options{
			Mode: mode, ApplyServices: apply, MaxRemove: 50, Workers: 3, Regions: []string{"global", "us-west-2"},
			Blocklist: []string{"999999999999"}, ArtifactsDir: e.dir, NukeBin: "aws-nuke", MaxWaitRetries: 100,
			RunSleepDelay: 5 * time.Second, RoundTimeout: time.Minute, MaxRounds: 3, SessionSeconds: 3600,
			MinAge: "24h", Includes: inc,
		},
		Deps: Deps{
			Assumer: e.aws, Identity: e.aws, Network: e.aws, Keyspaces: e.ks, Runner: e.nuke, Sleep: func(time.Duration) {},
		},
	}
	e.sw.Deps.Guard = Guard{Lister: listerFunc(func() ([]ProwJob, error) { return e.jobs, e.jobsE }), AgentE2EAccount: "444444444444"}
	return e
}

type listerFunc func() ([]ProwJob, error)

func (f listerFunc) Jobs(context.Context) ([]ProwJob, error) { return f() }

func acct(id string, services ...string) Account {
	return Account{ID: id, Services: services, RoleARN: roleARN(id, services[0]+"-ack-test-role-DO-NOT-DELETE"), RoleName: services[0] + "-ack-test-role-DO-NOT-DELETE"}
}

func TestDryRunNeverDeletes(t *testing.T) {
	e := newEnv(t, ModeDryRun, "sqs") // sqs listed, but the mode wins
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "sqs")})
	require.Equal(t, StatusOK, res[0].Status, res[0].Reason)
	assert.False(t, res[0].Applied)
	for _, c := range e.nuke.calls {
		assert.False(t, c.apply)
		assert.NotContains(t, c.args, "--no-dry-run")
	}
	for _, m := range e.aws.policies {
		assert.Equal(t, ModeDryRun, m, "only the read-only policy is ever assumed")
	}
	assert.Equal(t, 10, res[0].Found)
	assert.Equal(t, 7, res[0].Filtered)
	assert.Equal(t, 1, res[0].Removable)
}

func TestApplyOnlyForListedServices(t *testing.T) {
	e := newEnv(t, ModeApply, "sqs")
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "sqs"), acct("222222222222", "sns")})
	require.Equal(t, StatusOK, res[0].Status, res[0].Reason)
	assert.True(t, res[0].Applied)
	assert.Equal(t, 3, res[0].Removed)
	assert.False(t, res[1].Applied, "sns is not in apply_services")
	for _, c := range e.nuke.calls {
		if c.apply {
			assert.Equal(t, "111111111111", c.account)
			assert.Contains(t, c.args, "--no-prompt")
			assert.Contains(t, c.args, "--json")
			assert.Contains(t, c.args, "--max-wait-retries")
		}
	}
}

func TestApplyNeedsEveryServiceOfASharedAccount(t *testing.T) {
	e := newEnv(t, ModeApply, "autoscaling")
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "autoscaling", "elasticache")})
	assert.False(t, res[0].Applied)
}

func TestApplyWritesArtifactsAndUsesApplyPolicyOnlyForDeletion(t *testing.T) {
	e := newEnv(t, ModeApply, "sqs")
	e.sw.Sweep(context.Background(), []Account{acct("111111111111", "sqs")})
	for _, f := range []string{"scan.log", "apply-round-1.log", "post-apply.log"} {
		assert.FileExists(t, filepath.Join(e.dir, "sqs", f))
	}
	// The configs hold account IDs: they never reach the artifacts and are removed.
	for _, c := range e.nuke.calls {
		assert.NotEmpty(t, c.configText)
		assert.NoFileExists(t, c.config, "the config is deleted when the account is done")
		assert.False(t, strings.HasPrefix(c.config, e.dir), "the config is outside the artifacts directory")
	}
	assert.Contains(t, e.aws.policies, ModeApply)
	for _, c := range e.nuke.calls {
		for _, env := range c.env {
			if strings.HasPrefix(env, "AWS_SESSION_TOKEN=") {
				assert.Equal(t, c.apply, strings.Contains(env, "apply:"), "apply credentials are used for apply runs only")
			}
		}
	}
	var applyCfg string
	for _, c := range e.nuke.calls {
		if c.apply {
			applyCfg = c.configText
		}
	}
	require.NotEmpty(t, applyCfg)
	assert.NotContains(t, applyCfg, "IAMRole\n", "tier 2 types are not in the apply config includes")
}

func TestBlocklistedAccountRefusedByConfig(t *testing.T) {
	e := newEnv(t, ModeDryRun)
	res := e.sw.Sweep(context.Background(), []Account{acct("999999999999", "s3")})
	assert.Equal(t, StatusFailed, res[0].Status)
	assert.Contains(t, res[0].Reason, "on the blocklist")
	for _, c := range e.nuke.calls {
		t.Errorf("aws-nuke must not run for a blocklisted account: %v", c.args)
	}
}

func TestIdentityMismatchRefused(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.aws.identity["111111111111"] = "555555555555"
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusFailed, res[0].Status)
	assert.True(t, res[0].Infra)
	assert.Contains(t, res[0].Reason, "identity mismatch")
	assert.Empty(t, e.nuke.calls)
	assert.Error(t, ExitError(res, false))
}

func TestRoleAssumptionFailureIsInfra(t *testing.T) {
	e := newEnv(t, ModeDryRun)
	e.aws.assumeErr["111111111111"] = errors.New("AccessDenied")
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3"), acct("222222222222", "ec2")})
	assert.True(t, res[0].Infra)
	assert.Equal(t, StatusOK, res[1].Status, "one failing account does not stop the others")
	assert.Error(t, ExitError(res, false))
}

func TestGuardSkipIsReportedNotSilent(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.jobs = []ProwJob{{Name: "s3-kind-e2e", State: "pending"}}
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3"), acct("222222222222", "ec2")})
	assert.Equal(t, StatusSkipped, res[0].Status)
	assert.Contains(t, res[0].Reason, "s3-kind-e2e")
	assert.Equal(t, StatusOK, res[1].Status)
	assert.NoError(t, ExitError(res, false), "a skip is not a failure")

	var out bytes.Buffer
	WriteSummary(&out, res)
	assert.Contains(t, out.String(), "skipped")
	assert.Contains(t, out.String(), "s3-kind-e2e")
}

func TestGuardReadFailureFailsClosed(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.jobsE = errors.New("deck unreachable")
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusFailed, res[0].Status)
	assert.True(t, res[0].Infra)
	assert.Empty(t, e.nuke.calls, "nothing runs, not even a scan")
	assert.Empty(t, e.aws.policies)
}

func TestGuardRunsAgainBeforeApply(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	calls := 0
	e.sw.Deps.Guard.Lister = listerFunc(func() ([]ProwJob, error) {
		calls++
		if calls >= 2 { // the second check sees a job that started during the scan
			return []ProwJob{{Name: "s3-chainsaw-e2e", State: "pending"}}, nil
		}
		return nil, nil
	})
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusSkipped, res[0].Status)
	assert.False(t, res[0].Applied)
	for _, c := range e.nuke.calls {
		assert.False(t, c.apply)
	}
}

func TestMaxRemoveCap(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.sw.Opts.MaxRemove = 2
	e.nuke.scan = func(string) ([]byte, error) {
		return scanOut(20, 3, 17, item("SQSQueue", "would remove"), item("SQSQueue", "would remove"), item("SNSTopic", "would remove")), nil
	}
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusFailed, res[0].Status)
	assert.False(t, res[0].Infra)
	assert.Contains(t, res[0].Reason, "over the cap of 2")
	assert.False(t, res[0].Applied)
	assert.NoError(t, ExitError(res, false))
	assert.Error(t, ExitError(res, true), "strict exit fails on any failed account")
}

func TestTier2ItemsDoNotCountTowardsTheCap(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.sw.Opts.MaxRemove = 1
	e.nuke.scan = func(string) ([]byte, error) {
		return scanOut(50, 31, 19, item("SQSQueue", "would remove"), item("IAMRole", "would remove"), item("IAMRole", "would remove")), nil
	}
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, 1, res[0].Removable)
	assert.True(t, res[0].Applied, res[0].Reason)
}

func TestApplyRefusedWithoutCap(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.sw.Opts.MaxRemove = 0
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.False(t, res[0].Applied)
}

func TestScanParentChildViolationFailsAccount(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.nuke.scan = func(string) ([]byte, error) {
		return scanOut(5, 1, 4, item("EC2VPC", "would remove"), item("EC2Subnet", "filtered by config")), nil
	}
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusFailed, res[0].Status)
	assert.Contains(t, res[0].Reason, "parent/child")
	assert.False(t, res[0].Applied)
}

func TestApplyRoundsRestartAfterTimeout(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.sw.Opts.RoundTimeout = 20 * time.Millisecond
	e.nuke.apply = func(_ string, round int) ([]byte, error) {
		if round < 3 {
			time.Sleep(60 * time.Millisecond) // outlast the round deadline
			return []byte("still waiting"), errors.New("signal: killed")
		}
		return []byte("Nuke complete: 0 failed, 0 skipped, 2 finished\n"), nil
	}
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusOK, res[0].Status, res[0].Reason)
	assert.Equal(t, 3, e.nuke.round["111111111111"])
	assert.Equal(t, 2, res[0].Removed)
	assert.Equal(t, 3, countPolicy(e.aws.policies, ModeApply), "each round assumes fresh credentials")
}

func countPolicy(ps []Mode, m Mode) int {
	n := 0
	for _, p := range ps {
		if p == m {
			n++
		}
	}
	return n
}

func TestApplyWorkRemainingAfterMaxRoundsIsInfra(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.sw.Opts.RoundTimeout = 10 * time.Millisecond
	e.sw.Opts.MaxRounds = 2
	e.nuke.apply = func(string, int) ([]byte, error) {
		time.Sleep(40 * time.Millisecond)
		return nil, errors.New("signal: killed")
	}
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusFailed, res[0].Status)
	assert.True(t, res[0].Infra)
	assert.Contains(t, res[0].Reason, "work remains after 2 rounds")
}

func TestApplyFailedItemsStopWithoutRetryingRounds(t *testing.T) {
	e := newEnv(t, ModeApply, "s3")
	e.nuke.apply = func(string, int) ([]byte, error) {
		return []byte("Nuke complete: 2 failed, 0 skipped, 1 finished\n"), errors.New("exit status 1")
	}
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusFailed, res[0].Status)
	assert.False(t, res[0].Infra)
	assert.Equal(t, 2, res[0].Failed)
	assert.Equal(t, 1, e.nuke.round["111111111111"])
}

func TestPostApplyResidual(t *testing.T) {
	post := func(items ...string) func(string) ([]byte, error) {
		n := 0
		return func(string) ([]byte, error) {
			n++
			if n == 1 { // the first scan, before apply
				return scanOut(10, 1, 9, item("SQSQueue", "would remove")), nil
			}
			return scanOut(10, len(items), 10-len(items), items...), nil
		}
	}
	e := newEnv(t, ModeApply, "s3")
	e.nuke.scan = post(item("MSKCluster", "would remove"), item("EC2NATGateway", "would remove"))
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusOK, res[0].Status, res[0].Reason)
	assert.Equal(t, 2, res[0].ExpectedResidual)

	e = newEnv(t, ModeApply, "s3")
	e.nuke.scan = post(item("SQSQueue", "would remove"))
	res = e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, StatusFailed, res[0].Status)
	assert.Contains(t, res[0].Reason, "should be gone")
}

func TestKeyspacesStep(t *testing.T) {
	e := newEnv(t, ModeDryRun)
	e.ks.listed = []string{"system", "system_schema", "ks1", "ks2"}
	res := e.sw.Sweep(context.Background(), []Account{acct("111111111111", "keyspaces")})
	require.Equal(t, StatusOK, res[0].Status, res[0].Reason)
	assert.Equal(t, 2, res[0].KeyspacesFound)
	assert.Empty(t, e.ks.deleted, "dry-run only lists")

	e = newEnv(t, ModeApply, "keyspaces")
	e.ks.listed = []string{"system", "ks1"}
	e.ks.tables = map[string][]string{"ks1": {"t1", "t2"}}
	res = e.sw.Sweep(context.Background(), []Account{acct("111111111111", "keyspaces")})
	require.Equal(t, StatusOK, res[0].Status, res[0].Reason)
	assert.Equal(t, []string{"ks1"}, e.ks.deleted)
	assert.Equal(t, 1, res[0].KeyspacesRemoved)

	e = newEnv(t, ModeDryRun)
	e.ks.listed = []string{"ks1"}
	res = e.sw.Sweep(context.Background(), []Account{acct("111111111111", "s3")})
	assert.Equal(t, 0, res[0].KeyspacesFound, "other accounts skip the step")
}

func TestOneFailureDoesNotStopOthersAndSummaryCounts(t *testing.T) {
	e := newEnv(t, ModeDryRun)
	e.nuke.scan = func(account string) ([]byte, error) {
		if account == "222222222222" {
			return []byte("AccessDenied"), errors.New("exit status 1")
		}
		return scanOut(4, 1, 3, item("SQSQueue", "would remove")), nil
	}
	accounts := []Account{acct("111111111111", "a"), acct("222222222222", "b"), acct("333333333333", "c")}
	res := e.sw.Sweep(context.Background(), accounts)
	assert.Equal(t, []Status{StatusOK, StatusFailed, StatusOK}, []Status{res[0].Status, res[1].Status, res[2].Status})
	assert.Equal(t, "222222222222", res[1].Account.ID, "results keep input order")
	assert.NoError(t, ExitError(res, false), "a scan failure is not an infrastructure failure")
	var out bytes.Buffer
	WriteSummary(&out, res)
	assert.Contains(t, out.String(), "ok=2 failed=1 skipped=0")
}

func TestScanTimeoutIsInfra(t *testing.T) {
	e := newEnv(t, ModeDryRun)
	ctx, cancel := context.WithCancel(context.Background())
	e.nuke.scan = func(string) ([]byte, error) {
		cancel()
		return nil, errors.New("signal: killed")
	}
	res := e.sw.Sweep(ctx, []Account{acct("111111111111", "s3")})
	assert.True(t, res[0].Infra)
	assert.Error(t, ExitError(res, false))
}

func TestCredsNeverPrinted(t *testing.T) {
	c := Creds{AccessKeyID: "AKIAEXAMPLE", SecretAccessKey: "secret", SessionToken: "token"}
	assert.NotContains(t, fmt.Sprintf("%v %s %+v", c, c, c), "secret")
}
