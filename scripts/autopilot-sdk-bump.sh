#!/usr/bin/env bash
# One ACK Autopilot sdk-bump run (ack-build-tools autopilot sdk-bump) for
# one controller: regenerate at the ledger item's SDK model, gate with ack-dod,
# and publish a draft PR from autopilot/<service>/sdk-bump.
#
# Rendered only for services in jobs_config.yaml autopilot_sdk_bump_services
# (empty in Phase 1). AUTOPILOT_SDK_BUMP_WRITE=true adds --write; anything else
# is a dry run that writes nothing to GitHub and pushes nothing.
#
# Environment:
#   SERVICE                        service alias (required)
#   SDK_TO, WORK_ITEM              target and key hash (the launcher passes them);
#                                  unset = the service's open item in the ledger,
#                                  read before any clone (none: exit 0, NO_BUMP_ITEM)
#   AUTOPILOT_SDK_BUMP_MODE        bump (default) or refresh
#   AUTOPILOT_SDK_BUMP_WRITE       "true" to push and write to GitHub
#   AUTOPILOT_ORG                  default aws-controllers-k8s
#   AUTOPILOT_LEDGER_REPO_NAME     default ack-private (read only)
#   AUTOPILOT_CRD_COMPAT_REF       code-generator ref with crd-compat-check
#                                  --output json (default CRD_COMPAT_RELEASE)
#   AUTOPILOT_GIT_NAME/EMAIL/LOGIN default ack-bot / ack-bot@users.noreply.github.com / ack-bot
#   GITHUB_TOKEN                   ack-bot's token (preset-github-secrets);
#                                  moved to a 0600 file and unset first
#   ARTIFACTS                      set by Prow
#
# The clones, builds and the gate run code this job does not control, so the
# token is in no environment they inherit: ack-build-tools reads the file
# (--github-token-file) and hands it to the GitHub API client and git push
# alone. The push guard limits what ack-build-tools pushes; it does not limit
# what the token can do. So every build step runs as the build sandbox's uid
# (autopilot-dod-sandbox.sh, --build-sandbox): installing attribution-gen,
# building crd-compat's ack-generate, and in ack-build-tools the regeneration,
# attribution-gen, crd-compat-check and the gate's regen-clean and build
# check. That uid cannot read the root-only token file or the root
# processes' environment. git, the GitHub client and the push stay root.
#
# Do not add `set -x`: the ledger clone's header carries the token.
set -euo pipefail
unset GIT_TRACE GIT_TRACE_CURL GIT_CURL_VERBOSE GIT_TRACE_PACKET GIT_TRACE_SETUP \
  GIT_TRACE2 GIT_TRACE2_EVENT GIT_TRACE2_PERF

: "${SERVICE:?SERVICE must be set}"
ORG="${AUTOPILOT_ORG:-aws-controllers-k8s}"
LEDGER_REPO_NAME="${AUTOPILOT_LEDGER_REPO_NAME:-ack-private}"
# The code-generator release crd-compat-check runs from: the first one with
# `crd-compat-check --output json` (code-generator#768). Empty until
# that release exists, so a bump records needs_human CRD_COMPAT_UNPINNED
# rather than run whatever main is that day.
CRD_COMPAT_RELEASE=""
CRD_COMPAT_REF="${AUTOPILOT_CRD_COMPAT_REF:-$CRD_COMPAT_RELEASE}"
MODE="${AUTOPILOT_SDK_BUMP_MODE:-bump}"
WRITE="${AUTOPILOT_SDK_BUMP_WRITE:-false}"
ARTIFACTS="${ARTIFACTS:-/tmp/artifacts}"
# attribution-gen regenerates ATTRIBUTION.md with go.mod. v0.0.4 is
# awslabs/attribution-gen HEAD (0920d0ac), which the verify-attribution image
# builds, so both produce the same file.
ATTRIBUTION_GEN_VERSION="v0.0.4"
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TEST_INFRA_DIR="$(cd "$DIR/.." && pwd)"
WORK="$(mktemp -d)"
mkdir -p "$ARTIFACTS"

secrets="$(mktemp -d)"
chmod 700 "$secrets"
trap 'rm -rf "$secrets"' EXIT
token=()
if [ -n "${GITHUB_TOKEN:-}" ]; then
  ( umask 077; printf '%s' "$GITHUB_TOKEN" > "$secrets/token" )
  token=(--github-token-file "$secrets/token")
fi
unset GITHUB_TOKEN GH_TOKEN GIT_ASKPASS
export GIT_TERMINAL_PROMPT=0
clone() { git -c credential.helper= clone -q "$@"; }
SANDBOX="$DIR/autopilot-dod-sandbox.sh"
# sandbox_dir creates dir, root-owned and writable by the sandbox's group, for
# a sandboxed build step's output.
sandbox_dir() { mkdir -p "$1" && chgrp 65532 "$1" && chmod 0775 "$1"; }

