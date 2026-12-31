#!/bin/bash

set -eo pipefail


USAGE="
Usage:
  $(basename "$0")

Environment variables:
  WORKFLOW_NAME:       Selected workflow name (add-resource, add-field,
                       address-feedback or fix-bug).
  GITHUB_ACTOR:        Name of the GitHub account creating the issues & PR.
                       Replaced by the token's own account (logged if it differs).
  GITHUB_TOKEN:        Personal Access Token for '$GITHUB_ACTOR'
  GITHUB_ORG:          Name of the GitHub organization.
  GITHUB_EMAIL_PREFIX  Email prefix to use for GitHub commits. Replaced by the
                       token account's user id (logged if it differs).
  PR_TARGET_BRANCH:    Name of the GitHub branch where the PR should merge the
                       code. Defaults to 'main'

add-resource and add-field, when started by ACK Autopilot's Dispatcher:
  --work-item:         Ledger key hash (sha256:<16 hex>); adds provenance trailers.
  --change-class:      Ledger change class of the item (given with --work-item).
  --detector-work:     add-field only: what the API change detector found the
                       field needs (create-only, not-generated, server-default).
                       Shown to every role as ACK_DETECTOR_WORK.
  --server-default:    add-field only: "true" when the detector also found that
                       a read returns a value for the field the user did not
                       set, whatever --detector-work says. Shown to every role
                       as ACK_SERVER_DEFAULT.

Every run writes agent-result.json (workflows/result.py) to \$ARTIFACTS.

address-feedback only (set by the agent-plugin from the review event):
  ISSUE_NUMBER:        Number of the pull request that was reviewed.
  REPO_OWNER:          Owner of the pull request's repository.
  REPO_NAME:           Name of the pull request's repository.
  --review-id:         ID of the review that started the run.
  --review-sha:        Commit the review was made against.
  --team-members:      Comma-separated logins whose feedback is included.

fix-bug only (set by the agent-plugin from the /agent comment):
  ISSUE_NUMBER:        Number of the issue that reports the bug.
  REPO_OWNER:          Owner of the issue's repository; must be GITHUB_ORG.
  REPO_NAME:           Name of the issue's repository (community or ack-private).
"

# Default values
SERVICE=""
RESOURCE=""
FIELD=""
REVIEW_ID=""
REVIEW_SHA=""
TEAM_MEMBERS=""
# Optional; forwarded to `python -m workflows` only when set so the entrypoint's
# own defaults (DEFAULT_MODEL_ID, auto-detected SDK version) still apply otherwise.
MODEL=""
AWS_SDK_VERSION=""
WORK_ITEM=""
CHANGE_CLASS=""
DETECTOR_WORK=""
SERVER_DEFAULT=""
SCRIPT_NAME="prow-job.sh"



# Parse command line arguments
while [[ $# -gt 0 ]]; do
  key="$1"
  case $key in
    --service)
      SERVICE="$2"
      shift 2
      ;;
    --resource)
      RESOURCE="$2"
      shift 2
      ;;
    --field)
      FIELD="$2"
      shift 2
      ;;
    --model)
      MODEL="$2"
      shift 2
      ;;
    --aws-sdk-version)
      AWS_SDK_VERSION="$2"
      shift 2
      ;;
    --review-id)
      REVIEW_ID="$2"
      shift 2
      ;;
    --review-sha)
      REVIEW_SHA="$2"
      shift 2
      ;;
    --team-members)
      TEAM_MEMBERS="$2"
      shift 2
      ;;
    --work-item)
      WORK_ITEM="$2"
      shift 2
      ;;
    --change-class)
      CHANGE_CLASS="$2"
      shift 2
      ;;
    --detector-work)
      DETECTOR_WORK="$2"
      shift 2
      ;;
    --server-default)
      SERVER_DEFAULT="$2"
      shift 2
      ;;
    *)
      # Unknown option
      shift
      ;;
  esac
done

# Resolve the workflow package dir from this script's own location. Dispatch from
# the workflow selected by the plugin instead of inferring it from optional data.
WORKFLOW_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# agent-result.json is the run result ACK Autopilot's Dispatcher reads from the
# job artifacts (workflows/result.py). It is created as soon as the workflow
# directory is known, before any input check or other step that can exit, so a
# job that dies early still reports failed/JOB_INCOMPLETE, and each exit path
# below records its own outcome. An unknown WORKFLOW_NAME cannot be recorded
# (result.py rejects it), so that run leaves no file.
# The work item is recorded as soon as it has the ledger's form, before the
# other input checks, so an input error reaches the Dispatcher as
# needs_human INVALID_INPUT for its item. The Dispatcher compares it with its
# claim, so echoing it back grants nothing.
RESULT_WORK_ITEM=""
if [[ "$WORK_ITEM" =~ ^sha256:[0-9a-f]{16}$ ]]; then
  RESULT_WORK_ITEM="$WORK_ITEM"
fi
export AGENT_RESULT_FILE="${ARTIFACTS:-/tmp/ack-test-logs}/agent-result.json"
python "$WORKFLOW_DIR/workflows/result.py" init --workflow "${WORKFLOW_NAME:-}" --work-item "$RESULT_WORK_ITEM" \
  || echo "$SCRIPT_NAME][WARN] could not create $AGENT_RESULT_FILE" >&2

# set_result records the run's outcome, reason and PR. If the write fails
# (the agent in the pod can leave a file result.py refuses, which would make
# its own verdict stick), the file is repaired (rebuilt, keeping its valid
# counts) and the write retried. A failed write is logged and never fails the
# job: the Dispatcher then sees no verdict.
set_result() {
  local result_py="$WORKFLOW_DIR/workflows/result.py"
  local set_args=(set --outcome "$1" --reason "${2:-}" --pr "${3:-}")
  python "$result_py" "${set_args[@]}" && return 0
  echo "$SCRIPT_NAME][WARN] could not record the run result: $1 ${2:-}; repairing $AGENT_RESULT_FILE" >&2
  if ! python "$result_py" repair --workflow "${WORKFLOW_NAME:-}" --work-item "$RESULT_WORK_ITEM"; then
    echo "$SCRIPT_NAME][WARN] could not repair $AGENT_RESULT_FILE" >&2
    return 0
  fi
  python "$result_py" "${set_args[@]}" \
    || echo "$SCRIPT_NAME][WARN] could not record the run result after a rebuild: $1 ${2:-}" >&2
  return 0
}

