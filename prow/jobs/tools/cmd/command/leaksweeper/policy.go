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
	"encoding/json"
	"fmt"
)

// Mode is how the sweeper treats an account.
type Mode string

const (
	// ModeDryRun scans and reports. Nothing is deleted.
	ModeDryRun Mode = "dry-run"
	// ModeApply deletes in the accounts selected for it.
	ModeApply Mode = "apply"
)

// maxSessionPolicySize is the documented limit for an inline session policy
// passed to sts:AssumeRole, in characters of the JSON text. It is a variable so
// tests can check that an oversize policy is refused.
var maxSessionPolicySize = 2048

type policyStatement struct {
	Effect   string   `json:"Effect"`
	Action   []string `json:"Action"`
	Resource any      `json:"Resource"`
}

type policyDocument struct {
	Version   string            `json:"Version"`
	Statement []policyStatement `json:"Statement"`
}

// SessionPolicy returns the compact inline session policy for mode.
//
// The role being assumed has broad permissions, and a session policy can only
// narrow them. Dry-run is read-only by construction. Apply allows everything
// except a short deny list that protects the roles the tooling itself depends
// on, service-linked roles, account-level controls and soak resources. Which
// individual resources survive is the filter configuration's job, not this
// policy's.
func SessionPolicy(mode Mode) (string, error) {
	var doc policyDocument
	switch mode {
	case ModeDryRun:
		doc = policyDocument{Version: "2012-10-17", Statement: []policyStatement{
			{Effect: "Allow", Action: []string{"*:Describe*", "*:List*", "*:Get*", "cassandra:Select", "tag:GetResources"}, Resource: "*"},
			// Get* would otherwise let a dry-run read secret and object contents.
			{Effect: "Deny", Action: []string{"secretsmanager:GetSecretValue", "ssm:GetParameter*", "s3:GetObject*", "kms:Decrypt"}, Resource: "*"},
		}}
	case ModeApply:
		doc = policyDocument{Version: "2012-10-17", Statement: []policyStatement{
			{Effect: "Allow", Action: []string{"*"}, Resource: "*"},
			{Effect: "Deny", Action: []string{
				"iam:Add*", "iam:Attach*", "iam:Create*", "iam:Delete*", "iam:Detach*",
				"iam:Put*", "iam:Remove*", "iam:Set*", "iam:Tag*", "iam:Untag*", "iam:Update*",
			}, Resource: []string{
				"arn:*:iam::*:role/*-ack-test-role-DO-NOT-DELETE",
				"arn:*:iam::*:role/ack-carm-role-DO-NOT-DELETE",
				"arn:*:iam::*:role/Admin",
				"arn:*:iam::*:role/ReadOnly",
				"arn:*:iam::*:role/aws-service-role/*",
			}},
			{Effect: "Deny", Action: []string{
				"iam:CreateAccountAlias", "iam:DeleteAccountAlias", "organizations:*", "account:*",
			}, Resource: "*"},
			{Effect: "Deny", Action: []string{"eks:Delete*", "ecr-public:DeleteRepository"}, Resource: []string{
				"arn:*:eks:*:*:cluster/ack-soak-*",
				"arn:*:eks:*:*:nodegroup/ack-soak-*",
				"arn:*:ecr-public::*:repository/ack-*-soak",
			}},
		}}
	default:
		return "", fmt.Errorf("unknown mode %q", mode)
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return "", err
	}
	if len(raw) > maxSessionPolicySize {
		return "", fmt.Errorf("%s session policy is %d characters, over the %d limit", mode, len(raw), maxSessionPolicySize)
	}
	return string(raw), nil
}
