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
	"fmt"
	"os"
	"sort"

	"gopkg.in/yaml.v3"
)

// Filter is one aws-nuke filter. A match protects the resource.
type Filter struct {
	Property string `yaml:"property,omitempty"`
	Type     string `yaml:"type,omitempty"`
	Value    string `yaml:"value"`
	Invert   bool   `yaml:"invert,omitempty"`
}

// Preset is a named set of filters keyed by resource type.
type Preset struct {
	Filters map[string][]Filter `yaml:"filters"`
}

type resourceTypes struct {
	Includes     []string `yaml:"includes"`
	Alternatives []string `yaml:"alternatives,omitempty"`
}

type accountEntry struct {
	Presets []string `yaml:"presets"`
}

type nukeConfig struct {
	Blocklist   []string                   `yaml:"blocklist"`
	Regions     []string                   `yaml:"regions"`
	BypassAlias []string                   `yaml:"bypass-alias-check-accounts,omitempty"`
	Resources   resourceTypes              `yaml:"resource-types"`
	Settings    map[string]map[string]bool `yaml:"settings,omitempty"`
	Accounts    map[string]accountEntry    `yaml:"accounts"`
	Presets     map[string]Preset          `yaml:"presets"`
}

// requiredChildren are the types that must be included, and not left
// unprotected differently from their parent, for the parent's removal to
// succeed: AWS refuses to delete the parent while the child exists, and
// aws-nuke does not order or force it. The VPC entry lists children that the
// VPC type lists itself plus the two (security groups, NAT gateways) that only
// the retry loop orders.
var requiredChildren = map[string][]string{
	"EFSFileSystem":     {"EFSMountTarget"},
	"Route53HostedZone": {"Route53ResourceRecordSet"},
	"BackupVault":       {"AWSBackupRecoveryPoint"},
	"ECSCluster":        {"ECSService"},
	"EKSCluster":        {"EKSNodegroup", "EKSFargateProfile"},
	"SageMakerDomain":   {"SageMakerApp", "SageMakerSpace", "SageMakerUserProfiles"},
	"EC2VPC": {
		"EC2Subnet", "EC2RouteTable", "EC2NetworkInterface", "EC2InternetGatewayAttachment",
		"EC2VPCEndpoint", "EC2VPCPeeringConnection", "EC2NetworkACL", "EC2DHCPOption",
		"EC2EgressOnlyInternetGateway", "EC2SecurityGroup", "EC2NATGateway",
	},
}

// deletionProtectionSettings are the types whose settings turn on removal of
// deletion-protected resources. A setting is only written for a type that the
// config also includes, so it never widens what is scanned.
var deletionProtectionSettings = map[string]map[string]bool{
	"RDSInstance":     {"DisableDeletionProtection": true},
	"EKSCluster":      {"DisableDeletionProtection": true},
	"CognitoUserPool": {"DisableDeletionProtection": true},
	"DSQLCluster":     {"DisableDeletionProtection": true},
	// DisableStopProtection stays off: no test sets it.
	"EC2Instance": {"DisableDeletionProtection": true},
}

// cloudControlOnly are the includes that exist only as Cloud Control types.
var cloudControlOnly = []string{"AWS::ECR::PullThroughCacheRule", "AWS::MWAA::Environment"}

// dateProperty lists the types whose date property supports an age filter.
// Types not listed here expose none, so only timing and the run-in-progress
// guard protect them.
var dateProperty = map[string]string{
	"S3Bucket":               "CreationDate",
	"CloudWatchLogsLogGroup": "CreationTime",
	"EC2Instance":            "LaunchTime",
	"EC2Volume":              "CreateTime",
	"EC2NATGateway":          "CreateTime",
	"EKSCluster":             "CreatedAt",
	"RDSInstance":            "InstanceCreateTime",
	"CloudFormationStack":    "CreationTime",
	"SFNStateMachine":        "CreationDate",
	"S3TablesBucket":         "CreationDate",
	"ECRRepository":          "CreatedTime",
	"KMSAlias":               "CreationDate",
}

