package leaksweeper

import (
	"bytes"
	"context"
	"errors"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var twelveDigits = regexp.MustCompile(`[0-9]{12}`)

func TestRedactIDs(t *testing.T) {
	assert.Equal(t, "arn:aws:iam::<account>:role/x", RedactIDs("arn:aws:iam::111111111111:role/x"))
	assert.Equal(t, "<account>,<account>", RedactIDs("111111111111,222222222222"))
	assert.Equal(t, "acct_<account>x", RedactIDs("acct_111111111111x"))
	assert.Equal(t, "1111111111 and 1111111111111", RedactIDs("1111111111 and 1111111111111"), "other digit runs are kept")
	assert.Equal(t, "no ids here 42", RedactIDs("no ids here 42"))
}

func TestRedactWriter(t *testing.T) {
	var b bytes.Buffer
	n, err := redactWriter{&b}.Write([]byte("account 111111111111 failed\n"))
	require.NoError(t, err)
	assert.Equal(t, len("account 111111111111 failed\n"), n)
	assert.Equal(t, "account <account> failed\n", b.String())
}

func TestAccountLabelHasNoID(t *testing.T) {
	assert.Equal(t, "autoscaling+elasticache", acct("111111111111", "elasticache", "autoscaling").Label())
	assert.Equal(t, "unknown", Account{ID: "111111111111"}.Label())
}

// A fixture run where every output path is given IDs to leak: aws-nuke output,
// AWS errors, a blocklisted account, a guard skip and an identity mismatch.
func TestNoAccountIDsInSummaryArtifactsOrErrors(t *testing.T) {
	e := newEnv(t, ModeApply, "sqs")
	e.nuke.scan = func(account string) ([]byte, error) {
		out := "Account: " + account + " (alias) arn:aws:sqs:us-west-2:" + account + ":q\n" + string(scanOut(10, 3, 7, item("SQSQueue", "would remove")))
		if account == "333333333333" {
			return []byte("Error: account " + account + " is not allowed\n"), errors.New("exit status 1 for " + account)
		}
		return []byte(out), nil
	}
	e.nuke.apply = func(account string, _ int) ([]byte, error) {
		return []byte("Nuke complete: 0 failed, 0 skipped, 3 finished\nacct " + account + "\n"), nil
	}
	e.jobs = []ProwJob{{Name: "s3-kind-e2e", State: "pending"}}
	accounts := []Account{
		acct("111111111111", "sqs"),
		acct("222222222222", "s3"),  // skipped by the guard
		acct("333333333333", "sns"), // aws-nuke fails with IDs in its output
		acct("999999999999", "ec2"), // blocklisted
		acct("555555555555", "kms"), // identity mismatch
	}
	e.aws.identity = map[string]string{"555555555555": "666666666666"}
	res := e.sw.Sweep(context.Background(), accounts)

	var sum bytes.Buffer
	WriteSummary(&sum, res)
	assert.NotRegexp(t, twelveDigits, sum.String(), "summary")
	assert.NotRegexp(t, twelveDigits, ExitError(res, true).Error(), "exit error")
	for _, r := range res {
		assert.NotRegexp(t, twelveDigits, r.Reason, "reason of "+r.Account.Label())
	}
	require.NoError(t, filepath.Walk(e.dir, func(p string, info os.FileInfo, err error) error {
		require.NoError(t, err)
		rel, _ := filepath.Rel(e.dir, p)
		assert.NotRegexp(t, twelveDigits, rel, "artifact path")
		if !info.IsDir() {
			b, rerr := os.ReadFile(p)
			require.NoError(t, rerr)
			assert.NotRegexp(t, twelveDigits, string(b), "artifact "+rel)
		}
		return nil
	}))
	// The configs do hold IDs, so they must not be in the artifacts at all.
	for _, c := range e.nuke.calls {
		assert.False(t, strings.HasPrefix(c.config, e.dir))
		assert.NoFileExists(t, c.config)
	}
}

func TestLogDerivationNamesNoAccounts(t *testing.T) {
	var b bytes.Buffer
	log.SetOutput(redactWriter{&b})
	defer log.SetOutput(os.Stderr)
	d := Derivation{
		Refused:    []Refusal{{AccountID: "999999999999", Services: []string{"ec2"}, Reason: "on the blocklist"}, {AccountID: "444444444444", Services: []string{"s3"}, Reason: "the agent e2e account"}},
		Unresolved: map[string]error{"kms": errors.New("its account is reached through two different roles (a and b)")},
	}
	assert.Equal(t, []string{"kms"}, logDerivation(d))
	out := b.String()
	assert.Contains(t, out, "2 accounts refused by blocklist")
	assert.NotRegexp(t, twelveDigits, out)
	assert.NotContains(t, out, "ec2", "refused accounts are not named by service either")
	assert.NotContains(t, out, "s3")
}

func TestDeriveAccountsErrorsHaveNoID(t *testing.T) {
	ssm := fakeSSM{
		"/ack/prow/service_team_role/a": roleARN("111111111111", "r1"),
		"/ack/prow/service_team_role/b": roleARN("111111111111", "r2"),
		"/ack/prow/service_team_role/c": "not an arn 111111111111",
	}
	d := DeriveAccounts(context.Background(), []string{"a", "b", "c"}, ssm, nil)
	require.NotEmpty(t, d.Unresolved)
	for svc, err := range d.Unresolved {
		assert.NotRegexp(t, twelveDigits, err.Error(), svc)
	}
}
