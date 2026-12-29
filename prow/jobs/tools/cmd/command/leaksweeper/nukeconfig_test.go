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
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func testIncludes(t *testing.T) Includes {
	t.Helper()
	inc, err := DefaultIncludes()
	require.NoError(t, err)
	return inc
}

func baseInput(t *testing.T) ConfigInput {
	return ConfigInput{
		Account:   Account{ID: "111111111111", Services: []string{"s3"}, RoleName: "s3-ack-test-role-DO-NOT-DELETE"},
		Blocklist: []string{"222222222222"},
		Regions:   []string{"global", "us-west-2"},
		Includes:  testIncludes(t),
		MinAge:    "24h",
	}
}

func parseConfig(t *testing.T, raw []byte) nukeConfig {
	t.Helper()
	var c nukeConfig
	require.NoError(t, yaml.Unmarshal(raw, &c))
	return c
}

func values(fs []Filter) []string {
	var out []string
	for _, f := range fs {
		out = append(out, f.Value)
	}
	return out
}

func TestGenerateConfigShape(t *testing.T) {
	in := baseInput(t)
	in.WithTier2 = true
	raw, err := GenerateConfig(in)
	require.NoError(t, err)
	c := parseConfig(t, raw)

	assert.Equal(t, []string{"222222222222"}, c.Blocklist)
	assert.Equal(t, []string{"global", "us-west-2"}, c.Regions)
	assert.Contains(t, c.Accounts, "111111111111")
	assert.Equal(t, []string{"common"}, c.Accounts["111111111111"].Presets)
	assert.Empty(t, c.BypassAlias, "the alias check stays on")
	assert.Contains(t, c.Resources.Includes, "IAMRole", "scan config includes tier 2")
	assert.Contains(t, c.Resources.Alternatives, "AWS::MWAA::Environment")
}

func TestGenerateConfigApplyDropsTier2(t *testing.T) {
	raw, err := GenerateConfig(baseInput(t))
	require.NoError(t, err)
	c := parseConfig(t, raw)
	for _, bad := range []string{"IAMRole", "IAMPolicy", "IAMUser", "CloudTrailTrail", "S3Object", "DynamoDBTableItem"} {
		assert.NotContains(t, c.Resources.Includes, bad)
	}
	assert.Contains(t, c.Resources.Includes, "S3Bucket")
}

func TestGenerateConfigRefusals(t *testing.T) {
	tests := []struct {
		name string
		edit func(*ConfigInput)
		want string
	}{
		{"empty blocklist", func(in *ConfigInput) { in.Blocklist = nil }, "blocklist is empty"},
		{"account on the blocklist", func(in *ConfigInput) { in.Blocklist = []string{"111111111111"} }, "on the blocklist"},
		{"bad account ID", func(in *ConfigInput) { in.Account.ID = "123" }, "not 12 digits"},
		{"no regions", func(in *ConfigInput) { in.Regions = nil }, "no regions"},
		{"never type included", func(in *ConfigInput) {
			in.Includes.Tier1 = append(in.Includes.Tier1, "S3Object")
			in.Includes.Never = []string{"S3Object"}
		}, "never be included"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := baseInput(t)
			tt.edit(&in)
			_, err := GenerateConfig(in)
			assert.ErrorContains(t, err, tt.want)
		})
	}
}

