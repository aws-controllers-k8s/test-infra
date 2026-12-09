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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/aws-controllers-k8s/test-infra/prow/jobs/tools/cmd/command/autopilot/dispatcher"
)

// deployDir holds the manifests a human applies; these tests read
// them as files and never talk to a cluster.
var deployDir = filepath.Join("..", "..", "..", "..", "..", "..", "autopilot", "deploy")

// repoRoot is the test-infra checkout, relative to this package.
var repoRoot = filepath.Join("..", "..", "..", "..", "..", "..", "..")

func docs(t *testing.T, name string) []map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(deployDir, name))
	require.NoError(t, err)
	dec := yaml.NewDecoder(bytes.NewReader(b))
	var out []map[string]any
	for {
		var m map[string]any
		err := dec.Decode(&m)
		if errors.Is(err, io.EOF) {
			return out
		}
		require.NoError(t, err)
		out = append(out, m)
	}
}

func TestRoleIsProwJobsOnly(t *testing.T) {
	d := docs(t, "rbac.yaml")
	require.Len(t, d, 2)
	role, binding := d[0], d[1]
	assert.Equal(t, "Role", role["kind"], "namespaced, never a ClusterRole")
	assert.Equal(t, "prow", role["metadata"].(map[string]any)["namespace"])
	assert.Equal(t, []any{map[string]any{
		"apiGroups": []any{"prow.k8s.io"},
		"resources": []any{"prowjobs"},
		"verbs":     []any{"create", "get", "list", "patch"},
	}}, role["rules"])

	assert.Equal(t, "RoleBinding", binding["kind"])
	assert.Equal(t, "prow", binding["metadata"].(map[string]any)["namespace"])
	assert.Equal(t, map[string]any{"apiGroup": "rbac.authorization.k8s.io", "kind": "Role", "name": "autopilot-dispatcher"}, binding["roleRef"])
	assert.Equal(t, []any{map[string]any{"kind": "ServiceAccount", "name": "autopilot-dispatcher", "namespace": "test-pods"}}, binding["subjects"])

	sa := docs(t, "serviceaccount.yaml")
	require.Len(t, sa, 2, "the Dispatcher's and autopilot-dod's")
	assert.Equal(t, map[string]any{"name": "autopilot-dispatcher", "namespace": "test-pods",
		"labels": map[string]any{"app.kubernetes.io/part-of": "ack-autopilot"}}, sa[0]["metadata"])
}

func TestAdmissionPolicyCoversTheAllowlist(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(deployDir, "admission-policy.yaml"))
	require.NoError(t, err)
	s := string(b)
	for _, job := range Allowed {
		assert.Contains(t, s, "'"+job+"'", "every allowlisted job has its pod rule")
	}
	assert.Contains(t, s, "system:serviceaccount:test-pods:autopilot-dispatcher")
	m := regexp.MustCompile(`name\.matches\('([^']+)'\)`).FindStringSubmatch(s)
	require.NotNil(t, m, "the policy checks the job name")
	nameRule := regexp.MustCompile(m[1])
	for _, id := range []string{
		"autopilot-0123456789abcdef-g1-r1", "autopilot-0123456789abcdef-g12-f0123abcd",
		"autopilot-0123456789abcdef-g1-t1", "autopilot-0123456789abcdef-g1-t0",
		"autopilot-0123456789abcdef-g1-r0", "periodic-agent-add-field-1", "autopilot-0123456789abcdef-g1-r1x",
		"autopilot-0123456789abcdef-g1-d1", "autopilot-0123456789abcdef-g1-d0",
		"autopilot-0123456789abcdef-g1-x1", "autopilot-0123456789abcdef-g1-x0",
	} {
		assert.Equal(t, launchIDRE.MatchString(id), nameRule.MatchString(id), "the policy's name rule is the launcher's: %s", id)
	}
	tokens := regexp.MustCompile(`\$\{[A-Z_]+\}`).FindAllString(s, -1)
	set := map[string]bool{}
	for _, tok := range tokens {
		set[tok] = true
	}
	var got []string
	for tok := range set {
		got = append(got, tok)
	}
	sort.Strings(got)
	assert.Equal(t, []string{"${PROW_IMAGES_REPO_URI}", "${PROW_LOGS_BUCKET}", "${TEST_INFRA_ORG}"}, got)
	d := docs(t, "admission-policy.yaml")
	require.Len(t, d, 2)
	assert.Equal(t, "Fail", d[0]["spec"].(map[string]any)["failurePolicy"])
	assert.Equal(t, []any{"Deny"}, d[1]["spec"].(map[string]any)["validationActions"])
}