// ConfigInput is everything the generator needs for one account.
type ConfigInput struct {
	Account   Account
	Blocklist []string
	// Regions is ["global", "us-west-2"] for scheduled runs or ["all"] for discovery.
	Regions  []string
	Includes Includes
	// WithTier2 adds tier 2 types. Scan configs set it, apply configs do not.
	WithTier2 bool
	// MinAge protects resources younger than this on types with a date property.
	MinAge string
	// DefaultVPCObjects are resource IDs inside the account's default VPCs,
	// keyed by aws-nuke type, protected by exact ID.
	DefaultVPCObjects map[string][]string
	// ProtectedNames are extra globs per type, supplied at run time (not committed).
	ProtectedNames map[string][]string
	// AccountFilters come from the per-account preset file, if any.
	AccountFilters map[string][]Filter
	// BypassAliasAccounts is the explicit list of accounts that skip the alias check.
	BypassAliasAccounts []string
}

func glob(v string) Filter       { return Filter{Type: "glob", Value: v} }
func exact(v string) Filter      { return Filter{Value: v} }
func prop(p, v string) Filter    { return Filter{Property: p, Value: v} }
func tagGlob(k, v string) Filter { return Filter{Property: "tag:" + k, Type: "glob", Value: v} }

// commonFilters builds the preset shared by every account class.
func commonFilters(in ConfigInput) map[string][]Filter {
	f := map[string][]Filter{
		"EC2VPC":    {prop("IsDefault", "true")},
		"EC2Subnet": {prop("DefaultVPC", "true"), prop("DefaultForAz", "true")},
		"IAMRole": {
			exact("Admin"), exact("ReadOnly"), exact("ack-carm-role-DO-NOT-DELETE"),
			glob("*-ack-test-role-DO-NOT-DELETE"), glob("*DO-NOT-DELETE*"), glob("*TrustedService*"),
		},
		"S3Bucket": {
			glob("*do-not-delete*"), glob("aws-athena-query-results-*"), glob("cf-templates-*"), glob("cdk-*"),
		},
		"AthenaWorkGroup":        {exact("primary")},
		"CloudWatchLogsLogGroup": {glob("/aws/*")},
		"CloudTrailTrail":        {glob("*do-not-delete*")},
		// Soak clusters and the network they run in.
		"EKSCluster":          {glob("ack-soak-*")},
		"EKSNodegroup":        {glob("*ack-soak-*")},
		"EKSFargateProfile":   {glob("*ack-soak-*")},
		"ECRPublicRepository": {glob("ack-*-soak")},
	}
	for _, t := range []string{
		"EC2VPC", "EC2Subnet", "EC2SecurityGroup", "EC2NATGateway", "EC2InternetGateway",
		"EC2RouteTable", "EC2NetworkInterface", "EC2Instance", "EC2LaunchTemplate", "EC2Volume",
	} {
		f[t] = append(f[t], tagGlob("alpha.eksctl.io/cluster-name", "ack-soak-*"), tagGlob("aws:cloudformation:stack-name", "eksctl-ack-soak-*"))
	}
	if in.Account.RoleName != "" {
		f["IAMRole"] = append(f["IAMRole"], exact(in.Account.RoleName))
	}
	for t, ids := range in.DefaultVPCObjects {
		for _, id := range ids {
			f[t] = append(f[t], exact(id))
		}
	}
	for t, globs := range in.ProtectedNames {
		for _, g := range globs {
			f[t] = append(f[t], glob(g))
		}
	}
	if in.MinAge != "" {
		for t, p := range dateProperty {
			f[t] = append(f[t], Filter{Property: p, Type: "dateOlderThanNow", Value: "-" + in.MinAge, Invert: true})
		}
	}
	return f
}

// CheckParentChild reports filters that would protect a child without
// protecting its parent. A protected child makes AWS refuse the parent's
// deletion on every pass, so the run fails; the parent must be filtered too.
func CheckParentChild(includes []string, filters map[string][]Filter) []string {
	included := map[string]bool{}
	for _, t := range includes {
		included[t] = true
	}
	var problems []string
	parents := make([]string, 0, len(requiredChildren))
	for p := range requiredChildren {
		parents = append(parents, p)
	}
	sort.Strings(parents)
	for _, p := range parents {
		if !included[p] {
			continue
		}
		for _, c := range requiredChildren[p] {
			if !included[c] {
				problems = append(problems, fmt.Sprintf("%s is included but its required child %s is not", p, c))
				continue
			}
			if len(filters[c]) > 0 && len(filters[p]) == 0 {
				problems = append(problems, fmt.Sprintf("%s has filters but its parent %s does not, so %s would fail while protected children remain", c, p, p))
			}
		}
	}
	return problems
}