// Every account class gets the protections from the common preset.
func TestGenerateConfigProtectedNamesForEachAccountClass(t *testing.T) {
	classes := map[string]ConfigInput{}
	plain := baseInput(t)
	classes["plain"] = plain
	shared := baseInput(t)
	shared.Account = Account{ID: "333333333333", Services: []string{"autoscaling", "elasticache"}, RoleName: "autoscaling-ack-test-role-DO-NOT-DELETE"}
	classes["shared"] = shared
	withVPC := baseInput(t)
	withVPC.DefaultVPCObjects = map[string][]string{"EC2SecurityGroup": {"sg-0default"}, "EC2NetworkInterface": {"eni-0default"}, "EC2InternetGateway": {"igw-0default"}}
	classes["default VPC objects"] = withVPC
	discovery := baseInput(t)
	discovery.Regions = []string{"all"}
	discovery.WithTier2 = true
	classes["discovery"] = discovery

	for name, in := range classes {
		t.Run(name, func(t *testing.T) {
			raw, err := GenerateConfig(in)
			require.NoError(t, err)
			f := parseConfig(t, raw).Presets["common"].Filters

			assert.Equal(t, []Filter{{Property: "IsDefault", Value: "true"}}, f["EC2VPC"][:1])
			assert.Contains(t, f["EC2Subnet"], Filter{Property: "DefaultVPC", Value: "true"})
			assert.Contains(t, f["EC2Subnet"], Filter{Property: "DefaultForAz", Value: "true"})
			assert.Subset(t, values(f["IAMRole"]), []string{"Admin", "ReadOnly", "ack-carm-role-DO-NOT-DELETE", "*-ack-test-role-DO-NOT-DELETE", in.Account.RoleName})
			assert.Subset(t, values(f["S3Bucket"]), []string{"*do-not-delete*", "aws-athena-query-results-*"})
			assert.Equal(t, []string{"primary"}, values(f["AthenaWorkGroup"]))
			assert.Contains(t, values(f["CloudWatchLogsLogGroup"]), "/aws/*")
			assert.Contains(t, values(f["EKSCluster"]), "ack-soak-*")
			assert.Contains(t, values(f["ECRPublicRepository"]), "ack-*-soak")
			assert.Contains(t, f["EC2VPC"], Filter{Property: "tag:alpha.eksctl.io/cluster-name", Type: "glob", Value: "ack-soak-*"})
			for _, id := range in.DefaultVPCObjects["EC2SecurityGroup"] {
				assert.Contains(t, values(f["EC2SecurityGroup"]), id)
			}
			for _, id := range in.DefaultVPCObjects["EC2InternetGateway"] {
				assert.Contains(t, values(f["EC2InternetGateway"]), id)
			}
		})
	}
}

func TestGenerateConfigAgeFilters(t *testing.T) {
	raw, err := GenerateConfig(baseInput(t))
	require.NoError(t, err)
	f := parseConfig(t, raw).Presets["common"].Filters
	assert.Contains(t, f["S3Bucket"], Filter{Property: "CreationDate", Type: "dateOlderThanNow", Value: "-24h", Invert: true})
	assert.Contains(t, f["EC2Instance"], Filter{Property: "LaunchTime", Type: "dateOlderThanNow", Value: "-24h", Invert: true})
	assert.NotContains(t, f, "SQSQueue", "types without a date property get no age filter")

	in := baseInput(t)
	in.MinAge = ""
	raw, err = GenerateConfig(in)
	require.NoError(t, err)
	for _, fs := range parseConfig(t, raw).Presets["common"].Filters {
		for _, x := range fs {
			assert.NotEqual(t, "dateOlderThanNow", x.Type)
		}
	}
}

func TestGenerateConfigDeletionProtectionOnlyForIncludedTypes(t *testing.T) {
	in := baseInput(t)
	raw, err := GenerateConfig(in)
	require.NoError(t, err)
	c := parseConfig(t, raw)
	assert.Equal(t, map[string]map[string]bool{
		"RDSInstance":     {"DisableDeletionProtection": true},
		"EKSCluster":      {"DisableDeletionProtection": true},
		"CognitoUserPool": {"DisableDeletionProtection": true},
		"DSQLCluster":     {"DisableDeletionProtection": true},
		"EC2Instance":     {"DisableDeletionProtection": true},
	}, c.Settings)
	for _, off := range []string{"DynamoDBTable", "ELBv2", "CloudWatchLogsLogGroup", "KMSKey", "S3Bucket"} {
		assert.NotContains(t, c.Settings, off)
	}

	// A type that is not included gets no setting.
	in.Includes.Tier1 = without(in.Includes.Tier1, "DSQLCluster", "RDSInstance")
	raw, err = GenerateConfig(in)
	require.NoError(t, err)
	c = parseConfig(t, raw)
	assert.NotContains(t, c.Settings, "DSQLCluster")
	assert.NotContains(t, c.Settings, "RDSInstance")
	assert.Contains(t, c.Settings, "EKSCluster")

	// Scan configs delete nothing and carry no settings.
	in = baseInput(t)
	in.WithTier2 = true
	raw, err = GenerateConfig(in)
	require.NoError(t, err)
	assert.Empty(t, parseConfig(t, raw).Settings)
}

