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
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fakeSSM map[string]string

func (f fakeSSM) GetParameter(_ context.Context, name string) (string, error) {
	v, ok := f[name]
	if !ok {
		return "", fmt.Errorf("ParameterNotFound: %s", name)
	}
	return v, nil
}

func roleARN(account, name string) string {
	return fmt.Sprintf("arn:aws:iam::%s:role/%s", account, name)
}

// fixtureServices returns 80 services over 78 accounts: svc01 and svc02 share
// an account, and so do svc03 and svc04, as in the real data.
func fixtureServices() ([]string, fakeSSM) {
	ssm := fakeSSM{}
	var services []string
	for i := 0; i < 80; i++ {
		svc := fmt.Sprintf("svc%02d", i)
		services = append(services, svc)
		acct := fmt.Sprintf("1000000000%02d", i)
		switch i {
		case 2:
			acct = "100000000001"
		case 4:
			acct = "100000000003"
		}
		ssm[serviceRoleParamPrefix+svc] = roleARN(acct, svc+"-ack-test-role-DO-NOT-DELETE")
	}
	// Shared accounts use one role.
	ssm[serviceRoleParamPrefix+"svc02"] = ssm[serviceRoleParamPrefix+"svc01"]
	ssm[serviceRoleParamPrefix+"svc04"] = ssm[serviceRoleParamPrefix+"svc03"]
	return services, ssm
}

func TestDeriveAccountsDedupes(t *testing.T) {
	services, ssm := fixtureServices()
	d := DeriveAccounts(context.Background(), services, ssm, nil)
	assert.Empty(t, d.Unresolved)
	assert.Empty(t, d.Refused)
	assert.Len(t, d.Accounts, 78, "80 services, 2 shared accounts")
	for _, a := range d.Accounts {
		if a.ID == "100000000001" {
			assert.Equal(t, []string{"svc01", "svc02"}, a.Services)
		}
	}
}

func TestDeriveAccountsBlocklistRefused(t *testing.T) {
	services, ssm := fixtureServices()
	d := DeriveAccounts(context.Background(), services, ssm, map[string]string{"100000000010": "agent e2e account"})
	assert.Len(t, d.Accounts, 77)
	require.Len(t, d.Refused, 1)
	assert.Equal(t, "100000000010", d.Refused[0].AccountID)
	assert.Equal(t, []string{"svc10"}, d.Refused[0].Services)
	assert.Contains(t, d.Refused[0].Reason, "agent e2e")
}

func TestDeriveAccountsUnresolvedAreReported(t *testing.T) {
	ssm := fakeSSM{
		serviceRoleParamPrefix + "good": roleARN("111111111111", "good-ack-test-role-DO-NOT-DELETE"),
		serviceRoleParamPrefix + "bad":  "not-an-arn",
		// svc "gone" has no parameter at all.
	}
	d := DeriveAccounts(context.Background(), []string{"good", "bad", "gone"}, ssm, nil)
	assert.Len(t, d.Accounts, 1)
	assert.Contains(t, d.Unresolved, "bad")
	assert.Contains(t, d.Unresolved, "gone")
}

func TestDeriveAccountsTwoRolesInOneAccountIsRefused(t *testing.T) {
	ssm := fakeSSM{
		serviceRoleParamPrefix + "a": roleARN("111111111111", "a-ack-test-role-DO-NOT-DELETE"),
		serviceRoleParamPrefix + "b": roleARN("111111111111", "b-ack-test-role-DO-NOT-DELETE"),
	}
	d := DeriveAccounts(context.Background(), []string{"a", "b"}, ssm, nil)
	assert.Len(t, d.Accounts, 1)
	assert.Contains(t, d.Unresolved, "b")
}

func TestParseRoleARN(t *testing.T) {
	tests := []struct {
		arn, id, name string
		wantErr       bool
	}{
		{"arn:aws:iam::111111111111:role/x-ack-test-role-DO-NOT-DELETE", "111111111111", "x-ack-test-role-DO-NOT-DELETE", false},
		{"arn:aws:iam::111111111111:role/path/to/r", "111111111111", "r", false},
		{"arn:aws-us-gov:iam::111111111111:role/r", "111111111111", "r", false},
		{"arn:aws:iam::1111:role/r", "", "", true},
		{"arn:aws:s3:::bucket", "", "", true},
		{"", "", "", true},
	}
	for _, tt := range tests {
		id, name, err := ParseRoleARN(tt.arn)
		if tt.wantErr {
			assert.Error(t, err, tt.arn)
			continue
		}
		require.NoError(t, err, tt.arn)
		assert.Equal(t, tt.id, id)
		assert.Equal(t, tt.name, name)
	}
}

func TestLoadServices(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "jobs_config.yaml")
	require.NoError(t, os.WriteFile(p, []byte("other: 1\naws_services:\n- acm\n- s3\n"), 0o644))
	got, err := LoadServices(p)
	require.NoError(t, err)
	assert.Equal(t, []string{"acm", "s3"}, got)

	require.NoError(t, os.WriteFile(p, []byte("aws_services: []\n"), 0o644))
	_, err = LoadServices(p)
	assert.Error(t, err)
	_, err = LoadServices(filepath.Join(dir, "missing.yaml"))
	assert.Error(t, err)
}

func TestReadBlocklist(t *testing.T) {
	ctx := context.Background()
	ssm := fakeSSM{
		"/ok":    "111111111111, 222222222222",
		"/ok2":   "222222222222,333333333333",
		"/empty": "",
		"/blank": " , ",
		"/bad":   "111111111111,12345",
		"/words": "111111111111;222222222222",
	}
	got, err := ReadBlocklist(ctx, ssm, []string{"/ok", "/ok2"})
	assert.NoError(t, err)
	assert.Equal(t, []string{"111111111111", "222222222222", "333333333333"}, got)

	got, err = ReadBlocklist(ctx, ssm, nil)
	assert.NoError(t, err)
	assert.Empty(t, got)

	for name, want := range map[string]string{
		"/missing": "blocklist parameter /missing",
		"/empty":   "12-digit",
		"/blank":   "12-digit",
		"/bad":     "entry 2",
		"/words":   "12-digit",
	} {
		_, err = ReadBlocklist(ctx, ssm, []string{name})
		if assert.Error(t, err, name) {
			assert.Contains(t, err.Error(), want, name)
			assert.NotContains(t, err.Error(), "111111111111", "errors must not echo IDs")
		}
	}
}