// GenerateConfig renders the aws-nuke configuration for one account.
func GenerateConfig(in ConfigInput) ([]byte, error) {
	if !accountIDPattern.MatchString(in.Account.ID) {
		return nil, fmt.Errorf("account ID of %s is not 12 digits", in.Account.Label())
	}
	if len(in.Blocklist) == 0 {
		return nil, fmt.Errorf("blocklist is empty: aws-nuke refuses to run without one")
	}
	for _, b := range in.Blocklist {
		if b == in.Account.ID {
			return nil, fmt.Errorf("account of %s is on the blocklist", in.Account.Label())
		}
	}
	if len(in.Regions) == 0 {
		return nil, fmt.Errorf("no regions")
	}
	types := in.Includes.Types(in.WithTier2)
	for _, t := range types {
		for _, n := range in.Includes.Never {
			if t == n {
				return nil, fmt.Errorf("%s must never be included", t)
			}
		}
	}
	common := commonFilters(in)
	if problems := CheckParentChild(types, mergeFilters(common, in.AccountFilters)); len(problems) > 0 {
		return nil, fmt.Errorf("parent/child check failed for %s: %v", in.Account.Label(), problems)
	}

	cfg := nukeConfig{
		Blocklist: append([]string(nil), in.Blocklist...),
		Regions:   in.Regions,
		Resources: resourceTypes{Includes: types},
		Accounts:  map[string]accountEntry{in.Account.ID: {Presets: []string{"common"}}},
		Presets:   map[string]Preset{"common": {Filters: common}},
		Settings:  map[string]map[string]bool{},
	}
	for _, cc := range cloudControlOnly {
		for _, t := range types {
			if t == cc {
				cfg.Resources.Alternatives = append(cfg.Resources.Alternatives, cc)
			}
		}
	}
	if len(in.AccountFilters) > 0 {
		cfg.Presets["account"] = Preset{Filters: in.AccountFilters}
		cfg.Accounts[in.Account.ID] = accountEntry{Presets: []string{"common", "account"}}
	}
	// Deletion-protection settings are written only for types the config
	// includes, and only in apply configs (a scan config deletes nothing).
	for t, s := range deletionProtectionSettings {
		for _, inc := range types {
			if inc == t && !in.WithTier2 {
				cfg.Settings[t] = s
			}
		}
	}
	if len(cfg.Settings) == 0 {
		cfg.Settings = nil
	}
	for _, b := range in.BypassAliasAccounts {
		if b == in.Account.ID {
			cfg.BypassAlias = []string{b}
		}
	}

	var buf bytes.Buffer
	buf.WriteString("# Generated by ack-build-tools leak-sweeper. Do not edit.\n")
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(cfg); err != nil {
		return nil, err
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func mergeFilters(a, b map[string][]Filter) map[string][]Filter {
	out := map[string][]Filter{}
	for k, v := range a {
		out[k] = append(out[k], v...)
	}
	for k, v := range b {
		out[k] = append(out[k], v...)
	}
	return out
}

// LoadAccountFilters reads <dir>/<accountID>.yaml, if it exists.
func LoadAccountFilters(dir, accountID string) (map[string][]Filter, error) {
	if dir == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(dir + "/" + accountID + ".yaml")
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p Preset
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)
	if err := dec.Decode(&p); err != nil {
		return nil, fmt.Errorf("account preset file: %w", err)
	}
	return p.Filters, nil
}

// LoadProtectedNames reads a YAML map of resource type to name globs.
func LoadProtectedNames(path string) (map[string][]string, error) {
	if path == "" {
		return nil, nil
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m map[string][]string
	if err := yaml.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("protected names %s: %w", path, err)
	}
	return m, nil
}
