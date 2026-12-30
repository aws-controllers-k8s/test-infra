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

package issuefinder

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadTeam(t *testing.T) {
	path := filepath.Join(t.TempDir(), "OWNERS_ALIASES")
	require.NoError(t, os.WriteFile(path, []byte(`# comment
aliases:
  core:
    - maintainer
    - Mixed-Case
    - ""
  other:
    - stranger
  empty: []
  # retired:
  #   - former
`), 0o644))
	team, err := LoadTeam(path, "core")
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"maintainer": true, "mixed-case": true}, team)

	for _, alias := range []string{"empty", "retired", "nope"} {
		_, err := LoadTeam(path, alias)
		assert.ErrorContains(t, err, "missing or has no members", alias)
	}
}

func TestLoadTeamErrors(t *testing.T) {
	_, err := LoadTeam(filepath.Join(t.TempDir(), "none"), "core")
	assert.ErrorIs(t, err, os.ErrNotExist)

	bad := filepath.Join(t.TempDir(), "OWNERS_ALIASES")
	require.NoError(t, os.WriteFile(bad, []byte("aliases: [not, a, map]\n"), 0o644))
	_, err = LoadTeam(bad, "core")
	assert.ErrorContains(t, err, "parsing")
}

func TestInTeam(t *testing.T) {
	c := Config{Team: map[string]bool{"mixed-case": true, "": true}}
	assert.True(t, c.inTeam("Mixed-Case"))
	assert.False(t, c.inTeam("stranger"))
	assert.False(t, c.inTeam(""), "an authorless comment never matches")
}
