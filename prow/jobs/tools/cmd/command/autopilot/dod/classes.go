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

import "slices"

// Change classes. The first six are the ledger's names plus the two
// classes the ledger does not produce yet; breaking-API is only ever an output.
const (
	ClassMechanical  = "mechanical"
	ClassDocsOnly    = "docs-only"
	ClassSDKBump     = "SDK-bump"
	ClassConfigOnly  = "config-only"
	ClassHandWritten = "hand-written-code"
	ClassNewResource = "new-resource"
	ClassBreakingAPI = "breaking-API"
)

// InputClasses are the classes dod can be asked to gate.
var InputClasses = []string{ClassMechanical, ClassDocsOnly, ClassSDKBump, ClassConfigOnly, ClassHandWritten, ClassNewResource}

// classRank orders classes for "at least" (the downgrade rules).
var classRank = map[string]int{
	ClassMechanical: 0, ClassDocsOnly: 0, ClassSDKBump: 1, ClassConfigOnly: 2,
	ClassHandWritten: 3, ClassNewResource: 4, ClassBreakingAPI: 5,
}

func validClass(c string) bool { return slices.Contains(InputClasses, c) }

// atLeast returns the higher-ranked class; "" ranks below everything.
func atLeast(a, b string) string {
	switch {
	case a == "":
		return b
	case b == "":
		return a
	case classRank[b] > classRank[a]:
		return b
	}
	return a
}

// Check IDs, in the order Run runs them and the verdict lists them.
const (
	CheckPathAllowlist = "path-allowlist"
	CheckProvenance    = "provenance"
	CheckRegenClean    = "regen-clean"
	CheckBuild         = "build"
	CheckCRDDiff       = "crd-diff"
	CheckSensitive     = "sensitive-field"
	CheckCodeScan      = "code-scan"
	CheckLeaks         = "leak-inventory"
	CheckSDKPin        = "sdk-pin"
	CheckIgnore        = "ignore-effective"
)

var CheckOrder = []string{
	CheckPathAllowlist, CheckProvenance, CheckRegenClean, CheckBuild, CheckCRDDiff,
	CheckSensitive, CheckCodeScan, CheckLeaks, CheckSDKPin, CheckIgnore,
}

// Check sets: what one dod run does (Options.CheckSet, --checks).
const (
	// CheckSetAll runs every check in one process; the presubmit and
	// sdk-bump's in-process gate use it.
	CheckSetAll = "all"
	// CheckSetStatic runs StaticChecks and writes a verdict that lists
	// ExecChecks as delegated: they were not run here and the verdict does not
	// cover them.
	CheckSetStatic = "static"
	// CheckSetExec runs ExecChecks and writes an unsigned exec result, never a
	// verdict.
	CheckSetExec = "exec"
)

// CheckSets are the values Options.CheckSet takes ("" is CheckSetAll).
var CheckSets = []string{CheckSetAll, CheckSetStatic, CheckSetExec}

// ExecChecks run the PR's code, or tools other than git over the PR's files:
// build runs go build/vet/test (the PR's tests and module graph) and
// regen-clean runs code-generator's make build-controller over the PR's
// generator.yaml, templates and hooks. They are the checks a job that holds
// nothing worth stealing runs.
var ExecChecks = []string{CheckRegenClean, CheckBuild}

// StaticChecks execute nothing from the PR: they read git objects and data.
// Besides git, a static run may run only ack-generate crd-compat-check (a
// pinned code-generator build that parses the PR's CRD YAML, as these checks
// parse git objects) or take that document as a file, and it fetches the SDK
// model as one JSON file (fetchModelFile). It never regenerates, runs go, or
// runs anything from the PR's tree.
var StaticChecks = []string{
	CheckPathAllowlist, CheckProvenance, CheckCRDDiff, CheckSensitive,
	CheckCodeScan, CheckLeaks, CheckSDKPin, CheckIgnore,
}

// ChecksIn returns the checks a check set runs, in CheckOrder.
func ChecksIn(set string) []string {
	var out []string
	for _, id := range CheckOrder {
		if inCheckSet(set, id) {
			out = append(out, id)
		}
	}
	return out
}

func inCheckSet(set, id string) bool {
	switch set {
	case "", CheckSetAll:
		return slices.Contains(CheckOrder, id)
	case CheckSetStatic:
		return slices.Contains(StaticChecks, id)
	case CheckSetExec:
		return slices.Contains(ExecChecks, id)
	}
	return false
}

