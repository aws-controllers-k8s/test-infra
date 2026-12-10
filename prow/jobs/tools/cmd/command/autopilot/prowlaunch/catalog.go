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

// Package prowlaunch is the ACK Autopilot Dispatcher's real launcher.
// It builds ProwJobs itself, for an allowlist of workflows, the way
// agent-plugin's pkg/prowjob does (golden-tested against it), creates them in
// the prow namespace with the pod's own ServiceAccount, reads each finished
// run's agent-result.json from the Prow logs bucket, and aborts runs. It opens
// no network listener.
package prowlaunch

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Files the Dispatcher reads from the test-infra checkout it runs in.
const (
	// AgentWorkflowsFile is agent-plugin's workflow file; add-field comes
	// from it, as it does for agent-plugin.
	AgentWorkflowsFile = "prow/agent-workflows/agent-workflows.yaml"
	// JobsImagesFile names the Prow job images; sdk-bump runs in its
	// auto-generate-controllers image, like the sdk-bump periodic.
	JobsImagesFile = "prow/jobs/images_config.yaml"
	// SDKBumpImageKey is the images_config.yaml key of the sdk-bump image.
	SDKBumpImageKey = "auto-generate-controllers"
	// maxFileBytes bounds every file read here.
	maxFileBytes = 1 << 20
)

// Allowed is the allowlist: the only workflows the Dispatcher can start, and
// the Prow job name each runs as. add-field's and triage's names are
// agent-plugin's ("agent-workflow-<workflow>"). sdk-bump is defined in this package, not in
// agent-workflows.yaml, where any /agent comment could start it with ack-bot's
// token.
var Allowed = map[string]string{
	"add-field": "agent-workflow-add-field",
	"sdk-bump":  "autopilot-sdk-bump",
	// Tool-less, holds no GitHub token, writes only its
	// agent-result.json. agent-plugin's name for the workflow.
	"triage": "agent-workflow-triage",
	// The new-resource lane, agent-plugin's add-resource job.
	"add-resource": "agent-workflow-add-resource",
	// The Dispatcher's gate on a PR head is two jobs defined in this
	// package. dod (DOD) runs only the checks that read git objects and
	// signs the verdict; it runs no PR code. dod-exec (DODExec) runs the
	// PR's code (build, regen-clean) on the build cluster, holds nothing,
	// and only its ProwJob's state counts.
	"dod":      "autopilot-dod",
	"dod-exec": "autopilot-dod-exec",
}

// Workflow is one workflow the Dispatcher may start. The yaml fields are the
// ones agent-workflows.yaml has (agent-plugin pkg/prowjob Workflow); the rest
// shape the pod of a workflow defined in code.
type Workflow struct {
	Description            string                  `yaml:"description"`
	Image                  string                  `yaml:"image"`
	Command                []string                `yaml:"command"`
	RequiredArgs           []string                `yaml:"required_args"`
	OptionalArgs           []string                `yaml:"optional_args"`
	Timeout                string                  `yaml:"timeout"`
	Environment            map[string]string       `yaml:"environment"`
	EnvironmentFromSecrets map[string]SecretKeyRef `yaml:"environmentFromSecrets"`
	Resources              *Resources              `yaml:"resources"`
	ExtraRefs              []ExtraRef              `yaml:"extra_refs"`
	E2E                    bool                    `yaml:"e2e"`
	// DispatcherOnly: agent-plugin refuses the workflow (/agent cannot
	// start it). Triage must have it; add-field must not.
	DispatcherOnly bool `yaml:"dispatcher_only"`

	pod podShape
}

type SecretKeyRef struct {
	Name string `yaml:"name"`
	Key  string `yaml:"key"`
}

type Resources struct {
	CPU    string `yaml:"cpu"`
	Memory string `yaml:"memory"`
}

type ExtraRef struct {
	Org       string `yaml:"org"`
	Repo      string `yaml:"repo"`
	BaseRef   string `yaml:"base_ref"`
	PathAlias string `yaml:"path_alias"`
	Env       string `yaml:"env"`
	WorkDir   bool   `yaml:"-"`
}

