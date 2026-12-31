#!/usr/bin/env bash
# Runs one command ("$@") of ack-dod's build check (go build/vet/test/mod
# tidy on the PR head) as an unprivileged uid, for the Dispatcher's
# autopilot-dod-exec job (ack-build-tools autopilot dod --checks exec
# --build-sandbox).
#
# sdk-bump runs every build step through it too (autopilot-sdk-bump.sh and
# ack-build-tools autopilot sdk-bump --build-sandbox), as
# `autopilot-dod-sandbox.sh env <env...> <cmd>`, so that code nobody reviewed
# for the run cannot read the token. This script only opens $PWD for
# reading; ack-build-tools (root) opens the directories a step writes to the
# sandbox's group first (sdkbump prepareDirs), never a repository's top
# directory or its .git.
#
# Why: the build check runs the PR's own code (tests, init functions,
# go:generate'd helpers). In the exec job that is the same pod that then
# writes $ARTIFACTS/exec-result.json. Nothing trusts that file, and the exec
# job holds no key or token, but run as the same uid a test could still leave
# a detached process that rewrites it, or acts as the job's root process. So
# every build step runs as uid/gid 65532 with no groups, no new privileges and
# a clean environment, cannot write anything the root-owned dod process owns,
# and every process of that uid is killed when the step exits.
#
# It must run as root, and it fails closed (exit 125, which dod records as
# BUILD_SANDBOX_FAILED) when it is not root, when setpriv is missing, or when
# a sandbox process survives the kill. The dod image (Debian slim) has no
# procps, so the kill scans /proc/<pid>/status for the real uid: unlike the
# owner of /proc/<pid>, it does not change when a process clears its dumpable
# flag, and the sandbox uid cannot change its own uid.
#
# Environment:
#   AUTOPILOT_DOD_SANDBOX_DIR  root of the sandbox's HOME, GOPATH, GOMODCACHE,
#                              GOCACHE and TMPDIR (default /tmp/dod-sandbox)
#   GOFLAGS                    appended to -buildvcs=false
#   GOPROXY, GONOSUMDB, GOPRIVATE  passed only if set
#   CGO_ENABLED                passed (default 0)
#   AUTOPILOT_DOD_SANDBOX_PROTECT
#                              colon-separated absolute paths the sandbox uid
#                              must not be able to write (the exec job's
#                              logs volume, $ARTIFACTS, the code it runs
#                              from). Before the command runs, a shell as
#                              the sandbox uid tests each with test -w; one it
#                              can write, or a probe that does not answer,
#                              fails closed (125).
set -uo pipefail

SANDBOX_UID=65532
fail() { echo "autopilot-dod-sandbox: $*" >&2; exit 125; }

[ "$#" -gt 0 ] || fail "no command"
[ "$(id -u)" = "0" ] || fail "must run as root"
command -v setpriv >/dev/null 2>&1 || fail "setpriv is missing"

# sandbox_pids prints the pids whose real uid is the sandbox uid.
sandbox_pids() {
  local p u
  for p in /proc/[0-9]*; do
    u="$(awk '/^Uid:/ {print $2; exit}' "$p/status" 2>/dev/null)" || continue
    [ "$u" = "$SANDBOX_UID" ] && echo "${p#/proc/}"
  done
}

# The sandbox root is root-owned (0755) so the sandbox uid cannot replace it
# or its subdirectories (for example with a symlink root would then follow);
# only the subdirectories are the sandbox uid's.
SB="${AUTOPILOT_DOD_SANDBOX_DIR:-/tmp/dod-sandbox}"
case "$SB" in /*) ;; *) fail "AUTOPILOT_DOD_SANDBOX_DIR must be absolute" ;; esac
if [ -e "$SB" ] || [ -L "$SB" ]; then
  [ -d "$SB" ] && [ ! -L "$SB" ] && [ "$(stat -c %u "$SB")" = "0" ] || fail "$SB is not a root-owned directory"
else
  mkdir -m 0755 "$SB" || fail "could not create $SB"
fi
chmod 0755 "$SB" || fail "could not chmod $SB"
for d in home gopath gomodcache gocache tmp; do
  if [ -L "$SB/$d" ]; then fail "$SB/$d is a symlink"; fi
  mkdir -p "$SB/$d" || fail "could not create $SB/$d"
  chown -h "$SANDBOX_UID:$SANDBOX_UID" "$SB/$d" || fail "could not chown $SB/$d"
done

# The sandbox uid reads the checkout; everything stays owned by root.
chmod -R go+rX "$PWD" || fail "could not make $PWD readable"
d="$PWD"
while [ "$d" != "/" ]; do
  d="$(dirname "$d")"
  chmod o+x "$d" || fail "could not open $d"
done

envs=(PATH="$PATH"
  HOME="$SB/home" GOPATH="$SB/gopath" GOMODCACHE="$SB/gomodcache"
  GOCACHE="$SB/gocache" TMPDIR="$SB/tmp"
  CGO_ENABLED="${CGO_ENABLED:-0}")
# VCS stamping runs git as the sandbox uid in a root-owned checkout, which git
# refuses (exit 128: "error obtaining VCS status", seen in the staging e2e). The
# checks never need the stamp, so it is always off; the caller's GOFLAGS follow.
envs+=("GOFLAGS=-buildvcs=false${GOFLAGS:+ $GOFLAGS}")
for v in GOPROXY GONOSUMDB GOPRIVATE; do
  if [ -n "${!v+x}" ]; then envs+=("$v=${!v}"); fi
done

# The paths the caller protects, as the sandbox uid sees them. The probe
# must print ok last, so a probe that does not run is a failure too.
if [ -n "${AUTOPILOT_DOD_SANDBOX_PROTECT:-}" ]; then
  IFS=: read -r -a protect <<<"$AUTOPILOT_DOD_SANDBOX_PROTECT"
  for p in "${protect[@]}"; do
    case "$p" in /*) ;; *) fail "AUTOPILOT_DOD_SANDBOX_PROTECT has a relative path: $p" ;; esac
  done
  probe="$(setpriv --reuid=65532 --regid=65532 --clear-groups --no-new-privs \
    env -i /bin/sh -c 'for p; do if [ -w "$p" ]; then echo "writable $p"; fi; done; echo ok' sh "${protect[@]}")" \
    || fail "could not probe the protected paths as uid $SANDBOX_UID"
  [ "$probe" = ok ] || fail "uid $SANDBOX_UID can write a protected path: ${probe%ok}"
fi

setpriv --reuid=65532 --regid=65532 --clear-groups --no-new-privs \
  env -i "${envs[@]}" "$@"
code=$?

# Whatever the command's status: no process of the sandbox uid outlives it.
for _ in $(seq 1 20); do
  pids="$(sandbox_pids)"
  [ -n "$pids" ] || exit "$code"
  # shellcheck disable=SC2086 # one pid per word
  kill -9 $pids 2>/dev/null
  sleep 0.1
done
fail "processes of uid $SANDBOX_UID survived the kill"
