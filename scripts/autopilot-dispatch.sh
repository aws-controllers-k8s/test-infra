#!/bin/sh
# One ACK Autopilot Dispatcher tick: ingests detect-api-changes issues, then
# reconciles, routes and (shadow-)launches work items in the ledger at
# <org>/ack-private under autopilot/ (the repo is AUTOPILOT_ISSUES_REPO), then
# keeps the status comment on each api-change issue current.
#
# Usage: autopilot-dispatch.sh <org>
# AUTOPILOT_LEDGER_WRITE=true commits and pushes; anything else is a dry run that
# only prints what would change. Write mode needs AUTOPILOT_LEDGER_TOKEN (the
# least-privilege ledger token, not the shared PAT in GITHUB_TOKEN) and uses it
# for every git and GitHub call; it refuses to run without it. A push rejected
# as non-fast-forward (someone else pushed first) is a lost compare-and-swap:
# start again from the new main, up to 3 times. Any other push failure fails
# the tick at once. Never force-pushes, and commits only changes under
# autopilot/.
# AUTOPILOT_COMMENT=true posts the status comments (only with ledger writes on,
# so they are posted with the ledger token); anything else prints the planned
# comment edits.
# AUTOPILOT_METRICS_NAMESPACE and AUTOPILOT_METRICS_REGION publish the job's
# CloudWatch metrics; unset (as in the periodic until the Dispatcher
# has its own ServiceAccount) publishes nothing, and the tick still prints
# them. They are published once, from the exit trap (ack-build-tools autopilot
# publish-metrics): RunSucceeded is the job's exit status, so a failed push or
# post-status is 0, and the counts are those of the attempt whose ledger was
# saved (pushed, or unchanged), never of an attempt a retry discarded. A job
# that fails before a tick saves publishes RunSucceeded=0 alone. A dry run
# publishes only RunSucceeded, WorkItemsReapedToday and TickProblems.
#
# Bootstrap: before writes are enabled, ack-private needs autopilot/workitems/
# and autopilot/policy/, seeded from
# prow/jobs/tools/cmd/command/autopilot/policy/testdata/policy/.
#
# Optional overrides, for running against a sandbox repo (unset = production):
#   AUTOPILOT_ISSUES_REPO   repo with the issues and the ledger (default ack-private)
#   AUTOPILOT_BOT_LOGIN     account the issues are filed as (default ack-bot)
#   AUTOPILOT_OWNERS_ALIASES absolute path of the OWNERS_ALIASES file with the
#                           team (default: the one in this test-infra checkout)
#   AUTOPILOT_TEAM_ALIAS    alias in it whose members' commands count (default
#                           core-ack-team)
#   AUTOPILOT_COMMENT_LOGIN account the ledger token comments as; post-status
#                           checks it (default ack-bot, the ledger token's user
#                           until the ack-autopilot account replaces it)
#   AUTOPILOT_GIT_NAME      commit author name (default ack-bot)
#   AUTOPILOT_GIT_EMAIL     commit author email (default ack-bot@users.noreply.github.com)
#   AUTOPILOT_LEDGER_REPO   where to clone the ledger repo; must not exist
#                           (default /tmp/ack-private)
#   AUTOPILOT_BIN           the ack-build-tools binary (default /tmp/ack-build-tools)
#   AUTOPILOT_AGENT_AUTHOR  login add-field and add-resource PRs are opened as:
#                           the login of agent-github-pat-token (default ack-agent)
#   AUTOPILOT_SDK_BUMP_AUTHOR login sdk-bump PRs are opened as (default ack-bot)
#
# Requires GITHUB_TOKEN (from the preset-github-secrets preset; a dry run reads
# with it) and the ack-build-tools binary at AUTOPILOT_BIN. Run it from the
# test-infra checkout.
#
# The launcher is policy/autopilot.yaml's; "prow" also needs
# AUTOPILOT_LAUNCHER_ENABLED=true (the periodic sets "false"), and creates
# ProwJobs as the pod's ServiceAccount. A dry run never starts or aborts one.
#
# The tick reads the PRs its items link to with GITHUB_TOKEN. It marks a
# gated draft ready only with AUTOPILOT_PR_WRITE=true (the periodic sets "false")
# and AUTOPILOT_PR_GITHUB_TOKEN; a dry run never does. It trusts a dod verdict
# only with a valid signature from AUTOPILOT_DOD_PUBLIC_KEY (base64, the public
# half of autopilot-dod-signing-key; empty trusts none, invalid stops the tick).
#
# The daily health report (oncall is to read it; delivering it to
# oncall is a go-live item): the first
# tick of a UTC day that finds no autopilot/reports/<yesterday>.md writes the
# report for the previous full UTC day there (ack-build-tools autopilot
# health-report --once), so each file is complete and written once. A day
# whose next day has no tick that pushes gets no report; it is not
# backfilled. It is committed and pushed with the tick's ledger
# changes (one commit, the same --porcelain push that retries only a
# non-fast-forward rejection, and a retry writes it again from the new main),
# only with AUTOPILOT_LEDGER_WRITE=true; a dry run writes it to a temp
# file and prints it into the job log. A report error is printed and never
# fails or blocks the tick.
#
# POSIX sh only: the job image (golang alpine) has no bash.
#
# post-status runs after the push. If a comment write fails, it still writes the
# other issues' comments, then the job exits non-zero; the ledger is already
# pushed and consistent, and the next tick retries the comments. A token without
# Issues: write, or one that is not AUTOPILOT_COMMENT_LOGIN, therefore turns
# every tick red.
# In a dry run, post-status reads the ledger on main, not this tick's result, so
# its plan lags one tick.
# Push retries can exceed the job timeout. A kill at any point is safe: either
# nothing was pushed or the push already landed.
#
# Do not add `set -x`: GIT_ASKPASS hands the token to git, and tracing would put
# the environment of every command at risk of being logged.
set -eu
# busybox ash and recent dash support pipefail; skip it where unsupported.
# shellcheck disable=SC3040
(set -o pipefail) 2>/dev/null && set -o pipefail