// podShape is what differs between agent-plugin's pod and a code-defined one.
type podShape struct {
	Cluster, ServiceAccount string
	// The Secrets Store CSI volume: its name, SecretProviderClass and mount.
	SecretsVolume, SecretProviderClass, SecretsMount string
	// ArgEnv passes args as environment variables (arg -> variable) instead
	// of --flags. An arg with no entry is checked but not passed.
	ArgEnv map[string]string
	// GracePeriod is the decoration grace period; zero means agent-plugin's
	// 15 minutes.
	GracePeriod time.Duration
	// DoNotDisrupt annotates the job (and so its pod) with
	// karpenter.sh/do-not-disrupt: "true".
	DoNotDisrupt bool
	// RefreshResources, when set, replaces Resources for a --mode refresh
	// run, which regenerates nothing.
	RefreshResources *Resources
	// CensorSecret, when set, is a Kubernetes secret mounted read-only at
	// /etc/github-censor only so that Prow's sidecar censors its value in the
	// logs (the sidecar censors secret volumes, not a CSI mount).
	CensorSecret string
	// ControllerRef adds <org>/<service>-controller at main as an extra ref
	// (the dod job checks the PR out of it).
	ControllerRef bool
	// NoServiceAccountToken sets automountServiceAccountToken: false: the
	// pod gets no Kubernetes API token (the dod, dod-exec and triage jobs).
	NoServiceAccountToken bool
	// SigningSecret, when set, is a Kubernetes secret mounted read-only at
	// SigningMount with mode 0400 (root only): the key that signs the dod
	// verdict. Only the dod job, which runs no PR code, has it.
	SigningSecret, SigningMount string
}

// agentPod is agent-plugin's pod (pkg/prowjob CreateWorkflowProwJob), which
// is also annotated karpenter.sh/do-not-disrupt.
var agentPod = podShape{
	Cluster: "build", ServiceAccount: "workflow-runner",
	SecretsVolume: "agent-secrets", SecretProviderClass: "agent-secrets", SecretsMount: "/mnt/secrets-store",
	DoNotDisrupt: true,
}

// triagePod is the triage job's pod: on the build cluster like
// agent-plugin's, but as its own ServiceAccount, autopilot-triage, whose Pod
// Identity grants only Bedrock invoke and writes to its own logs prefix
// (prow/autopilot/deploy), with no Kubernetes API token and no secrets volume.
var triagePod = podShape{Cluster: "build", ServiceAccount: "autopilot-triage", NoServiceAccountToken: true, DoNotDisrupt: true}

// Vars resolve the ${TOKEN}s in agent-workflows.yaml and images_config.yaml.
// The agent-workflow-config Helm chart resolves the same two for agent-plugin.
type Vars struct {
	ImagesRepo   string // PROW_IMAGES_REPO_URI
	TestInfraOrg string // TEST_INFRA_ORG
	// SDKBumpWrite is sdk-bump's own write switch
	// (AUTOPILOT_SDK_BUMP_WRITE_ENABLED), not a token.
	SDKBumpWrite bool
}

var (
	imagesRepoRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9.-]*[a-z0-9])?(:[0-9]{1,5})?(/[a-z0-9]([a-z0-9._-]*[a-z0-9])?)+$`)
	orgRE        = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,37}[A-Za-z0-9])?$`)
	tokenRE      = regexp.MustCompile(`\$\{[A-Z_]+\}`)
	tagRE        = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

func (v Vars) validate() error {
	if !imagesRepoRE.MatchString(v.ImagesRepo) {
		return fmt.Errorf("PROW_IMAGES_REPO_URI %q is not an image repository", v.ImagesRepo)
	}
	if !orgRE.MatchString(v.TestInfraOrg) {
		return fmt.Errorf("TEST_INFRA_ORG %q is not a GitHub org", v.TestInfraOrg)
	}
	return nil
}

