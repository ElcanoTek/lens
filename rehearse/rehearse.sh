#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
#
# rehearse/rehearse.sh: `make rehearse`. Installs, updates and rolls back
# this tree on a throwaway RHEL 9 box (a rootless Podman container running
# systemd, with rootless Podman inside it for the service) through the real
# signed-release path, runs `lens doctor`, submits one small job answered by a
# fake model, and replays the attacks that still apply to the release-folder
# layout. Prints PASS or FAIL and exits non-zero on failure. Everything it
# makes is removed on exit, pass or fail.
#
# Two releases are built: the base (the merge base with origin/main, or
# REHEARSE_BASE) and this tree (tracked and untracked files, uncommitted
# edits included). Two boxes run in turn: "update" installs the base with its
# install.sh, moves to this tree with `lens update` and runs the job, podman
# and attack replays on this tree's release; "fresh" installs this tree with
# its own install.sh and re-runs its bootstrap.sh. Releases come from a local
# release server signed by a key made for this run; no GitHub, Sigstore,
# OpenRouter or real key is ever reached. The only network use is on a fresh
# machine: pulling UBI 9 and the `dnf install` into the cached base image
# (localhost/lens-rehearse-base:<packages hash>); the boxes run with
# --network=none.
#
# The one difference from a published release: the rehearsal's copies of
# scripts/cosign.lock and install.sh pin the run's stand-in cosign
# (rehearse/fakes, built with the run's public key) instead of Sigstore's
# cosign. rehearse/box.sh is the scenario; AGENTS.md says when to run it.
#
# Knobs: REHEARSE_BASE=<git ref> (the release installed first),
# REHEARSE_KEEP=1 (keep the containers and scratch folder for debugging),
# REHEARSE_LOG (default bin/rehearse.log).
set -euo pipefail
umask 022

ROOT="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
LOG="${REHEARSE_LOG:-$ROOT/bin/rehearse.log}"
UBI_IMAGE="registry.access.redhat.com/ubi9/ubi:latest"
# What the box needs that UBI 9 lacks: bootstrap.sh's packages (it runs
# dnf install for them; the box's dnf only checks they are here), sudo for
# the operator, and podman for the service's rootless containers.
PACKAGES=(sudo procps-ng findutils diffutils curl jq openssl util-linux ca-certificates bind-utils podman fuse-overlayfs)
BASE_IMAGE="localhost/lens-rehearse-base:$(printf '%s\n' "${PACKAGES[@]}" | sha256sum | cut -c1-12)"
NAME="lens-rehearse-$$-$RANDOM"
BOXES=()
SCRATCH=""
STEP="setup"

say() { printf '==> %s\n' "$*"; }
die() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  local rc=$?
  if [[ "${REHEARSE_KEEP:-0}" == 1 ]]; then
    echo "REHEARSE_KEEP=1: kept containers ${BOXES[*]} and $SCRATCH (remove: podman rm -f ${BOXES[*]}; podman unshare rm -rf $SCRATCH)"
  else
    podman rm -f "${BOXES[@]}" "$NAME-prep" >/dev/null 2>&1 || true
    local c
    for c in "${BOXES[@]}" "$NAME-prep"; do
      if podman container exists "$c"; then
        echo "could not remove container $c; remove it with: podman rm -f $c" >&2
        [[ $rc -ne 0 ]] || { rc=1; STEP="cleanup"; }
      fi
    done
    if [[ -n "$SCRATCH" ]]; then
      podman unshare rm -rf -- "$SCRATCH" || rm -rf -- "$SCRATCH" || true
      # The scratch folder holds the run's signing key and source copies: a
      # run that cannot remove it does not pass.
      if [[ -e "$SCRATCH" ]]; then
        echo "could not remove $SCRATCH (holds the run's signing key); remove it with: podman unshare rm -rf $SCRATCH" >&2
        [[ $rc -ne 0 ]] || { rc=1; STEP="cleanup"; }
      fi
    fi
  fi
  if [[ $rc -eq 0 ]]; then
    echo "PASS: make rehearse (log: $LOG)"
  else
    echo "FAIL: make rehearse, at step: $STEP (log: $LOG)" >&2
  fi
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