VALIDATION_ARGS=(--service "$SERVICE" --resource "$RESOURCE")
[ -n "$AWS_SDK_VERSION" ] && VALIDATION_ARGS+=(--aws-sdk-version "$AWS_SDK_VERSION")
[ -n "$WORK_ITEM" ] && VALIDATION_ARGS+=(--work-item "$WORK_ITEM")
[ -n "$CHANGE_CLASS" ] && VALIDATION_ARGS+=(--change-class "$CHANGE_CLASS")
[ -n "$DETECTOR_WORK" ] && VALIDATION_ARGS+=(--detector-work "$DETECTOR_WORK")
[ -n "$SERVER_DEFAULT" ] && VALIDATION_ARGS+=(--server-default "$SERVER_DEFAULT")
case "${WORKFLOW_NAME:-}" in
  add-resource)
    if [ -n "$FIELD" ]; then
      echo "$SCRIPT_NAME][ERROR] --field is not supported by add-resource" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    WORKFLOW_COMMAND="resource-addition"
    WORKFLOW_LABEL="resource addition"
    LOCAL_GIT_BRANCH="$SERVICE-add-$RESOURCE"
    COMMIT_MSG="Add $RESOURCE to $SERVICE"
    ;;
  add-field)
    if [ -z "$FIELD" ]; then
      echo "$SCRIPT_NAME][ERROR] --field is required by add-field" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    VALIDATION_ARGS+=(--field "$FIELD" --require-field)
    WORKFLOW_COMMAND="field-addition"
    WORKFLOW_LABEL="field addition"
    LOCAL_GIT_BRANCH="$SERVICE-add-$RESOURCE-$FIELD"
    COMMIT_MSG="Add $FIELD field to $RESOURCE"
    ;;
  address-feedback)
    # The plugin derives service, resource and field from the PR's head
    # branch; the branch is checked against them after the PR is fetched.
    [ -n "$FIELD" ] && VALIDATION_ARGS+=(--field "$FIELD")
    if ! [[ "${ISSUE_NUMBER:-}" =~ ^[0-9]+$ && "$REVIEW_ID" =~ ^[0-9]+$ ]]; then
      echo "$SCRIPT_NAME][ERROR] ISSUE_NUMBER and --review-id must be numbers" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    if ! [[ "$REVIEW_SHA" =~ ^[0-9a-f]{40}$ ]]; then
      echo "$SCRIPT_NAME][ERROR] --review-sha must be a full commit SHA" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    if ! [[ "${REPO_OWNER:-}" =~ ^[A-Za-z0-9-]+$ && "${REPO_NAME:-}" == "$SERVICE-controller" ]]; then
      echo "$SCRIPT_NAME][ERROR] REPO_OWNER/REPO_NAME must name the $SERVICE-controller repository" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    if [ -z "$TEAM_MEMBERS" ]; then
      echo "$SCRIPT_NAME][ERROR] --team-members is required by address-feedback" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    WORKFLOW_COMMAND="address-feedback"
    WORKFLOW_LABEL="address feedback"
    LOCAL_GIT_BRANCH="$SERVICE-add-$RESOURCE${FIELD:+-$FIELD}"
    COMMIT_MSG="Address review feedback"
    ;;
  fix-bug)
    if [ -n "$FIELD" ]; then
      echo "$SCRIPT_NAME][ERROR] --field is not supported by fix-bug" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    if ! [[ "${ISSUE_NUMBER:-}" =~ ^[0-9]+$ ]]; then
      echo "$SCRIPT_NAME][ERROR] ISSUE_NUMBER must be a number" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    if ! [[ "${REPO_OWNER:-}" == "$GITHUB_ORG" && "${REPO_NAME:-}" =~ ^(community|ack-private)$ ]]; then
      echo "$SCRIPT_NAME][ERROR] fix-bug runs only on issues in $GITHUB_ORG/community or $GITHUB_ORG/ack-private" >&2
      set_result needs_human INVALID_INPUT
      exit 2
    fi
    WORKFLOW_COMMAND="fix-bug"
    WORKFLOW_LABEL="bug fix"
    LOCAL_GIT_BRANCH="$SERVICE-fix-$RESOURCE-$REPO_NAME-$ISSUE_NUMBER"
    COMMIT_MSG="fix: address $RESOURCE bug from $REPO_NAME#$ISSUE_NUMBER"
    ;;
  *)
    echo "$SCRIPT_NAME][ERROR] unsupported WORKFLOW_NAME: ${WORKFLOW_NAME:-<unset>}" >&2
    exit 2
    ;;
esac

# Validate invocation values before using them in repository paths or Git
# commands. This keeps one structural-validation implementation for the shell
# wrapper and workflow adapters.
if ! python "$WORKFLOW_DIR/workflows/validation.py" "${VALIDATION_ARGS[@]}"; then
  set_result needs_human INVALID_INPUT
  exit 2
fi
# The harness shows it to every add-field role (roles/workflow.py ADD_FIELD
# optional_context_env); it was validated above.
if [ -n "$DETECTOR_WORK" ]; then
  export ACK_DETECTOR_WORK="$DETECTOR_WORK"
fi
if [ -n "$SERVER_DEFAULT" ]; then
  export ACK_SERVER_DEFAULT="$SERVER_DEFAULT"
fi

# Provenance trailers for runs ACK Autopilot started. They go on
# the commit and at the end of the PR body. The PR body is what reaches main:
# Tide squash-merges with a merge_commit_template whose body is the PR body
# (prow/config/templates/config-ConfigMap.yaml), so a reused PR's body is
# refreshed below to keep the trailers. They are labels, not proof of origin:
# any team member's /agent comment can pass --work-item, so no check may grant
# anything because of them (ack-dod only uses them to make its checks
# stricter, and the Dispatcher trusts the ledger's PR link).
TRAILERS=""
if [ -n "$WORK_ITEM" ]; then
  TRAILERS="Producer: autopilot/$WORKFLOW_NAME
Work-Item: $WORK_ITEM
Change-Class: $CHANGE_CLASS"
fi

DEFAULT_PR_TARGET_BRANCH="main"
PR_TARGET_BRANCH=${PR_TARGET_BRANCH:-$DEFAULT_PR_TARGET_BRANCH}
# The workflow directory was resolved before input validation so decorated Prow
# jobs do not depend on their initial working directory.
JOB_USER="prow"
SERVICE_REPO=$SERVICE-controller
ORG_REPO=$GITHUB_ORG/$SERVICE-controller
# Clone the controller fork into the same directory clonerefs placed the
# code-generator / runtime / test-infra extra_refs, so `make kind-test` (via
# scripts/controller-setup.sh) can resolve them as siblings
REPO_ROOT="$(dirname "${CODEGEN_DIR:-/home/$JOB_USER/go/src/github.com/aws-controllers-k8s/code-generator}")"
SERVICE_REPO_DIR="$REPO_ROOT/$SERVICE-controller"
PR_SOURCE_BRANCH="$LOCAL_GIT_BRANCH"