// resolve replaces the two tokens and fails on any other, as the Helm chart
// does: a literal ${...} would otherwise reach a pod spec.
func (v Vars) resolve(b []byte) ([]byte, error) {
	if err := v.validate(); err != nil {
		return nil, err
	}
	s := strings.ReplaceAll(string(b), "${PROW_IMAGES_REPO_URI}", v.ImagesRepo)
	s = strings.ReplaceAll(s, "${TEST_INFRA_ORG}", v.TestInfraOrg)
	if m := tokenRE.FindString(s); m != "" {
		return nil, fmt.Errorf("unresolved %s", m)
	}
	return []byte(s), nil
}

func readFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxFileBytes {
		return nil, fmt.Errorf("%s is larger than %d bytes", path, maxFileBytes)
	}
	return b, nil
}

// decodeStrict decodes one YAML document and rejects unknown keys, so a new
// agent-workflows.yaml key that shapes the pod cannot be silently dropped.
func decodeStrict(path string, b []byte, v any) error {
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

// LoadAgentWorkflows reads agent-workflows.yaml with its tokens resolved.
func LoadAgentWorkflows(path string, v Vars) (map[string]Workflow, error) {
	b, err := readFile(path)
	if err != nil {
		return nil, err
	}
	if b, err = v.resolve(b); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	var doc struct {
		Workflows map[string]Workflow `yaml:"workflows"`
	}
	if err := decodeStrict(path, b, &doc); err != nil {
		return nil, err
	}
	for name, w := range doc.Workflows {
		w.pod = agentPod
		doc.Workflows[name] = w
	}
	return doc.Workflows, nil
}

// LoadImage reads one image reference from an images_config.yaml.
func LoadImage(path, key string, v Vars) (string, error) {
	b, err := readFile(path)
	if err != nil {
		return "", err
	}
	if b, err = v.resolve(b); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	var doc struct {
		ImageRepo string            `yaml:"image_repo"`
		Images    map[string]string `yaml:"images"`
	}
	if err := decodeStrict(path, b, &doc); err != nil {
		return "", err
	}
	tag, ok := doc.Images[key]
	if !ok || !tagRE.MatchString(tag) {
		return "", fmt.Errorf("%s: no valid image %q", path, key)
	}
	return doc.ImageRepo + ":" + tag, nil
}

// SDKBump is the sdk-bump workflow: the pod of the
// autopilot-sdk-bump-<service> periodic (prow/jobs/templates/periodics/
// autopilot-sdk-bump.tpl) with preset-github-secrets inlined, since presets
// apply only to jobs Prow loads from its config. Its args reach
// scripts/autopilot-sdk-bump.sh as environment variables. write sets
// AUTOPILOT_SDK_BUMP_WRITE: it is the lane's own switch
// (AUTOPILOT_SDK_BUMP_WRITE_ENABLED in autopilot-dispatch.tpl), separate from
// the launcher's and from services:, because the pod holds ack-bot's token
// while it builds untrusted code (SECURITY-REVIEW.md). With it off, bump and
// refresh runs are dry runs: they push nothing and edit no PR.
func SDKBump(image, org string, write bool) Workflow {
	return Workflow{
		Description:  "ACK Autopilot sdk-bump, started by the Dispatcher",
		Image:        image,
		Command:      []string{"/bin/bash", "-c", "./scripts/autopilot-sdk-bump.sh"},
		RequiredArgs: []string{"service", "sdk-to", "work-item", "change-class"},
		OptionalArgs: []string{"mode"},
		Timeout:      "3h",
		Environment: map[string]string{
			"AUTOPILOT_SDK_BUMP_WRITE": strconv.FormatBool(write),
			"AUTOPILOT_ORG":            org,
			// preset-github-secrets (prow/config/templates/config-ConfigMap.yaml).
			"GITHUB_ACTOR":    "ack-bot",
			"GITHUB_EMAIL_ID": "82905295",
			"TEST_INFRA_ORG":  org,
		},
		EnvironmentFromSecrets: map[string]SecretKeyRef{"GITHUB_TOKEN": {Name: "prowjob-github-pat-token", Key: "token"}},
		Resources:              &Resources{CPU: "8", Memory: "8Gi"},
		// main, not the Dispatcher's TEST_INFRA_BRANCH: the launcher is
		// prod-only (Namespace), and the admission policy pins main.
		ExtraRefs: []ExtraRef{{
			Org: org, Repo: "test-infra", BaseRef: "main",
			PathAlias: "github.com/aws-controllers-k8s/test-infra", WorkDir: true,
		}},
		pod: podShape{
			Cluster: "default", ServiceAccount: "periodic-service-account",
			SecretsVolume: "github-token", SecretProviderClass: "prow-secrets", SecretsMount: "/etc/github",
			ArgEnv: map[string]string{"service": "SERVICE", "sdk-to": "SDK_TO", "work-item": "WORK_ITEM", "mode": "AUTOPILOT_SDK_BUMP_MODE"},
			// As the sdk-bump periodic (autopilot-sdk-bump.tpl): a 3h run that
			// Karpenter must not consolidate away, and the PAT censored.
			GracePeriod: 10 * time.Minute, DoNotDisrupt: true, CensorSecret: "prowjob-github-pat-token",
			// A refresh clones the ledger and the controller and builds
			// ack-build-tools only (scripts/autopilot-sdk-bump.sh).
			RefreshResources: &Resources{CPU: "2", Memory: "4Gi"},
		},
	}
}

// The dod job's verdict signing key: the secret, its volume and its mount.
// The secret's data key is "key".
const (
	DodSigningSecret = "autopilot-dod-signing-key"
	DodSigningVolume = "autopilot-dod-signing"
	DodSigningMount  = "/etc/autopilot-dod-signing"
)

// dodArgs are what both gate jobs get: the PR head, from the GitHub API, and
// the item, from the ledger.
var dodArgs = []string{"service", "pr", "head-sha", "base-sha", "pr-author", "work-item", "change-class"}

// dodArgEnv passes dodArgs to scripts/autopilot-dod.sh.
func dodArgEnv(extra map[string]string) map[string]string {
	m := map[string]string{
		"service": "SERVICE", "pr": "AUTOPILOT_DOD_PR", "head-sha": "AUTOPILOT_DOD_HEAD_SHA",
		"base-sha": "AUTOPILOT_DOD_BASE_SHA", "pr-author": "AUTOPILOT_DOD_PR_AUTHOR",
		"work-item": "AUTOPILOT_DOD_WORK_ITEM", "change-class": "AUTOPILOT_DOD_CLASS",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}

// DOD is the signing half of the Dispatcher's gate: scripts/autopilot-dod.sh
// with AUTOPILOT_DOD_CHECKS=static on one PR head, in the
// auto-generate-controllers image.
// It runs no PR code: only the checks that read git objects, ack-generate
// crd-compat-check (built from code-generator main) over the PR's CRD YAML,
// and the SDK model fetched as data. build and regen-clean are delegated to
// the dod-exec job its delegated-ref names (<exec launch id>@<head sha>), so
// its verdict is pending at best and the gate also needs that job's ProwJob
// to succeed. It holds no secret but its verdict signing key (root-only,
// 0400). It runs as its own ServiceAccount, autopilot-dod, whose Pod
// Identity can only write logs/autopilot-dod/* (what Prow's uploads need;
// the presubmits' pre-submit-service-account can write the whole logs
// bucket), with no Kubernetes API token, and writes verdict.json, verdict.sig
// and gate-verdict.txt. The script fetches pull/<pr>/head into the controller
// checkout and refuses any other head than head-sha.
func DOD(image, org string) Workflow {
	return Workflow{
		Description:  "ACK Autopilot ack-dod gate, static checks and the signed verdict, started by the Dispatcher",
		Image:        image,
		Command:      []string{"/bin/bash", "-c", "./scripts/autopilot-dod.sh"},
		RequiredArgs: append(slices.Clone(dodArgs), "delegated-ref"),
		Timeout:      "2h",
		// The org of the controller repo and of the verdict's subject.
		Environment: map[string]string{"TEST_INFRA_ORG": org, "AUTOPILOT_DOD_CHECKS": "static"},
		Resources:   &Resources{CPU: "2", Memory: "4Gi"},
		// code-generator only to build ack-generate for crd-compat-check:
		// nothing regenerates here, so there is no runtime checkout.
		ExtraRefs: []ExtraRef{
			{Org: org, Repo: "code-generator", BaseRef: "main", PathAlias: "github.com/aws-controllers-k8s/code-generator"},
			{Org: org, Repo: "test-infra", BaseRef: "main", PathAlias: "github.com/aws-controllers-k8s/test-infra", WorkDir: true},
		},
		pod: podShape{
			// default, not build: build runs privileged agent and presubmit
			// pods, which could read the signing key's volume from the host
			// (SECURITY-REVIEW.md "Why the dod job runs on the default
			// cluster").
			Cluster: "default", ServiceAccount: "autopilot-dod",
			ArgEnv:      dodArgEnv(map[string]string{"delegated-ref": "AUTOPILOT_DOD_DELEGATED_REF"}),
			GracePeriod: 10 * time.Minute, DoNotDisrupt: true, ControllerRef: true,
			NoServiceAccountToken: true,
			SigningSecret:         DodSigningSecret, SigningMount: DodSigningMount,
		},
	}
}

// DODExec is the untrusted half of the Dispatcher's gate:
// scripts/autopilot-dod.sh with AUTOPILOT_DOD_CHECKS=exec on the same PR head,
// on the build cluster with the other jobs that run PR code. It runs build
// and regen-clean, the PR's code, with every build step as the sandbox uid
// (autopilot-dod-sandbox.sh), and writes an unsigned exec-result.json for
// people; the gate reads only its ProwJob's state, which Prow derives from the
// pod's containers. Before the first sandbox step the script makes Prow's logs
// volume (the marker file), $ARTIFACTS and the code volume it runs from
// unwritable for the sandbox uid, and every sandbox step checks that they
// are. It holds nothing: no signing key, no GitHub token, no secret volume
// and no Kubernetes API token. It runs as its own ServiceAccount,
// autopilot-dod-exec, whose Pod Identity can only write
// logs/autopilot-dod-exec/*.
func DODExec(image, org string) Workflow {
	return Workflow{
		Description:  "ACK Autopilot ack-dod gate, build and regen-clean on the PR's code, started by the Dispatcher",
		Image:        image,
		Command:      []string{"/bin/bash", "-c", "./scripts/autopilot-dod.sh"},
		RequiredArgs: slices.Clone(dodArgs),
		Timeout:      "2h",
		Environment:  map[string]string{"TEST_INFRA_ORG": org, "AUTOPILOT_DOD_CHECKS": "exec"},
		Resources:    &Resources{CPU: "4", Memory: "8Gi"},
		ExtraRefs: []ExtraRef{
			{Org: org, Repo: "code-generator", BaseRef: "main", PathAlias: "github.com/aws-controllers-k8s/code-generator"},
			{Org: org, Repo: "runtime", BaseRef: "main", PathAlias: "github.com/aws-controllers-k8s/runtime"},
			{Org: org, Repo: "test-infra", BaseRef: "main", PathAlias: "github.com/aws-controllers-k8s/test-infra", WorkDir: true},
		},
		pod: podShape{
			Cluster: "build", ServiceAccount: "autopilot-dod-exec",
			ArgEnv:      dodArgEnv(nil),
			GracePeriod: 10 * time.Minute, DoNotDisrupt: true, ControllerRef: true,
			NoServiceAccountToken: true,
		},
	}
}

// Catalog holds the allowlisted workflows, ready to build jobs from.
type Catalog struct {
	workflows map[string]Workflow
}

// NewCatalog takes add-field (required), triage and add-resource (optional)
// from agentWorkflows and adds sdkBump, dod and dodExec. Every other workflow
// in agentWorkflows is ignored: it is not on the allowlist.
func NewCatalog(agentWorkflows map[string]Workflow, sdkBump, dod, dodExec Workflow) (*Catalog, error) {
	af, ok := agentWorkflows["add-field"]
	if !ok {
		return nil, errors.New("agent-workflows.yaml has no add-field workflow")
	}
	if af.DispatcherOnly {
		return nil, errors.New("workflow add-field must not be dispatcher_only: the Dispatcher's runs must match agent-plugin's")
	}
	c := &Catalog{workflows: map[string]Workflow{"add-field": af, "sdk-bump": sdkBump, "dod": dod, "dod-exec": dodExec}}
	// add-resource has add-field's shape (agent-plugin's pod, e2e,
	// the agent token); the admission policy pins it to that shape.
	if ar, ok := agentWorkflows["add-resource"]; ok {
		if ar.DispatcherOnly {
			return nil, errors.New("workflow add-resource must not be dispatcher_only: agent-plugin serves /agent add-resource, and the Dispatcher's runs must match it")
		}
		c.workflows["add-resource"] = ar
	}
	if len(dod.EnvironmentFromSecrets) > 0 || dod.E2E {
		return nil, errors.New("workflow dod must have no environmentFromSecrets or e2e")
	}
	// The exec job runs the PR's code: it must hold nothing at all.
	if len(dodExec.EnvironmentFromSecrets) > 0 || dodExec.E2E || dodExec.pod.SigningSecret != "" || dodExec.pod.SecretsVolume != "" ||
		dodExec.pod.CensorSecret != "" || !dodExec.pod.NoServiceAccountToken || dodExec.pod.Cluster != "build" {
		return nil, errors.New("workflow dod-exec must hold no secret or token and run on the build cluster")
	}
	// Triage comes from agent-workflows.yaml like add-field, when the
	// file has it. It must hold no secret, run no e2e and clone nothing:
	// Build then mounts no secrets volume, and the admission policy denies
	// any other triage pod. It must be dispatcher_only, so that agent-plugin
	// (which mounts agent-secrets on every pod) refuses `/agent triage`. It
	// runs as triagePod, not agent-plugin's pod.
	if tr, ok := agentWorkflows["triage"]; ok {
		if len(tr.EnvironmentFromSecrets) > 0 || tr.E2E || len(tr.ExtraRefs) > 0 {
			return nil, errors.New("workflow triage must have no environmentFromSecrets, e2e or extra_refs")
		}
		if !tr.DispatcherOnly {
			return nil, errors.New("workflow triage must be dispatcher_only")
		}
		tr.pod = triagePod
		c.workflows["triage"] = tr
	}
	for name, w := range c.workflows {
		if err := w.validate(); err != nil {
			return nil, fmt.Errorf("workflow %s: %w", name, err)
		}
	}
	return c, nil
}

func (w Workflow) validate() error {
	switch {
	case w.Image == "":
		return errors.New("image is empty")
	case len(w.Command) == 0:
		return errors.New("command is empty")
	case w.pod.ServiceAccount == "":
		return errors.New("no pod shape")
	}
	if _, err := w.timeout(); err != nil {
		return err
	}
	return nil
}

func (w Workflow) timeout() (time.Duration, error) {
	d, err := time.ParseDuration(w.Timeout)
	if err != nil || d <= 0 {
		return 0, fmt.Errorf("timeout %q is not a positive duration", w.Timeout)
	}
	return d, nil
}

// FromCheckout builds the catalog from a test-infra checkout.
func FromCheckout(root string, v Vars) (*Catalog, error) {
	aw, err := LoadAgentWorkflows(filepath.Join(root, AgentWorkflowsFile), v)
	if err != nil {
		return nil, err
	}
	image, err := LoadImage(filepath.Join(root, JobsImagesFile), SDKBumpImageKey, v)
	if err != nil {
		return nil, err
	}
	return NewCatalog(aw, SDKBump(image, v.TestInfraOrg, v.SDKBumpWrite), DOD(image, v.TestInfraOrg), DODExec(image, v.TestInfraOrg))
}