func TestPodIdentityIsNarrow(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(deployDir, "pod-identity.yaml"))
	require.NoError(t, err)
	s := string(b)
	// The one "Resource": "*" is PutMetricData, which has no
	// resource-level permissions: TestPodIdentityMetricsAreScoped.
	assert.Equal(t, 1, strings.Count(s, `"Resource": "*"`))
	assert.NotContains(t, s, `"Action": "*"`)
	assert.NotContains(t, s, "s3:*")
	assert.NotContains(t, s, "secret:ack/prow/*")
	// Exactly the files the launcher reads (Status, Verdict). None of
	// dod-exec's: the gate reads only its ProwJob's state.
	files := map[string][]string{
		"add-field": {"agent-result.json"}, "sdk-bump": {"agent-result.json", "verdict.json"},
		"triage": {"agent-result.json"}, "add-resource": {"agent-result.json"}, "dod": {"verdict.json", "verdict.sig"},
		"dod-exec": nil,
	}
	require.Len(t, files, len(Allowed))
	var dispatcherRole string
	for _, d := range docs(t, "pod-identity.yaml") {
		if d["kind"] == "Role" && d["metadata"].(map[string]any)["name"] == "autopilot-dispatcher-role" {
			dispatcherRole = d["spec"].(map[string]any)["inlinePolicies"].(map[string]any)["RunResults"].(string)
		}
	}
	require.NotEmpty(t, dispatcherRole)
	want := 0
	for wf, job := range Allowed {
		for _, f := range files[wf] {
			assert.Contains(t, s, "/logs/"+job+"/*/artifacts/"+f)
			want++
		}
		if len(files[wf]) == 0 {
			assert.NotContains(t, dispatcherRole, "logs/"+job+"/", "the Dispatcher reads nothing %s wrote", job)
			continue
		}
		assert.Contains(t, s, `"logs/`+job+`/*"`, "ListBucket on the job's prefix, so a missing result is a 404")
	}
	assert.Equal(t, want, strings.Count(s, "/artifacts/"), "no other artifact is readable")
	// ListBucket only under the result prefixes, never the whole bucket.
	assert.Equal(t, 1, strings.Count(s, `"s3:ListBucket"`))
	assert.Contains(t, s, `"s3:prefix": [`)
}