echo "$SCRIPT_NAME][INFO] Running $WORKFLOW_LABEL workflow for service: $SERVICE, resource: $RESOURCE${FIELD:+, field: $FIELD}"
echo "$SCRIPT_NAME][INFO] Target repository: $GITHUB_ORG/$SERVICE-controller"

# The fork, push, PR head and commit identity are the token's account
# (utils/scripts/github-identity.sh), whatever GITHUB_ACTOR says.
# shellcheck source=utils/scripts/github-identity.sh
. "$WORKFLOW_DIR/utils/scripts/github-identity.sh"
if ! resolve_github_identity; then
  echo "$SCRIPT_NAME][ERROR] could not read the GitHub account of GITHUB_TOKEN" >&2
  set_result failed IDENTITY_LOOKUP_FAILED
  exit 1
fi
echo "$SCRIPT_NAME][INFO] GitHub account: $GITHUB_ACTOR"
# The agent's token must not be able to write the org's repository: the
# agent has a shell and the token, so an org writer's token would let it push
# to the controller itself. A token that can is a deployment error every
# rerun repeats: a person fixes it. Only an explicit false passes; a response
# without permissions ("unknown") cannot show the token is read-only.
if ! ORG_WRITE=$(gh api "repos/$GITHUB_ORG/$SERVICE_REPO" --jq '.permissions | if . == null or .push == null then "unknown" else (.push or .maintain or .admin) end'); then
  echo "$SCRIPT_NAME][ERROR] could not read the token's permissions on $GITHUB_ORG/$SERVICE_REPO" >&2
  set_result failed IDENTITY_LOOKUP_FAILED
  exit 1
fi
if [ "$ORG_WRITE" = "unknown" ]; then
  echo "$SCRIPT_NAME][ERROR] GitHub returned no permissions for $GITHUB_ACTOR on $GITHUB_ORG/$SERVICE_REPO, so the token cannot be shown not to write it; refusing to run the agent with it" >&2
  set_result needs_human IDENTITY_TOO_PRIVILEGED
  exit 1
fi
if [ "$ORG_WRITE" != "false" ]; then
  echo "$SCRIPT_NAME][ERROR] the token of $GITHUB_ACTOR can write $GITHUB_ORG/$SERVICE_REPO (permissions: $ORG_WRITE); refusing to run the agent with it" >&2
  set_result needs_human IDENTITY_TOO_PRIVILEGED
  exit 1
fi

USER_EMAIL="${GITHUB_ACTOR}@users.noreply.${GITHUB_DOMAIN:-"github.com"}"
if [ -n "${GITHUB_EMAIL_PREFIX}" ]; then
    USER_EMAIL="${GITHUB_EMAIL_PREFIX}+${USER_EMAIL}"
fi

# Configure the commit identity and use GitHub CLI as Git's credential helper,
# so authenticated remote URLs never contain the token.
git config --global user.name "${GITHUB_ACTOR}" >/dev/null
git config --global user.email "${USER_EMAIL}" >/dev/null
gh auth setup-git

mkdir -p "$REPO_ROOT" && cd "$REPO_ROOT"

# pr_comment posts a comment on the reviewed pull request (address-feedback).
pr_comment() {
  gh pr comment "$PR_NUMBER" -R "$ORG_REPO" "$@" >/dev/null
}

# issue_comment posts a comment on the bug report (fix-bug).
issue_comment() {
  gh issue comment "$ISSUE_NUMBER" -R "$REPO_OWNER/$REPO_NAME" "$@" >/dev/null
}

# regenerate_attribution refreshes ATTRIBUTION.md from go.mod before committing.
# It is a no-op when dependencies did not change and required when the agent
# added or bumped one, so it runs unconditionally rather than being left to the
# agent. attribution-gen is baked into the image. A failure is logged and
# skipped, matching cd/lib/attribution.sh.
regenerate_attribution() {
  echo -n "$SCRIPT_NAME][INFO] Generating ATTRIBUTION.md for $SERVICE_REPO ... "
  if attribution-gen --modfile "$SERVICE_REPO_DIR/go.mod" \
       --output "$SERVICE_REPO_DIR/ATTRIBUTION.md" >/dev/null 2>&1; then
    echo "ok"
  else
    echo "failed (skipping)"
  fi
}

