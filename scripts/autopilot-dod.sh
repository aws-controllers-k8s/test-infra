#!/usr/bin/env bash
# Runs ack-dod (ack-build-tools autopilot dod) on the controller PR a Prow
# job checked out, the way the sdk-bump workflow does in-process. Writes
# $ARTIFACTS/verdict.json and $ARTIFACTS/gate-verdict.txt (and, dispatched,
# $ARTIFACTS/verdict.sig; or, with AUTOPILOT_DOD_CHECKS=exec,
# $ARTIFACTS/exec-result.json) and exits with dod's code: 0 pass, 1 fail, 2 no
# verdict, 3 pending (static: the checks that ran passed; build and regen-clean
# are delegated and must pass in their own job). Dispatched, a static run
# exits 0 for a pending verdict once it has checked the signed verdict it
# wrote: pending is all the signing job can say, so its job succeeds.
#
# The Dispatcher's autopilot-dod-exec and autopilot-dod jobs run it in
# dispatched mode (below); the default (AUTOPILOT_DOD_CHECKS=all) is for
# running every check by hand on a checkout.
#
# Environment:
#   SERVICE                    service alias (required)
#   PULL_BASE_SHA              the PR's base commit (set by Prow; required)
#   PULL_PULL_SHA              the PR's head commit (set by Prow; required).
#                              Prow's checkout HEAD is a merge commit, so it
#                              is never used as the head.
#   JOB_SPEC                   Prow's job spec; .refs.pulls[0].author is the
#                              PR author, .refs.org/.refs.repo the controller
#                              repository (required)
#   ARTIFACTS                  where the verdict goes (set by Prow)
#   AUTOPILOT_DOD_CLASS        change class (required)
#   AUTOPILOT_DOD_WORK_ITEM    ledger key hash (required)
#                              Both come from the ledger through the job's
#                              trigger (the Dispatcher's launch), never from
#                              the PR's commits or body, which the PR author
#                              controls. Without them the job gives no
#                              verdict.
#   AUTOPILOT_DOD_BOT_LOGIN    GitHub login of the autopilot bot (default
#                              ack-bot); the PR author decides "autopilot PR"
#   AUTOPILOT_DOD_BOT_EMAIL    author email of autopilot commits
#                              (default ack-bot@users.noreply.github.com;
#                              ack-bot's GitHub noreply address
#                              82905295+ack-bot@… is always accepted too)
#   AUTOPILOT_DOD_PR_BODY_FILE the PR description to scan for leaks (default:
#                              fetched anonymously from the GitHub API; not
#                              read with AUTOPILOT_DOD_CHECKS=exec)
#   AUTOPILOT_DOD_CHECKS       dod --checks (default all): all runs every
#                              check here; static runs
#                              no PR code (no regeneration, no go over the
#                              PR; besides git only crd-compat-check, and the
#                              SDK model fetched as data) and delegates build
#                              and regen-clean; exec runs only those two and
#                              writes an unsigned exec-result.json that no
#                              gate trusts
#   AUTOPILOT_DOD_ACK_GENERATE
#                              static only: a prebuilt ack-generate for
#                              crd-compat-check (default: built from the
#                              code-generator checkout, as all does)
#   AUTOPILOT_DOD_CRD_COMPAT_JSON
#                              static only: the ack.crd-compat/v1 document
#                              for this head (dod --crd-compat-json), instead
#                              of running crd-compat-check
#   AUTOPILOT_DOD_DELEGATED_REF
#                              static only: where the delegated checks run,
#                              recorded in the verdict (dod --delegated-ref)
#
# Dispatched mode: the Dispatcher's gate is two periodics on one PR head, each
# with the controller at main as an extra ref, so Prow sets no PULL_* variables
# and JOB_SPEC has no refs. They pass the PR instead, all read from the GitHub
# API:
#   AUTOPILOT_DOD_PR           PR number
#   AUTOPILOT_DOD_HEAD_SHA     the PR head to gate (40 hex)
#   AUTOPILOT_DOD_BASE_SHA     the PR's base commit (40 hex)
#   AUTOPILOT_DOD_PR_AUTHOR    the PR author's login
#   TEST_INFRA_ORG             the org of the controller repo (default
#                              aws-controllers-k8s); the repo is
#                              <SERVICE>-controller
# The script fetches pull/<pr>/head and gives no verdict (exit 2) unless it is
# AUTOPILOT_DOD_HEAD_SHA: the head moved, and the Dispatcher gates the new one.
# Dispatched, AUTOPILOT_DOD_CHECKS must be static or exec:
#   - exec (autopilot-dod-exec, build cluster) runs the PR's code. Every build
#     step runs as an unprivileged uid (autopilot-dod-sandbox.sh). The
#     Dispatcher reads only this job's ProwJob state, which Prow derives from
#     the pod's containers, so before the first sandbox step the script, as
#     root, makes the pod's shared volumes unwritable for that uid: $ARTIFACTS
#     must be owned by this (root) uid, and it, Prow's logs volume (/logs,
#     where the sidecar reads the job's exit code from marker-file.txt) and
#     the code volume this script runs from (/home/prow/go, with every
#     directory down to this script) are made 0755 and owned by root. Every
#     sandbox step first checks, as the sandbox uid, that it cannot write any
#     of them (AUTOPILOT_DOD_SANDBOX_PROTECT); one it can write fails the
#     build check (BUILD_SANDBOX_FAILED). A marker file that exists before
#     this script ends was not written by Prow: the job then fails.
#     exec-result.json is written to a private directory first and copied
#     into $ARTIFACTS, by exclusive create, after dod exits. It holds no key.
#   - static (autopilot-dod, default cluster) runs no PR code and signs its
#     verdict with:
#   AUTOPILOT_DOD_SIGNING_KEY  the verdict signing key (default
#                              /etc/autopilot-dod-signing/key, the secret
#                              autopilot-dod-signing-key mounted 0400, root
#                              only). dod signs the exact verdict bytes into
#                              verdict.sig; the Dispatcher trusts a dod verdict
#                              only with a valid signature, because presubmits
#                              can write the logs bucket. No key, no verdict
#                              (exit 2). A pending verdict exits 0 once
#                              verify-verdict finds it consistent and pending
#                              for this head and the signature is there (dod
#                              checks the signature it writes).
#     Its AUTOPILOT_DOD_DELEGATED_REF names the exec job's launch and the
#     head (<launch id>@<head sha>), so the verdict says which job ran build
#     and regen-clean.
#
# dod itself needs no credentials. With all or exec the build check runs the
# PR's code (go build/vet/test) with whatever the caller's environment holds,
# in the same container that writes the verdict or exec result. An unsigned
# verdict from all is therefore advisory, and the Dispatcher never trusts it.
# An exec result is never trusted, whoever runs it. The dispatched jobs run as
# their own ServiceAccounts, autopilot-dod and autopilot-dod-exec (whose AWS
# roles can only write logs/autopilot-dod/* and logs/autopilot-dod-exec/*; no
# API token). Only autopilot-dod mounts a secret, the signing key, and it runs
# no PR code.
#
# Everything runs in main, called on the script's last line: bash has read the
# whole file before the first command runs, so a rewrite of the file while it
# runs changes nothing.
set -euo pipefail