func without(list []string, drop ...string) []string {
	var out []string
	for _, x := range list {
		keep := true
		for _, d := range drop {
			if x == d {
				keep = false
			}
		}
		if keep {
			out = append(out, x)
		}
	}
	return out
}

func TestGenerateConfigAliasBypassOnlyFromExplicitList(t *testing.T) {
	in := baseInput(t)
	raw, err := GenerateConfig(in)
	require.NoError(t, err)
	assert.Empty(t, parseConfig(t, raw).BypassAlias)

	in.BypassAliasAccounts = []string{"999999999999"}
	raw, err = GenerateConfig(in)
	require.NoError(t, err)
	assert.Empty(t, parseConfig(t, raw).BypassAlias, "a listed account that is not this one does not bypass")

	in.BypassAliasAccounts = []string{"111111111111"}
	raw, err = GenerateConfig(in)
	require.NoError(t, err)
	assert.Equal(t, []string{"111111111111"}, parseConfig(t, raw).BypassAlias)
}

func TestGenerateConfigParentChildViolation(t *testing.T) {
	// A filter on a child with no filter on its parent: the parent would fail
	// every pass while the protected child remains.
	in := baseInput(t)
	in.AccountFilters = map[string][]Filter{"EFSMountTarget": {{Value: "fsmt-0keep"}}}
	_, err := GenerateConfig(in)
	assert.ErrorContains(t, err, "EFSMountTarget has filters but its parent EFSFileSystem does not")

	// Filtering the parent as well is accepted.
	in.AccountFilters["EFSFileSystem"] = []Filter{{Value: "fs-0keep"}}
	_, err = GenerateConfig(in)
	assert.NoError(t, err)

	// A required child missing from the includes is refused.
	in = baseInput(t)
	in.Includes.Tier1 = without(in.Includes.Tier1, "EFSMountTarget")
	_, err = GenerateConfig(in)
	assert.ErrorContains(t, err, "EFSFileSystem is included but its required child EFSMountTarget is not")
}

func TestCheckParentChildSeveralParents(t *testing.T) {
	inc := []string{"EKSCluster", "EKSNodegroup", "EKSFargateProfile", "SageMakerDomain", "SageMakerApp", "SageMakerSpace", "SageMakerUserProfiles"}
	problems := CheckParentChild(inc, map[string][]Filter{
		"EKSNodegroup":   {{Value: "ng"}},
		"SageMakerApp":   {{Value: "a"}},
		"SageMakerSpace": {{Value: "s"}},
	})
	assert.Len(t, problems, 3)
	assert.Empty(t, CheckParentChild(inc, nil))
}

func TestAccountPresetFile(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "111111111111.yaml"), []byte("filters:\n  SQSQueue:\n  - value: keep-me\n"), 0o644))
	f, err := LoadAccountFilters(dir, "111111111111")
	require.NoError(t, err)
	in := baseInput(t)
	in.AccountFilters = f
	raw, err := GenerateConfig(in)
	require.NoError(t, err)
	c := parseConfig(t, raw)
	assert.Equal(t, []string{"common", "account"}, c.Accounts["111111111111"].Presets)
	assert.Equal(t, "keep-me", c.Presets["account"].Filters["SQSQueue"][0].Value)

	none, err := LoadAccountFilters(dir, "222222222222")
	assert.NoError(t, err)
	assert.Nil(t, none)

	require.NoError(t, os.WriteFile(filepath.Join(dir, "333333333333.yaml"), []byte("filterz: {}\n"), 0o644))
	_, err = LoadAccountFilters(dir, "333333333333")
	assert.Error(t, err, "unknown keys are rejected")
}

func TestProtectedNamesFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "names.yaml")
	require.NoError(t, os.WriteFile(p, []byte("IAMRole:\n- Baseline*\n"), 0o644))
	names, err := LoadProtectedNames(p)
	require.NoError(t, err)
	in := baseInput(t)
	in.ProtectedNames = names
	raw, err := GenerateConfig(in)
	require.NoError(t, err)
	assert.Contains(t, values(parseConfig(t, raw).Presets["common"].Filters["IAMRole"]), "Baseline*")
}
