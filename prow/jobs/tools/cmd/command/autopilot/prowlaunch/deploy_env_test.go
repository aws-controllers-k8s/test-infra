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
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dispatcher"
)

// policyText is admission-policy.yaml as written.
func policyText(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(deployDir, "admission-policy.yaml"))
	require.NoError(t, err)
	return string(b)
}

// policyList is the admission policy's list variable name.
func policyList(t *testing.T, s, name string) []string {
	t.Helper()
	m := regexp.MustCompile(`(?s)name: ` + name + `\n\s+expression: "\[([^\]]*)\]"`).FindStringSubmatch(s)
	require.NotNil(t, m, "the policy has a %s variable", name)
	var out []string
	for _, k := range strings.Split(m[1], ",") {
		out = append(out, strings.Trim(strings.TrimSpace(k), "'"))
	}
	sort.Strings(out)
	return out
}

// planJobs are every job Build makes for the Dispatcher, by the policy's
// env list for it, with the job's WORKFLOW_NAME.
func planJobs(t *testing.T) map[string]struct {
	list string
	job  *ProwJob
} {
	t.Helper()
	c := testCatalog(t)
	tc := triageCatalog(t)
	refresh := withArgs(goldenSDKBump, func(a map[string]string) { a["mode"] = ModeRefresh })
	refresh.LaunchID = "autopilot-0123456789abcdef-g1-f0123abcd"
	out := map[string]struct {
		list string
		job  *ProwJob
	}{}
	for name, tc := range map[string]struct {
		cat  *Catalog
		req  dispatcher.LaunchRequest
		list string
	}{
		"add-field": {c, goldenAddField, "agentEnv"}, "add-resource": {c, goldenAddResource, "agentEnv"},
		"sdk-bump": {c, goldenSDKBump, "sdkBumpEnv"}, "sdk-bump refresh": {c, refresh, "sdkBumpEnv"},
		"triage": {tc, goldenTriage, "triageEnv"}, "dod": {c, goldenDod, "dodEnv"},
		"dod-exec": {c, goldenDodExec, "dodExecEnv"},
	} {
		pj, err := tc.cat.Build(testConfig, tc.req)
		require.NoError(t, err, name)
		out[name] = struct {
			list string
			job  *ProwJob
		}{tc.list, pj}
	}
	return out
}

// TestAdmissionPolicyEnvIsBuilds: each job's env list in the policy is
// exactly the names Build gives that job, every value has the policy's
// pinned shape (envPins), and only GITHUB_TOKEN comes from a secret.
func TestAdmissionPolicyEnvIsBuilds(t *testing.T) {
	s := policyText(t)
	pins := map[string]*regexp.Regexp{}
	block := regexp.MustCompile(`(?s)name: envPins\n\s+expression: >-\n(.*?)\n  # `).FindStringSubmatch(s)
	require.NotNil(t, block, "the policy has an envPins variable")
	for _, m := range regexp.MustCompile(`'([A-Z0-9_]+)': '([^']*)'`).FindAllStringSubmatch(block[1], -1) {
		pins[m[1]] = regexp.MustCompile(strings.ReplaceAll(m[2], "${TEST_INFRA_ORG}", testConfig.Org))
	}
	require.NotEmpty(t, pins)
	union := map[string][]string{}
	for name, j := range planJobs(t) {
		var got []string
		for _, e := range j.job.Spec.PodSpec.Containers[0].Env {
			got = append(got, e.Name)
			if e.Name == "GITHUB_TOKEN" {
				assert.NotNil(t, e.ValueFrom, name)
				continue
			}
			assert.Nil(t, e.ValueFrom, "%s: %s", name, e.Name)
			require.Contains(t, pins, e.Name, "%s: %s has no pinned shape", name, e.Name)
			assert.Regexp(t, pins[e.Name], e.Value, "%s: %s", name, e.Name)
		}
		sort.Strings(got)
		assert.Equal(t, got, slices.Compact(slices.Clone(got)), "%s: each name once", name)
		for _, n := range got {
			assert.Contains(t, policyList(t, s, j.list), n, "%s: %s is in %s", name, n, j.list)
			union[j.list] = append(union[j.list], n)
		}
	}
	for list, names := range union {
		slices.Sort(names)
		assert.Equal(t, policyList(t, s, list), slices.Compact(names), "%s: every env name Build gives its jobs, and no other", list)
	}
	assert.Contains(t, s, "variables.container.env.all(e, e.name in variables.jobEnv)")
	assert.Contains(t, s, "variables.container.env.all(e, variables.container.env.exists_one(f, f.name == e.name))")
	assert.Contains(t, s, "variables.container.env.all(e, e.name != 'WORKFLOW_NAME' || e.value == variables.workflowName)")
	for _, w := range []string{"add-field", "add-resource", "sdk-bump", "triage", "dod", "dod-exec"} {
		assert.Contains(t, s, "'"+w+"'", "workflowName names %s", w)
	}
}