if [ "$WORKFLOW_NAME" = "address-feedback" ]; then
  PR_NUMBER="$ISSUE_NUMBER"
  # The reviewed PR's repository, as reported by the review event.
  ORG_REPO="$REPO_OWNER/$REPO_NAME"
  echo "$SCRIPT_NAME][INFO] Fetching $ORG_REPO#$PR_NUMBER..."
  PR_JSON=$(gh pr view "$PR_NUMBER" -R "$ORG_REPO" \
    --json state,url,author,baseRefName,headRefName,headRefOid,headRepository,headRepositoryOwner,body)
  PR_STATE=$(jq -r .state <<<"$PR_JSON")
  PR_URL=$(jq -r .url <<<"$PR_JSON")
  PR_AUTHOR=$(jq -r .author.login <<<"$PR_JSON")
  BASE_REF=$(jq -r .baseRefName <<<"$PR_JSON")
  HEAD_REF=$(jq -r .headRefName <<<"$PR_JSON")
  HEAD_SHA=$(jq -r .headRefOid <<<"$PR_JSON")
  HEAD_REPO=$(jq -r .headRepository.name <<<"$PR_JSON")
  HEAD_OWNER=$(jq -r .headRepositoryOwner.login <<<"$PR_JSON")
  # An ACK Autopilot PR (its body has the Producer and Change-Class trailers
  # prow-job.sh writes) gets the same pre-push preflight as the run that
  # opened it, for that class. A /agent PR has none.
  PR_BODY=$(jq -r '.body // ""' <<<"$PR_JSON")
  FEEDBACK_CLASS=""
  if grep -qE '^Producer: autopilot/' <<<"$PR_BODY"; then
    FEEDBACK_CLASS=$(sed -n 's/^Change-Class: \([A-Za-z-]*\)$/\1/p' <<<"$PR_BODY" | tail -n 1)
    case "$FEEDBACK_CLASS" in
      SDK-bump|config-only|hand-written-code|new-resource) ;;
      *)
        echo "$SCRIPT_NAME][ERROR] $PR_URL is an ACK Autopilot PR with no valid Change-Class trailer" >&2
        set_result needs_human INVALID_INPUT "$PR_URL"
        exit 1
        ;;
    esac
  fi

  if [ "$PR_STATE" != "OPEN" ]; then
    echo "$SCRIPT_NAME][INFO] $PR_URL is $PR_STATE; nothing to do"
    set_result completed_no_change PR_NOT_OPEN "$PR_URL"
    exit 0
  fi
  # The job pushes to the PR's head branch, so the head repository must be
  # the PR author's fork and this job's token must belong to that author.
  TOKEN_USER="$GITHUB_ACTOR"
  if [ "${HEAD_OWNER,,}" != "${PR_AUTHOR,,}" ] || [ "${TOKEN_USER,,}" != "${PR_AUTHOR,,}" ]; then
    echo "$SCRIPT_NAME][ERROR] head repository owner ($HEAD_OWNER), PR author ($PR_AUTHOR) and token user ($TOKEN_USER) must match" >&2
    set_result needs_human IDENTITY_MISMATCH "$PR_URL"
    exit 1
  fi
  if [ "${HEAD_REPO,,}" != "${REPO_NAME,,}" ]; then
    echo "$SCRIPT_NAME][ERROR] head repository $HEAD_REPO does not match $REPO_NAME" >&2
    set_result needs_human IDENTITY_MISMATCH "$PR_URL"
    exit 1
  fi
  # fix-bug PRs carry no field and end in the issue they fix.
  FIX_BRANCH_RE="^$SERVICE-fix-$RESOURCE-(community|ack-private)-[0-9]+\$"
  if [ "$HEAD_REF" != "$LOCAL_GIT_BRANCH" ] && ! [[ -z "$FIELD" && "$HEAD_REF" =~ $FIX_BRANCH_RE ]]; then
    echo "$SCRIPT_NAME][ERROR] head branch $HEAD_REF does not match $LOCAL_GIT_BRANCH or $SERVICE-fix-$RESOURCE-<repo>-<issue>" >&2
    set_result needs_human BRANCH_MISMATCH "$PR_URL"
    exit 1
  fi
  if [ "$HEAD_SHA" != "$REVIEW_SHA" ]; then
    echo "$SCRIPT_NAME][INFO] PR head moved from $REVIEW_SHA to $HEAD_SHA after the review; not addressing it"
    set_result completed_no_change HEAD_MOVED "$PR_URL"
    pr_comment -b "This pull request changed after the review (reviewed \`${REVIEW_SHA:0:7}\`, head is now \`${HEAD_SHA:0:7}\`), so the agent did not address it. Submit a new review on the latest commit to have the feedback addressed."
    exit 0
  fi

  echo "$SCRIPT_NAME][INFO] cloning $HEAD_OWNER/$HEAD_REPO at $HEAD_REF..."
  gh repo clone "$HEAD_OWNER/$HEAD_REPO" "$SERVICE_REPO_DIR" -- --quiet --branch "$HEAD_REF"
  cd "$SERVICE_REPO_DIR"
  if [ "$(git rev-parse HEAD)" != "$HEAD_SHA" ]; then
    echo "$SCRIPT_NAME][ERROR] cloned $HEAD_REF is not at $HEAD_SHA" >&2
    set_result failed CLONE_MISMATCH "$PR_URL"
    exit 1
  fi
  # The merge base with the PR's base branch, so `git diff PR_BASE_SHA..HEAD`
  # shows only this PR's changes.
  git fetch --quiet "https://github.com/$ORG_REPO.git" "$BASE_REF"
  PR_BASE_SHA=$(git merge-base HEAD FETCH_HEAD)

  # Collect the feedback here, not in the agents, so the agents never call
  # GitHub and only allowed authors' text reaches them.
  FEEDBACK_FILE="${FEEDBACK_FILE:-/tmp/ack-feedback.md}"
  # Review threads the job may reply in, chosen here before the agents run.
  FEEDBACK_TARGETS_FILE="/tmp/ack-feedback-targets.json"
  if ! FEEDBACK_COUNT=$(python "$WORKFLOW_DIR/workflows/feedback.py" \
      --owner "$REPO_OWNER" --repo "$REPO_NAME" --number "$PR_NUMBER" \
      --review-id "$REVIEW_ID" --team-members "$TEAM_MEMBERS" \
      --pr-author "$PR_AUTHOR" --output "$FEEDBACK_FILE" \
      --targets-output "$FEEDBACK_TARGETS_FILE"); then
    set_result failed FEEDBACK_COLLECTION_FAILED "$PR_URL"
    pr_comment -b "The agent could not collect this feedback. See job \`${PROW_JOB_ID:-unknown}\` for details."
    exit 1
  fi
  echo "$SCRIPT_NAME][INFO] collected $FEEDBACK_COUNT feedback item(s) into $FEEDBACK_FILE"
  if [ "$FEEDBACK_COUNT" = "0" ]; then
    echo "$SCRIPT_NAME][INFO] no unresolved feedback from team members; nothing to do"
    set_result completed_no_change NO_FEEDBACK "$PR_URL"
    pr_comment -b "The agent found no unresolved feedback from team members to address."
    exit 0
  fi
  # The harness writes the reply writer's per-item replies here.
  FEEDBACK_REPLIES_FILE="/tmp/ack-feedback-replies.json"
  export PR_URL PR_BASE_SHA FEEDBACK_FILE FEEDBACK_REPLIES_FILE
else
  # Create a fork of the repository
  echo "$SCRIPT_NAME][INFO] forking and cloning $GITHUB_ORG/$SERVICE_REPO... "
  if ! gh repo fork "$GITHUB_ORG/$SERVICE_REPO" --clone=true >/dev/null; then
  echo ""
  echo "$SCRIPT_NAME][ERROR] failed to fork and clone $GITHUB_ORG/$SERVICE_REPO. Exiting "
  set_result failed FORK_FAILED
  exit 1
  fi
  echo "ok"

  # Sync the fork's main with upstream before branching.
  cd "$SERVICE_REPO_DIR"
  gh repo sync "$GITHUB_ACTOR/$SERVICE_REPO" --branch main --force >/dev/null
  git fetch origin main >/dev/null
  git reset --hard origin/main >/dev/null
  # What the PR will merge into; the preflight diffs the agent's commit from it.
  PREFLIGHT_BASE_SHA=$(git rev-parse HEAD)
fi