// TestAdmissionPolicyAbortIsOnlyAnAbort: the UPDATE rules pin finalizers and
// ownerReferences, refuse a job that has finished, and pin every status field
// of the ProwJob CRD but the two Abort sets. A new status field in the CRD
// fails here until the policy names it.
func TestAdmissionPolicyAbortIsOnlyAnAbort(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(deployDir, "admission-policy.yaml"))
	require.NoError(t, err)
	s := string(b)
	for _, f := range []string{"finalizers", "ownerReferences"} {
		assert.Contains(t, s, "(has(object.metadata."+f+") ? object.metadata."+f+" : []) ==\n         (has(oldObject.metadata."+f+") ? oldObject.metadata."+f+" : [])")
	}
	assert.Contains(t, s, "!(has(oldObject.status.state) && oldObject.status.state in ['success', 'failure', 'aborted', 'error'])")

	crd, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..", "..", "flux", "prow", "crds", "prowjob_customresourcedefinition.yaml"))
	require.NoError(t, err)
	var doc struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Status struct {
								Properties map[string]any `yaml:"properties"`
							} `yaml:"status"`
						} `yaml:"properties"`
					} `yaml:"openAPIV3Schema"`
				} `yaml:"schema"`
			} `yaml:"versions"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(crd, &doc))
	require.NotEmpty(t, doc.Spec.Versions)
	fields := doc.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Status.Properties
	require.Contains(t, fields, "state")
	for f := range fields {
		if f == "state" || f == "description" {
			continue
		}
		assert.Contains(t, s, "(!has(object.status."+f+") || object.status."+f+" == oldObject.status."+f+")", "status field %s is pinned on abort", f)
	}
}

// TestDodAndTriageServiceAccounts: the dod, dod-exec and triage jobs run as
// their own ServiceAccounts with no API token, and their pods name them. Each
// has a Pod Identity whose S3 grant is write-only on its own logs prefix
// (Prow's uploads use the pod's credentials); triage's adds Bedrock invoke.
// No Role binds any of them.
func TestDodAndTriageServiceAccounts(t *testing.T) {
	sas := map[string]map[string]any{}
	for _, f := range []string{"serviceaccount.yaml", "serviceaccount-build.yaml"} {
		for _, d := range docs(t, f) {
			sas[d["metadata"].(map[string]any)["name"].(string)] = d
		}
	}
	for _, name := range []string{"autopilot-dod", "autopilot-dod-exec", "autopilot-triage"} {
		require.Contains(t, sas, name)
		assert.Equal(t, false, sas[name]["automountServiceAccountToken"], name)
	}
	build := map[string]bool{}
	for _, d := range docs(t, "serviceaccount-build.yaml") {
		build[d["metadata"].(map[string]any)["name"].(string)] = true
	}
	assert.Equal(t, map[string]bool{"autopilot-dod-exec": true, "autopilot-triage": true}, build, "the build cluster's")
	assert.Equal(t, "autopilot-dod", DOD("img", "aws-controllers-k8s").pod.ServiceAccount)
	assert.True(t, DOD("img", "aws-controllers-k8s").pod.NoServiceAccountToken)
	assert.Equal(t, "autopilot-dod-exec", DODExec("img", "aws-controllers-k8s").pod.ServiceAccount)
	assert.True(t, DODExec("img", "aws-controllers-k8s").pod.NoServiceAccountToken)
	assert.Equal(t, "autopilot-triage", triagePod.ServiceAccount)
	assert.True(t, triagePod.NoServiceAccountToken)

	ownLogs := func(job string) string {
		return `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":["s3:PutObject","s3:AbortMultipartUpload"],` +
			`"Resource":"arn:aws:s3:::${STACK_NAME}-prow-logs-${ACCOUNT_ID}/logs/` + job + `/*"}]}`
	}
	compact := func(s string) string { return strings.Join(strings.Fields(s), "") }
	want := map[string]map[string]string{
		"autopilot-dod-role":      {"OwnLogs": ownLogs(Allowed["dod"])},
		"autopilot-dod-exec-role": {"OwnLogs": ownLogs(Allowed["dod-exec"])},
		"autopilot-triage-role":   {"OwnLogs": ownLogs(Allowed["triage"])},
	}
	clusters := map[string]string{} // service account -> clusterName or clusterRef
	roles := map[string]string{}    // role name -> service account
	bound := map[string]string{}
	for _, d := range docs(t, "pod-identity.yaml") {
		spec := d["spec"].(map[string]any)
		switch d["kind"] {
		case "PodIdentityAssociation":
			arn := spec["roleARN"].(string)
			bound[spec["serviceAccount"].(string)] = arn[strings.LastIndex(arn, "}-")+2:]
			if ref, ok := spec["clusterRef"].(map[string]any); ok {
				clusters[spec["serviceAccount"].(string)] = ref["from"].(map[string]any)["name"].(string)
			} else {
				clusters[spec["serviceAccount"].(string)] = spec["clusterName"].(string)
			}
		case "Role":
			name := d["metadata"].(map[string]any)["name"].(string)
			w, ok := want[name]
			if !ok {
				continue
			}
			roles[name] = ""
			policies := spec["inlinePolicies"].(map[string]any)
			for k, v := range policies {
				if k == "BedrockInvoke" && name == "autopilot-triage-role" {
					assert.NotContains(t, v, "s3:")
					assert.NotContains(t, v, "secretsmanager:")
					assert.Contains(t, v, "bedrock:InvokeModel")
					continue
				}
				require.Contains(t, w, k, "%s has only its logs grant", name)
				assert.Equal(t, w[k], compact(v.(string)), name)
			}
			assert.Len(t, policies, len(w)+map[bool]int{true: 1}[name == "autopilot-triage-role"], name)
		}
	}
	assert.Len(t, roles, 3)
	assert.Equal(t, map[string]string{
		"autopilot-dispatcher": "autopilot-dispatcher-role",
		"autopilot-dod":        "autopilot-dod-role",
		"autopilot-dod-exec":   "autopilot-dod-exec-role",
		"autopilot-triage":     "autopilot-triage-role",
	}, bound)
	assert.Equal(t, map[string]string{
		"autopilot-dispatcher": "${STACK_NAME}-cluster",
		"autopilot-dod":        "${STACK_NAME}-cluster",
		"autopilot-dod-exec":   "build-cluster",
		"autopilot-triage":     "build-cluster",
	}, clusters, "the signing job on default, the jobs that run PR code or an LLM on build")
	rbac, err := os.ReadFile(filepath.Join(deployDir, "rbac.yaml"))
	require.NoError(t, err)
	assert.NotContains(t, string(rbac), "name: autopilot-dod\n")
	assert.NotContains(t, string(rbac), "name: autopilot-triage\n")
	assert.NotContains(t, string(rbac), "autopilot-dod-exec")

	policy, err := os.ReadFile(filepath.Join(deployDir, "admission-policy.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(policy), "variables.pod.serviceAccountName == 'autopilot-dod'")
	assert.Contains(t, string(policy), "variables.pod.serviceAccountName == 'autopilot-triage'")
	assert.Contains(t, string(policy), "variables.pod.serviceAccountName == 'autopilot-dod-exec'")
	assert.NotContains(t, string(policy), "'pre-submit-service-account'")
}

// TestPodIdentityMetricsAreScoped: every statement on all resources
// is cloudwatch:PutMetricData limited to namespace ACK/Autopilot.
func TestPodIdentityMetricsAreScoped(t *testing.T) {
	type statement struct {
		Effect    string
		Action    []string
		Resource  any
		Condition map[string]map[string]any
	}
	found := 0
	for _, d := range docs(t, "pod-identity.yaml") {
		spec, _ := d["spec"].(map[string]any)
		policies, _ := spec["inlinePolicies"].(map[string]any)
		for name, doc := range policies {
			var p struct{ Statement []statement }
			require.NoError(t, json.Unmarshal([]byte(doc.(string)), &p), name)
			for _, st := range p.Statement {
				if st.Resource != "*" {
					continue
				}
				found++
				assert.Equal(t, "Allow", st.Effect, name)
				assert.Equal(t, []string{"cloudwatch:PutMetricData"}, st.Action, name)
				assert.Equal(t, map[string]map[string]any{"StringEquals": {"cloudwatch:namespace": "ACK/Autopilot"}}, st.Condition, name)
			}
		}
	}
	assert.Equal(t, 1, found)
}

// TestOnlyTheDispatcherRoleHasMetricsOrSecrets: of the Autopilot roles in
// pod-identity.yaml, autopilot-dispatcher-role alone publishes metrics or
// reads a secret. The job roles (autopilot-dod, autopilot-dod-exec,
// autopilot-triage) do neither: a job that could publish to ACK/Autopilot
// could forge the gate's results, and the exec job, which runs the PR's
// code, holds nothing at all.
func TestOnlyTheDispatcherRoleHasMetricsOrSecrets(t *testing.T) {
	grants := map[string][]string{} // role -> inline policies that publish metrics or read secrets
	for _, d := range docs(t, "pod-identity.yaml") {
		if d["kind"] != "Role" {
			continue
		}
		name := d["metadata"].(map[string]any)["name"].(string)
		grants[name] = nil
		for k, v := range d["spec"].(map[string]any)["inlinePolicies"].(map[string]any) {
			if strings.Contains(v.(string), "cloudwatch:") || strings.Contains(v.(string), "secretsmanager:") {
				grants[name] = append(grants[name], k)
			}
		}
		sort.Strings(grants[name])
	}
	assert.Equal(t, map[string][]string{
		"autopilot-dispatcher-role": {"GitHubToken", "LedgerToken", "Metrics"},
		"autopilot-dod-role":        nil,
		"autopilot-dod-exec-role":   nil,
		"autopilot-triage-role":     nil,
	}, grants)

	// Nor do their pods mount a secret store or the ledger token's class:
	// only the dod job has a secret, its signing key.
	for name, pod := range map[string]podShape{
		"dod": DOD("img", "aws-controllers-k8s").pod, "dod-exec": DODExec("img", "aws-controllers-k8s").pod, "triage": triagePod,
	} {
		assert.Empty(t, pod.SecretsVolume, name)
		assert.Empty(t, pod.SecretProviderClass, name)
		assert.Empty(t, pod.CensorSecret, name)
		if name != "dod" {
			assert.Empty(t, pod.SigningSecret, name)
		}
	}
}

// TestSharedRolesHaveNoAutopilotMetricsGrant: every
// periodic and the sdk-bump pods run as periodic-service-account, so a
// PutMetricData grant on ACK/Autopilot there would let any of them forge
// RunSucceeded. The flux chart's roles have none; only
// autopilot-dispatcher-role does (TestPodIdentityMetricsAreScoped), and the
// periodic sets the namespace only once it runs as autopilot-dispatcher.
func TestSharedRolesHaveNoAutopilotMetricsGrant(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot, "flux", "ack", "charts", "ack-pod-identity-roles", "templates", "prow-iam-roles.yaml"))
	require.NoError(t, err)
	assert.NotContains(t, string(b), "ACK/Autopilot")
	assert.NotContains(t, string(b), "CloudWatchAutopilotMetrics")

	env := regexp.MustCompile(`- name: AUTOPILOT_METRICS_NAMESPACE\n\s+value: "([^"]*)"`)
	sa := regexp.MustCompile(`(?m)^\s+serviceAccountName: (\S+)$`)
	for _, f := range []string{filepath.Join("prow", "jobs", "templates", "periodics", "autopilot-dispatch.tpl"), filepath.Join("prow", "jobs", "jobs.yaml")} {
		b, err := os.ReadFile(filepath.Join(repoRoot, f))
		require.NoError(t, err)
		text := string(b)
		if f == filepath.Join("prow", "jobs", "jobs.yaml") {
			i := strings.Index(text, "- name: autopilot-dispatch\n")
			require.GreaterOrEqual(t, i, 0)
			text = text[i:]
			if j := strings.Index(text[1:], "\n  - name: "); j >= 0 {
				text = text[:j+1]
			}
		}
		m, s := env.FindStringSubmatch(text), sa.FindStringSubmatch(text)
		require.NotNil(t, m, f)
		require.NotNil(t, s, f)
		if s[1] != "autopilot-dispatcher" {
			assert.Empty(t, m[1], "%s: no metrics namespace while the job runs as %s", f, s[1])
		}
	}
}