# Git tracing would log the credential exchange, so make sure none is enabled in
# the job environment.
unset GIT_TRACE GIT_TRACE_CURL GIT_CURL_VERBOSE GIT_TRACE_PACKET \
  GIT_TRACE_SETUP GIT_TRACE2 GIT_TRACE2_EVENT GIT_TRACE2_PERF

OWNER="${1:?usage: $0 <org>}"
# The job starts in the test-infra checkout; the prow launcher reads
# agent-workflows.yaml and images_config.yaml from it (the script cds away).
TEST_INFRA_DIR="$(pwd)"
BIN="${AUTOPILOT_BIN:-/tmp/ack-build-tools}"
LEDGER_REPO="${AUTOPILOT_LEDGER_REPO:-/tmp/ack-private}"
LEDGER_DIR="$LEDGER_REPO/autopilot"
BRANCH=main
ISSUES_REPO="${AUTOPILOT_ISSUES_REPO:-ack-private}"
BOT_LOGIN="${AUTOPILOT_BOT_LOGIN:-ack-bot}"
# Absolute, because the script changes directory below. Not the ack-admin org
# team: GitHub hides it from ack-bot, which is not a member of the org.
OWNERS_ALIASES="${AUTOPILOT_OWNERS_ALIASES:-$(cd "$(dirname "$0")/.." && pwd)/OWNERS_ALIASES}"
TEAM_ALIAS="${AUTOPILOT_TEAM_ALIAS:-core-ack-team}"
COMMENT_LOGIN="${AUTOPILOT_COMMENT_LOGIN:-ack-bot}"
AGENT_AUTHOR="${AUTOPILOT_AGENT_AUTHOR:-ack-agent}"
SDK_BUMP_AUTHOR="${AUTOPILOT_SDK_BUMP_AUTHOR:-ack-bot}"
GIT_NAME="${AUTOPILOT_GIT_NAME:-ack-bot}"
GIT_EMAIL="${AUTOPILOT_GIT_EMAIL:-ack-bot@users.noreply.github.com}"
COMMENT="${AUTOPILOT_COMMENT:-false}"
METRICS_NAMESPACE="${AUTOPILOT_METRICS_NAMESPACE:-}"
METRICS_REGION="${AUTOPILOT_METRICS_REGION:-}"

fail() { echo "autopilot-dispatch: $*" >&2; exit 1; }

