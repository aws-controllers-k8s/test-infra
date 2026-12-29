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
	_ "embed"
	"fmt"
	"sort"
	"strings"
)

//go:embed data/includes.txt
var defaultIncludesFile string

// Includes is the set of aws-nuke resource types the sweeper scans.
type Includes struct {
	// Tier1 types are scanned and, in apply mode, removed.
	Tier1 []string
	// Tier2 types are scanned in every mode and never removed.
	Tier2 []string
	// Never types must not appear in any generated includes.
	Never []string
}

// ParseIncludes parses the includes file: `<tier> <Type>` per line, `#` comments.
func ParseIncludes(text string) (Includes, error) {
	var inc Includes
	seen := map[string]string{}
	for i, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if len(f) != 2 {
			return inc, fmt.Errorf("includes line %d: want `<tier> <Type>`, got %q", i+1, line)
		}
		if prev, dup := seen[f[1]]; dup {
			return inc, fmt.Errorf("includes line %d: %s is already listed as %s", i+1, f[1], prev)
		}
		seen[f[1]] = f[0]
		switch f[0] {
		case "tier1":
			inc.Tier1 = append(inc.Tier1, f[1])
		case "tier2":
			inc.Tier2 = append(inc.Tier2, f[1])
		case "never":
			inc.Never = append(inc.Never, f[1])
		default:
			return inc, fmt.Errorf("includes line %d: unknown tier %q", i+1, f[0])
		}
	}
	sort.Strings(inc.Tier1)
	sort.Strings(inc.Tier2)
	sort.Strings(inc.Never)
	return inc, nil
}

// DefaultIncludes returns the includes compiled into the binary.
func DefaultIncludes() (Includes, error) {
	return ParseIncludes(defaultIncludesFile)
}

// Types returns the types to scan: tier 1, plus tier 2 when withTier2 is set.
func (i Includes) Types(withTier2 bool) []string {
	out := append([]string(nil), i.Tier1...)
	if withTier2 {
		out = append(out, i.Tier2...)
	}
	sort.Strings(out)
	return out
}

// Has reports whether t is in the given tiers.
func (i Includes) Has(t string, withTier2 bool) bool {
	for _, x := range i.Types(withTier2) {
		if x == t {
			return true
		}
	}
	return false
}

// ParseResourceTypes parses a list of aws-nuke resource type names, one per line.
func ParseResourceTypes(text string) map[string]bool {
	out := map[string]bool{}
	for _, line := range strings.Split(text, "\n") {
		if f := strings.Fields(line); len(f) > 0 && !strings.HasPrefix(f[0], "#") && f[0] != ">" {
			out[f[0]] = true
		}
	}
	return out
}

// CheckIncludes returns one problem per includes entry that is not a known
// aws-nuke type, per `never` type that is listed as a tier, and per required
// child of an included parent that is missing.
func CheckIncludes(inc Includes, known map[string]bool) []string {
	var problems []string
	for _, t := range append(append([]string(nil), inc.Tier1...), inc.Tier2...) {
		if !known[t] {
			problems = append(problems, fmt.Sprintf("includes lists %s, which aws-nuke does not know", t))
		}
	}
	neverSet := map[string]bool{}
	for _, t := range inc.Never {
		neverSet[t] = true
	}
	for _, t := range inc.Types(true) {
		if neverSet[t] {
			problems = append(problems, fmt.Sprintf("%s is both included and never", t))
		}
	}
	for _, p := range inc.Tier1 {
		for _, c := range requiredChildren[p] {
			if !inc.Has(c, false) {
				problems = append(problems, fmt.Sprintf("%s is removed but its required child %s is not in tier1", p, c))
			}
		}
	}
	return problems
}