// secretARNRE finds Secrets Manager ARN patterns once template expressions
// ({{ ... }}, ${...}) are replaced by "*".
var (
	secretARNRE    = regexp.MustCompile(`arn:[^"'\s,\]\[]*:secretsmanager:[^"'\s,\]\[]*`)
	templateExprRE = regexp.MustCompile(`\{\{[^}]*\}\}|\$\{[^}]*\}`)
	// statementRE splits a policy into statements: JSON ("Effect") and HCL
	// (Effect =).
	statementRE = regexp.MustCompile(`"Effect"\s*:|\bEffect\s*=`)
	anyResource = regexp.MustCompile(`"Resource"\s*:\s*"\*"|\bResource\s*=\s*"\*"`)
)

// iamGlob reports whether an IAM resource pattern matches arn: "*" matches
// any run of characters, "/" and ":" included, and "?" any one character.
func iamGlob(pattern, arn string) bool {
	var re strings.Builder
	re.WriteString("^")
	for _, r := range pattern {
		switch r {
		case '*':
			re.WriteString(".*")
		case '?':
			re.WriteString(".")
		default:
			re.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	re.WriteString("$")
	return regexp.MustCompile(re.String()).MatchString(arn)
}

func TestIAMGlob(t *testing.T) {
	arn := "arn:aws:secretsmanager:us-west-2:123456789012:secret:ack-autopilot/ledger-token-AbCdEf"
	for p, want := range map[string]bool{
		"arn:aws:secretsmanager:*:*:secret:ack-autopilot/ledger-token-*":      true,
		"arn:aws:secretsmanager:*:*:secret:ack-autopilot/*":                   true,
		"arn:*:secretsmanager:*:*:secret:*":                                   true,
		"arn:aws:secretsmanager:*:*:secret:ack-autopilot/ledger-token-??????": true,
		"arn:aws:secretsmanager:*:*:secret:ack/prow/*":                        false,
		"arn:aws:secretsmanager:*:*:secret:ack-autopilot/ledger-token-?":      false,
	} {
		assert.Equal(t, want, iamGlob(p, arn), p)
	}
}

// secretGrantsFor lists, under root, every Secrets Manager resource pattern
// that matches arn ("<file>: <pattern>", template expressions as "*") and
// every statement that grants Secrets Manager on "Resource": "*", in the
// IAM policy files (YAML, Helm templates, Terraform, JSON). It also returns
// how many files mention Secrets Manager.
func secretGrantsFor(t *testing.T, root, arn string) ([]string, int) {
	t.Helper()
	var matches []string
	scanned := 0
	require.NoError(t, filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", "testdata", ".terraform":
				return filepath.SkipDir
			}
			return nil
		}
		switch filepath.Ext(path) {
		case ".yaml", ".yml", ".tf", ".json", ".tpl":
		default:
			return nil
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		text := templateExprRE.ReplaceAllString(string(b), "*")
		if !strings.Contains(text, "secretsmanager:") {
			return nil
		}
		scanned++
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		for _, p := range secretARNRE.FindAllString(text, -1) {
			if iamGlob(p, arn) {
				matches = append(matches, rel+": "+p)
			}
		}
		for _, st := range statementRE.Split(text, -1) {
			if strings.Contains(st, `"secretsmanager:`) && anyResource.MatchString(st) {
				matches = append(matches, rel+`: Secrets Manager on "Resource": "*"`)
			}
		}
		return nil
	}))
	return matches, scanned
}