(cd "$TEST_INFRA_DIR" && go build -mod=mod -o /tmp/ack-build-tools ./prow/jobs/tools/cmd)
ledger=()
# The header goes in this one git's environment (GIT_CONFIG_*), never on a
# command line.
if [ -s "$secrets/token" ] && GIT_CONFIG_COUNT=1 GIT_CONFIG_KEY_0=http.https://github.com/.extraheader \
  GIT_CONFIG_VALUE_0="Authorization: Basic $(printf 'x-access-token:%s' "$(cat "$secrets/token")" | base64 | tr -d '\n')" \
  git -c credential.helper= clone -q --depth 1 "https://github.com/$ORG/$LEDGER_REPO_NAME.git" "$WORK/ledger"; then
  ledger=(--ledger-dir "$WORK/ledger/autopilot")
elif [ -n "${SDK_TO:-}" ]; then
  echo "autopilot-sdk-bump: ledger not readable; server-default dependents are unknown and the merge stays blocked" >&2
else
  echo "autopilot-sdk-bump: ledger not readable; no open item can be read (LEDGER_UNAVAILABLE)" >&2
fi

base=(autopilot sdk-bump --service "$SERVICE" --mode "$MODE" --org "$ORG" --artifacts-dir "$ARTIFACTS")
if [ -z "${SDK_TO:-}" ]; then
  # Most days there is no item: read the ledger before any clone or build.
  set +e
  /tmp/ack-build-tools "${base[@]}" --from-ledger ${ledger[@]+"${ledger[@]}"} --resolve-to "$WORK/item"
  code=$?
  set -e
  if [ ! -s "$WORK/item" ]; then
    echo "autopilot-sdk-bump: no item to run; exit code $code"
    exit "$code"
  fi
  SDK_TO="$(sed -n 's/^sdk_to=//p' "$WORK/item")"
  WORK_ITEM="$(sed -n 's/^work_item=//p' "$WORK/item")"
fi

clone "https://github.com/$ORG/${SERVICE}-controller.git" "$WORK/controller"
args=("${base[@]}" --controller-dir "$WORK/controller" --cache-dir "$WORK/cache"
  --bot-name "${AUTOPILOT_GIT_NAME:-ack-bot}" --bot-email "${AUTOPILOT_GIT_EMAIL:-ack-bot@users.noreply.github.com}"
  --bot-login "${AUTOPILOT_GIT_LOGIN:-ack-bot}" ${ledger[@]+"${ledger[@]}"}
  --sdk-to "$SDK_TO" --work-item "${WORK_ITEM:?WORK_ITEM must come with SDK_TO}" --change-class SDK-bump)
# A refresh only re-reads the open PR's merge block: no regeneration.
if [ "$MODE" = "bump" ]; then
  clone "https://github.com/$ORG/code-generator.git" "$WORK/code-generator"
  clone "https://github.com/$ORG/runtime.git" "$WORK/runtime"
  sandbox_dir "$WORK/bin"
  (cd "$WORK/bin" && "$SANDBOX" env GOBIN="$WORK/bin" go install "github.com/awslabs/attribution-gen@$ATTRIBUTION_GEN_VERSION")
  args+=(--codegen-repo "$WORK/code-generator" --runtime-repo "$WORK/runtime" --attribution-gen "$WORK/bin/attribution-gen"
    --build-sandbox "$SANDBOX")
  if [ -n "$CRD_COMPAT_REF" ]; then
    git -C "$WORK/code-generator" worktree add -q --detach "$WORK/crd-compat" "$CRD_COMPAT_REF"
    sandbox_dir "$WORK/crd-compat/bin"
    (cd "$WORK/crd-compat" && "$SANDBOX" make build-ack-generate)
    args+=(--ack-generate "$WORK/crd-compat/bin/ack-generate" --crd-compat-ref "$CRD_COMPAT_REF"
      --crd-compat-rev "$(git -C "$WORK/crd-compat" rev-parse HEAD)")
  else
    echo "autopilot-sdk-bump: no code-generator release with crd-compat-check --output json is pinned (CRD_COMPAT_RELEASE, code-generator#768); the bump records needs_human CRD_COMPAT_UNPINNED" >&2
  fi
fi
if [ "$WRITE" = "true" ]; then
  args+=(--write)
fi

set +e
/tmp/ack-build-tools "${args[@]}" ${token[@]+"${token[@]}"}
code=$?
set -e
echo "autopilot-sdk-bump: exit code $code (0 pr_opened/no change, 1 needs_human/failed, 2 no result)"
exit "$code"
