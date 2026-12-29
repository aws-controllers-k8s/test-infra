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
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSessionPolicySize(t *testing.T) {
	for _, mode := range []Mode{ModeDryRun, ModeApply} {
		p, err := SessionPolicy(mode)
		require.NoError(t, err, mode)
		assert.LessOrEqual(t, len(p), 2048, "%s policy is %d characters", mode, len(p))
		t.Logf("%s session policy: %d of 2048 characters", mode, len(p))
		assert.True(t, json.Valid([]byte(p)))
	}
}

func TestSessionPolicyTooLargeFails(t *testing.T) {
	old := maxSessionPolicySize
	defer func() { maxSessionPolicySize = old }()
	maxSessionPolicySize = 100
	for _, mode := range []Mode{ModeDryRun, ModeApply} {
		_, err := SessionPolicy(mode)
		assert.ErrorContains(t, err, "over the 100 limit", mode)
	}
}

func TestSessionPolicyUnknownMode(t *testing.T) {
	_, err := SessionPolicy("nuke-everything")
	assert.Error(t, err)
}

func TestDryRunPolicyAllowsOnlyReads(t *testing.T) {
	p, err := SessionPolicy(ModeDryRun)
	require.NoError(t, err)
	var doc policyDocument
	require.NoError(t, json.Unmarshal([]byte(p), &doc))
	for _, st := range doc.Statement {
		if st.Effect != "Allow" {
			continue
		}
		for _, a := range st.Action {
			assert.Regexp(t, `^(\*:(Describe|List|Get)\*|cassandra:Select|tag:GetResources)$`, a)
		}
	}
}

func TestApplyPolicyDeniesProtectedRoles(t *testing.T) {
	p, err := SessionPolicy(ModeApply)
	require.NoError(t, err)
	for _, want := range []string{
		"role/*-ack-test-role-DO-NOT-DELETE", "role/Admin", "role/ReadOnly", "role/aws-service-role/*",
		"iam:DeleteAccountAlias", "organizations:*", "cluster/ack-soak-*", "repository/ack-*-soak",
	} {
		assert.Contains(t, p, want)
	}
}
