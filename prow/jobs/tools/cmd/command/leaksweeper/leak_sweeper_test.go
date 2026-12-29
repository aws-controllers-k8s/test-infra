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
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValidateOptions(t *testing.T) {
	valid := func() {
		optMode, optBlocklist, optBlocklistParams, optBypassAlias = "dry-run", []string{"111111111111"}, nil, nil
		optProwURL, optArtifactsDir, optMaxRemove, optDiscovery = "https://prow.example.com", "/tmp/a", 0, false
	}
	tests := []struct {
		name string
		edit func()
		want string
	}{
		{"valid dry-run", func() {}, ""},
		{"unknown mode", func() { optMode = "yolo" }, "--mode must be"},
		{"no blocklist", func() { optBlocklist = nil }, "--blocklist-account or --blocklist-ssm-param is required"},
		{"blocklist from ssm only", func() { optBlocklist, optBlocklistParams = nil, []string{"/p"} }, ""},
		{"bad blocklist ID", func() { optBlocklist = []string{"abc"} }, "12-digit"},
		{"bad bypass ID", func() { optBypassAlias = []string{"abc"} }, "12-digit"},
		{"no prow url, so no guard", func() { optProwURL = "" }, "guard cannot be skipped"},
		{"no artifacts dir", func() { optArtifactsDir = "" }, "--artifacts-dir"},
		{"apply without a cap", func() { optMode = "apply" }, "--max-remove-per-account must be positive"},
		{"apply with a cap", func() { optMode, optMaxRemove = "apply", 5 }, ""},
		{"discovery with apply", func() { optMode, optMaxRemove, optDiscovery = "apply", 5, true }, "dry-run only"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			valid()
			tt.edit()
			_, err := validateOptions()
			if tt.want == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, tt.want)
		})
	}
}