// LabelSensitivePath is the label for a change to a sensitive path.
const LabelSensitivePath = "autopilot/sensitive-path"

var sdkBumpGates = []string{
	CheckPathAllowlist, CheckProvenance, CheckRegenClean, CheckBuild, CheckCRDDiff,
	CheckSensitive, CheckCodeScan, CheckLeaks, CheckSDKPin,
}

// gateSets are the binding checks per class.
var gateSets = map[string][]string{
	ClassMechanical:  {CheckPathAllowlist, CheckProvenance, CheckBuild, CheckCodeScan, CheckLeaks, CheckSDKPin},
	ClassDocsOnly:    sdkBumpGates,
	ClassSDKBump:     sdkBumpGates,
	ClassConfigOnly:  append(slices.Clone(sdkBumpGates), CheckIgnore),
	ClassHandWritten: append(slices.Clone(sdkBumpGates), CheckIgnore),
	ClassNewResource: append(slices.Clone(sdkBumpGates), CheckIgnore),
}

// notCovered names the gates for a class that dod does not run, so a
// pass is never read as "all gates green". Every class allows ATTRIBUTION.md,
// which dod does not regenerate (verify-attribution).
var notCovered = map[string][]string{
	ClassMechanical:  {"real-aws-e2e", "rescan", "verify-attribution"},
	ClassDocsOnly:    {"verify-attribution"},
	ClassSDKBump:     {"real-aws-e2e", "behavior-probe", "upgrade-probe", "detector-rerun", "aws-resource-leak-check", "verify-attribution"},
	ClassConfigOnly:  {"real-aws-e2e", "behavior-probe", "new-e2e-test", "emulator-e2e", "aws-resource-leak-check", "verify-attribution"},
	ClassHandWritten: {"real-aws-e2e", "behavior-probe", "new-e2e-test", "emulator-e2e", "aws-resource-leak-check", "red-green-proof", "verify-attribution"},
	ClassNewResource: {"real-aws-e2e", "behavior-probe", "plan-schema-hash", "crud-tags-adoption-e2e", "iam-recommended-policy", "aws-resource-leak-check", "verify-attribution"},
}

func binding(class string, provenanceBinds bool, id string) bool {
	if id == CheckProvenance && !provenanceBinds {
		return false
	}
	return slices.Contains(gateSets[class], id)
}

// Decide is decide for callers outside dod (test fixtures that must pass
// Consistent): it sets each check's binding flag and the verdict fields.
func Decide(class string, provenanceBinds bool, checks []Check) Verdict {
	return decide(class, provenanceBinds, checks)
}

// decide applies the class's gate set: the verdict passes only when every
// binding check passes. Reclassification comes from binding checks and only
// ever moves up.
//
// Delegated checks (a static run's ExecChecks) did not run here. They keep
// their binding flag, so a reader sees which of them the class needs, but
// nothing else is taken from them: no reasons, labels or reclassification.
// The rest is decided over the checks that ran. A failing binding check that
// ran makes the verdict fail, which is final; otherwise a verdict with any
// delegated check is pending, never pass, so a consumer that only asks "is it
// pass?" cannot take a static verdict for a full one. CheckSet and Delegated
// follow from the checks.
func decide(class string, provenanceBinds bool, checks []Check) Verdict {
	v := Verdict{Schema: Schema, Verdict: StatusPass, NotCovered: slices.Clone(notCovered[class]),
		CheckSet: CheckSetAll, Delegated: []string{}}
	reclass := ""
	for i := range checks {
		c := &checks[i]
		c.Binding = binding(class, provenanceBinds, c.ID)
		if c.Status == StatusDelegated {
			v.Delegated = append(v.Delegated, c.ID)
			continue
		}
		v.Labels = append(v.Labels, c.Labels...)
		if !c.Binding {
			continue
		}
		if c.Status != StatusPass {
			v.Verdict = StatusFail
			reasons := c.Reasons
			if len(reasons) == 0 {
				reasons = []string{"NO_REASON"}
			}
			for _, r := range reasons {
				v.Reasons = append(v.Reasons, c.ID+":"+r)
			}
		}
		reclass = atLeast(reclass, c.Reclassify)
	}
	if reclass != "" && classRank[reclass] > classRank[class] {
		v.ReclassifyTo = reclass
	}
	if len(v.Delegated) > 0 {
		v.CheckSet = CheckSetStatic
		if v.Verdict == StatusPass {
			v.Verdict = StatusPending
		}
	}
	v.Checks = checks
	return v
}