# Prow's decoration: the logs volume (the marker file the sidecar reads the
# job's exit code from, the process log, $ARTIFACTS), the code volume the
# repositories are cloned into, and the tools volume. All are emptyDirs.
PROW_LOGS_DIR=/logs
PROW_CODE_DIR=/home/prow/go
PROW_TOOLS_DIR=/tools

# No verdict (exit 2) when an input is missing.
die() { echo "autopilot-dod: $*" >&2; exit 2; }

# lock_down makes each directory 0755, after checking that it is a directory
# (not a symlink) owned by this uid: the sandbox uid can then neither write
# into it nor rename what is in it.
lock_down() {
  local d
  for d in "$@"; do
    [ -d "$d" ] && [ ! -L "$d" ] || die "$d is not a directory"
    [ "$(stat -c %u "$d")" = "$(id -u)" ] || die "$d is not owned by uid $(id -u)"
    chmod 0755 "$d" || die "could not chmod $d"
  done
}

# refuse_marker dies if Prow's marker file is already there: only the
# entrypoint writes it, after this script exits.
refuse_marker() {
  local m="$1/marker-file.txt"
  if [ -e "$m" ] || [ -L "$m" ]; then
    die "$m exists before this job ended; it was not written by Prow"
  fi
}

# copy_out copies $1 to $2/$3 by exclusive create: a target that already
# exists, as a file or a symlink, is never written (or written through).
copy_out() {
  local dst="$2/$3"
  [ -d "$2" ] && [ ! -L "$2" ] || die "$2 is not a directory"
  if [ -e "$dst" ] || [ -L "$dst" ]; then
    die "$dst already exists"
  fi
  (set -C; cat "$1" > "$dst") || die "could not copy $3 into $2"
}