// TestSecretGrantsFor: the scan sees a Helm wildcard, a Terraform one, and
// Secrets Manager on any resource.
func TestSecretGrantsFor(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "roles.yaml"), []byte(`    P: |
      {"Statement": [
        {"Effect": "Allow", "Action": ["secretsmanager:GetSecretValue"],
         "Resource": "arn:aws:secretsmanager:{{ $region }}:{{ $accountId }}:secret:ack-autopilot/*"},
        {"Effect": "Allow", "Action": ["s3:GetObject"], "Resource": "*"},
        {"Effect": "Allow", "Action": ["secretsmanager:GetSecretValue"], "Resource": "*"}
      ]}
`), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "role.tf"), []byte(`
      {
        Effect = "Allow"
        Action = ["secretsmanager:GetSecretValue"]
        Resource = "arn:${local.partition}:secretsmanager:${var.region}:${local.account_id}:secret:ack-*"
      },
`), 0o644))
	got, scanned := secretGrantsFor(t, dir, "arn:aws:secretsmanager:us-west-2:1:secret:ack-autopilot/ledger-token-AbCdEf")
	assert.Equal(t, 2, scanned)
	assert.ElementsMatch(t, []string{
		"roles.yaml: arn:aws:secretsmanager:*:*:secret:ack-autopilot/*",
		`roles.yaml: Secrets Manager on "Resource": "*"`,
		"role.tf: arn:*:secretsmanager:*:*:secret:ack-*",
	}, got)
}