// TestAdmissionPolicyArgsAreBuilds: every flag Build can pass as a
// container arg is in argFlags, and every value fits the arg rule's shape.
func TestAdmissionPolicyArgsAreBuilds(t *testing.T) {
	s := policyText(t)
	flags := policyList(t, s, "argFlags")
	value := regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.:/_-]{0,255}$`)
	assert.Contains(t, s, `a.matches('^[A-Za-z0-9][A-Za-z0-9.:/_-]{0,255}$')`)
	for name, j := range planJobs(t) {
		args := j.job.Spec.PodSpec.Containers[0].Args
		require.Zero(t, len(args)%2, name)
		for i := 0; i < len(args); i += 2 {
			assert.Contains(t, flags, args[i], name)
			assert.Regexp(t, value, args[i+1], name)
		}
	}
	// Every arg the Dispatcher may pass to an args workflow (a validator and
	// in its required or optional args) is a flag the policy allows.
	c := triageCatalog(t)
	for _, wf := range []string{"add-field", "add-resource", "triage"} {
		w, ok := c.workflows[wf]
		require.True(t, ok, wf)
		for _, a := range append(slices.Clone(w.RequiredArgs), w.OptionalArgs...) {
			_, generic := validators[a]
			_, own := workflowValidators[wf][a]
			if generic || own {
				assert.Contains(t, flags, "--"+a, "%s passes --%s", wf, a)
			}
		}
	}
}

// TestAdmissionPolicyNamesEveryOtherKey: every property of the ProwJob
// CRD's pod spec, container, container securityContext and decoration config
// that Build never sets is required absent by the policy, and Build sets no
// other key.
func TestAdmissionPolicyNamesEveryOtherKey(t *testing.T) {
	s := policyText(t)
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..", "..", "flux", "prow", "crds", "prowjob_customresourcedefinition.yaml"))
	require.NoError(t, err)
	type props struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									PodSpec          json.RawMessage `json:"pod_spec"`
									DecorationConfig json.RawMessage `json:"decoration_config"`
								} `json:"properties"`
							} `json:"spec"`
						} `json:"properties"`
					} `json:"openAPIV3Schema"`
				} `json:"schema"`
			} `json:"versions"`
		} `json:"spec"`
	}
	var doc any
	require.NoError(t, yaml.Unmarshal(b, &doc))
	js, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(js, &crd))
	require.NotEmpty(t, crd.Spec.Versions)
	sp := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties
	keysOf := func(raw json.RawMessage) map[string]json.RawMessage {
		var p props
		require.NoError(t, json.Unmarshal(raw, &p))
		require.NotEmpty(t, p.Properties)
		return p.Properties
	}
	pod := keysOf(sp.PodSpec)
	var containers struct {
		Items json.RawMessage `json:"items"`
	}
	require.NoError(t, json.Unmarshal(pod["containers"], &containers))
	container := keysOf(containers.Items)
	sections := []struct {
		variable string
		props    map[string]json.RawMessage
		allowed  []string
	}{
		{"variables.pod", pod, []string{"automountServiceAccountToken", "containers", "restartPolicy", "serviceAccountName", "volumes"}},
		{"variables.container", container, []string{"args", "command", "env", "image", "name", "resources", "securityContext", "volumeMounts"}},
		{"variables.container.securityContext", keysOf(container["securityContext"]), []string{"privileged"}},
		{"variables.dc", keysOf(sp.DecorationConfig), []string{"censor_secrets", "censoring_options", "gcs_configuration", "grace_period", "timeout", "utility_images"}},
	}
	for _, sec := range sections {
		for k := range sec.props {
			if slices.Contains(sec.allowed, k) {
				continue
			}
			assert.Contains(t, s, "!has("+sec.variable+"."+k+")", "the policy requires %s.%s absent", sec.variable, k)
		}
	}

	// What Build sets stays inside the allowed keys.
	for name, j := range planJobs(t) {
		raw, err := json.Marshal(j.job.Spec)
		require.NoError(t, err)
		var top map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(raw, &top))
		var podSpec map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(top["pod_spec"], &podSpec))
		for k := range podSpec {
			assert.Contains(t, sections[0].allowed, k, "%s: pod key %s", name, k)
		}
		var containers []map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(podSpec["containers"], &containers))
		require.Len(t, containers, 1, name)
		for k, v := range containers[0] {
			assert.Contains(t, sections[1].allowed, k, "%s: container key %s", name, k)
			if k == "securityContext" {
				assert.JSONEq(t, `{"privileged":true}`, string(v), name)
				assert.Contains(t, []string{"add-field", "add-resource"}, name)
			}
		}
		var dcKeys map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(top["decoration_config"], &dcKeys))
		for k := range dcKeys {
			assert.Contains(t, sections[3].allowed, k, "%s: decoration key %s", name, k)
		}
		dc := j.job.Spec.DecorationConfig
		require.NotNil(t, dc, name)
		assert.True(t, dc.CensorSecrets != nil && *dc.CensorSecrets, name)
	}
	assert.Contains(t, s, "duration(variables.dc.timeout) <= duration('5h')")
	assert.Contains(t, s, "variables.pod.restartPolicy == 'Never'")
}
