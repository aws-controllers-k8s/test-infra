# ACK Autopilot Dispatcher: builder-security review checklist

The real launcher lets the `autopilot-dispatch` periodic create ProwJobs. This
is the checklist the builder-security review signs off before it goes live
(owner decisions 2026-11-13 and 2026-11-16). Until every
box in "Going live" is ticked, `AUTOPILOT_LAUNCHER_ENABLED` stays `"false"` in
`prow/jobs/templates/periodics/autopilot-dispatch.tpl`, `policy/autopilot.yaml`
says `launcher: shadow`, and nothing in this directory is applied.

Nothing in this directory is deployed by Argo CD or Flux
(`argocd/applications/values.yaml` has no path under `prow/autopilot`;
`prowlaunch.TestNothingDeploysThisDirectory` checks it). A human applies it.

## What changes

| Before | After (live) |
|---|---|
| The Dispatcher logs the runs it would start (shadow launcher) | It creates ProwJobs in `prow`: `agent-workflow-add-field` (config-only lane, at most 2 at once), `autopilot-sdk-bump` (SDK-bump lane and `--mode refresh`), `agent-workflow-triage` (triage lane), `agent-workflow-add-resource` (new-resource lane, at most 1 at once and 1 a day) and its own gate on a PR head, two jobs: `autopilot-dod` (static checks, signed verdict, default cluster) and `autopilot-dod-exec` (build and regen-clean on the PR's code, build cluster) |
| Runs as `periodic-service-account` | Runs as `autopilot-dispatcher` (test-pods) with the Role in `rbac.yaml` and the AWS role in `pod-identity.yaml` |
| No cluster API calls | `create`, `get`, `list`, `patch` on `prowjobs` in `prow` |
| No result reads | One S3 GET per finished run: `logs/<job>/<build id>/artifacts/agent-result.json`, at most 64 KiB; and, for GATING, `verdict.json` of a finished `autopilot-sdk-bump` or `autopilot-dod` job, at most 1 MiB, and the `autopilot-dod` job's `verdict.sig`, at most 1 KiB; nothing of `autopilot-dod-exec`, whose ProwJob state alone counts; `s3:ListBucket` only under the five reading jobs' `logs/<job>/` prefixes, so a missing result is a 404 and a 403 is an error (a wrong role or bucket never reads as "the run wrote nothing") |
| No PR reads or writes | Reads, with `GITHUB_TOKEN`, only the PRs the ledger's `links.pr` names (pull, commits, reviews, commit tree, compare) and each queued repo's open PRs (runtime-release back-off). Its writes, marking a gated draft ready for review and turning a PR it marked ready back into a draft while a new head re-gates, need `AUTOPILOT_PR_WRITE=true` and a separate `AUTOPILOT_PR_GITHUB_TOKEN`; both are off/absent in the periodic |
| No other ProwJob reads | `list` of agent-plugin's `address-feedback` jobs for one PR (label selector), to wait while one runs and to see one finish without a push (FEEDBACK back to HUMAN_REVIEW, `FEEDBACK_NO_PUSH`); read only, never adopted, aborted or reconciled |
| No metrics | One `cloudwatch:PutMetricData` per job, from the script's exit trap, in namespace `ACK/Autopilot` only ("Metrics" below), only when `AUTOPILOT_METRICS_NAMESPACE` is set in `autopilot-dispatch.tpl`. It is empty until the go-live step that switches the Dispatcher to `autopilot-dispatcher`: `periodic-service-account`'s role, which every periodic and the sdk-bump pods share, has no CloudWatch grant, so no other job can write these metrics |

No listener is opened anywhere: the Dispatcher is a client of the Kubernetes
API (pod ServiceAccount token, cluster CA, no proxy), of S3 and of CloudWatch
(SigV4 with the pod's Pod Identity credentials). There is no new endpoint, port, Service or
Ingress, and no new public storage.

## Identities and credentials

| Credential | Where it lives | Who can read it | Lifetime |
|---|---|---|---|
| `autopilot-dispatcher` ServiceAccount token | projected into every container of the Dispatcher pod (test container, clonerefs, initupload, sidecar) | code running in that pod | bound token, rotated by the kubelet (about 1 h); the client re-reads it on every request |
| Pod Identity credentials of `<stack>-autopilot-dispatcher-role` | EKS Pod Identity agent, per pod | code running in that pod | short-lived STS credentials; can read the ack-bot token and the ledger token, read the run result files, write `logs/autopilot-dispatch/*`, and `cloudwatch:PutMetricData` in namespace `ACK/Autopilot` only. PutMetricData has no resource-level permissions, so that statement is `"Resource": "*"` scoped by the `cloudwatch:namespace` condition; the worst a stolen credential does with it is write misleading Autopilot metrics (false or silenced alarms), nothing else |
| ack-bot PAT (`ack/prow/github-pat-token`) | `prow-secrets` CSI mount, as today through `preset-github-secrets` | code running in that pod | long-lived; a dry run reads issues and PRs with it, and write mode never uses it |
| Ledger token (`ack-autopilot/ledger-token`): for now a classic PAT of `ack-bot` (scope `repo`), separate from the shared ack-bot token. ack-bot is an outside collaborator with Write on ack-private, and an outside collaborator's fine-grained PAT cannot reach org repos, so this token reaches every repo ack-bot can. It is replaced, under the same secret name, by a classic `repo` PAT of the dedicated GitHub user `ack-autopilot`, whose only access is Write on ack-private. No token reads org teams: whose `/autopilot` commands count comes from `core-ack-team` in `OWNERS_ALIASES` | `autopilot-ledger-token` SecretProviderClass (`secret-provider.yaml`, test-pods, the Dispatcher's alone, not `prow-secrets`), synced to the secret `autopilot-ledger-github-token` (key `token`) while the Dispatcher pod mounts it; `AUTOPILOT_LEDGER_TOKEN` in `autopilot-dispatch.tpl`. Only `autopilot-dispatcher-role` may read it (`pod-identity.yaml` `LedgerToken`). It is outside `ack/prow/` on purpose: `prow-periodic-role`, `prow-postsubmit-role` and `prow-deployment-role` (`prow-iam-roles.yaml`) and the Argo CD capability role (`bootstrap/argocd.tf`) can read every `ack/prow/*` secret, so under that prefix every periodic, postsubmit and deployment pod could read it. `prowlaunch.TestLedgerTokenIsDispatcherOnly` checks that no other Secrets Manager resource pattern in the repo matches its ARN | code running in that pod; while it runs, the synced secret is readable by any pod spec in test-pods that names it (job specs come from test-infra `main`; the admission policy denies it in every job the Dispatcher creates) | 90 days, rotated by hand (runbook below) |

`ack-agent` (the fork account whose token the LLM agent pods hold) must never
get access to ack-private: an agent could then rewrite the ledger or the
policy. Only the ledger token's user (ack-bot for now, then `ack-autopilot`)
writes ack-private `main`. While that is ack-bot, every ack-bot token with
`repo` scope can too, including the shared one other jobs hold; moving to
`ack-autopilot` removes that.

Code in the Dispatcher pod is test-infra `main`, built in the pod at every tick
(`go build -mod=mod`): whoever can merge to test-infra `main`, or publish a Go
module version that test-infra resolves, controls these credentials. That is
the same trust as every other test-infra periodic. Keep the dependency set
small: the launcher uses no client-go, no sigs.k8s.io/prow and no new AWS SDK
module (only the core module's SigV4 signer and `config`, already required).

## What the token can do

RBAC (`rbac.yaml`): `create`, `get`, `list`, `patch` on `prowjobs` in `prow`.
No `update`, `delete`, `deletecollection`, `watch`; nothing else in any
namespace; no ClusterRole.

- **Why `patch`.** Abort sets `status.state=aborted` (Prow's plank then deletes
  the pod: `syncAbortedJob`, sigs.k8s.io/prow v20260908 `pkg/plank/reconciler.go`).
  The ProwJob CRD has `subresources: {}` (no status subresource,
  `flux/prow/crds/prowjob_customresourcedefinition.yaml`), so this is a patch
  of the object. The 2026-11-13 decision listed `create/get/list/watch`; the launcher
  replaces `watch` (never used: each tick polls) with `patch`.
- **What RBAC cannot stop.** A ProwJob is a pod spec Prow runs with its own
  identity. With `create` alone, the token could start any image, as any
  ServiceAccount, with any secret in `test-pods` (including the ack-bot PAT and
  the postsubmit role's ECR publish rights), or privileged pods on the build
  cluster. With `patch` it could rewrite any job's spec. agent-plugin's
  ClusterRole has the same reach today (`create/get/list/watch/update/patch`
  on `prowjobs`, cluster-wide).
- **What closes it: `admission-policy.yaml`.** A ValidatingAdmissionPolicy that
  matches only this ServiceAccount's requests (`failurePolicy: Fail`,
  `Deny`). CREATE: only the six allowlisted job names, named by a launch id,
  labelled `ack-autopilot/managed-by=autopilot-dispatcher`; for each, exactly
  the cluster, ServiceAccount, image repository and tag prefix, command,
  secret, SecretProviderClass and volumes `prowlaunch.Build` makes; no
  `spec.namespace`, `refs`, init or ephemeral containers, host namespaces,
  `envFrom`, credential secrets in the decoration config, or other utility
  images; extra_refs only `main` of four org repos; only the annotations
  `Build` sets (Prow copies a job's annotations to its pod, so no AppArmor,
  seccomp or other pod annotation), with `karpenter.sh/do-not-disrupt` only as
  `"true"` (every job it makes carries it: API-made jobs miss Prow's
  `default_decoration_configs`, and agent-plugin's generator sets it too);
  `agent-workflow-triage` only with no volume, no secret in its environment,
  no extra ref and no security context, and named by a triage launch id
  (`-t<n>`, which no other job may carry); `autopilot-dod-exec` only on the
  build cluster as `autopilot-dod-exec`, with no volume, no secret, no API
  token, `AUTOPILOT_DOD_CHECKS=exec` and no delegated ref, named by an exec
  launch id (`-x<n>`, which no other job may carry); `autopilot-dod` only
  with `AUTOPILOT_DOD_CHECKS=static`, a delegated ref and no `runtime`
  checkout.
  For every job: only the environment variable names `Build` gives that job
  (`agentEnv`, `sdkBumpEnv`, `triageEnv`, `dodEnv`, `dodExecEnv`),
  each once, each value of a pinned shape (`envPins`: the organisation is the
  Dispatcher's, `ISSUE_NUMBER` `0`, `ISSUE_AUTHOR` `ack-autopilot`, the
  clonerefs paths exact, `AUTOPILOT_SDK_BUMP_WRITE` `true`/`false`, the
  mode `bump`/`refresh`, ids and SHAs by regex), `WORKFLOW_NAME` the job's
  own, and only `GITHUB_TOKEN` from a secret; container args only as
  `--<flag> <value>` pairs of the flags `Build` passes, with plain values; on
  the pod, its container and the decoration only the keys `Build` sets
  (every other CRD property is required absent: no `tolerations`,
  `nodeSelector`, `hostAliases`, `dnsConfig`, `workingDir`, probes, ...),
  `restartPolicy: Never`, a `securityContext` only `{privileged: true}` and
  only on add-field and add-resource, `censor_secrets: true`, a timeout of at
  most 5 h and a grace period of at most 15 min.
  `prowlaunch.TestAdmissionPolicyEnvIsBuilds`, `TestAdmissionPolicyArgsAreBuilds`
  and `TestAdmissionPolicyNamesEveryOtherKey` check these against `Build` and
  the CRD.
  UPDATE: only an abort of a running job it made (spec, labels, annotations, finalizers, ownerReferences
  and every status field but `state` and `description` unchanged; old state
  not `success`/`failure`/`aborted`/`error`; new state `aborted`).
  `prowlaunch.TestAdmissionPolicyAbortIsOnlyAnAbort` checks the status fields
  against the CRD.
  `prowlaunch.TestAdmissionPolicyAllowsWhatBuildMakes` fails when `Build`
  gains an annotation or secret volume the policy does not name.
- **Residual with the policy applied.** The token can start the six workflows
  for any args of the right shape (service, resource, field), so a stolen
  token can start up to "add-field on any controller" runs (5 h, e2e pod,
  ack-agent fork PAT), add-resource runs, sdk-bump runs (ack-bot token, and
  `AUTOPILOT_SDK_BUMP_WRITE=true` whatever the Dispatcher's switch says: the
  policy pins its shape, not its value), triage runs (30 min, no token, one
  Bedrock call each) and dod and dod-exec jobs. It can abort only the Dispatcher's own
  jobs, and read their state. Left free: the container's `resources` and
  `volumeMounts` inside what the volume rule allows, the args' order, and
  the values the shapes allow. The CEL runs only where the policy is
  applied; CI checks the policy's text against `Build` and the CRD, not its
  evaluation (the kind run below does that).

## sdk-bump holds ack-bot's token while it builds untrusted code

An sdk-bump pod has the shared ack-bot PAT (`GITHUB_TOKEN`, and the
`prow-secrets` CSI mount at `/etc/github`) and runs code nobody reviewed for
this run: `go get` of the new SDK and its dependencies, `make build-controller`
at the controller's pinned code-generator revision (its scripts, `go install`s),
`go mod tidy`, attribution-gen, crd-compat-check, and the controller's
`go test ./...` in the dod build check. Its pod runs as
`periodic-service-account`, whose AWS role can read every `ack/prow/*` secret
and write the whole logs bucket.

The sdk-bump push guard (only `autopilot/<svc>/sdk-bump`, always a draft PR)
limits what the **binary** pushes. It is not a limit on the token: anything
that ran as the same user could read the token and use it with all of
ack-bot's rights. So (#1235):
- the script moves `GITHUB_TOKEN` to a root-only 0600 file in a 0700 directory
  and unsets it before the first build; the binary reads the file, keeps the
  token out of every child's environment (`sdkbump.ChildEnv`) and gives it
  only to the GitHub API client and to `git push` (as an extra header in that
  one command's environment). git runs with hooks, fsmonitor and the global
  config off, and a build step that replaces the checkout's `.git` or its
  config stops the run (`CHECKOUT_TAMPERED`);
- every build step runs as the build sandbox
  (`scripts/autopilot-dod-sandbox.sh`, `--build-sandbox`): installing
  attribution-gen, building crd-compat's ack-generate, regeneration (`go get`,
  `make build-controller` twice, `go mod tidy`, attribution-gen),
  crd-compat-check, and the in-process gate's regen-clean and build check. It
  runs as uid/gid 65532 with no groups, no new privileges, a clean
  environment (the step's variables are on its command line; none is a
  secret), and every process of the uid is killed after each step. The root
  process opens to the sandbox's group only what a step writes (the
  controller checkout below its top directory, never `.git`;
  code-generator's `bin/`; the cache) and lets it read the code-generator and
  runtime worktrees. The sandbox uid cannot read the token file, the
  `/etc/github-censor` secret volume (0400), or a root process's environment
  (`/proc/<pid>/environ`). A step the sandbox cannot run is
  `REGEN_ENV_FAILED` (backed off); nothing then runs unsandboxed. A bump
  with `--write` without `--build-sandbox` is refused (`INVALID_INPUT`);
- sdk-bump's own verdict is advice only: the Dispatcher gates every bump PR
  with its own dod gate (below).

Residual until the "Going live" sdk-bump items are done: the `prow-secrets`
CSI mount at `/etc/github` is mounted with the driver's default file mode,
which the sandbox uid may be able to read; and the token is ack-bot's PAT,
with all its rights, held by a pod whose ServiceAccount reads every
`ack/prow/*` secret.

So sdk-bump has its own write switch, `AUTOPILOT_SDK_BUMP_WRITE_ENABLED` in
`autopilot-dispatch.tpl` (`"false"`): the launcher passes it to every sdk-bump
job as `AUTOPILOT_SDK_BUMP_WRITE`. While it is `"false"`, bump and refresh runs
are dry runs (no push, no PR edit) even with the launcher on and the service
listed. The sdk-bump lane stays off (no service listed, the switch
`"false"`) until the sdk-bump items in "Going live" are done. The periodic
added in #1232 has the same exposure in its dry runs (it holds the token
too); it never writes.

## What the Dispatcher can launch (code-side controls)

- **Allowlist** (`prowlaunch.Allowed`): `add-field` -> `agent-workflow-add-field`
  (from `prow/agent-workflows/agent-workflows.yaml`, the same entry agent-plugin
  uses) and `sdk-bump` -> `autopilot-sdk-bump` (defined in code, kept out of
  `agent-workflows.yaml` so no `/agent` comment can start it with ack-bot's
  token), `triage` -> `agent-workflow-triage` (from `agent-workflows.yaml`),
  `add-resource` -> `agent-workflow-add-resource` (from
  `agent-workflows.yaml`, add-field's pod shape: the admission policy's
  `agentJob` rules), and the gate's two jobs, both defined in code:
  `dod` -> `autopilot-dod` (no secret but its verdict signing key, no other
  volume, no privilege, its own `autopilot-dod` ServiceAccount on the default
  cluster with a Pod Identity that can only write `logs/autopilot-dod/*`, no
  RBAC, no API token; code-generator, test-infra and the controller at `main`
  as extra refs) and `dod-exec` -> `autopilot-dod-exec` (no secret, no volume,
  no privilege, its own `autopilot-dod-exec` ServiceAccount on the build
  cluster with a Pod Identity that can only write `logs/autopilot-dod-exec/*`,
  no RBAC, no API token; code-generator, runtime, test-infra and the
  controller at `main`). `address-feedback` is refused.
- **Why a separate gate**: the authoring pod
  (add-field, add-resource) runs an LLM with a GitHub token and can write any
  file in its artifacts, including a passing `verdict.json` for its real head
  tree. The Dispatcher therefore never reads a
  `verdict.json` from an agent job (`Launcher.Verdict` refuses any workflow but
  `sdk-bump` and `dod`), and gates agent PRs with its own jobs. It gates
  sdk-bump PRs with its own jobs too: sdk-bump's pod runs no
  LLM, but it builds code nobody reviewed for this run, so its in-process
  verdict is advice only. Bound to the PR body's `Gate-Verdict` trailer and
  checked against the head with `dod.VerifyWith` (tree and ancestry through
  the GitHub API), a failing one stops the PR (retry, reclassify or
  escalate) and a passing one only launches the dod gate on the head
  (`GATE_SDK_BUMP_ADVISORY`). sdk-bump never marks a PR ready itself;
  only the Dispatcher's own gate for the head leads to PR_READY. Cost: one
  gate (two jobs) per bump PR head.
- **Why the gate is two jobs** (owner decision 2026-12-09): the signing key
  and the PR's code never share a pod or a cluster. For one head the
  Dispatcher launches both together, `d<n>` and `x<n>` of the same gate
  (adopted by request digest like any launch):
  - `autopilot-dod-exec` (build cluster, untrusted) runs `dod --checks exec`:
    `build` (go build, vet, test, mod tidy) and `regen-clean` (code-generator's
    `make build-controller` over the PR's `generator.yaml`, templates and
    hooks). It holds nothing: no signing key, no GitHub token, no secret or
    volume, no API token, and a role that can only write its own logs prefix.
    It keeps the build sandbox as defence in depth: every build step runs
    through `scripts/autopilot-dod-sandbox.sh` (`--build-sandbox`) as uid/gid
    65532 (`setpriv --clear-groups --no-new-privs`), with a clean environment
    and its own HOME, Go caches and TMPDIR, and every process of that uid is
    killed (by real uid from `/proc/<pid>/status`; the image has no procps)
    after each step; a survivor fails the step. The gate trusts this job's
    ProwJob state, which Prow derives from the pod's containers: the test
    container exits with the script's code, and the sidecar reports the
    exit code it reads from `/logs/marker-file.txt`. Prow's `/logs` (marker
    file, process log, `$ARTIFACTS`) and `/home/prow/go` (the code volume
    the script and the sandbox script run from) are 0777 emptyDirs, so
    before the first sandbox step the script, as root, makes `$ARTIFACTS`,
    `/logs`, `/tools`, `/home/prow/go` and every directory from there down
    to `scripts/` root-owned 0755 (a symlink or another owner fails the
    job). The sandbox uid can then neither write a marker file nor rename
    `/logs/artifacts` or the checkout away. Every sandbox step, the build
    check's probe first, checks as uid 65532 that it cannot write any of
    them, the two scripts, `/tmp/ack-build-tools` or the code-generator and
    runtime checkouts (`AUTOPILOT_DOD_SANDBOX_PROTECT`); one it can write
    fails the build check with `BUILD_SANDBOX_FAILED`. A
    `/logs/marker-file.txt` that exists before the script ends was not
    written by Prow's entrypoint, and the job fails. `exec-result.json` is
    written by root into a private `mktemp -d` directory and copied into
    `$ARTIFACTS` by exclusive create (an existing file or symlink there is
    never written through). That file is unsigned and for people only: the
    gate never reads it. The script's body is one function called on its
    last line, so a rewrite of the file during the run has no effect.
    regen-clean's `make build-controller` runs as root, outside the
    sandbox, with `CGO_ENABLED=0` and `GOTOOLCHAIN=local`.
  - `autopilot-dod` (default cluster, trusted) runs `dod --checks static`:
    only the checks that read git objects (path-allowlist, provenance,
    crd-diff, sensitive-field, code-scan, leak-inventory, sdk-pin,
    ignore-effective), `ack-generate crd-compat-check` built from
    code-generator `main` (not the PR) over the PR's CRD YAML in a scratch
    clone, and the head pin's SDK model fetched by version from
    raw.githubusercontent.com as data. It never regenerates, never runs `go`
    over the PR's module graph and runs nothing from the PR tree, so it has
    no sandbox (`dod` refuses `--build-sandbox` with `--checks static`, and
    `--sign-key` with `--checks exec`). Its verdict lists `build` and
    `regen-clean` as delegated (`check_set: static`, `delegated_ref:
    <exec launch id>@<head>`), so it is `pending` at best. `dod` exits 3
    for pending; the script, dispatched, turns that into 0 once the
    signature is written (`dod` reads it back and checks it) and
    `verify-verdict` finds the verdict consistent and pending for the head,
    so a gate that passes leaves a green `autopilot-dod` job. The gate reads
    the verdict of any finished static job, success or failure, never its
    state alone.
  - The gate passes only when the signed verdict is valid, `pending`,
    `check_set: static`, delegates exactly `build` and `regen-clean`, its
    `delegated_ref` names this gate's exec launch and the gated head, and
    that exec job's ProwJob is `success` (state written by Prow, not by the
    pod). A failing static verdict decides at once and stops the exec job.
    A failed exec job is the PR's own failure (`RETRY GATE_EXEC_FAILED`, or
    `GATE_EXEC_FAILED_AFTER_REVIEW` once a person changed the PR); its result
    cannot say whether the environment caused it, so it is never classified
    as one. An exec job that Prow aborted, errored or that overran is the
    environment's (RETRY_ENV, `GATE_EXEC_JOB_*`, `GATE_OVERDUE`), as is a
    static verdict that fails only with `SDK_MODEL_MISSING` (the model fetch).
    A signed verdict that ran the exec checks itself
    (`GATE_VERDICT_NOT_DELEGATED`) or names another exec job or head
    (`GATE_DELEGATED_REF_MISMATCH`) escalates. A head move stops both jobs
    and gates the new head.
  - No other job runs dod: there is no dod presubmit. `--checks all`
    remains the CLI default, for sdk-bump's in-process gate and hand runs.
