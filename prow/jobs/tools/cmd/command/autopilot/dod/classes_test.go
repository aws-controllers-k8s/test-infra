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

package dod

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
)

// allPass is one passing check per ID, in CheckOrder.
func allPass() []Check {
	out := make([]Check, 0, len(CheckOrder))
	for _, id := range CheckOrder {
		out = append(out, newCheck(id, nil))
	}
	return out
}

func with(checks []Check, c Check) []Check {
	for i := range checks {
		if checks[i].ID == c.ID {
			checks[i] = c
		}
	}
	return checks
}

func TestDecideAllPass(t *testing.T) {
	v := decide(ClassSDKBump, true, allPass())
	assert.Equal(t, StatusPass, v.Verdict)
	assert.Empty(t, v.Reasons)
	assert.Empty(t, v.ReclassifyTo)
	assert.Contains(t, v.NotCovered, "real-aws-e2e")
	for _, c := range v.Checks {
		assert.Equal(t, c.ID != CheckIgnore, c.Binding, c.ID)
	}
}

func TestDecideBindingFailAndSkip(t *testing.T) {
	fail := newCheck(CheckPathAllowlist, []Finding{{Signature: "PATH_NOT_ALLOWED", Fails: true}})
	fail.Reclassify = ClassHandWritten
	v := decide(ClassSDKBump, false, with(with(allPass(), fail), skipCheck(CheckRegenClean, "CODEGEN_DIR_NOT_SET")))
	assert.Equal(t, StatusFail, v.Verdict)
	assert.ElementsMatch(t, []string{"path-allowlist:PATH_NOT_ALLOWED", "regen-clean:CODEGEN_DIR_NOT_SET"}, v.Reasons)
	assert.Equal(t, ClassHandWritten, v.ReclassifyTo)
}

func TestDecideIgnoresNonBindingFailures(t *testing.T) {
	// ignore-effective is not in the SDK-bump gate set; provenance binds only
	// with a work item or an autopilot head.
	ig := newCheck(CheckIgnore, []Finding{{Signature: "IGNORE_FIELD_PATH_NO_EFFECT", Fails: true}})
	pv := newCheck(CheckProvenance, []Finding{{Signature: "NO_BOT_COMMIT", Fails: true}})
	v := decide(ClassSDKBump, false, with(with(allPass(), ig), pv))
	assert.Equal(t, StatusPass, v.Verdict)

	v = decide(ClassSDKBump, true, with(allPass(), pv))
	assert.Equal(t, StatusFail, v.Verdict)
}

func TestDecideReclassifiesOnlyUpward(t *testing.T) {
	c := newCheck(CheckPathAllowlist, []Finding{{Signature: "PATH_NOT_ALLOWED", Fails: true}})
	c.Reclassify = ClassConfigOnly
	v := decide(ClassHandWritten, false, with(allPass(), c))
	assert.Empty(t, v.ReclassifyTo)
}

func TestDecideCollectsLabelsFromEveryCheck(t *testing.T) {
	c := newCheck(CheckIgnore, nil)
	c.Labels = []string{LabelSensitivePath}
	v := decide(ClassMechanical, false, with(allPass(), c))
	assert.Equal(t, []string{LabelSensitivePath}, v.Labels)
}

func TestGateSetsCoverEveryInputClass(t *testing.T) {
	for _, c := range InputClasses {
		assert.NotEmpty(t, gateSets[c], c)
		assert.Contains(t, gateSets[c], CheckPathAllowlist, c)
		assert.Contains(t, gateSets[c], CheckLeaks, c)
	}
	assert.False(t, validClass(ClassBreakingAPI))
	assert.Equal(t, ClassBreakingAPI, atLeast(ClassSDKBump, ClassBreakingAPI))
	assert.Equal(t, ClassConfigOnly, atLeast(ClassConfigOnly, ClassSDKBump))
	assert.Equal(t, ClassSDKBump, atLeast("", ClassSDKBump))
}

// staticChecks is allPass with ExecChecks delegated, as a static run writes.
func staticChecks() []Check {
	checks := allPass()
	for _, id := range ExecChecks {
		checks = with(checks, DelegatedCheck(id))
	}
	return checks
}

func TestDecideDelegated(t *testing.T) {
	leak := newCheck(CheckLeaks, []Finding{{Signature: "AWS_ACCESS_KEY", Fails: true}})
	labelled := DelegatedCheck(CheckBuild)
	labelled.Labels, labelled.Reclassify = []string{LabelSensitivePath}, ClassBreakingAPI
	for name, tc := range map[string]struct {
		class      string
		checks     []Check
		verdict    Status
		reasons    []string
		reclassify string
	}{
		"all ran and passed":           {ClassSDKBump, allPass(), StatusPass, nil, ""},
		"static passes: pending":       {ClassSDKBump, staticChecks(), StatusPending, nil, ""},
		"mechanical: regen-clean info": {ClassMechanical, staticChecks(), StatusPending, nil, ""},
		"a failure that ran is final":  {ClassSDKBump, with(staticChecks(), leak), StatusFail, []string{"leak-inventory:AWS_ACCESS_KEY"}, ""},
		"a skip that ran fails":        {ClassSDKBump, with(staticChecks(), skipCheck(CheckCRDDiff, "CRD_COMPAT_MISSING")), StatusFail, []string{"crd-diff:CRD_COMPAT_MISSING"}, ""},
		"delegated gives nothing":      {ClassSDKBump, with(staticChecks(), labelled), StatusPending, nil, ""},
	} {
		v := decide(tc.class, true, tc.checks)
		assert.Equal(t, tc.verdict, v.Verdict, name)
		assert.ElementsMatch(t, tc.reasons, v.Reasons, name)
		assert.Equal(t, tc.reclassify, v.ReclassifyTo, name)
		if tc.verdict == StatusPass {
			assert.Equal(t, CheckSetAll, v.CheckSet, name)
			assert.Empty(t, v.Delegated, name)
			continue
		}
		assert.Equal(t, CheckSetStatic, v.CheckSet, name)
		assert.Equal(t, ExecChecks, v.Delegated, name)
		assert.Empty(t, v.Labels, name)
		for _, c := range v.Checks {
			// Delegated checks keep the class's binding flag: build binds
			// every class, regen-clean all but mechanical.
			assert.Equal(t, binding(tc.class, true, c.ID), c.Binding, "%s %s", name, c.ID)
		}
	}
}

// Every check is in exactly one of StaticChecks and ExecChecks; the exec ones
// are those that run something other than git over the PR.
func TestCheckSetsPartitionTheChecks(t *testing.T) {
	assert.ElementsMatch(t, CheckOrder, append(slices.Clone(StaticChecks), ExecChecks...))
	for _, id := range StaticChecks {
		assert.NotContains(t, ExecChecks, id)
	}
	assert.ElementsMatch(t, []string{CheckBuild, CheckRegenClean}, ExecChecks)
	assert.Equal(t, CheckOrder, ChecksIn(CheckSetAll))
	assert.Equal(t, CheckOrder, ChecksIn(""))
	assert.Equal(t, []string{CheckRegenClean, CheckBuild}, ChecksIn(CheckSetExec))
	assert.Len(t, ChecksIn(CheckSetStatic), len(StaticChecks))
	assert.Empty(t, ChecksIn("nope"))
	for _, class := range InputClasses {
		assert.Contains(t, gateSets[class], CheckBuild, "the exec job always matters: build binds %s", class)
	}
}