# Pre-push preflight for runs ACK Autopilot started, and for address-feedback
# runs on an ACK Autopilot PR (FEEDBACK_CLASS, from its trailers): ack-dod's
# git-only checks (path-allowlist, code-scan, leak-inventory, sdk-pin) on the
# agent's commit before it reaches the fork, which is public. Built here,
# before the agent runs, so a build failure costs no tokens. It is advisory:
# it runs in the same pod, as the same user, as an agent that has a shell and
# the token, so the agent could push without it or replace the binary. It
# checks the harness's own push only; the separate, signed ack-dod job still
# gates the PR. A /agent run (no work item) and an address-feedback run on a
# person's PR get no preflight.
PREFLIGHT_BIN=""
if { [ -n "$WORK_ITEM" ] && [ "$WORKFLOW_NAME" != "address-feedback" ]; } || [ -n "${FEEDBACK_CLASS:-}" ]; then
  PREFLIGHT_SRC="${TEST_INFRA_DIR:-$REPO_ROOT/test-infra}"
  PREFLIGHT_BIN="/tmp/ack-preflight/ack-build-tools"
  echo "$SCRIPT_NAME][INFO] Building the pre-push preflight from $PREFLIGHT_SRC..."
  mkdir -p "$(dirname "$PREFLIGHT_BIN")"
  if ! (cd "$PREFLIGHT_SRC" && go build -mod=mod -o "$PREFLIGHT_BIN" ./prow/jobs/tools/cmd); then
    echo "$SCRIPT_NAME][ERROR] could not build the pre-push preflight" >&2
    set_result failed PREFLIGHT_UNAVAILABLE
    exit 1
  fi
fi

if [ "$WORKFLOW_NAME" = "fix-bug" ]; then
  # Collect the report here, not in the agents, so the agents never call
  # GitHub and only the report and trusted comments reach them.
  ISSUE_FILE="${ISSUE_FILE:-/tmp/ack-issue.md}"
  echo "$SCRIPT_NAME][INFO] Collecting $REPO_OWNER/$REPO_NAME#$ISSUE_NUMBER into $ISSUE_FILE..."
  if ! ISSUE_URL=$(python "$WORKFLOW_DIR/workflows/issue.py" \
      --owner "$REPO_OWNER" --repo "$REPO_NAME" --number "$ISSUE_NUMBER" \
      --output "$ISSUE_FILE"); then
    issue_comment -b "The agent could not read this issue. See job \`${PROW_JOB_ID:-unknown}\` for details."
    exit 1
  fi
  # The harness writes why it stopped here when it opens no PR.
  AGENT_OUTCOME_FILE="/tmp/ack-agent-outcome.md"
  export ISSUE_URL ISSUE_FILE AGENT_OUTCOME_FILE
fi

cd "$WORKFLOW_DIR"

# Point the workflow at the forked controller checkout this script later commits
# and pushes, so edits land in exactly that tree (otherwise CONTROLLER_DIR would
# default to the agents package cwd).
export CONTROLLER_DIR="$SERVICE_REPO_DIR"

# code-generator's `make build-controller` defaults the controller source path to
# <code-generator>/../<service>-controller, but the fork lives under a different
# parent ($REPO_ROOT) than the clonerefs-mounted deps. Point it explicitly at the
# forked checkout so code generation writes into the tree this script commits.
export SERVICE_CONTROLLER_SOURCE_PATH="$CONTROLLER_DIR"

# code-generator and ack-dev-skills are delivered to this pod as Prow extra_refs
# cloned by the clonerefs init container. The agent-plugin sets CODEGEN_DIR /
# ACK_DEV_SKILLS_DIR explicitly; default to the standard clonerefs paths here so a
# manual/local run still resolves them.
export CODEGEN_DIR="${CODEGEN_DIR:-/home/$JOB_USER/go/src/github.com/aws-controllers-k8s/code-generator}"
export ACK_DEV_SKILLS_DIR="${ACK_DEV_SKILLS_DIR:-/home/$JOB_USER/go/src/github.com/aws-controllers-k8s/ack-dev-skills}"

# Where the workflow writes the composed PR description; used for `gh pr create
# -F` below (falls back to a static body if the workflow didn't produce one).
export PR_BODY_FILE="${PR_BODY_FILE:-/tmp/ack-pr-body.md}"

# Where the workflow writes a validated commit message (fix-bug only); the
# static COMMIT_MSG is used when it is empty.
export COMMIT_MSG_FILE="${COMMIT_MSG_FILE:-/tmp/ack-commit-msg.txt}"
: > "$COMMIT_MSG_FILE"

# E2E setup, only when RUN_E2E=true (the agent-plugin sets it on the e2e pod). The
# workflow runs `make kind-test` in-process, so Docker and the sandbox test-role
# must be ready before `python -m workflows` is invoked below.
if [ "${RUN_E2E,,}" = "true" ]; then
  export AWS_REGION="${AWS_REGION:-us-west-2}"
  export AWS_DEFAULT_REGION="${AWS_DEFAULT_REGION:-$AWS_REGION}"

  # Start Docker-in-Docker, mirroring prow/jobs/images/wrapper.sh. The image
  # disables cgroupfs_mount and forces iptables-legacy so kind's nodes boot here.
  echo "$SCRIPT_NAME][INFO] RUN_E2E=true: starting Docker-in-Docker..."
  sysctl net.ipv6.conf.all.disable_ipv6=0 || true
  sysctl net.ipv6.conf.all.forwarding=1 || true
  modprobe -v ip6table_nat || true
  sed -i 's|ulimit -Hn|ulimit -n|' /etc/init.d/docker || true
  service docker start
  WAIT_N=0
  until docker ps -q >/dev/null 2>&1; do
    if [ "$WAIT_N" -ge 5 ]; then
      echo "$SCRIPT_NAME][ERROR] Docker daemon did not become ready; e2e cannot run"
      set_result failed E2E_SETUP_FAILED
      exit 1
    fi
    WAIT_N=$((WAIT_N + 1))
    echo "$SCRIPT_NAME][INFO] waiting for Docker (${WAIT_N})..."
    sleep "$WAIT_N"
  done
  echo "$SCRIPT_NAME][INFO] Docker-in-Docker ready"

  if ! { aws ecr-public get-login-password --region us-east-1 \
       | docker login --username AWS --password-stdin public.ecr.aws; } >/dev/null 2>&1; then
    echo "$SCRIPT_NAME][INFO] ECR Public login unavailable; continuing without it"
  fi

  ASSUMED_ROLE_ARN=$(aws ssm get-parameter --name /ack/prow/agent-e2e-role \
    --query Parameter.Value --output text) || {
    echo "$SCRIPT_NAME][ERROR] could not read /ack/prow/agent-e2e-role from SSM; e2e cannot run"
    set_result failed E2E_SETUP_FAILED
    exit 1
  }
  export ASSUMED_ROLE_ARN
  echo "$SCRIPT_NAME][INFO] Exported ASSUMED_ROLE_ARN for e2e"

  # The e2e harness runs the AWS CLI via `daws` — a nested container inside DinD
  # that cannot reach the EKS Pod Identity credential endpoint. Resolve this pod's
  # own (workflow-runner) Pod Identity credentials into static env vars so daws can
  # authenticate; the harness then assumes ASSUMED_ROLE_ARN from them for the tests.
  CREDS_ENV=$(aws configure export-credentials --format env) || {
    echo "$SCRIPT_NAME][ERROR] could not export static AWS credentials for daws; e2e cannot run"
    set_result failed E2E_SETUP_FAILED
    exit 1
  }
  eval "$CREDS_ENV"
  echo "$SCRIPT_NAME][INFO] Exported static AWS credentials for daws"