// TestLedgerTokenIsDispatcherOnly: the ledger token has
// its own SecretProviderClass in test-pods, apart from the shared
// prow-secrets one, and its own prefix, ack-autopilot/: no Secrets Manager
// resource pattern in any IAM policy in the repo matches its ARN but
// autopilot-dispatcher-role's LedgerToken statement (prow-periodic-role,
// prow-postsubmit-role and prow-deployment-role read every ack/prow/*
// secret), no statement grants Secrets Manager on "Resource": "*", and only
// the autopilot-dispatch periodic names the class or the secret.
func TestLedgerTokenIsDispatcherOnly(t *testing.T) {
	const object, class, secret = "ack-autopilot/ledger-token", "autopilot-ledger-token", "autopilot-ledger-github-token"
	spc := docs(t, "secret-provider.yaml")
	require.Len(t, spc, 1)
	assert.Equal(t, "SecretProviderClass", spc[0]["kind"])
	meta := spc[0]["metadata"].(map[string]any)
	assert.Equal(t, class, meta["name"])
	assert.Equal(t, "test-pods", meta["namespace"])
	spec := spc[0]["spec"].(map[string]any)
	params := spec["parameters"].(map[string]any)
	assert.Equal(t, "true", params["usePodIdentity"])
	var objects []map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(params["objects"].(string)), &objects))
	assert.Equal(t, []map[string]any{{"objectName": object, "objectType": "secretsmanager", "objectAlias": "token"}}, objects)
	assert.Equal(t, []any{map[string]any{"secretName": secret, "type": "Opaque",
		"data": []any{map[string]any{"objectName": "token", "key": "token"}}}}, spec["secretObjects"])

	// The Dispatcher's role has the one statement that reads it.
	var lt struct{ Statement []map[string]any }
	for _, d := range docs(t, "pod-identity.yaml") {
		if d["kind"] == "Role" && d["metadata"].(map[string]any)["name"] == "autopilot-dispatcher-role" {
			doc := d["spec"].(map[string]any)["inlinePolicies"].(map[string]any)["LedgerToken"].(string)
			require.NoError(t, json.Unmarshal([]byte(doc), &lt))
		}
	}
	require.Len(t, lt.Statement, 1)
	allowed := "arn:aws:secretsmanager:${REGION}:${ACCOUNT_ID}:secret:" + object + "-*"
	assert.Equal(t, map[string]any{"Effect": "Allow", "Action": []any{"secretsmanager:GetSecretValue", "secretsmanager:DescribeSecret"},
		"Resource": allowed}, lt.Statement[0])

	// Every Secrets Manager pattern elsewhere misses its ARN, in any account
	// and region, with Secrets Manager's random suffix.
	arn := "arn:aws:secretsmanager:us-west-2:123456789012:secret:" + object + "-AbCdEf"
	matches, scanned := secretGrantsFor(t, repoRoot, arn)
	assert.GreaterOrEqual(t, scanned, 4, "the chart, pod-identity.yaml, argocd.tf and the capability role")
	assert.Equal(t, []string{"prow/autopilot/deploy/pod-identity.yaml: arn:aws:secretsmanager:*:*:secret:" + object + "-*"}, matches)

	for _, f := range []string{"flux/secrets/secrets-provider.yaml", "flux/ack/charts/ack-pod-identity-roles/templates/prow-iam-roles.yaml"} {
		b, err := os.ReadFile(filepath.Join(repoRoot, f))
		require.NoError(t, err)
		assert.NotContains(t, string(b), "autopilot-ledger", "%s: the shared class and roles never see it", f)
		assert.NotContains(t, string(b), object, f)
	}
	templates := filepath.Join(repoRoot, "prow", "jobs", "templates")
	require.NoError(t, filepath.WalkDir(templates, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if filepath.Base(path) != "autopilot-dispatch.tpl" {
			assert.NotContains(t, string(b), "autopilot-ledger", path)
			assert.NotContains(t, string(b), object, path)
		}
		return nil
	}))
	b, err := os.ReadFile(filepath.Join(templates, "periodics", "autopilot-dispatch.tpl"))
	require.NoError(t, err)
	assert.Contains(t, string(b), "secretProviderClass: "+class)
	assert.Contains(t, string(b), "name: "+secret)
}

// TestNothingDeploysThisDirectory: the manifests are applied by a human, so
// no Argo CD Application may point at them.
func TestNothingDeploysThisDirectory(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "..", "..", "argocd", "applications", "values.yaml"))
	require.NoError(t, err)
	for _, line := range strings.Split(string(b), "\n") {
		if p, ok := strings.CutPrefix(strings.TrimSpace(line), "path:"); ok {
			p = strings.TrimSpace(p)
			assert.False(t, p == "prow" || strings.HasPrefix("prow/autopilot", p) || strings.HasPrefix(p, "prow/autopilot"), p)
		}
	}
}