# The job's metrics are published once, here, with its exit status. dispatch
# saves an attempt's metrics to attempt.json; keep_metrics promotes them to
# tick.json once that attempt's ledger is saved, so a failed or retried push
# never publishes counts the next tick will count again.
askdir=""
reportdir=""
metricsdir="$(mktemp -d)"
keep_metrics() {
  if [ -f "$metricsdir/attempt.json" ]; then
    mv "$metricsdir/attempt.json" "$metricsdir/tick.json"
  fi
}
on_exit() {
  rc=$1
  if [ -x "$BIN" ]; then
    "$BIN" autopilot publish-metrics --in "$metricsdir/tick.json" --exit-code "$rc" \
      --metrics-namespace "$METRICS_NAMESPACE" --metrics-region "$METRICS_REGION" || true
  fi
  rm -rf "$metricsdir" ${askdir:+"$askdir"} ${reportdir:+"$reportdir"}
  exit "$rc"
}
trap 'on_exit $?' EXIT

: "${GITHUB_TOKEN:?GITHUB_TOKEN is required}"

WRITE=false
if [ "${AUTOPILOT_LEDGER_WRITE:-false}" = "true" ]; then
  WRITE=true
  # Fail closed: flipping the flag alone must not push with the shared PAT.
  [ -n "${AUTOPILOT_LEDGER_TOKEN:-}" ] \
    || fail "AUTOPILOT_LEDGER_WRITE=true needs AUTOPILOT_LEDGER_TOKEN (secret autopilot-ledger-github-token)"
  [ "$AUTOPILOT_LEDGER_TOKEN" != "$GITHUB_TOKEN" ] \
    || fail "AUTOPILOT_LEDGER_TOKEN must not be the shared GITHUB_TOKEN"
  # The ledger token cannot see the org's teams (its account is an outside
  # collaborator on ack-private), so the team-membership read keeps the shared
  # token. Nothing else uses it in write mode.
  AUTOPILOT_TEAM_GITHUB_TOKEN="$GITHUB_TOKEN"
  export AUTOPILOT_TEAM_GITHUB_TOKEN
  # From here on, git (through askpass) and ack-build-tools use the ledger token.
  GITHUB_TOKEN="$AUTOPILOT_LEDGER_TOKEN"
  export GITHUB_TOKEN
fi

[ -x "$BIN" ] || fail "ack-build-tools not found or not executable at $BIN"
if [ -e "$LEDGER_REPO" ]; then
  fail "$LEDGER_REPO already exists; refusing to reuse it"
fi
# Comments describe the pushed ledger, so they need ledger writes.
if [ "$COMMENT" = "true" ] && [ "$WRITE" != "true" ]; then
  fail "AUTOPILOT_COMMENT=true needs AUTOPILOT_LEDGER_WRITE=true"
fi

# The token never appears in a URL, on a command line or in a file: the askpass
# helper reads it from the environment when git asks for the password.
askdir="$(mktemp -d)"
reportdir="$(mktemp -d)"
askpass="$askdir/askpass.sh"
# The single quotes are deliberate: $GITHUB_TOKEN must expand when git runs the
# helper, not here.
# shellcheck disable=SC2016
printf '#!/bin/sh\nprintf "%%s\\n" "$GITHUB_TOKEN"\n' > "$askpass"
chmod 700 "$askpass"
export GIT_ASKPASS="$askpass" GIT_TERMINAL_PROMPT=0

# An empty credential.helper clears any helper configured in the image, so the
# token is never cached on disk.
git -c credential.helper= clone -q --branch "$BRANCH" \
  "https://x-access-token@github.com/${OWNER}/${ISSUES_REPO}.git" "$LEDGER_REPO" \
  || fail "could not clone ${OWNER}/${ISSUES_REPO}"
[ -d "$LEDGER_REPO/.git" ] || fail "clone did not produce a checkout at $LEDGER_REPO"
cd "$LEDGER_REPO"
git config credential.helper ""
git config user.name "$GIT_NAME"
git config user.email "$GIT_EMAIL"

dispatch() {
  "$BIN" autopilot dispatch \
    --issues-owner "$OWNER" --issues-repo "$ISSUES_REPO" \
    --bot-login "$BOT_LOGIN" --owners-aliases "$OWNERS_ALIASES" --team-alias "$TEAM_ALIAS" \
    --ledger-dir "$LEDGER_DIR" --test-infra-dir "$TEST_INFRA_DIR" \
    --agent-author "$AGENT_AUTHOR" --sdk-bump-author "$SDK_BUMP_AUTHOR" \
    --metrics-out "$metricsdir/attempt.json" "$@"
}