fi

# Run the workflow command
echo "$SCRIPT_NAME][INFO] Starting workflow"
# Forward optional args only when provided, so the workflow's own defaults apply
# otherwise (DEFAULT_MODEL_ID; SDK version auto-detected).
WORKFLOW_ARGS=("$WORKFLOW_COMMAND" --service "$SERVICE" --resource "$RESOURCE")
[ -n "$FIELD" ] && WORKFLOW_ARGS+=(--field "$FIELD")
[ -n "$MODEL" ] && WORKFLOW_ARGS+=(--model "$MODEL")
[ -n "$AWS_SDK_VERSION" ] && WORKFLOW_ARGS+=(--aws-sdk-version "$AWS_SDK_VERSION")

if [ "$WORKFLOW_NAME" = "address-feedback" ]; then
  if ! python -m workflows "${WORKFLOW_ARGS[@]}"; then
    pr_comment -b "The agent could not address this feedback: the workflow failed. See job \`${PROW_JOB_ID:-unknown}\` for details."
    exit 1
  fi
  echo "$SCRIPT_NAME][INFO] $WORKFLOW_LABEL workflow completed successfully"

  cd "$SERVICE_REPO_DIR"
  # The agents are told to leave their changes uncommitted. If one committed
  # or amended anyway, HEAD is no longer the PR head: an amended HEAD cannot
  # be pushed without --force, and the check below would see a clean tree.
  # A soft reset keeps every change, staged, on top of the PR head.
  if [ "$(git rev-parse HEAD)" != "$HEAD_SHA" ]; then
    echo "$SCRIPT_NAME][INFO] the workflow moved HEAD off ${HEAD_SHA:0:7}; folding its commits into one new commit"
    git reset --soft "$HEAD_SHA"
  fi
  regenerate_attribution
  # Same rule as roles/e2e.py controller_has_changes: regeneration rewrites
  # ack-generate-metadata.yaml and pkg/version/version.go with code-generator
  # build info on every run, so on their own they are not a change. The
  # pattern must match REGEN_ONLY_PATHS there. Porcelain lines are "XY path";
  # cut drops the status columns. Captured rather than piped into `grep -q`,
  # which can exit early and fail the pipeline under pipefail.
  CHANGES=$(git status --porcelain | cut -c4- \
    | grep -vE '^(apis/[^/]+/ack-generate-metadata\.yaml|pkg/version/version\.go)$' || true)
  if [ -n "$CHANGES" ]; then
    echo "$SCRIPT_NAME][INFO] Committing changes..."
    git add -A >/dev/null
    git commit -m "$COMMIT_MSG" >/dev/null
    if [ -n "$PREFLIGHT_BIN" ]; then
      echo "$SCRIPT_NAME][INFO] Running the pre-push preflight ($FEEDBACK_CLASS)..."
      set +e
      "$PREFLIGHT_BIN" autopilot preflight --repo-dir "$SERVICE_REPO_DIR" \
        --base-ref "$PR_BASE_SHA" --head-ref HEAD --change-class "$FEEDBACK_CLASS" \
        --report-out "${ARTIFACTS:-/tmp/ack-test-logs}/preflight.txt"
      PREFLIGHT_CODE=$?
      set -e
      if [ "$PREFLIGHT_CODE" != 0 ]; then
        PREFLIGHT_REASON=PREFLIGHT_UNAVAILABLE
        [ "$PREFLIGHT_CODE" = 1 ] && PREFLIGHT_REASON=PREFLIGHT_FAILED
        echo "$SCRIPT_NAME][ERROR] the pre-push preflight did not pass (exit $PREFLIGHT_CODE); not pushing" >&2
        set_result failed "$PREFLIGHT_REASON" "$PR_URL"
        pr_comment -b "The agent could not address this feedback: its change did not pass the pre-push checks. See job \`${PROW_JOB_ID:-unknown}\` for details."
        exit 1
      fi
    fi
    # No --force: if the branch moved during the run, the push fails instead
    # of overwriting someone else's commits.
    echo "$SCRIPT_NAME][INFO] Pushing to $HEAD_OWNER/$HEAD_REPO:$HEAD_REF..."
    if ! git push "https://github.com/$HEAD_OWNER/$HEAD_REPO.git" \
         "HEAD:refs/heads/$HEAD_REF"; then
      set_result failed PUSH_FAILED "$PR_URL"
      pr_comment -b "The agent addressed this feedback but could not push the changes. See job \`${PROW_JOB_ID:-unknown}\` for details, then submit a new review to try again."
      exit 1
    fi
    PUSHED_SHA=$(git rev-parse HEAD)
    STATUS_LINE="Pushed $PUSHED_SHA to address this feedback."
    FEEDBACK_OUTCOME=(pr_updated "" "$PR_URL")
  else
    STATUS_LINE="No code changes were needed for this feedback."
    FEEDBACK_OUTCOME=(completed_no_change NO_CODE_CHANGE "$PR_URL")
  fi

  # Reply in the review threads this run addressed. Reached only after a
  # successful push or a run with no code change, so a reply never describes
  # a commit that did not land. reply.py answers only threads feedback.py
  # listed, and a failed reply does not fail the job.
  if [ -s "$FEEDBACK_REPLIES_FILE" ] && [ -s "$FEEDBACK_TARGETS_FILE" ]; then
    THREAD_REPLIES=$(python "$WORKFLOW_DIR/workflows/reply.py" \
      --targets "$FEEDBACK_TARGETS_FILE" --replies "$FEEDBACK_REPLIES_FILE") || THREAD_REPLIES=0
    echo "$SCRIPT_NAME][INFO] Posted $THREAD_REPLIES review thread reply(ies)"
  fi

  # The marker tells workflows/feedback.py where the next run's conversation
  # feedback starts. Keep it in sync with REPLY_MARKER there.
  REPLY_FILE="/tmp/ack-feedback-reply.md"
  {
    echo "$STATUS_LINE"
    echo
    if [ -s "$PR_BODY_FILE" ]; then
      cat "$PR_BODY_FILE"
    else
      echo "The agent addressed the review feedback."
    fi
    echo
    echo "<!-- ack-agent:feedback-reply -->"
  } > "$REPLY_FILE"
  # Record the outcome before commenting: a failed comment exits the job under
  # set -e, and the outcome must already be in agent-result.json by then.
  set_result "${FEEDBACK_OUTCOME[@]}"
  pr_comment -F "$REPLY_FILE"
  echo "$SCRIPT_NAME][INFO] Posted the reply on $PR_URL"
  exit 0