- **Why the dod verdict is signed** (owner decision 2026-11-18): the Prow
  logs bucket is writable by presubmits and by the exec job. In staging
  `pre-submit-service-account` has Pod Identity with `s3:Put*` and
  `s3:DeleteObject` on the whole bucket, and so does every presubmit that runs
  PR code; any of them can replace an `autopilot-dod` job's `verdict.json`
  after upload. (The dod job itself no longer runs as that ServiceAccount.
  Prow's initupload and sidecar upload with the pod's credentials, so
  `autopilot-dod-role` grants `s3:PutObject` and `s3:AbortMultipartUpload` on
  `logs/autopilot-dod/*` and nothing else: no read, no delete, no other
  prefix, no secret, no test account. The dod job runs no PR code. The exec
  job's PR code can reach `autopilot-dod-exec-role`, which writes only
  `logs/autopilot-dod-exec/*`: nothing the Dispatcher reads, and not
  `logs/autopilot-dod/`. A forged verdict anywhere counts only with the
  signature below, and the Dispatcher reads only the keys of its own
  launches, `logs/autopilot-dod/<build id of its launch
  id>/artifacts/verdict.json` and `verdict.sig`. Triage's
  `autopilot-triage-role` has the same write grant on
  `logs/agent-workflow-triage/*` beside Bedrock invoke.) sdk-bump verdicts are bound to the PR
  body's `Gate-Verdict` trailer, which the bucket cannot change, and can only
  stop a PR or start its dod gate (above). A dod verdict
  is therefore trusted only with a valid Ed25519 signature over its exact
  bytes (`verdict.sig`, `dod.VerifySignature`) from the key in the secret
  `autopilot-dod-signing-key` (data key `key`). The dod job mounts it
  read-only at `/etc/autopilot-dod-signing` with mode 0400, owned by root
  (no pod `securityContext`, so no `fsGroup`; no `items` or `defaultUser`:
  the admission policy denies each); the exec job has no such volume, and
  the admission policy denies one. Only the root script passes it to `dod
  --sign-key`, which refuses a key file
  with any group or other bit or a symlink (the script resolves the secret
  volume's `..data` link first). The Dispatcher holds only the public key
  (`AUTOPILOT_DOD_PUBLIC_KEY`, not a secret). In `gate`, a dod verdict with no
  key configured is a problem and the item waits (`GateTimeout` escalates it
  `GATE_STALLED`); a missing or invalid signature aborts the claim and
  escalates `GATE_VERDICT_UNSIGNED` (tampering: never retried).
  Residual: the signer parses untrusted input. The static job reads the
  PR's git objects (`git cat-file`, `diff`, `log`, `rev-list` in its own
  checkout), runs `ack-generate crd-compat-check` (built from code-generator
  `main`, not from the PR) over the PR's CRD YAML, and fetches the SDK model the PR's pin
  names as data (only a `v?X.Y.Z(-pre)` pin and a `[a-z0-9-]` name go into
  the URL and the cache path; anything else is not fetched). A parser bug in
  git, the YAML or JSON decoders or crd-compat-check could run code in the
  pod that holds the key; nothing from the PR tree is executed there. The
  key signs only dod verdicts, which still pass `dod.VerifyWith` against the
  PR head and count only with a succeeded exec job of the same gate.
  Anyone who can write `logs/autopilot-dod/` (presubmits, while their role
  is bucket-wide) could copy another run's signed `verdict.json` and
  `verdict.sig` into a dod job's prefix; that replay
  counts only for the same head (`subject.head_sha` must be the gated head,
  and `dod.VerifyWith` checks it against the PR) and the same exec launch
  (`delegated_ref`), where it gives the same answer.
  A verdict also counts only when it names the head being gated
  (`subject.head_sha`; sdk-bump's for another commit gets its own dod gate,
  a dod job's is a verify failure) and a tool built from a clean commit
  (`tool.revision` not `unknown` or `-dirty`: `GATE_TOOL_UNPINNED`, escalated).
- **Why the dod job runs on the `default` cluster**: it holds the signing
  key and runs no PR code. `build` runs privileged pods (add-field and
  add-resource kind e2e, the presubmits), and a privileged pod on the same
  node can read another pod's secret volume from the host: there the key
  would be one privileged agent pod away. On `default` no untrusted pod is
  privileged. Every job that runs PR or LLM code, `autopilot-dod-exec`
  included, runs on `build`. The dod job still has egress (GitHub for the PR
  head and body, raw.githubusercontent.com for the SDK model); "Going live"
  has a staging check that `kubectl exec` into it shows no credential but
  its own Pod Identity and the key.
- **Args**: every arg must be in the workflow's `required_args`/`optional_args`
  and match a fixed shape (`prowlaunch` `validators`); `work-item` must be the
  launch id's key hash; `change-class` must be the workflow's class. Triage has
  its own shapes (`prowlaunch` `workflowValidators`: `finding-class`, any
  lower-case detector work name, change class `config-only` or
  `hand-written-code`). Args reach the pod as container args or environment
  variables, never through a shell.
  An item whose args or launch id fail these checks can never launch: it is
  escalated `INVALID_LAUNCH_ARGS` at once (`dispatcher.ErrLaunchInvalid`) and
  gives its lane slot back, so it cannot hold a slot tick after tick. A triage
  launch fails the same way: the item stays `DETECTED` with its triage failed
  `INVALID_LAUNCH_ARGS`, for a person. A dod gate launch the launcher calls
  invalid escalates the item `INVALID_LAUNCH_ARGS` too. The dod job's
  `delegated-ref` must be its own gate's exec id (`x<n>` for its `d<n>`) at
  its `head-sha`.
- **Names**: the job name is the launch id
  (`autopilot-<16 hex>-g<gen>-(r<run>|f<8 hex>|t<run>|d<run>|x<run>)`), so
  Launch is idempotent and adopts a job only when its `ack-autopilot/request`
  digest matches. A `t` id names only a triage run, and a triage run only a
  `t` id; a `d` id names only a dod job, and a dod job only a `d` id; an `x`
  id names only a dod-exec job, and a dod-exec job only an `x` id. A gate's
  pair launches whole: an exec id another request holds burns both ids.
  add-field and add-resource jobs must have an `r` id.
- **Golden tests**: `prowlaunch.TestAddFieldMatchesAgentPlugin` and agent-plugin's
  `TestAutopilotGolden` pin the add-field job to what agent-plugin builds.
  The same pair pins add-resource (`TestAddResourceMatchesAgentPlugin`,
  `TestAutopilotGolden/add-resource`); `TestDodGolden` pins the dod and
  dod-exec jobs, and `TestDodExecJobHoldsNothing` that the exec job has no
  volume, secret or token.
  `prowlaunch.TestTriageGolden` pins the triage job, which has **no** secrets
  volume, secret env, extra ref or privilege (`NewCatalog` refuses a triage
  entry with any of them, and the admission policy denies such a pod).
- **`/agent triage` is refused**: the triage entry is `dispatcher_only`, which
  agent-plugin refuses (its pods would get the `agent-secrets` volume and
  `workflow-runner`, and skip the triage caps); `NewCatalog` requires the flag
  on triage and refuses it on add-field.

## Metrics

The contract with the alarms: namespace
`ACK/Autopilot`, unit `Count`, names and dimensions never renamed (new ones are
added at the end; `metrics.go` has the same list). `autopilot-dispatch.sh`
publishes them once per job from its exit trap (`ack-build-tools autopilot
publish-metrics`), with the counts of the attempt whose ledger was saved, so a
retried push is counted once and a failed one publishes `RunSucceeded=0` alone.
A dry run publishes only `RunSucceeded`, `WorkItemsReapedToday` and
`TickProblems`: its counts were never saved and the next tick would count them
again. Every tick prints all of them on its `metrics` line.

| Metric | Dimensions | What it is | Alarm on |
|---|---|---|---|
| `RunSucceeded` | `Job=autopilot-dispatch` | 1 when the job exited 0, else 0 (a failed tick, push or post-status) | Minimum < 1, and missing data (a job that never ends, or never ran) |
| `WorkItemsReapedToday` | none | gauge: runs the reaper ended in the last 24 h (no verdict, or stopped past the deadline: `RUN_OVERDUE`) | Maximum > 2; never Sum, every job publishes it again |
| `GateFirstPass`, `GateFirstFail` | none | items whose first valid gate result came this tick: for the dod gate, its signed static verdict with its exec job's end (a failed exec job is a fail); a bump PR's is its dod gate's | Sum; GateFirstPassRate = pass / (pass + fail) as metric math |
| `RunsCompleted`, `RunsFailed`, `RunsFailedInfra` | none | lane runs reconciled this tick; the infra part by `dispatcher.InfraFailure` | Sum |
| `ItemsEscalated`, `ItemsEscalatedInfra` | none | moves into ESCALATED this tick; the infra part as above, which includes every gate verdict the Dispatcher cannot trust (`GATE_VERDICT_UNSIGNED`, `GATE_VERDICT_FOR_OTHER_ITEM`, `GATE_TOOL_UNPINNED`, `GATE_VERDICT_NOT_DELEGATED`, `GATE_DELEGATED_REF_MISMATCH`) | Sum |
| `TickProblems` | none | problem lines the tick printed; a lasting one repeats every tick | Minimum > 0 over N periods (it lasts), or Maximum |
| `RunsStarted` | none (total), and `Lane` = `add-field`, `add-resource`, `sdk-bump`, `dod`, `dod-exec`, `triage` | runs the tick started (shadow launches not included; refreshes are `sdk-bump`). A dod gate is two jobs: `Lane=dod` counts gates, `Lane=dod-exec` their exec jobs, and the total counts each gate once | Sum per lane over an hour or a day (a runaway lane) |
| `TokensSpent`, `E2ERuns` | none | what the runs reconciled this tick spent (growth of the items' `usage`) | Sum over a day; the spend caps are these alarms' thresholds, not policy budgets |
| `RunsOverdue` | none | gauge: runs in flight past their deadline (RUNNING, a dod gate, whose two jobs share one deadline, triage) | Maximum > 0 over a few periods |

## Log censoring

Prow's sidecar censors the values of **secret volumes** mounted in the test
container (`censor_secrets: true`); it does not read the Secrets Store CSI
mounts.
- `autopilot-sdk-bump` mounts `prowjob-github-pat-token` read-only at
  `/etc/github-censor` for that reason, as the sdk-bump periodic and
  `autopilot-dispatch` do; its `GITHUB_TOKEN` is censored in the logs. The
  volume is mode 0400 (root only), as the periodic's, and the policy pins it.
- `autopilot-dod` mounts its verdict signing key `autopilot-dod-signing-key`
  as a secret volume, so its value is censored too. `autopilot-dod-exec` has
  no secret to censor.
- `autopilot-dispatch` mounts `autopilot-ledger-github-token` (optional) at
  `/etc/autopilot-ledger-censor` for the same reason. The CSI driver creates
  that secret when the pod mounts `autopilot-ledger-token` and deletes it
  with the pod, so the censor volume may still be empty when the sidecar
  starts. The script never prints the token (askpass, no `set -x`, git
  tracing unset); the staging check below confirms what the sidecar sees.
- `agent-workflow-add-field` is agent-plugin's job byte for byte (golden):
  its `agent-github-pat-token` reaches the pod as an env var and through the
  `agent-secrets` CSI mount only, so the sidecar does not censor it. That is
  agent-plugin's behaviour today for every `/agent add-field`; changing it is
  an agent-plugin change (and the golden moves with it). Reviewer: decide
  whether it blocks going live.

## Results are untrusted

The agents share the pod and can write `agent-result.json`. So can other
jobs: every Prow pod role (deployment, postsubmit, presubmit, periodic,
workflow-runner, build-workflow-runner in
`flux/ack/charts/ack-pod-identity-roles/templates/prow-iam-roles.yaml`) has
`s3:Put*` and `s3:DeleteObject` on the whole logs bucket, so a presubmit
running PR code could overwrite a run's result before the next tick. The
identity fields are not secret (the launch id is the job name, the work item
its hash). The Dispatcher:
- reads at most 64 KiB (`dispatcher.MaxResultBytes`), from one key shape;
- requires the file's `work_item`, `prow_job_id` and `workflow` to be the
  job's;
- cross-checks the outcome against the job's exit state (a failed job may only
  report `failed`/`needs_human`, a succeeded one only
  `pr_opened`/`pr_updated`/`completed_no_change`); a mismatch is retried as
  `RESULT_STATE_MISMATCH` and nothing from the file reaches the ledger;
- never lets an LLM run (add-field, add-resource) close its finding: its
  `completed_no_change`, `needs_human` or `wont_fix:*` goes to ESCALATED for a
  person, whatever the exit state, and is not retried;
- retries a file it cannot use (too large, invalid, another job's) at once,
  as a run's own failure, so it counts against `max_runs_per_item` with no
  back-off; only a missing file or a job Prow could not run backs off, and a
  newer schema escalates as `RESULT_SCHEMA_UNSUPPORTED`;
- keeps only token-shaped reasons and PR links in the item's repo;
- reads a triage verdict only after the cross-check passes, and checks it
  again with `dispatcher.ParseTriage`, which fails closed to `undecided`; the
  worst case is a wrong proposal that waits for a maintainer. The Dispatcher
  checks the evidence refs for form only (it has neither the SDK model nor
  the CRD), and the proposal comment says so: a forged verdict's refs carry no
  "checked" label.

Residual: an agent, or any job that can write the bucket, can still make a
failed run look like a different failure, send an item to a person early, or
name another PR in the item's repo. A forged `pr_opened` reaches only
GATING. Before the gate acts on that PR, it checks it through the GitHub API:
the author is the lane's login (`PR_AUTHOR_MISMATCH`), and the head branch is
the lane's for the item (`autopilot/<svc>/sdk-bump`, or prow-job.sh's
`<svc>-add-<Resource>[-<Field>]`) with a body line `Work-Item: <key hash>`
(`PR_IDENTITY_MISMATCH`); either mismatch escalates. A forged sdk-bump
`completed_no_change` for an item with no PR goes to DONE only when no PR is
open from its branch (else `NO_CHANGE_PR_OPEN`). Signing results, triage verdicts included (as the dod
verdict is), or an IAM Deny on the result keys for every role but the job's own
uploader, is the Phase 2 item.
The gate-agreement record and the ledger's `links.pr` are the checks
after that.

Residual (agent and token share a uid): add-field and add-resource run the
agent, which has an unrestricted shell tool, in the same pod and as the same
user as `prow-job.sh` and the agent PAT (`GITHUB_TOKEN`, the `agent-secrets`
mount). The pre-push preflight (and the org-write check: a token that can
write the controller repository, or one whose permissions GitHub does not
return, stops the job, `IDENTITY_TOO_PRIVILEGED`)
checks the harness's own push; the agent could push to the ack-agent fork,
or use the PAT, without it, or replace the preflight binary. Only the prompt
stops that today. The real fix, the agent as a separate uid without the
token and a root-owned final push step, changes agent-plugin's pod and the
image: a Phase 2 item. The signed dod gate and human merge still stand
between such a push and `main`.

## Launch ids are used once

A launch id is consumed once the ledger records it (the item's claim and
`links.prowjobs`; `attempts.runs` picks the next run's id). The launcher does
not remember ids after Prow's sinker deletes a job; it need not: a claimed run
whose job is gone reads as unknown, is reaped after its deadline plus grace,
and the next run gets a new id (`dispatcher.TestTickNeverRelaunchesAGoneJob`).
Refresh ids are recorded in the bump's `links.prowjobs` the same way. The gap
is a tick whose ledger push is lost: the next tick repeats the same id and
adopts the job while it exists (the sinker keeps jobs for days; a tick is 30
minutes), and the inventory counts it against the caps.

## Kill switches and caps

| Switch | Who flips it | Effect |
|---|---|---|
| `AUTOPILOT_LAUNCHER_ENABLED` in `autopilot-dispatch.tpl` | test-infra PR | not `"true"`: the prow launcher is refused; nothing reconciled or launched |
| `AUTOPILOT_SDK_BUMP_WRITE_ENABLED` in `autopilot-dispatch.tpl` | test-infra PR | not `"true"`: sdk-bump runs (bump and refresh) are dry runs; nothing pushed, no PR edited |
| `launcher: shadow` in `policy/autopilot.yaml` | ack-private PR | no runs start; runs in flight report unknown and are reaped after deadline + grace |
| `paused: true` | ack-private PR | no launches (runs in flight continue) |
| `abort_inflight: true` | ack-private PR | every run in flight (and every orphan) is aborted on the next tick, its item ESCALATED `ABORTED_BY_POLICY`; every triage run in flight is aborted too (its item returns to `DETECTED`, `TRIAGE_FAILED ABORTED_BY_POLICY`, and gets the run back); nothing launches |
| `paused_repos`, `services` | ack-private PR | per repo / per service |
| delete the RoleBinding | cluster admin | every create, read and abort fails; the tick reports problems and changes nothing |

Caps (`policy/budgets.yaml`) plus a code ceiling: the config-only
lane never runs more than 2 at once whatever the budgets say. Runs in flight
that no item claims (a lost ledger push) are counted against the caps, and if
the run list cannot be read, nothing launches. Triage has its own caps
(`policy/triage.yaml`, default 1 at once and 10 a day); without that file no
triage run starts. A tick is at most 30 minutes
apart, so the time to stop everything is one tick after the switch merges.

## Blast radius (worst case per lane, Phase 1 caps)

| Lane | At once | Per day | Each run can |
|---|---|---|---|
| config-only (add-field) | 2 | bounded by caps and `max_runs_per_item` | 5 h privileged e2e pod on the build cluster, not evicted by Karpenter (`do-not-disrupt`); push to the ack-agent fork; open a PR (human-merge); real-AWS e2e in the agent test account. As `workflow-runner` (agent-plugin's ServiceAccount, `prow-build-workflow-runner-role`) the pod can read the agent PAT, assume the agent account's e2e role, call Bedrock and read, write and delete anywhere in the logs bucket |
| SDK-bump | 1 per repo | 5 (`max_sdk_bump_launches_per_day`) | 3 h on 8 CPU / 8 Gi, not evicted by Karpenter (`do-not-disrupt`); with `AUTOPILOT_SDK_BUMP_WRITE_ENABLED`, push `autopilot/<svc>/sdk-bump` with ack-bot's token and open a draft PR |
| sdk-bump refresh | 1 per bump (none while one is in flight); outside the caps | one per change of a bump's dependents, plus at most 2 retries of a failed one | 30 min on 2 CPU / 4 Gi; with `AUTOPILOT_SDK_BUMP_WRITE_ENABLED`, edit the bump PR's body, labels, status and draft state |
| new-resource (add-resource) | 1 (lane `MaxRunning`) | 1 (`policy/new-resource.yaml`, ceiling 1); off unless that file says `enabled: true`; 1 open PR per repo | as add-field (the same `workflow-runner` reach): 5 h privileged e2e pod; push to the ack-agent fork; open a **draft** PR that stays draft (draft level). A dod pass covers only the class's binding checks, now including that the PR adds its new Kind's e2e test and resource template (`NEW_RESOURCE_E2E_MISSING`); real-AWS e2e, IAM sufficiency (`config/iam`), tags and adoption, whether the test covers create, read, update and delete, and the `generator.yaml` field configuration (`is_primary_key`, references, `terminal_codes`, renames) stay a maintainer's review. The PR body's harness-written "Not gated by Autopilot" section lists them |
| dod gate | 1 pair per item in GATING; holds the repo like a run | at most `ledger.MaxEnvRetries` (2) env retries per head, then 3 long back-offs, plus one per head move | `autopilot-dod`: 2 h unprivileged pod on `default` as `autopilot-dod` (AWS: write `logs/autopilot-dod/*` only; no API token), no credentials but its verdict signing key (root-only, 0400), runs no PR code; reads public GitHub, the SDK model and the controller at `main`; writes only `verdict.json`, `verdict.sig` and `gate-verdict.txt`. With the key, a dod job could sign a verdict for its own head: the key's only power is making a dod verdict count, which still passes `dod.VerifyWith` and needs the exec job's success. `autopilot-dod-exec`: 2 h unprivileged pod on `build` as `autopilot-dod-exec` (AWS: write `logs/autopilot-dod-exec/*` only; no API token, no secret), runs the PR's build and regeneration as the sandbox uid; its only power over the gate is its own success or failure |
| PR ready | one GraphQL call per gated PR | once per gate pass | `markPullRequestReadyForReview` on a PR `links.pr` names, by the bot the lane names, after a passing dod gate for its current head (a signed pending `autopilot-dod` verdict and its `autopilot-dod-exec` job succeeded; never sdk-bump's own); never while `autopilot/blocked-server-default` is on or the head's `autopilot/server-default` status is anything but success; never in a dry run |
| triage | 1 (max_concurrent_triage_runs) | 10 (max_triage_launches_per_day) | 30-min unprivileged pod on the build cluster as `autopilot-triage` (no API token); no GitHub token or secrets volume; reads public GitHub; one tool-less Bedrock Converse call through `autopilot-triage-role`, whose only grants are Bedrock invoke on Anthropic models and writes to `logs/agent-workflow-triage/*` (`pod-identity.yaml`); writes only agent-result.json |

A triage run's model cost is bounded by `max_triage_launches_per_day` times the
evidence pack's size caps and the call's 1024 output tokens. The call sends
no temperature (newer Claude models reject sampling parameters), so a retry
of the same item may answer differently; each answer still goes to a
maintainer. A
reclassified item (its detector work or server-default mark changes) gets
fresh runs, so a detector that keeps flipping an item is bounded only by the
daily cap. The model is the job's default (Claude Opus) unless
`policy/triage.yaml` sets `model`, which the policy and the launcher accept only
as an Anthropic model id.

All PRs stay human-merge (Phases 1-4); the org rulesets make that a control.

## Going live (all required, in order)

- [ ] Org rulesets on `main` of every controller repo (bypass: Tide only), ack-bot not admin.
- [ ] This review signed off by the builder-security reviewer.
- [ ] Run `prowlaunch`'s kind tests (`go test -tags kindintegration -run Kind`, a throwaway kind cluster with the ProwJob CRD and these manifests: `TestKindRBACAndAdmissionPolicy`, `TestKindAdmitsOnlyTheTriageJobBuildMakes`, `TestKindAdmitsTheAddResourceAndDodJobs`, `TestKindAdmitsOnlyTheDodExecJobBuildMakes` (the dod-exec denials: the signing key or any volume, a token, another ServiceAccount or cluster, privilege, the static checks or a delegated ref, an x id on another job) and `TestKindDeniesWhatBuildNeverSets`, the env, args, pod, container and decoration allowlists) and attach the output, with the list of denied cases, to the enabling PR. CI does not evaluate the policy's CEL (owner decision: a manual run, not a CI job).
- [ ] Apply `serviceaccount.yaml`, `rbac.yaml`, then `admission-policy.yaml` (values resolved; `kubectl apply --server-side`), and `serviceaccount-build.yaml` on the build cluster.
- [ ] Verify the policy before anything else: as the ServiceAccount (`kubectl create token autopilot-dispatcher -n test-pods`), a create of a job with another image is denied, and `kubectl auth can-i --as=system:serviceaccount:test-pods:autopilot-dispatcher delete prowjobs -n prow` says no.
- [ ] Apply `pod-identity.yaml` (values resolved) and wait for the ACK Roles and PodIdentityAssociations (the Dispatcher's, dod's, and dod-exec's and triage's on the build cluster) to be synced.
- [ ] test-infra PR: `serviceAccountName: autopilot-dispatcher` and `AUTOPILOT_METRICS_NAMESPACE: "ACK/Autopilot"` in `autopilot-dispatch.tpl` (`AUTOPILOT_LAUNCHER_ENABLED` stays `"false"`); `make prow-gen`. The namespace is set here, not before: only `autopilot-dispatcher-role` may publish to it. Watch one dry tick on the new ServiceAccount: no `problem inventory:` line, Status reads work, the job's last `metrics` line says `published to ACK/Autopilot`, and `aws cloudwatch list-metrics --namespace ACK/Autopilot` shows `RunSucceeded` with `Job=autopilot-dispatch`. Only then create the alarms below.
- [ ] Ledger token: create the separate ack-bot classic PAT (scope `repo`, 90 days) and the secret `ack-autopilot/ledger-token` (`bootstrap/README.md` step 2), apply `secret-provider.yaml`, then a test-infra PR uncomments the `ledger-token` volume and mount in `autopilot-dispatch.tpl` (`make prow-gen`). The next dry tick starts (the CSI mount works) and `AUTOPILOT_LEDGER_TOKEN` is set.
- [ ] ack-private `main` ruleset: pull requests required, no force-push, no deletion; the only bypass is the ledger token's user, ack-bot for now (the Dispatcher pushes the ledger straight to `main`). `ack-agent` has no access to ack-private.
- [ ] Staging check: one `autopilot-dod` run, one `autopilot-dod-exec` run and one `agent-workflow-triage` run each upload their logs and artifacts (`verdict.json`, `verdict.sig`, `gate-verdict.txt`; `exec-result.json`; triage's `agent-result.json`) to the logs bucket with their write-only roles, and the sidecar logs no `AccessDenied`.
- [ ] Staging check: a tick with `AUTOPILOT_LEDGER_WRITE: "true"` clones and pushes the ledger with the ledger token (`ledger pushed`, through the ruleset bypass), a `/autopilot` command from a `core-ack-team` member counts, a push by anyone else to `main` is refused, and the job log shows no token.
- [ ] ack-private `autopilot/` bootstrapped (`workitems/` and `policy/`), then `AUTOPILOT_LEDGER_WRITE: "true"` (and later `AUTOPILOT_COMMENT: "true"`) in `autopilot-dispatch.tpl`.
- [ ] Problems alarm: an alarm on `TickProblems` (and on missing `RunSucceeded` data). Problems never fail the tick, so this alarm is the only signal that one lasts. A dry run before the bootstrap always has one problem (no policy).
- [ ] The other alarms of "Metrics" above, with the spend caps as the `TokensSpent`/`E2ERuns` thresholds, before any lane is enabled.
- [ ] Before `AUTOPILOT_LEDGER_WRITE: "true"`: the daily report reaches oncall. Recommended: the first write tick of a UTC day posts the report's summary table, with a link to `autopilot/reports/<date>.md`, as a comment on a pinned "Autopilot daily" issue in ack-private (post-status, the ledger token's Issues write). Until then the report is in each dry run's job log only.
- [ ] Confirm the production `pre-submit-service-account` permissions on the Prow logs bucket (staging has `s3:Put*` and `s3:DeleteObject` on the whole bucket; see "Why the dod verdict is signed"). Narrowing them is the infra item below.
- [ ] Ledger token rotation runbook, every 90 days (the PAT's expiry): as the ledger token's user, create a new PAT with the same scope; `aws secretsmanager put-secret-value --secret-id ack-autopilot/ledger-token`; check that the next tick (which mounts the new value) pushes or reports `ledger unchanged`; revoke the old PAT. Set a reminder 2 weeks before expiry: an expired token turns every write tick red.
- [ ] Move the ledger to `ack-autopilot` once GitHub has the account visible: invite it to ack-private with Write, store its classic `repo` PAT with `put-secret-value` on `ack-autopilot/ledger-token`, set `AUTOPILOT_COMMENT_LOGIN`, `AUTOPILOT_GIT_NAME` and `AUTOPILOT_GIT_EMAIL` to it (the defaults in `scripts/autopilot-dispatch.sh`), make it the ruleset's only bypass, then revoke the ack-bot ledger PAT.
- [ ] Land the policy change (ack-private) before or with enabling: merging adds the `autopilot-dispatch` periodic, which reads the policy every 30 minutes; with no lane enabled it launches nothing.
- [ ] test-infra PR: `AUTOPILOT_LAUNCHER_ENABLED: "true"` in `autopilot-dispatch.tpl`; `make prow-gen`.
- [ ] The image bot has updated `prow/agent-workflows/agent-workflows.yaml` to the stack's add-resource tag (the one in `prow/agent-workflows/images_config.yaml`) before any lane is enabled in the policy. The committed file keeps the older tag until the image is built.
- [ ] ack-private PR: `launcher: prow`, `services:` reduced to one low-risk service first.
- [x] Code: sdk-bump's build steps (attribution-gen's install, crd-compat's ack-generate, regeneration, `go get`, `go mod tidy`, attribution-gen, crd-compat-check, the gate's regen-clean and build check) run as the sandbox user with a clean environment, and only the root process holds the token (autopilot-lifecycle).
- [ ] Before any service is listed for sdk-bump or `AUTOPILOT_SDK_BUMP_WRITE_ENABLED: "true"`: code-generator#768 (`crd-compat-check --output json`) is merged and released, and `CRD_COMPAT_RELEASE` in `scripts/autopilot-sdk-bump.sh` is that tag. Until then every bump stops with `CRD_COMPAT_UNPINNED`.
- [ ] Before `AUTOPILOT_SDK_BUMP_WRITE_ENABLED: "true"`: one staging dry run (the ack-prow-staging Prow) of `autopilot-sdk-bump` against ec2 or eks (staging has no s3-controller) with a real SDK version change, with the sandbox: every step passes as uid 65532 (no `REGEN_ENV_FAILED` from the sandbox; `controller-gen` is on the image's PATH, since the sandbox's GOPATH is its own), and from inside a sandboxed step the token file, `/etc/github` and `/proc/1/environ` cannot be read. Attach the log and artifacts to the enabling PR.
- [ ] Before `AUTOPILOT_SDK_BUMP_WRITE_ENABLED: "true"` (infra): the `prow-secrets` SecretProviderClass mounts the token root-only (`filePermission: "0400"`, CSI mount `/etc/github`), so the sandbox uid cannot read it.
- [ ] Before `AUTOPILOT_SDK_BUMP_WRITE_ENABLED: "true"` (infra, org admin): sdk-bump has its own identity instead of ack-bot's PAT. Recommended: a GitHub App installed on the controller repos with Contents: write and Pull requests: write only, whose 1-hour installation token the job mints, so a stolen token is bounded by GitHub and by time, not by the binary; and its own ServiceAccount whose AWS role reads only that App's key, not every `ack/prow/*` secret. The sdk-bump lane stays off until this item and the sandbox are in place.
- [ ] After the first finished run: the next tick reads its `agent-result.json` with the new role (no `problem` line for it), and a GET of a key that does not exist under `logs/autopilot-sdk-bump/` answers 404, not 403 (the `s3:prefix` condition on `s3:ListBucket`). If staging shows 403, drop the condition (ListBucket on the bucket shows only key names Deck already serves).
- [ ] Before any lane gates for real: create the dod signing key with `ack-build-tools autopilot dod-keygen --private-out <path>` on a trusted machine, store the seed as the secret `autopilot-dod-signing-key` (data key `key`) in `test-pods`, delete the local file, and set `AUTOPILOT_DOD_PUBLIC_KEY` in `autopilot-dispatch.tpl` to the printed public key (`make prow-gen`). Until then no dod verdict is trusted and dod gates escalate `GATE_STALLED`.
- [ ] Before any lane gates for real: verify the `autopilot-dod` rule too (a dod job with a secret env, a volume other than its signing key, the signing key with another secret name, a writable mount, `defaultMode` other than 0400 or `items`, another controller repo, a `runtime` checkout, `AUTOPILOT_DOD_CHECKS` other than `static`, no delegated ref, an env var Build does not set such as `BASH_ENV`, `automountServiceAccountToken: true`, another ServiceAccount than `autopilot-dod` or a `SERVICE` that is not a service alias is denied), the same for `autopilot-dod-exec` (any volume, the signing key, a secret env, a ServiceAccount token, another ServiceAccount than `autopilot-dod-exec`, the default cluster, `AUTOPILOT_DOD_CHECKS` other than `exec`, a delegated ref) and for triage (another ServiceAccount than `autopilot-triage`, `automountServiceAccountToken: true`), and that neither `autopilot-dod`'s nor `autopilot-dod-exec`'s credentials can read or delete in the logs bucket or write outside their own `logs/<job>/` prefix.
- [ ] Before any lane gates for real: in staging, `kubectl exec` into a running `autopilot-dod` pod shows only the `autopilot-dod-role` Pod Identity variables and token file, the signing key and no other credential, and its log shows no `go build`, `make build-controller` or sandbox step (it runs no PR code). Optional (infra): a NetworkPolicy so test-pods on `default` cannot reach in-cluster services.
- [ ] Before any lane gates for real: in staging, `kubectl exec` into a running `autopilot-dod-exec` pod on the build cluster shows only the `autopilot-dod-exec-role` Pod Identity variables and token file, no `/etc/autopilot-dod-signing`, no `GITHUB_TOKEN` and no other secret mount or credential; its role can `PutObject` under `logs/autopilot-dod-exec/` and is denied a `GetObject`, a `DeleteObject` and a `PutObject` under `logs/autopilot-dod/`; from the sandbox uid, `curl -m 5 http://169.254.169.254/latest/meta-data/` fails (IMDS blocked, or hop limit 1) and the Pod Identity endpoint returns only `autopilot-dod-exec-role`.
- [ ] Before any lane gates for real: one staging gate runs both jobs on the same head: `autopilot-dod-exec` shows the `build` check passing under the sandbox (its log has no `build sandbox probe` failure and `exec-result.json` has no `build:BUILD_SANDBOX_FAILED`), so the pod can `setpriv` to uid 65532, and `autopilot-dod`'s verdict is `pending` with `delegated_ref` naming that exec job and head, and the gate passes.
- [ ] Before any lane gates for real: staging probe of the exec job's pod. A sandboxed step (run through `scripts/autopilot-dod-sandbox.sh` in a running `autopilot-dod-exec` pod, after the script's lock-down) that runs `printf 0 > /logs/marker-file.txt` and one that runs `mv /logs/artifacts /logs/x` must both fail, as must writing under `/home/prow/go`. Then the sidecar and initupload must still upload that job's logs and artifacts with the root-owned 0755 `/logs` and `$ARTIFACTS`: `build-log.txt`, `finished.json` and `exec-result.json` are in the bucket, the ProwJob state matches the script's exit code, and the sidecar logs no `Failed to censor data` (censoring rewrites files in `/logs` and `$ARTIFACTS` in place, which needs write access there if the sidecar does not run as root). If they cannot, the gate needs an exec result the PR's code cannot write, not the ProwJob state.
- [ ] Before any lane gates for real: `AUTOPILOT_AGENT_AUTHOR` and `AUTOPILOT_SDK_BUMP_AUTHOR` in `autopilot-dispatch.tpl` are the logins of the deployment's tokens (`gh api user --jq .login` with `agent-github-pat-token` and with sdk-bump's token; staging's agent token is `ack-test-agent`), and in staging the first gated PR's author matches (no `PR_AUTHOR_MISMATCH`).
- [ ] To mark drafts ready: a test-infra PR adds `AUTOPILOT_PR_GITHUB_TOKEN` (a controller-repo token with Pull requests: write; ack-bot's PAT in Phase 1) to `autopilot-dispatch.tpl` and sets `AUTOPILOT_PR_WRITE: "true"`. Until then every gated draft stays draft and a person marks it ready.
- [ ] Before `policy/new-resource.yaml` says `enabled: true` (infra): narrow `prow-build-workflow-runner-role`'s bucket-wide `s3:Get*`/`List*`/`Put*`/`DeleteObject` on the logs bucket to `s3:PutObject` on the prefixes agent jobs upload to (`logs/agent-workflow-*/*` and agent-plugin's `pr-logs/...`), so an agent cannot overwrite other runs' results or delete logs. The new-resource lane stays off until then.
- [ ] Before `policy/new-resource.yaml` says `enabled: true`: a maintainer has read the "Not gated by Autopilot" steps for the lane (real-AWS e2e, IAM sufficiency, tags and adoption, CRUD coverage, `generator.yaml` field configuration) and owns them in review.
- [ ] Infra: narrow the presubmit role's bucket-wide `s3:Put*` and `s3:DeleteObject` on the Prow logs bucket to the prefixes Prow's uploads need.
- [ ] Noted: the agent runs' `agent-result.json` files are writable by any presubmit too (pre-existing). The job-state cross-check ("Results are untrusted") limits what a forged one can do; signing agent results is a Phase 2 item.
- [ ] After the first runs: check the Dispatcher's own logs upload (`OwnLogs` in `pod-identity.yaml` is the minimum Prow needs; widen only inside `logs/autopilot-dispatch/`).

## Rollback

`launcher: shadow` (ledger PR) or `AUTOPILOT_LAUNCHER_ENABLED: "false"` (test-infra
PR) stops new runs; `abort_inflight: true` stops running ones. Deleting the
RoleBinding is the cluster-side stop. Items left RUNNING are reaped after
their deadline plus grace.
