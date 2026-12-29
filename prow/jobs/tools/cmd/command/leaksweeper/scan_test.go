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
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseNukeOutputTextAndJSON(t *testing.T) {
	text := "us-west-2 - EC2VPC - vpc-1 - would remove\n" +
		"us-west-2 - EC2Subnet - subnet-1 - filtered by config\n" +
		"Scan complete: 2 total, 1 nukeable, 1 filtered\n"
	jsonLines := `{"level":"info","msg":"us-west-2 - EC2VPC - vpc-1 - would remove"}` + "\n" +
		`{"level":"info","msg":"us-west-2 - EC2Subnet - subnet-1 - filtered by config"}` + "\n" +
		`{"level":"info","msg":"Scan complete: 2 total, 1 nukeable, 1 filtered"}` + "\n" +
		`{"level":"info","msg":"Nuke complete: 1 failed, 2 skipped, 3 finished"}` + "\n"
	for name, out := range map[string]string{"text": text, "json": jsonLines} {
		t.Run(name, func(t *testing.T) {
			s := ParseNukeOutput([]byte(out))
			assert.True(t, s.HaveScan)
			assert.Equal(t, 2, s.Total)
			assert.Equal(t, 1, s.Nukeable)
			assert.Equal(t, 1, s.Filtered)
			assert.Equal(t, 1, s.WouldRemoveByType["EC2VPC"])
			assert.Equal(t, 1, s.FilteredByType["EC2Subnet"])
		})
	}
	s := ParseNukeOutput([]byte(jsonLines))
	assert.True(t, s.HaveNuke)
	assert.Equal(t, [3]int{1, 2, 3}, [3]int{s.Failed, s.Skipped, s.Finished})
	assert.False(t, ParseNukeOutput([]byte("garbage")).HaveScan)
}

func TestCheckScanParentChild(t *testing.T) {
	tests := []struct {
		name   string
		remove map[string]int
		filter map[string]int
		want   int
	}{
		{"filtered parent with filtered children is fine", map[string]int{}, map[string]int{"EC2VPC": 1, "EC2Subnet": 3}, 0},
		{"removed parent, removed children", map[string]int{"EC2VPC": 1, "EC2Subnet": 3}, nil, 0},
		{"removed vpc with a filtered subnet", map[string]int{"EC2VPC": 1}, map[string]int{"EC2Subnet": 1}, 1},
		{"removed file system with a filtered mount target", map[string]int{"EFSFileSystem": 1}, map[string]int{"EFSMountTarget": 2}, 1},
		{"removed domain with two filtered children", map[string]int{"SageMakerDomain": 1}, map[string]int{"SageMakerApp": 1, "SageMakerSpace": 1}, 2},
		{"unrelated filtered type", map[string]int{"EC2VPC": 1}, map[string]int{"SQSQueue": 1}, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := CheckScanParentChild(ScanSummary{WouldRemoveByType: tt.remove, FilteredByType: tt.filter})
			assert.Len(t, got, tt.want, got)
		})
	}
}

type ksCall struct{ op, ks, table string }

type seqKS struct {
	listed []string
	// tablesLeft is how many ListTables calls still return the table.
	tablesLeft int
	calls      []ksCall
	deleteErr  error
}

func (s *seqKS) ListKeyspaces(context.Context, Creds, string) ([]string, error) {
	return s.listed, nil
}
func (s *seqKS) ListTables(_ context.Context, _ Creds, _, ks string) ([]string, error) {
	s.calls = append(s.calls, ksCall{"list-tables", ks, ""})
	if s.tablesLeft > 0 {
		s.tablesLeft--
		return []string{"t"}, nil
	}
	return nil, nil
}
func (s *seqKS) DeleteTable(_ context.Context, _ Creds, _, ks, t string) error {
	s.calls = append(s.calls, ksCall{"delete-table", ks, t})
	return s.deleteErr
}
func (s *seqKS) DeleteKeyspace(_ context.Context, _ Creds, _, ks string) error {
	s.calls = append(s.calls, ksCall{"delete-keyspace", ks, ""})
	return nil
}