// TestAdmissionPolicyAllowsWhatBuildMakes: the policy's annotation allowlist
// names every annotation Build puts on either job (Prow copies a job's
// annotations to its pod), and its volume rule names the sdk-bump censor
// secret. A new annotation or volume in Build fails here, not at the first
// live create.
func TestAdmissionPolicyAllowsWhatBuildMakes(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(deployDir, "admission-policy.yaml"))
	require.NoError(t, err)
	s := string(b)
	m := regexp.MustCompile(`(?s)annotationKeys\n\s+expression: "\[([^\]]*)\]"`).FindStringSubmatch(s)
	require.NotNil(t, m, "the policy has an annotationKeys variable")
	allowed := map[string]bool{}
	for _, k := range strings.Split(m[1], ",") {
		allowed[strings.Trim(strings.TrimSpace(k), "'")] = true
	}
	c := testCatalog(t)
	for name, req := range map[string]dispatcher.LaunchRequest{
		"add-field": goldenAddField, "sdk-bump": goldenSDKBump, "add-resource": goldenAddResource, "dod": goldenDod,
		"dod-exec": goldenDodExec,
	} {
		pj, err := c.Build(testConfig, req)
		require.NoError(t, err)
		for k := range pj.Metadata.Annotations {
			assert.True(t, allowed[k], "%s: annotation %s is not in the policy's annotationKeys", name, k)
		}
		for _, v := range pj.Spec.PodSpec.Volumes {
			if v.Secret != nil {
				assert.Contains(t, s, "'"+v.Name+"'", name)
				assert.Contains(t, s, "'"+v.Secret.SecretName+"'", name)
				require.NotNil(t, v.Secret.DefaultMode, name)
				assert.Contains(t, s, fmt.Sprintf("v.secret.defaultMode == %d", *v.Secret.DefaultMode), name)
			}
		}
	}
	assert.True(t, allowed[AnnotationDoNotDisrupt])
	assert.Contains(t, s, "object.metadata.annotations['"+AnnotationDoNotDisrupt+"'] == 'true'")
}

// TestAdmissionPolicyDodEnvIsBuilds: the policy's dod and dod-exec rules list
// exactly the environment variables Build gives each job, and require no
// ServiceAccount token and a service alias for SERVICE.
func TestAdmissionPolicyDodEnvIsBuilds(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(deployDir, "admission-policy.yaml"))
	require.NoError(t, err)
	s := string(b)
	for list, req := range map[string]dispatcher.LaunchRequest{"dodEnv": goldenDod, "dodExecEnv": goldenDodExec} {
		m := regexp.MustCompile(`(?s)name: ` + list + `\n\s+expression: "\[([^\]]*)\]"`).FindStringSubmatch(s)
		require.NotNil(t, m, "the policy has a %s variable", list)
		var allowed []string
		for _, k := range strings.Split(m[1], ",") {
			allowed = append(allowed, strings.Trim(strings.TrimSpace(k), "'"))
		}
		sort.Strings(allowed)
		pj, err := testCatalog(t).Build(testConfig, req)
		require.NoError(t, err)
		var got []string
		for _, e := range pj.Spec.PodSpec.Containers[0].Env {
			got = append(got, e.Name)
		}
		sort.Strings(got)
		assert.Equal(t, got, allowed, "every env name Build gives the %s job, and no other", req.Workflow)
	}
	assert.NotContains(t, policyList(t, s, "dodExecEnv"), "AUTOPILOT_DOD_DELEGATED_REF", "the exec job delegates nothing")
	assert.Contains(t, s, "variables.container.env.all(e, e.name in variables.dodEnv)")
	assert.Contains(t, s, "variables.container.env.all(e, e.name in variables.dodExecEnv)")
	assert.Contains(t, dodRule(t), "e.name == 'AUTOPILOT_DOD_CHECKS' && has(e.value) && e.value == 'static'")
	assert.Contains(t, dodExecRule(t), "e.name == 'AUTOPILOT_DOD_CHECKS' && has(e.value) && e.value == 'exec'")
	assert.Contains(t, s, "has(variables.pod.automountServiceAccountToken) && variables.pod.automountServiceAccountToken == false")
	assert.Contains(t, s, `e.value.matches('^[a-z0-9][a-z0-9-]{0,62}$')`)
}

// dodExecRule is the admission policy's autopilot-dod-exec CREATE rule.
func dodExecRule(t *testing.T) string {
	t.Helper()
	m := regexp.MustCompile(`(?s)request\.operation != 'CREATE' \|\| !variables\.dodExec \|\|(.*?)\n    message:`).FindStringSubmatch(policyText(t))
	require.NotNil(t, m, "the policy has a dod-exec rule")
	return m[1]
}

// TestAdmissionPolicyDodExecHoldsNothing: the exec job, which runs the PR's
// code, is pinned to the build cluster and its own ServiceAccount, with no
// volume, no mount, no env from a secret and no API token, and only the
// exec job's name.
func TestAdmissionPolicyDodExecHoldsNothing(t *testing.T) {
	rule := dodExecRule(t)
	for _, want := range []string{
		"object.spec.cluster == 'build'",
		"variables.pod.serviceAccountName == 'autopilot-dod-exec'",
		"variables.pod.automountServiceAccountToken == false",
		"!has(variables.pod.volumes) && !has(variables.container.volumeMounts)",
		"variables.container.env.all(e, !has(e.valueFrom))",
		"!has(variables.container.securityContext)",
		"variables.container.command == ['/bin/bash', '-c', './scripts/autopilot-dod.sh']",
		"object.metadata.name.matches('-g[0-9]{1,4}-x[1-9][0-9]{0,2}$')",
	} {
		assert.Contains(t, rule, want)
	}
	assert.NotContains(t, rule, "autopilot-dod-signing")
	pj, err := testCatalog(t).Build(testConfig, goldenDodExec)
	require.NoError(t, err)
	assert.Equal(t, "build", pj.Spec.Cluster)
	assert.Empty(t, pj.Spec.PodSpec.Volumes)
	s := policyText(t)
	assert.Contains(t, s, "request.operation != 'CREATE' || variables.dodExec ||\n      !object.metadata.name.matches('-x[0-9]+$')")
	// The static job has no runtime checkout: nothing regenerates there.
	assert.Contains(t, dodRule(t), "object.spec.extra_refs.all(r, r.repo != 'runtime' && r.repo != 'ack-dev-skills')")
}