fi

if [ "$WORKFLOW_NAME" = "fix-bug" ]; then
  # The agents read text from the issue, so they run without the GitHub
  # token. This script keeps it for the push and the pull request below.
  if ! env -u GITHUB_TOKEN -u GH_TOKEN python -m workflows "${WORKFLOW_ARGS[@]}"; then
    OUTCOME_BODY="The agent did not open a pull request for this bug."
    if [ -s "$AGENT_OUTCOME_FILE" ]; then
      OUTCOME_BODY+=$'\n\n'"$(head -c 4000 "$AGENT_OUTCOME_FILE")"
    fi
    OUTCOME_BODY+=$'\n\n'"See job \`${PROW_JOB_ID:-unknown}\` for the full report."
    issue_comment -b "$OUTCOME_BODY"
    exit 1
  fi
else
  python -m workflows "${WORKFLOW_ARGS[@]}"
fi
echo "$SCRIPT_NAME][INFO] $WORKFLOW_LABEL workflow completed successfully"

cd "$SERVICE_REPO_DIR"
regenerate_attribution

# Same rule as the address-feedback path above and roles/e2e.py
# controller_has_changes: files regeneration always rewrites are not a change.
CHANGES=$(git status --porcelain | cut -c4- \
  | grep -vE '^(apis/[^/]+/ack-generate-metadata\.yaml|pkg/version/version\.go)$' || true)
if [ -z "$CHANGES" ]; then
  echo "$SCRIPT_NAME][INFO] the workflow made no controller changes; no pull request to open"
  if [ -n "$WORK_ITEM" ]; then
    # An LLM run cannot tell "nothing was needed" from "the agent did not
    # manage it", so it never closes a Dispatcher item: a person does.
    set_result needs_human NO_CODE_CHANGE
    exit 1
  fi
  set_result completed_no_change NO_CODE_CHANGE
  # A /agent run: tell the person who asked, on the issue they asked on. The
  # agent-plugin sets ISSUE_NUMBER, REPO_OWNER and REPO_NAME.
  if [[ "${ISSUE_NUMBER:-}" =~ ^[1-9][0-9]*$ && "${REPO_OWNER:-}" =~ ^[A-Za-z0-9-]+$ && "${REPO_NAME:-}" =~ ^[A-Za-z0-9._-]+$ ]]; then
    gh api "repos/$REPO_OWNER/$REPO_NAME/issues/$ISSUE_NUMBER/comments" \
      -f body="The $WORKFLOW_LABEL workflow finished without controller changes, so no pull request was opened. See job \`${PROW_JOB_ID:-unknown}\` for details." >/dev/null \
      || echo "$SCRIPT_NAME][WARN] could not comment on $REPO_OWNER/$REPO_NAME#$ISSUE_NUMBER" >&2
  fi
  exit 0
fi

# Create a new branch
echo "$SCRIPT_NAME][INFO] Creating a new branch..."
git checkout -b "$LOCAL_GIT_BRANCH" >/dev/null

# Commit changes
echo "$SCRIPT_NAME][INFO] Committing changes..."
git add -A >/dev/null
if [ "$WORKFLOW_NAME" = "fix-bug" ] && [ -s "$COMMIT_MSG_FILE" ]; then
  printf '\nFixes %s/%s#%s\n' "$REPO_OWNER" "$REPO_NAME" "$ISSUE_NUMBER" >> "$COMMIT_MSG_FILE"
  COMMIT_MSG=$(head -n 1 "$COMMIT_MSG_FILE")
  git commit -a -F "$COMMIT_MSG_FILE" >/dev/null
else
  COMMIT_ARGS=(-m "$COMMIT_MSG")
  [ -n "$TRAILERS" ] && COMMIT_ARGS+=(-m "$TRAILERS")
  git commit "${COMMIT_ARGS[@]}" >/dev/null
fi

# This script pushes only if the preflight passes (see above: it checks the
# harness's push, not the agent, which shares the pod and the token). Exit 1
# is a failing check, 2 is no decision; both are a failed run, which the
# Dispatcher retries.
if [ -n "$PREFLIGHT_BIN" ]; then
  echo "$SCRIPT_NAME][INFO] Running the pre-push preflight..."
  PREFLIGHT_ARGS=(autopilot preflight --repo-dir "$SERVICE_REPO_DIR"
    --base-ref "$PREFLIGHT_BASE_SHA" --head-ref HEAD --change-class "$CHANGE_CLASS"
    --report-out "${ARTIFACTS:-/tmp/ack-test-logs}/preflight.txt")
  [ -s "$PR_BODY_FILE" ] && PREFLIGHT_ARGS+=(--pr-body-file "$PR_BODY_FILE")
  set +e
  "$PREFLIGHT_BIN" "${PREFLIGHT_ARGS[@]}"
  PREFLIGHT_CODE=$?
  set -e
  case "$PREFLIGHT_CODE" in
    0) ;;
    1)
      echo "$SCRIPT_NAME][ERROR] the pre-push preflight blocked this commit; not pushing" >&2
      set_result failed PREFLIGHT_FAILED
      exit 1
      ;;
    *)
      echo "$SCRIPT_NAME][ERROR] the pre-push preflight could not decide (exit $PREFLIGHT_CODE); not pushing" >&2
      set_result failed PREFLIGHT_UNAVAILABLE
      exit 1
      ;;
  esac
fi