func TestCleanKeyspaces(t *testing.T) {
	ctx := context.Background()

	t.Run("dry-run lists only and skips system keyspaces", func(t *testing.T) {
		api := &seqKS{listed: []string{"system", "system_schema", "system_multiregion_info", "mine"}, tablesLeft: 1}
		res, err := CleanKeyspaces(ctx, api, Creds{}, "us-west-2", false, func(time.Duration) {})
		require.NoError(t, err)
		assert.Equal(t, []string{"mine"}, res.Found)
		assert.Empty(t, api.calls)
	})
	t.Run("apply deletes the table, waits, then the keyspace", func(t *testing.T) {
		api := &seqKS{listed: []string{"system", "mine"}, tablesLeft: 3}
		slept := 0
		res, err := CleanKeyspaces(ctx, api, Creds{}, "us-west-2", true, func(time.Duration) { slept++ })
		require.NoError(t, err)
		assert.Equal(t, 1, res.Removed)
		assert.Equal(t, 3, slept, "polls until the table is gone")
		var ops []string
		for _, c := range api.calls {
			ops = append(ops, c.op)
		}
		assert.Equal(t, "delete-table", ops[1])
		assert.Equal(t, "delete-keyspace", ops[len(ops)-1])
		assert.NotContains(t, fmt.Sprint(api.calls), "system")
	})
	t.Run("a table that never goes away is an error", func(t *testing.T) {
		api := &seqKS{listed: []string{"mine"}, tablesLeft: 1000}
		_, err := CleanKeyspaces(ctx, api, Creds{}, "us-west-2", true, func(time.Duration) {})
		assert.ErrorContains(t, err, "still has")
		for _, c := range api.calls {
			assert.NotEqual(t, "delete-keyspace", c.op)
		}
	})
	t.Run("a delete error stops the keyspace", func(t *testing.T) {
		api := &seqKS{listed: []string{"mine"}, tablesLeft: 1, deleteErr: errors.New("denied")}
		_, err := CleanKeyspaces(ctx, api, Creds{}, "us-west-2", true, func(time.Duration) {})
		assert.Error(t, err)
	})
}

// fakeRunner answers aws commands from a table keyed by the first words.
type fakeRunner struct {
	answers map[string]string
	seen    []string
}

func (f *fakeRunner) Run(_ context.Context, env []string, name string, args ...string) ([]byte, error) {
	cmd := strings.Join(args, " ")
	f.seen = append(f.seen, name+" "+cmd)
	for prefix, out := range f.answers {
		if strings.HasPrefix(cmd, prefix) {
			return []byte(out), nil
		}
	}
	return []byte("unexpected: " + cmd), errors.New("exit status 254")
}

func TestCLIAdapters(t *testing.T) {
	r := &fakeRunner{answers: map[string]string{
		"ssm get-parameter":               `{"Parameter":{"Value":"arn:aws:iam::111111111111:role/x"}}`,
		"sts assume-role":                 `{"Credentials":{"AccessKeyId":"A","SecretAccessKey":"S","SessionToken":"T"}}`,
		"sts get-caller-identity":         `{"Account":"111111111111"}`,
		"ec2 describe-vpcs":               `{"Vpcs":[{"VpcId":"vpc-1"}]}`,
		"ec2 describe-security-groups":    `{"SecurityGroups":[{"GroupId":"sg-1"},{"GroupId":"sg-2"}]}`,
		"ec2 describe-network-interfaces": `{"NetworkInterfaces":[{"NetworkInterfaceId":"eni-1"}]}`,
		"ec2 describe-internet-gateways":  `{"InternetGateways":[{"InternetGatewayId":"igw-1"}]}`,
		"ec2 describe-route-tables":       `{"RouteTables":[{"RouteTableId":"rtb-1"}]}`,
		"ec2 describe-network-acls":       `{"NetworkAcls":[{"NetworkAclId":"acl-1"}]}`,
		"ec2 describe-vpc-endpoints":      `{"VpcEndpoints":[]}`,
		"keyspaces list-keyspaces":        `{"keyspaces":[{"keyspaceName":"ks"}]}`,
	}}
	cli := CLI{Runner: r, SSMRegion: "us-west-2"}
	ctx := context.Background()

	v, err := cli.GetParameter(ctx, "/p")
	require.NoError(t, err)
	assert.Contains(t, v, "111111111111")

	c, err := cli.Assume(ctx, "arn:aws:iam::111111111111:role/x", "{}", 3600)
	require.NoError(t, err)
	assert.Equal(t, Creds{"A", "S", "T"}, c)

	id, err := cli.AccountID(ctx, c)
	require.NoError(t, err)
	assert.Equal(t, "111111111111", id)

	objs, err := cli.DefaultVPCObjects(ctx, c, []string{"global", "us-west-2"})
	require.NoError(t, err)
	assert.Equal(t, []string{"sg-1", "sg-2"}, objs["EC2SecurityGroup"])
	assert.Equal(t, []string{"igw-1"}, objs["EC2InternetGateway"])
	assert.Equal(t, []string{"acl-1"}, objs["EC2NetworkACL"])

	ks, err := cli.ListKeyspaces(ctx, c, "us-west-2")
	require.NoError(t, err)
	assert.Equal(t, []string{"ks"}, ks)

	_, err = cli.GetParameter(ctx, "/p") // still fine
	assert.NoError(t, err)
	_, err = (CLI{Runner: &fakeRunner{answers: map[string]string{}}}).GetParameter(ctx, "/p")
	assert.Error(t, err)
}