main() {
DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TEST_INFRA_DIR="$(cd "$DIR/.." && pwd)"
WORKSPACE_DIR="$(cd "$TEST_INFRA_DIR/.." && pwd)"
CODEGEN_DIR="$WORKSPACE_DIR/code-generator"
RUNTIME_DIR="$WORKSPACE_DIR/runtime"
CHECKS="${AUTOPILOT_DOD_CHECKS:-all}"
case "$CHECKS" in
  all|static|exec) ;;
  *) die "AUTOPILOT_DOD_CHECKS must be all, static or exec, not '$CHECKS'" ;;
esac
if [ "$CHECKS" != static ] && { [ -n "${AUTOPILOT_DOD_CRD_COMPAT_JSON:-}" ] || [ -n "${AUTOPILOT_DOD_DELEGATED_REF:-}" ] || [ -n "${AUTOPILOT_DOD_ACK_GENERATE:-}" ]; }; then
  die "AUTOPILOT_DOD_ACK_GENERATE, AUTOPILOT_DOD_CRD_COMPAT_JSON and AUTOPILOT_DOD_DELEGATED_REF are for AUTOPILOT_DOD_CHECKS=static"
fi
if [ -n "${AUTOPILOT_DOD_ACK_GENERATE:-}" ] && [ -n "${AUTOPILOT_DOD_CRD_COMPAT_JSON:-}" ]; then
  die "give AUTOPILOT_DOD_ACK_GENERATE or AUTOPILOT_DOD_CRD_COMPAT_JSON, not both"
fi
[ -n "${SERVICE:-}" ] || die "SERVICE must be set"
[ -n "${PULL_BASE_SHA:-}${AUTOPILOT_DOD_HEAD_SHA:-}" ] || die "PULL_BASE_SHA must be set"
TARGET_DIR="$WORKSPACE_DIR/${SERVICE}-controller"
ARTIFACTS="${ARTIFACTS:-/tmp/artifacts}"
mkdir -p "$ARTIFACTS"