# Push changes to the forked repository
echo "$SCRIPT_NAME][INFO] Pushing changes to the forked repository..."
if ! git push --force "https://github.com/$GITHUB_ACTOR/$SERVICE_REPO.git" \
     "$LOCAL_GIT_BRANCH:$PR_SOURCE_BRANCH"; then
  set_result failed PUSH_FAILED
  exit 1
fi

# fetch all remotes to bring changes locally
git fetch --all >/dev/null
# set local branch to track origin(PR source)
git branch "$LOCAL_GIT_BRANCH" --set-upstream-to origin/"$PR_SOURCE_BRANCH" >/dev/null
# sync local branch with the origin, if there is a diff the gh pr command
# prompts for user input
git pull --rebase >/dev/null

# Prefer the workflow-composed PR description (summary + key design decisions);
# fall back to a static body if it wasn't produced.
if [ "$WORKFLOW_NAME" = "fix-bug" ]; then
  if [ ! -s "$PR_BODY_FILE" ]; then
    echo "ACK Agent fix for a $RESOURCE bug in $SERVICE-controller" > "$PR_BODY_FILE"
  fi
  # Link the report; GitHub closes it when the pull request merges.
  printf '\n\nFixes %s/%s#%s\n' "$REPO_OWNER" "$REPO_NAME" "$ISSUE_NUMBER" >> "$PR_BODY_FILE"
fi
if [ ! -s "$PR_BODY_FILE" ]; then
  if [ -n "$FIELD" ]; then
    echo "ACK Agent changes adding $FIELD to $RESOURCE in $SERVICE-controller" > "$PR_BODY_FILE"
  else
    echo "ACK Agent changes adding $RESOURCE to $SERVICE-controller" > "$PR_BODY_FILE"
  fi
fi
# A new-resource PR says what the Autopilot gate does not check (#1235
# review). The harness writes it, not the agent: ack-dod's not_covered for
# the class (dod/classes.go; a Go test keeps the lists equal) and the review
# steps that stay a person's.
if [ -n "$WORK_ITEM" ] && [ "$CHANGE_CLASS" = "new-resource" ]; then
  cat >> "$PR_BODY_FILE" <<'NOT_GATED'


## Not gated by Autopilot

The ack-dod gate on this PR does not run or check these; a maintainer does:

- real-aws-e2e
- behavior-probe
- plan-schema-hash
- crud-tags-adoption-e2e
- iam-recommended-policy
- aws-resource-leak-check
- verify-attribution

It also does not check that the e2e test covers create, read, update and
delete, that `config/iam` grants enough, or the `generator.yaml` field
configuration (tags, `is_primary_key`, references, `terminal_codes`, renames).
NOT_GATED
fi
# The blank line ends the paragraph before it (the harness body has no
# trailing newline), so git interpret-trailers finds the block.
[ -n "$TRAILERS" ] && printf '\n\n%s\n' "$TRAILERS" >> "$PR_BODY_FILE"

# A retried run pushes to the same branch, whose pull request may still be
# open: reuse it rather than fail on "a pull request already exists".
# A failed lookup falls back to creating one (which then fails visibly if a
# pull request does exist) rather than killing the job after the push.
PR_URL=$(gh pr list -R "$ORG_REPO" --head "$PR_SOURCE_BRANCH" --base "$PR_TARGET_BRANCH" \
  --author "$GITHUB_ACTOR" --state open --json url --jq '.[0].url // ""') || PR_URL=""
# A run ACK Autopilot started opens a draft: the Dispatcher's GATING pass marks
# it ready once its own ack-dod job passes on this head. A /agent run
# keeps today's ready PR.
DRAFT_ARGS=()
[ -n "$WORK_ITEM" ] && DRAFT_ARGS=(--draft)
if [ -n "$PR_URL" ]; then
  echo "$SCRIPT_NAME][INFO] Reusing the open pull request $PR_URL"
  # A pull request this item's Autopilot runs own (its body carries their
  # trailers) gets this run's body, so the squash merge carries this run's
  # description and trailers. Any other one keeps its body, which a person
  # may have edited, and gets the new description as a comment.
  OLD_BODY=$(gh pr view "$PR_URL" -R "$ORG_REPO" --json body --jq .body) || OLD_BODY=""
  if [ -n "$WORK_ITEM" ] && grep -qxF "Producer: autopilot/$WORKFLOW_NAME" <<<"$OLD_BODY" \
       && grep -qxF "Work-Item: $WORK_ITEM" <<<"$OLD_BODY"; then
    gh pr edit "$PR_URL" -R "$ORG_REPO" -F "$PR_BODY_FILE" >/dev/null \
      || echo "$SCRIPT_NAME][WARN] could not refresh the body of $PR_URL" >&2
  else
    {
      echo "Job \`${PROW_JOB_ID:-unknown}\` updated this branch. Its description:"
      echo
      cat "$PR_BODY_FILE"
    } | gh pr comment "$PR_URL" -R "$ORG_REPO" -F - >/dev/null \
      || echo "$SCRIPT_NAME][WARN] could not comment on $PR_URL" >&2
  fi
  # The new head has no verdict yet: back to draft until GATING passes. It
  # fails harmlessly when the PR is a draft already.
  if [ -n "$WORK_ITEM" ]; then
    gh pr ready "$PR_URL" -R "$ORG_REPO" --undo >/dev/null 2>&1 \
      || echo "$SCRIPT_NAME][INFO] $PR_URL is a draft already (or could not be made one)"
  fi
else
  echo "$SCRIPT_NAME][INFO] Creating a new pull request for $ORG_REPO , from $PR_SOURCE_BRANCH -> $PR_TARGET_BRANCH branch... "
  if ! PR_URL=$(gh pr create -R "$ORG_REPO" -t "$COMMIT_MSG" -F "$PR_BODY_FILE" \
       -B "$PR_TARGET_BRANCH" --head "$GITHUB_ACTOR:$PR_SOURCE_BRANCH" "${DRAFT_ARGS[@]}"); then
    echo ""
    echo "gh.sh][ERROR] Failed to create pull request. Exiting... "
    set_result failed PR_CREATE_FAILED
    exit 1
  fi
fi
echo "ok: $PR_URL"
set_result pr_opened "" "$PR_URL"
if [ "$WORKFLOW_NAME" = "fix-bug" ]; then
  # The PR is open; a failed comment must not fail the job.
  issue_comment -b "The pull request for this bug is $PR_URL." \
    || echo "$SCRIPT_NAME][INFO] could not comment on $REPO_OWNER/$REPO_NAME#$ISSUE_NUMBER"
fi
