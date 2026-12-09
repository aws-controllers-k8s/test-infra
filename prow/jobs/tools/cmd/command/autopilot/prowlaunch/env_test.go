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

package prowlaunch

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func envOf(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func TestEnvFrom(t *testing.T) {
	good := map[string]string{
		"PROW_IMAGES_REPO_URI": "registry.example/prow", "TEST_INFRA_ORG": "aws-controllers-k8s", "AWS_REGION": "us-west-2",
		"JOB_SPEC": `{"type":"periodic","job":"autopilot-dispatch","buildid":"1","prowjobid":"x","decoration_config":{"gcs_configuration":{"bucket":"s3://example-prow-logs","path_strategy":"explicit"}}}`,
	}
	e, err := EnvFrom(envOf(good))
	require.NoError(t, err)
	assert.Equal(t, Env{Vars: testVars, Bucket: "s3://example-prow-logs", Region: "us-west-2"}, e)
	for v, want := range map[string]bool{"": false, "false": false, "true": true} {
		m := map[string]string{SDKBumpWriteEnv: v}
		for k, val := range good {
			m[k] = val
		}
		e, err := EnvFrom(envOf(m))
		require.NoError(t, err)
		assert.Equal(t, want, e.Vars.SDKBumpWrite, v)
	}

	for name, edit := range map[string][2]string{
		"no job spec":      {"JOB_SPEC", ""},
		"no decoration":    {"JOB_SPEC", `{"type":"periodic"}`},
		"gcs bucket":       {"JOB_SPEC", `{"decoration_config":{"gcs_configuration":{"bucket":"gs://x"}}}`},
		"no region":        {"AWS_REGION", ""},
		"no images repo":   {"PROW_IMAGES_REPO_URI", ""},
		"unresolved token": {"PROW_IMAGES_REPO_URI", "${PROW_IMAGES_REPO_URI}"},
		"write switch":     {SDKBumpWriteEnv, "yes"},
	} {
		m := map[string]string{}
		for k, v := range good {
			m[k] = v
		}
		m[edit[0]] = edit[1]
		_, err := EnvFrom(envOf(m))
		assert.Error(t, err, name)
	}
}