ORG="${TEST_INFRA_ORG:-aws-controllers-k8s}"
OUT_DIR="$ARTIFACTS"
sandbox_args=()
sign_args=()
if [ -n "${AUTOPILOT_DOD_HEAD_SHA:-}" ]; then
  case "$CHECKS" in
    static)
      # A Kubernetes secret volume's file is a symlink into ..data/, and dod
      # refuses a symlinked key, so resolve it.
      SIGN_KEY_PATH="${AUTOPILOT_DOD_SIGNING_KEY:-/etc/autopilot-dod-signing/key}"
      [ -f "$SIGN_KEY_PATH" ] || die "no verdict signing key at $SIGN_KEY_PATH"
      SIGN_KEY="$(realpath -e "$SIGN_KEY_PATH")" || die "could not resolve $SIGN_KEY_PATH"
      sign_args=(--sign-key "$SIGN_KEY" --signature-out "$OUT_DIR/verdict.sig")
      ;;
    exec)
      [ -z "${AUTOPILOT_DOD_SIGNING_KEY:-}" ] || die "the exec job holds no signing key"
      # The sandboxed build must not be able to write $ARTIFACTS, Prow's
      # logs volume (the marker file the job's state comes from) or the code
      # this script and the sandbox script run from.
      case "$DIR/" in "$PROW_CODE_DIR"/*) ;; *) die "$DIR is not in Prow's code volume $PROW_CODE_DIR" ;; esac
      code_dirs=("$PROW_CODE_DIR")
      d="$DIR"
      while [ "$d" != "$PROW_CODE_DIR" ]; do
        code_dirs+=("$d")
        d="$(dirname "$d")"
      done
      lock_down "$ARTIFACTS" "$PROW_LOGS_DIR" "${code_dirs[@]}"
      if [ -e "$PROW_TOOLS_DIR" ] || [ -L "$PROW_TOOLS_DIR" ]; then lock_down "$PROW_TOOLS_DIR"; fi
      refuse_marker "$PROW_LOGS_DIR"
      protect=("$PROW_LOGS_DIR" "$ARTIFACTS" "${code_dirs[@]}" "$DIR/autopilot-dod.sh"
        "$DIR/autopilot-dod-sandbox.sh" "$CODEGEN_DIR" "$RUNTIME_DIR" /tmp/ack-build-tools)
      [ ! -e "$PROW_TOOLS_DIR" ] || protect+=("$PROW_TOOLS_DIR")
      AUTOPILOT_DOD_SANDBOX_PROTECT="$(IFS=:; echo "${protect[*]}")"
      export AUTOPILOT_DOD_SANDBOX_PROTECT
      OUT_DIR="$(mktemp -d)" || die "could not create a private result directory"
      chmod 0700 "$OUT_DIR"
      sandbox_args=(--build-sandbox "$DIR/autopilot-dod-sandbox.sh")
      ;;
    *) die "the Dispatcher's jobs run AUTOPILOT_DOD_CHECKS=static or exec, not $CHECKS" ;;
  esac
  [[ "${AUTOPILOT_DOD_PR:-}" =~ ^[1-9][0-9]{0,9}$ ]] || die "AUTOPILOT_DOD_PR must be a PR number"
  [[ "$AUTOPILOT_DOD_HEAD_SHA" =~ ^[0-9a-f]{40}$ ]] || die "AUTOPILOT_DOD_HEAD_SHA must be a full commit SHA"
  if [ "$CHECKS" = static ]; then
    [[ "${AUTOPILOT_DOD_DELEGATED_REF:-}" =~ ^autopilot-[0-9a-f]{16}-g[0-9]{1,4}-x[1-9][0-9]{0,2}@${AUTOPILOT_DOD_HEAD_SHA}$ ]] \
      || die "AUTOPILOT_DOD_DELEGATED_REF must be <exec launch id>@AUTOPILOT_DOD_HEAD_SHA"
  fi
  [[ "${AUTOPILOT_DOD_BASE_SHA:-}" =~ ^[0-9a-f]{40}$ ]] || die "AUTOPILOT_DOD_BASE_SHA must be a full commit SHA"
  [[ "${AUTOPILOT_DOD_PR_AUTHOR:-}" =~ ^[A-Za-z0-9][A-Za-z0-9-]{0,38}$ ]] || die "AUTOPILOT_DOD_PR_AUTHOR must be a GitHub login"
  [[ "$ORG" =~ ^[A-Za-z0-9][A-Za-z0-9-]{0,38}$ ]] || die "TEST_INFRA_ORG must be a GitHub org"
  # clonerefs adds no remote to its checkouts: fetch from the repository URL.
  git -C "$TARGET_DIR" fetch --quiet --no-tags "https://github.com/${ORG}/${SERVICE}-controller.git" "pull/${AUTOPILOT_DOD_PR}/head" || die "could not fetch pull/${AUTOPILOT_DOD_PR}/head"
  fetched="$(git -C "$TARGET_DIR" rev-parse FETCH_HEAD)"
  [ "$fetched" = "$AUTOPILOT_DOD_HEAD_SHA" ] || die "pull/${AUTOPILOT_DOD_PR}/head is $fetched, not $AUTOPILOT_DOD_HEAD_SHA: the head moved"
  git -C "$TARGET_DIR" cat-file -e "${AUTOPILOT_DOD_BASE_SHA}^{commit}" || die "base $AUTOPILOT_DOD_BASE_SHA is not in the controller checkout"
  PULL_PULL_SHA="$AUTOPILOT_DOD_HEAD_SHA"
  PULL_BASE_SHA="$AUTOPILOT_DOD_BASE_SHA"
  PR_AUTHOR="$AUTOPILOT_DOD_PR_AUTHOR"
  PR_NUMBER="$AUTOPILOT_DOD_PR"
  REPO="${SERVICE}-controller"
fi
[ -n "${PULL_PULL_SHA:-}" ] || die "PULL_PULL_SHA must be set"
[ -n "${AUTOPILOT_DOD_CLASS:-}" ] || die "AUTOPILOT_DOD_CLASS must be set (from the ledger)"
[ -n "${AUTOPILOT_DOD_WORK_ITEM:-}" ] || die "AUTOPILOT_DOD_WORK_ITEM must be set (from the ledger)"
if [ -z "${AUTOPILOT_DOD_HEAD_SHA:-}" ]; then
  PR_AUTHOR="$(jq -r '.refs.pulls[0].author // empty' <<<"${JOB_SPEC:-}")" || die "JOB_SPEC is not JSON"
  [ -n "$PR_AUTHOR" ] || die "JOB_SPEC has no PR author"
  PR_NUMBER="$(jq -r '.refs.pulls[0].number // empty' <<<"${JOB_SPEC:-}")"
  # The repository Prow checked out, never a hard-coded org (a fork's Prow).
  ORG="$(jq -r '.refs.org // empty' <<<"${JOB_SPEC:-}")"
  REPO="$(jq -r '.refs.repo // empty' <<<"${JOB_SPEC:-}")"
  name_re='^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$'
  [[ "$ORG" =~ $name_re ]] || die "JOB_SPEC .refs.org ${ORG@Q} is not a GitHub owner"
  [[ "$REPO" =~ $name_re ]] || die "JOB_SPEC .refs.repo ${REPO@Q} is not a GitHub repository"
fi

PR_BODY="${AUTOPILOT_DOD_PR_BODY_FILE:-}"
if [ -z "$PR_BODY" ] && [ "$CHECKS" != exec ]; then
  [[ "$PR_NUMBER" =~ ^[0-9]+$ ]] || die "JOB_SPEC has no PR number"
  PR_BODY="$ARTIFACTS/pr-body.md"
  curl -fsSL --retry 3 "https://api.github.com/repos/${ORG}/${REPO}/pulls/${PR_NUMBER}" \
    | jq -r '.body // ""' > "$PR_BODY" || die "could not read the PR body"
fi

(cd "$TEST_INFRA_DIR" && go build -mod=mod -o /tmp/ack-build-tools ./prow/jobs/tools/cmd) || die "could not build ack-build-tools"

args=(autopilot dod --checks "$CHECKS"
  --repo-dir "$TARGET_DIR" --repo "${ORG}/${REPO}" --service "$SERVICE"
  --base-ref "$PULL_BASE_SHA" --head-ref "$PULL_PULL_SHA" --change-class "$AUTOPILOT_DOD_CLASS"
  --work-item "$AUTOPILOT_DOD_WORK_ITEM"
  --pr-author "$PR_AUTHOR" --bot-login "${AUTOPILOT_DOD_BOT_LOGIN:-ack-bot}"
  --bot-email "${AUTOPILOT_DOD_BOT_EMAIL:-ack-bot@users.noreply.github.com}"
  --bot-email 82905295+ack-bot@users.noreply.github.com)
case "$CHECKS" in
  all)
    make -C "$CODEGEN_DIR" build-ack-generate || die "could not build ack-generate"
    args+=(--pr-body-file "$PR_BODY"
      --codegen-dir "$CODEGEN_DIR" --runtime-dir "$RUNTIME_DIR"
      --ack-generate "$CODEGEN_DIR/bin/ack-generate"
      --verdict-out "$OUT_DIR/verdict.json" --trailer-out "$OUT_DIR/gate-verdict.txt")
    ;;
  static)
    # No regeneration and no go over the PR: no --codegen-dir/--runtime-dir.
    # crd-compat-check (a code-generator build, not PR code) only parses the
    # PR's CRD YAML; dod fetches the SDK model into its cache as data.
    args+=(--pr-body-file "$PR_BODY"
      --verdict-out "$OUT_DIR/verdict.json" --trailer-out "$OUT_DIR/gate-verdict.txt")
    if [ -n "${AUTOPILOT_DOD_CRD_COMPAT_JSON:-}" ]; then
      args+=(--crd-compat-json "$AUTOPILOT_DOD_CRD_COMPAT_JSON")
    elif [ -n "${AUTOPILOT_DOD_ACK_GENERATE:-}" ]; then
      args+=(--ack-generate "$AUTOPILOT_DOD_ACK_GENERATE")
    else
      make -C "$CODEGEN_DIR" build-ack-generate || die "could not build ack-generate"
      args+=(--ack-generate "$CODEGEN_DIR/bin/ack-generate")
    fi
    [ -z "${AUTOPILOT_DOD_DELEGATED_REF:-}" ] || args+=(--delegated-ref "$AUTOPILOT_DOD_DELEGATED_REF")
    ;;
  exec)
    args+=(--codegen-dir "$CODEGEN_DIR" --runtime-dir "$RUNTIME_DIR"
      --exec-result-out "$OUT_DIR/exec-result.json")
    ;;
esac
args+=(${sandbox_args[@]+"${sandbox_args[@]}"} ${sign_args[@]+"${sign_args[@]}"})

set +e
/tmp/ack-build-tools "${args[@]}"
code=$?
set -e
echo "ack-dod --checks $CHECKS exit code $code (0 pass, 1 fail, 2 no verdict, 3 pending)"
if [ "$OUT_DIR" != "$ARTIFACTS" ]; then
  # The build ran as the sandbox uid: no success if Prow's marker file is
  # already there.
  refuse_marker "$PROW_LOGS_DIR"
  for f in exec-result.json; do
    if [ -f "$OUT_DIR/$f" ]; then
      copy_out "$OUT_DIR/$f" "$ARTIFACTS" "$f"
    fi
  done
fi
if [ -n "${AUTOPILOT_DOD_HEAD_SHA:-}" ] && [ "$CHECKS" = static ] && [ "$code" = 3 ]; then
  # Pending is the most a static verdict can say, so it is this job's
  # success, once the signed verdict it wrote is checked: dod checked the
  # signature it wrote; here the files are there and the verdict is
  # consistent and pending for this head. The gate reads the verdict
  # whatever this job's state.
  [ -s "$OUT_DIR/verdict.sig" ] || die "no verdict signature in $OUT_DIR"
  gate_verdict="$(sed -n 's/^Gate-Verdict: //p' "$OUT_DIR/gate-verdict.txt")"
  set +e
  /tmp/ack-build-tools autopilot verify-verdict --file "$OUT_DIR/verdict.json" \
    --gate-verdict "$gate_verdict" --repo-dir "$TARGET_DIR" --commit "$PULL_PULL_SHA"
  verified=$?
  set -e
  [ "$verified" = 3 ] || die "the pending verdict does not verify as pending (verify-verdict exit $verified)"
  echo "a pending static verdict, signed and verified: exit 0"
  code=0
fi
exit "$code"
}

# Sourced (by the script tests), only the functions above are defined.
if [ "${BASH_SOURCE[0]}" != "$0" ]; then return 0; fi; main "$@"; exit $?