health_report() {
  if [ "$WRITE" = "true" ]; then
    "$BIN" autopilot health-report --ledger-dir "$LEDGER_DIR" --once \
      || echo "autopilot-dispatch: health report failed; the tick goes on" >&2
  elif [ -d "$LEDGER_DIR" ]; then
    if "$BIN" autopilot health-report --ledger-dir "$LEDGER_DIR" --once \
      --out "$reportdir/health-report.md"; then
      # Nobody can read a dry run's file: print it (sanitized ledger text).
      if [ -f "$reportdir/health-report.md" ]; then
        echo "----- health report (dry run, not saved) -----"
        cat "$reportdir/health-report.md"
        echo "----- end of health report -----"
      fi
    else
      echo "autopilot-dispatch: health report failed; the tick goes on" >&2
    fi
  else
    echo "no $LEDGER_DIR yet: no health report"
  fi
}

post_status() {
  if [ "$COMMENT" = "true" ]; then
    "$BIN" autopilot post-status --issues-owner "$OWNER" --issues-repo "$ISSUES_REPO" \
      --comment-login "$COMMENT_LOGIN" --bot-login "$BOT_LOGIN" --ledger-dir "$LEDGER_DIR"
  else
    "$BIN" autopilot post-status --issues-owner "$OWNER" --issues-repo "$ISSUES_REPO" \
      --comment-login "$COMMENT_LOGIN" --bot-login "$BOT_LOGIN" --ledger-dir "$LEDGER_DIR" --dry-run
  fi
}

if [ "$WRITE" != "true" ]; then
  echo "dry run (AUTOPILOT_LEDGER_WRITE is not \"true\")"
  # The CLI accepts a missing ledger dir in a dry run (before the bootstrap).
  rm -f "$metricsdir/attempt.json"
  dispatch --dry-run
  keep_metrics
  health_report
  post_status
  exit 0
fi

for attempt in 1 2 3; do
  git fetch -q origin "$BRANCH"
  git reset -q --hard "origin/$BRANCH"
  # Drop files a failed attempt left behind so the retry starts from main alone.
  git clean -q -fd -- autopilot
  rm -f "$metricsdir/attempt.json"
  [ -d "$LEDGER_DIR" ] \
    || fail "$LEDGER_DIR does not exist on ${OWNER}/${ISSUES_REPO} ${BRANCH}; bootstrap the ledger (seed policy: prow/jobs/tools/cmd/command/autopilot/policy/testdata/policy/) before enabling writes"
  dispatch
  health_report
  # Assign first so that a failing git status stops the script under set -e.
  changes="$(git status --porcelain -- autopilot)"
  if [ -z "$changes" ]; then
    echo "ledger unchanged"
    keep_metrics
    post_status
    exit 0
  fi
  git add -A -- autopilot
  # Stage nothing but autopilot/: anything else in the index is a bug.
  staged="$(git diff --cached --name-only)"
  while IFS= read -r path; do
    case "$path" in
      "" | autopilot/*) ;;
      *) fail "refusing to commit changes outside autopilot/: $path" ;;
    esac
  done <<STAGED
$staged
STAGED
  git commit -q -m "autopilot: dispatcher tick" -m "Producer: autopilot/dispatcher"
  # --porcelain names the reason for a rejected ref on stdout. Only a lost
  # race (main moved: non-fast-forward or fetch first) is worth a retry; a
  # protected-branch or permission rejection would fail again.
  if pushed="$(git push --porcelain origin "HEAD:refs/heads/$BRANCH" 2>&1)"; then
    echo "ledger pushed"
    keep_metrics
    post_status
    exit 0
  fi
  case "$pushed" in
    *"[rejected] (non-fast-forward)"* | *"[rejected] (fetch first)"*) ;;
    *)
      printf '%s\n' "$pushed" >&2
      fail "push failed and was not a lost race; not retrying"
      ;;
  esac
  echo "push rejected (attempt $attempt): $BRANCH moved; retrying on the new $BRANCH" >&2
done
fail "could not push the ledger after 3 attempts"
