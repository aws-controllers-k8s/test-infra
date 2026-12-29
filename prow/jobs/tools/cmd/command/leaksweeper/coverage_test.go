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
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pinnedTypesFile is the output of `aws-nuke resource-types` for the pinned
// release, one top-level type per line. Regenerate it with
// `make leak-sweeper-update-types` when the aws-nuke pin changes.
const pinnedTypesFile = "testdata/resource-types-v3.69.1.txt"

// kindMapFile maps each controller CRD kind to the aws-nuke types that remove
// it: controller, plural, status (C covered, P via parent, A ambiguous,
// G gap, N nothing to delete), comma-separated types.
const kindMapFile = "testdata/kind-map.tsv"

func readKnownTypes(t *testing.T) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(pinnedTypesFile)
	require.NoError(t, err)
	known := ParseResourceTypes(string(raw))
	require.Len(t, known, 611, "v3.69.1 has 611 top-level resource types")
	return known
}

func TestIncludesFileParses(t *testing.T) {
	inc, err := DefaultIncludes()
	require.NoError(t, err)
	assert.NotEmpty(t, inc.Tier1)
	assert.NotEmpty(t, inc.Tier2)
	assert.Equal(t, []string{"DynamoDBTableItem", "S3Object"}, inc.Never)
}

// TestCoverageIncludesAreKnownTypes is the coverage guard: an includes entry
// that the pinned aws-nuke does not know would make every run fail.
func TestCoverageIncludesAreKnownTypes(t *testing.T) {
	inc, err := DefaultIncludes()
	require.NoError(t, err)
	assert.Empty(t, CheckIncludes(inc, readKnownTypes(t)))
}

func TestCoverageGuardFailsOnUnknownType(t *testing.T) {
	inc, err := ParseIncludes("tier1 S3Bucket\ntier1 NotARealType\n")
	require.NoError(t, err)
	problems := CheckIncludes(inc, readKnownTypes(t))
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "NotARealType")
}

func TestCoverageGuardFailsOnMissingChild(t *testing.T) {
	inc, err := ParseIncludes("tier1 EFSFileSystem\n")
	require.NoError(t, err)
	problems := CheckIncludes(inc, readKnownTypes(t))
	require.Len(t, problems, 1)
	assert.Contains(t, problems[0], "EFSMountTarget")
}

func TestParseIncludesErrors(t *testing.T) {
	for _, text := range []string{"tier1", "tier3 S3Bucket", "tier1 A\ntier2 A", "tier1 A B"} {
		_, err := ParseIncludes(text)
		assert.Error(t, err, text)
	}
}

// TestCoverageKindMap is the mapping check: every controller kind the matrix
// marks covered or removed through a parent maps to types that exist and are
// in the includes, every gap says so, and the counts are the reviewed ones.
func TestCoverageKindMap(t *testing.T) {
	known := readKnownTypes(t)
	inc, err := DefaultIncludes()
	require.NoError(t, err)
	raw, err := os.ReadFile(kindMapFile)
	require.NoError(t, err)

	counts := map[string]int{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		f := strings.Split(line, "\t")
		require.Len(t, f, 4, line)
		controller, kind, status, types := f[0], f[1], f[2], f[3]
		counts[status]++
		switch status {
		case "C", "P":
			require.NotEmpty(t, types, "%s/%s is %s but maps to no type", controller, kind, status)
		case "G":
			assert.Empty(t, types, "%s/%s is a gap but maps to %s", controller, kind, types)
		case "A", "N":
		default:
			t.Errorf("%s/%s: unknown status %q", controller, kind, status)
		}
		if types == "" {
			continue
		}
		for _, ty := range strings.Split(types, ",") {
			assert.True(t, known[ty], "%s/%s maps to %s, which aws-nuke does not know", controller, kind, ty)
			if status == "C" || status == "P" {
				assert.True(t, inc.Has(ty, true), "%s/%s maps to %s, which is not in the includes", controller, kind, ty)
			}
		}
	}
	// The counts reviewed against the 80 controllers' CRDs. A change here means
	// the matrix was regenerated and the new kinds need a decision.
	assert.Equal(t, map[string]int{"C": 181, "P": 34, "G": 70, "A": 10, "N": 5}, counts)
}

func TestNeverTypesAreNotInIncludes(t *testing.T) {
	inc, err := DefaultIncludes()
	require.NoError(t, err)
	for _, n := range inc.Never {
		assert.False(t, inc.Has(n, true), n)
	}
}

func TestTier1ExcludesIAM(t *testing.T) {
	inc, err := DefaultIncludes()
	require.NoError(t, err)
	for _, ty := range inc.Tier1 {
		assert.False(t, strings.HasPrefix(ty, "IAM"), "%s: IAM stays dry-run only", ty)
	}
}