mkdir -p "$(dirname -- "$LOG")"
: >"$LOG"
exec > >(tee -a "$LOG") 2>&1

[[ "$(uname -s)" == Linux ]] || die "make rehearse needs Linux (rootless Podman with systemd containers)"
for tool in podman go git tar sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || die "make rehearse needs $tool on PATH"
done

SCRATCH="$(mktemp -d "${TMPDIR:-/tmp}/lens-rehearse.XXXXXX")"
chmod 0755 "$SCRATCH"
BOX="$SCRATCH/box"
mkdir -p "$BOX/bin" "$BOX/srv/releases/download" "$BOX/srv/cosign" "$SCRATCH/keys" "$SCRATCH/trees"

# ---- releases --------------------------------------------------------------
STEP="build the fakes and the run's signing key"
say "$STEP"
go -C "$ROOT" build -trimpath -o "$SCRATCH/fakes" ./rehearse/fakes
pub="$("$SCRATCH/fakes" keygen -out "$SCRATCH/keys")"
mkdir -p "$SCRATCH/keys/other"
"$SCRATCH/fakes" keygen -out "$SCRATCH/keys/other" >/dev/null
# The stand-in cosign: the fakes with this run's public key built in. Its
# digest is what the rehearsal's cosign.lock pins.
CGO_ENABLED=0 go -C "$ROOT" build -trimpath -ldflags "-X main.trustedKey=$pub" -o "$BOX/srv/cosign/cosign-linux-amd64" ./rehearse/fakes
cosign_digest="$(sha256sum "$BOX/srv/cosign/cosign-linux-amd64" | cut -d' ' -f1)"
CGO_ENABLED=0 go -C "$ROOT" build -trimpath -o "$BOX/bin/fakes" ./rehearse/fakes
# A cosign that is not the pinned one, for the box's "wrong cosign" replay.
cp "$BOX/bin/fakes" "$BOX/bin/unpinned-cosign"

# pin_cosign TREE: point TREE's cosign pins (scripts/cosign.lock and
# install.sh) at the stand-in cosign. Fails unless exactly those four pins
# changed, so a tree whose pins moved elsewhere stops here, not later.
pin_cosign() {
  local tree="$1" before after
  before="$(cat "$tree/scripts/cosign.lock" "$tree/install.sh")"
  sed -E -i "s/^(linux\/(amd64|arm64)) [0-9a-f]{64}$/\1 $cosign_digest/" "$tree/scripts/cosign.lock"
  sed -E -i "s/^(  local cosign_(amd64|arm64)=)[0-9a-f]{64}$/\1$cosign_digest/" "$tree/install.sh"
  after="$(cat "$tree/scripts/cosign.lock" "$tree/install.sh")"
  [[ "$(diff <(printf '%s\n' "$before") <(printf '%s\n' "$after") | grep -c '^>')" == 4 ]] ||
    die "$tree: expected to re-pin exactly 4 cosign digests in scripts/cosign.lock and install.sh"
}

# build_lens TREE VERSION COMMIT OUT: as `make build` stamps it.
build_lens() {
  CGO_ENABLED=0 go -C "$1" build -trimpath \
    -ldflags "-s -w -X github.com/ElcanoTek/lens/internal/version.Version=$2 -X github.com/ElcanoTek/lens/internal/version.Commit=$3" \
    -o "$4" ./cmd/lens
}

