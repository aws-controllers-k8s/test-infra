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

package sdkbump

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestChildEnvDropsSecrets(t *testing.T) {
	got := ChildEnv([]string{
		"PATH=/usr/bin", "HOME=/root", "GITHUB_TOKEN=ghp_x", "GIT_ASKPASS=/tmp/askpass.sh", "GH_TOKEN=y",
		"AWS_SECRET_ACCESS_KEY=z", "GOOGLE_APPLICATION_CREDENTIALS=/k", "GOPATH=/go", "GOFLAGS=-mod=mod",
		"LC_ALL=C", "CGO_ENABLED=0", "JOB_SPEC={}", "GIT_CONFIG_COUNT=1", "malformed",
	})
	assert.Equal(t, []string{"PATH=/usr/bin", "HOME=/root", "GOPATH=/go", "GOFLAGS=-mod=mod", "LC_ALL=C", "CGO_ENABLED=0"}, got)
}
