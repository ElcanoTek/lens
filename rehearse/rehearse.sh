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
# REHEARSE_BASE) is installed with its install.sh, and this tree (tracked and
# untracked files, uncommitted edits included) is what `lens update` moves
# to. Both come from a local release server signed by a key made for this run;
# no GitHub, Sigstore, OpenRouter or real key is ever reached. The only
# network use is the first run's `dnf install` into the cached base image
# (localhost/lens-rehearse-base:<packages hash>); after that the container
# runs with --network=none.
#
# The one difference from a published release: the rehearsal's copies of
# scripts/cosign.lock and install.sh pin the run's stand-in cosign
# (rehearse/fakes, built with the run's public key) instead of Sigstore's
# cosign. rehearse/box.sh is the scenario; AGENTS.md says when to run it.
#
# Knobs: REHEARSE_BASE=<git ref> (the release installed first),
# REHEARSE_KEEP=1 (keep the container and scratch folder for debugging),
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
SCRATCH=""
STEP="setup"

say() { printf '==> %s\n' "$*"; }
die() { printf 'FAIL: %s\n' "$*" >&2; exit 1; }

cleanup() {
  local rc=$?
  if [[ "${REHEARSE_KEEP:-0}" == 1 ]]; then
    echo "REHEARSE_KEEP=1: kept container $NAME and $SCRATCH (remove: podman rm -f $NAME; podman unshare rm -rf $SCRATCH)"
  else
    podman rm -f "$NAME" "$NAME-prep" >/dev/null 2>&1 || true
    [[ -z "$SCRATCH" ]] || podman unshare rm -rf -- "$SCRATCH" 2>/dev/null || rm -rf -- "$SCRATCH" 2>/dev/null || true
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

[[ "$(uname -s)" == Linux ]] || die "make rehearse needs Linux (rootless Podman with systemd containers)"
for tool in podman go git tar sha256sum; do
  command -v "$tool" >/dev/null 2>&1 || die "make rehearse needs $tool on PATH"
done
podman image exists "$UBI_IMAGE" || die "$UBI_IMAGE is not on this machine; pull it once: podman pull $UBI_IMAGE"

mkdir -p "$(dirname -- "$LOG")"
: >"$LOG"
exec > >(tee -a "$LOG") 2>&1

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
# published wrongly or for the failure replays.
declare -A TAGS=([BASE]=1 [HEAD]=2 [NOLAYOUT]=3 [OTHERKEY]=4 [FORK]=5 [HEALTH]=6 [TAMPER]=7)
: >"$BOX/tags.env"
for role in BASE HEAD NOLAYOUT OTHERKEY FORK HEALTH TAMPER; do
  n="${TAGS[$role]}" tag="v$day.${TAGS[$role]}"
  tree="$SCRATCH/trees/head" sha="$this_sha" key="$SCRATCH/keys/signing.key" layout=2
  identity="https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main"
  case "$role" in
    BASE) tree="$SCRATCH/trees/base" sha="$base_sha" ;;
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
cp "$SCRATCH/trees/base/install.sh" "$BOX/install.sh"
cp "$ROOT/rehearse/box.sh" "$BOX/box.sh"
chmod -R a+rX "$BOX"

# ---- the box ---------------------------------------------------------------
STEP="prepare the RHEL 9 base image"
say "$STEP"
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

STEP="start the box (systemd, no network)"
say "$STEP"
podman run -d --pull=never --network=none --systemd=always --privileged --device /dev/fuse \
  --add-host openrouter.ai:127.0.0.1 --hostname lens-rehearse \
  --name "$NAME" -v "$BOX":/rehearse:ro "$BASE_IMAGE" /usr/sbin/init >/dev/null
state=""
for _ in $(seq 1 120); do
  state="$(podman exec "$NAME" systemctl is-system-running 2>/dev/null || true)"
  [[ "$state" == running || "$state" == degraded ]] && break
  sleep 0.5
done
[[ "$state" == running || "$state" == degraded ]] || die "systemd in the box did not come up (state: ${state:-none})"

STEP="run the scenario in the box (rehearse/box.sh)"
say "$STEP"
podman exec "$NAME" bash /rehearse/box.sh
STEP="done"