STEP="copy the base and this tree"
say "$STEP"
# This tree as it is (tracked and untracked files, uncommitted edits, minus
# what .gitignore leaves out) as a commit object of its own, made with a
# private index and referenced by nothing: release.json and the binary name
# it, as a published release names the commit it was built from. A release
# built from the same commit as the current one is a rebuild that keeps no
# rollback target, so the update must move between two commits.
head_sha="$(git -C "$ROOT" rev-parse HEAD)"
export GIT_INDEX_FILE="$SCRATCH/index"
git -C "$ROOT" read-tree HEAD
git -C "$ROOT" add -A
tree="$(git -C "$ROOT" write-tree)"
unset GIT_INDEX_FILE
if [[ "$tree" == "$(git -C "$ROOT" rev-parse 'HEAD^{tree}')" ]]; then
  this_sha="$head_sha"
else
  this_sha="$(GIT_AUTHOR_NAME='lens rehearse' GIT_AUTHOR_EMAIL=rehearse@invalid GIT_COMMITTER_NAME='lens rehearse' \
    GIT_COMMITTER_EMAIL=rehearse@invalid git -C "$ROOT" commit-tree "$tree" -p HEAD -m 'make rehearse: the working tree')"
fi
# The release after this tree's: the same tree as a child commit, so the
# update from this tree's release is a real update (a new commit), not a
# rebuild of the same one.
next_sha="$(GIT_AUTHOR_NAME='lens rehearse' GIT_AUTHOR_EMAIL=rehearse@invalid GIT_COMMITTER_NAME='lens rehearse' \
  GIT_COMMITTER_EMAIL=rehearse@invalid git -C "$ROOT" commit-tree "$tree" -p "$this_sha" -m 'make rehearse: the next release')"
# The base: REHEARSE_BASE, else where this branch left origin/main; on main
# itself (nothing to compare), the commit before.
if [[ -n "${REHEARSE_BASE:-}" ]]; then
  base_sha="$(git -C "$ROOT" rev-parse --verify "${REHEARSE_BASE}^{commit}")"
elif git -C "$ROOT" rev-parse --verify -q origin/main >/dev/null; then
  base_sha="$(git -C "$ROOT" merge-base HEAD origin/main)"
else
  base_sha="$head_sha"
fi
if [[ "$base_sha" == "$this_sha" ]]; then
  base_sha="$(git -C "$ROOT" rev-parse --verify "${this_sha}^")" || die "no commit before ${this_sha:0:12} to install first; set REHEARSE_BASE"
fi
mkdir -p "$SCRATCH/trees/base" "$SCRATCH/trees/head"
git -C "$ROOT" archive "$base_sha" | tar -x -C "$SCRATCH/trees/base"
git -C "$ROOT" archive "$this_sha" | tar -x -C "$SCRATCH/trees/head"
pin_cosign "$SCRATCH/trees/base"
pin_cosign "$SCRATCH/trees/head"
if [[ "$this_sha" == "$head_sha" ]]; then
  echo "install base ${base_sha:0:12}, update to this tree (HEAD ${head_sha:0:12})"
else
  echo "install base ${base_sha:0:12}, update to this tree (HEAD ${head_sha:0:12} plus uncommitted edits, as ${this_sha:0:12})"
fi

STEP="build and sign the releases"
say "$STEP"
day="$(date -u +%Y.%m.%d)"
# .1 base (installed); .2 this tree (the update); .3 to .7 this tree again,
# published wrongly or for the failure replays; .8 this tree once more, the
# healthy update that starts from this tree's own release (its update.sh
# stages it).
declare -A TAGS=([BASE]=1 [HEAD]=2 [NOLAYOUT]=3 [OTHERKEY]=4 [FORK]=5 [HEALTH]=6 [TAMPER]=7 [NEXT]=8)
: >"$BOX/tags.env"
for role in BASE HEAD NOLAYOUT OTHERKEY FORK HEALTH TAMPER NEXT; do
  n="${TAGS[$role]}" tag="v$day.${TAGS[$role]}"
  tree="$SCRATCH/trees/head" sha="$this_sha" key="$SCRATCH/keys/signing.key" layout=2
  identity="https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main"
  case "$role" in
    BASE) tree="$SCRATCH/trees/base" sha="$base_sha" ;;
    NEXT) sha="$next_sha" ;;
    NOLAYOUT) layout=0 ;;
    OTHERKEY) key="$SCRATCH/keys/other/signing.key" ;;
    FORK) identity="https://github.com/someone-else/lens/.github/workflows/release.yml@refs/heads/main" ;;
  esac
  build_lens "$tree" "$day.$n" "$sha" "$SCRATCH/lens-$n"
  "$SCRATCH/fakes" release -dir "$BOX/srv/releases/download/$tag" -tag "$tag" -commit "$sha" \
    -bin "$SCRATCH/lens-$n" -key "$key" -identity "$identity" -layout "$layout"
  printf 'TAG_%s=%s\nSHA_%s=%s\n' "$role" "$tag" "$role" "$sha" >>"$BOX/tags.env"
  echo "$role $tag (${sha:0:12})"
