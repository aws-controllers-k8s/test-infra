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
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// serviceRoleParamPrefix is the SSM parameter prefix that names each service's
// test role. The parameter value is the role ARN.
const serviceRoleParamPrefix = "/ack/prow/service_team_role/"

var (
	accountIDPattern = regexp.MustCompile(`^[0-9]{12}$`)
	roleARNPattern   = regexp.MustCompile(`^arn:[a-z-]+:iam::([0-9]{12}):role/(?:[^/]+/)*([^/]+)$`)
)

// ParameterReader reads SSM parameters.
type ParameterReader interface {
	GetParameter(ctx context.Context, name string) (string, error)
}

// ReadBlocklist reads each named SSM parameter as a comma-separated list of
// 12-digit account IDs and returns the union, sorted. It fails closed: a
// missing parameter, an empty value or a malformed ID is an error, so the
// sweeper never runs with a blocklist it could not read. No names are
// required (hand runs may use --blocklist-account only); then it returns nil.
func ReadBlocklist(ctx context.Context, ssm ParameterReader, params []string) ([]string, error) {
	seen := map[string]bool{}
	for _, name := range params {
		v, err := ssm.GetParameter(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("blocklist parameter %s: %w", name, err)
		}
		n := 0
		for _, id := range strings.Split(v, ",") {
			id = strings.TrimSpace(id)
			if !accountIDPattern.MatchString(id) {
				return nil, fmt.Errorf("blocklist parameter %s: value must be comma-separated 12-digit account IDs (entry %d is not)", name, n+1)
			}
			seen[id] = true
			n++
		}
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids, nil
}

// Account is one AWS account to sweep. Services lists every ACK service that
// uses it, because shared accounts are swept once and guarded for all of them.
type Account struct {
	ID       string
	Services []string
	RoleARN  string
	RoleName string
}

// Refusal is an account the tool will not touch, with the reason.
type Refusal struct {
	AccountID string
	Services  []string
	Reason    string
}

// Derivation is the outcome of resolving the sweep set.
type Derivation struct {
	Accounts []Account
	Refused  []Refusal
	// Unresolved maps a service to why its role could not be resolved. These
	// are infrastructure failures, never silently dropped.
	Unresolved map[string]error
}

// LoadServices reads aws_services from jobs_config.yaml.
func LoadServices(jobsConfigPath string) ([]string, error) {
	raw, err := os.ReadFile(jobsConfigPath)
	if err != nil {
		return nil, fmt.Errorf("unable to read %s: %w", jobsConfigPath, err)
	}
	var cfg struct {
		AWSServices []string `yaml:"aws_services"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("unable to parse %s: %w", jobsConfigPath, err)
	}
	if len(cfg.AWSServices) == 0 {
		return nil, fmt.Errorf("%s has no aws_services", jobsConfigPath)
	}
	return cfg.AWSServices, nil
}

// ParseRoleARN returns the account ID and role name of an IAM role ARN.
func ParseRoleARN(arn string) (accountID, roleName string, err error) {
	m := roleARNPattern.FindStringSubmatch(strings.TrimSpace(arn))
	if m == nil {
		return "", "", fmt.Errorf("value is not an IAM role ARN")
	}
	return m[1], m[2], nil
}

// DeriveAccounts resolves each service's test role through SSM and groups the
// services by account ID. blocked maps an account ID to the reason it must
// never be swept; such accounts are returned in Refused, not in Accounts.
func DeriveAccounts(ctx context.Context, services []string, ssm ParameterReader, blocked map[string]string) Derivation {
	d := Derivation{Unresolved: map[string]error{}}
	byID := map[string]*Account{}
	seen := map[string]bool{}
	for _, svc := range services {
		if seen[svc] {
			continue
		}
		seen[svc] = true
		val, err := ssm.GetParameter(ctx, serviceRoleParamPrefix+svc)
		if err != nil {
			d.Unresolved[svc] = err
			continue
		}
		id, name, err := ParseRoleARN(val)
		if err != nil {
			d.Unresolved[svc] = err
			continue
		}
		acct := byID[id]
		if acct == nil {
			acct = &Account{ID: id, RoleARN: strings.TrimSpace(val), RoleName: name}
			byID[id] = acct
		} else if acct.RoleARN != strings.TrimSpace(val) {
			// Two services in one account with different roles: the tool assumes
			// one role per account, so refuse rather than pick one.
			d.Unresolved[svc] = fmt.Errorf("its account is reached through two different roles (%s and %s)", acct.RoleName, name)
			continue
		}
		acct.Services = append(acct.Services, svc)
	}
	ids := make([]string, 0, len(byID))
	for id := range byID {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		acct := byID[id]
		sort.Strings(acct.Services)
		if reason, ok := blocked[id]; ok {
			d.Refused = append(d.Refused, Refusal{AccountID: id, Services: acct.Services, Reason: reason})
			continue
		}
		d.Accounts = append(d.Accounts, *acct)
	}
	return d
}