// dodRule is the admission policy's autopilot-dod CREATE rule.
func dodRule(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(deployDir, "admission-policy.yaml"))
	require.NoError(t, err)
	m := regexp.MustCompile(`(?s)request\.operation != 'CREATE' \|\| !variables\.dod \|\|(.*?)\n    message:`).FindStringSubmatch(string(b))
	require.NotNil(t, m, "the policy has a dod rule")
	return m[1]
}

// TestAdmissionPolicyDodVolumeIsTheSigningKey: the dod job's
// only volume is its verdict signing key exactly as Build makes it (secret
// autopilot-dod-signing-key, mode 0400, no items, owner or other source),
// mounted read-only once at /etc/autopilot-dod-signing; and the general
// volume rule allows that secret for autopilot-dod only.
func TestAdmissionPolicyDodVolumeIsTheSigningKey(t *testing.T) {
	rule := dodRule(t)
	pj, err := testCatalog(t).Build(testConfig, goldenDod)
	require.NoError(t, err)
	require.Len(t, pj.Spec.PodSpec.Volumes, 1)
	v := pj.Spec.PodSpec.Volumes[0]
	vm := pj.Spec.PodSpec.Containers[0].VolumeMounts
	require.Len(t, vm, 1)
	for _, want := range []string{
		"size(variables.pod.volumes) == 1", "size(variables.container.volumeMounts) == 1",
		"variables.pod.volumes[0].name == '" + v.Name + "'",
		"variables.pod.volumes[0].secret.secretName == '" + v.Secret.SecretName + "'",
		"variables.pod.volumes[0].secret.defaultMode == 256",
		"!has(variables.pod.volumes[0].secret.items)", "!has(variables.pod.volumes[0].secret.defaultUser)",
		"variables.container.volumeMounts[0].name == '" + vm[0].Name + "'",
		"variables.container.volumeMounts[0].mountPath == '" + vm[0].MountPath + "'",
		"variables.container.volumeMounts[0].readOnly == true",
		"!has(variables.container.volumeMounts[0].subPath)",
	} {
		assert.Contains(t, rule, want)
	}
	assert.Equal(t, int32(256), *v.Secret.DefaultMode)
	assert.Contains(t, rule, "'autopilot-dod-signing-key'")
	assert.NotContains(t, rule, "!has(variables.pod.volumes) && !has(variables.container.volumeMounts)")
	assert.Contains(t, rule, "!has(variables.container.env) || variables.container.env.all(e, !has(e.valueFrom))", "still no env valueFrom")

	// No other volume source: every source the ProwJob CRD knows but secret.
	root := filepath.Join(deployDir, "..", "..", "..")
	b, err := os.ReadFile(filepath.Join(root, "flux", "prow", "crds", "prowjob_customresourcedefinition.yaml"))
	require.NoError(t, err)
	var crd struct {
		Spec struct {
			Versions []struct {
				Schema struct {
					OpenAPIV3Schema struct {
						Properties struct {
							Spec struct {
								Properties struct {
									PodSpec struct {
										Properties struct {
											Volumes struct {
												Items struct {
													Properties map[string]any `yaml:"properties"`
												} `yaml:"items"`
											} `yaml:"volumes"`
										} `yaml:"properties"`
									} `yaml:"pod_spec"`
								} `yaml:"properties"`
							} `yaml:"spec"`
						} `yaml:"properties"`
					} `yaml:"openAPIV3Schema"`
				} `yaml:"schema"`
			} `yaml:"versions"`
		} `yaml:"spec"`
	}
	require.NoError(t, yaml.Unmarshal(b, &crd))
	require.NotEmpty(t, crd.Spec.Versions)
	sources := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties.Spec.Properties.PodSpec.Properties.Volumes.Items.Properties
	require.Contains(t, sources, "hostPath")
	for src := range sources {
		if src == "name" || src == "secret" {
			continue
		}
		assert.Contains(t, rule, "!has(variables.pod.volumes[0]."+src+")", "the dod volume has no %s source", src)
	}

	pol, err := os.ReadFile(filepath.Join(deployDir, "admission-policy.yaml"))
	require.NoError(t, err)
	assert.Contains(t, string(pol), "(variables.dod && v.name == 'autopilot-dod-signing' && has(v.secret) &&\n         v.secret.secretName == 'autopilot-dod-signing-key' &&\n         has(v.secret.defaultMode) && v.secret.defaultMode == 256)")
}