done
printf '{"tag_name": "%s"}\n' "v$day.1" >"$BOX/srv/latest.json"
mkdir -p "$BOX/base" "$BOX/head"
cp "$SCRATCH/trees/base/install.sh" "$BOX/base/install.sh"
cp "$SCRATCH/trees/head/install.sh" "$BOX/head/install.sh"
cp "$ROOT/rehearse/box.sh" "$BOX/box.sh"
chmod -R a+rX "$BOX"

# ---- the box ---------------------------------------------------------------
STEP="prepare the RHEL 9 base image"
say "$STEP"
# A fresh machine: UBI 9 and the packages below are the only network this
# ever uses. Pulled whenever it is missing, cached base image or not: the
# boxes' rootless podman needs it saved below.
podman image exists "$UBI_IMAGE" || podman pull "$UBI_IMAGE"
if ! podman image exists "$BASE_IMAGE"; then
  # The one step with network: packages from UBI 9's own repositories.
  podman rm -f "$NAME-prep" >/dev/null 2>&1 || true
  podman run --pull=never --name "$NAME-prep" "$UBI_IMAGE" dnf -y install --allowerasing "${PACKAGES[@]}"
  podman commit -q "$NAME-prep" "$BASE_IMAGE" >/dev/null
  podman rm -f "$NAME-prep" >/dev/null
fi
echo "$BASE_IMAGE"

STEP="save the image the service's rootless podman runs"
say "$STEP"
podman save -q -o "$BOX/ubi9.tar" "$UBI_IMAGE"
chmod 0644 "$BOX/ubi9.tar"

# run_box MODE: a fresh container (systemd, no network) running
# rehearse/box.sh MODE; removed afterwards, pass or fail.
run_box() {
  local mode="$1" name="$NAME-$1" state=""
  STEP="start the $mode box (systemd, no network)"
  say "$STEP"
  BOXES+=("$name")
  podman run -d --pull=never --network=none --systemd=always --privileged --device /dev/fuse \
    --add-host openrouter.ai:127.0.0.1 --hostname lens-rehearse \
    --name "$name" -v "$BOX":/rehearse:ro "$BASE_IMAGE" /usr/sbin/init >/dev/null
  for _ in $(seq 1 120); do
    state="$(podman exec "$name" systemctl is-system-running 2>/dev/null || true)"
    [[ "$state" == running || "$state" == degraded ]] && break
    sleep 0.5
  done
  [[ "$state" == running || "$state" == degraded ]] || die "systemd in the $mode box did not come up (state: ${state:-none})"
  STEP="the $mode scenario in the box (rehearse/box.sh $mode)"
  say "$STEP"
  podman exec "$name" bash /rehearse/box.sh "$mode"
  [[ "${REHEARSE_KEEP:-0}" == 1 ]] || podman rm -f "$name" >/dev/null
}

# update: install the base, update to this tree and run everything on it.
# fresh: install this tree with its own install.sh and re-run its bootstrap.sh.
START="$(date +%s)"
run_box update
run_box fresh
# SELinux policy and its audit log are the host's: checked here, not in a box.
STEP="SELinux on this host"
say "$STEP"
bash "$ROOT/rehearse/selinux.sh" "$START"
STEP="done"
