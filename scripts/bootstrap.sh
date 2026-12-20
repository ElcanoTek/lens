#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
# scripts/bootstrap.sh — interactive installer for Elcano Lens.
#
# What this does:
#   1. Installs system deps via dnf (golang + make, git, rsync, podman,
#      chromium runtime libs), then removes Cockpit when cockpit-ws is installed
#      (LENS_KEEP_COCKPIT=1 keeps it), and makes SSH key-only when a key
#      is installed (LENS_KEEP_SSH_PASSWORDS=1 keeps passwords)
#   2. Creates 'lens' system user + /opt/lens
#   3. Syncs source to /opt/lens-src and /opt/lens
#   4. Builds bin/lens with `make build` (GOTOOLCHAIN=auto, root-owned
#      caches in /var/cache/lens-build)
#   5. Writes /opt/lens/.env and migrates persistent auth state to /var/lib/lens
#   6. Installs the lens systemd unit + operator CLI (/usr/local/bin/lens
#      → /opt/lens/bin/lens)
#   7. Enables and starts the service; health-checks /health
#
# Given a public hostname, it also names the box after it when the current
# hostname is an unset cloud default (vultr.guest, localhost,
# localhost.localdomain). LENS_SET_HOSTNAME=1 forces, =0 skips.
#
# Usage:
#   sudo bash scripts/bootstrap.sh
#
# Re-run safe. Scripted: LENS_BOOTSTRAP_NON_INTERACTIVE=1
# plus AUTH_SIGNING_PUBKEY (from `auth pubkey`).
#
# The new layout (F-127 redesign, scripts/lib/layout2.sh): a box whose
# /opt/lens already holds release folders, or a fresh box (no install in
# /opt/lens) bootstrapped from a checkout marked layout 2 (deploy/layout),
# is installed as root's home with release folders. Such a bootstrap first
# makes its root-only clone (/opt/lens-src, 0700, made by git clone as root:
# an existing one is reused only when a trusted release binary finds it
# root-only all the way down, and is otherwise retired) and re-executes the
# clone's own bootstrap.sh; the release it installs must say it is layout 2.
# Every other box takes the path below unchanged.

set -euo pipefail
# Every root step starts from umask 022, whatever the caller's shell had:
# under 0002 the directories and files it creates would be group-writable
# (and so not root-trusted), under 077 the service could not read them.
umask 022

if [[ ! -t 0 && -t 1 ]]; then exec </dev/tty; fi

APP_DIR="${APP_DIR:-/opt/lens}"
# The service account: APP_USER, else LENS_APP_USER, else lens (as update.sh).
APP_USER="${APP_USER:-${LENS_APP_USER:-lens}}"
SRC_DIR="${SRC_DIR:-$(cd "$(dirname "$0")/.." && pwd)}"
INSTALL_SRC_DIR="${LENS_SRC_DIR:-/opt/lens-src}"
ORIG_ARGS=("$@")
FROM_SOURCE="${LENS_FROM_SOURCE:-0}"
EXPLICIT_ARTIFACT=0
RELEASE_TAG="${LENS_UPDATE_TAG:-${LENS_RELEASE_TAG:-}}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --from-source) FROM_SOURCE=1; EXPLICIT_ARTIFACT=0; export LENS_FROM_SOURCE=1; shift ;;
    --artifact) FROM_SOURCE=0; EXPLICIT_ARTIFACT=1; export LENS_FROM_SOURCE=0; shift ;;
    --tag)
      [[ $# -ge 2 && -n "${2:-}" ]] || { echo "--tag requires a release tag (vYYYY.MM.DD.N)" >&2; exit 2; }
      RELEASE_TAG="$2"; export LENS_UPDATE_TAG="$2"; shift 2 ;;
    --tag=*)
      RELEASE_TAG="${1#--tag=}"; export LENS_UPDATE_TAG="$RELEASE_TAG"; shift ;;
    --help|-h) echo 'Usage: sudo bash scripts/bootstrap.sh [--tag vYYYY.MM.DD.N] [--from-source]'; exit 0 ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done
set -- "${ORIG_ARGS[@]}"
# shellcheck source=lib/deploy.sh
. "$SRC_DIR/scripts/lib/deploy.sh"
# shellcheck source=lib/release.sh
. "$SRC_DIR/scripts/lib/release.sh"
# shellcheck source=lib/layout2.sh
. "$SRC_DIR/scripts/lib/layout2.sh"
# shellcheck source=lib/hostname.sh
. "$SRC_DIR/scripts/lib/hostname.sh"
# Sourced now, not at the Caddy step: run from $INSTALL_SRC_DIR, step 3 moves
# this checkout to the release it installs, which may predate these helpers.
# shellcheck source=lib/caddy-site.sh
. "$SRC_DIR/scripts/lib/caddy-site.sh"
# runuser keeps the caller's working directory. Started from /root, the service
# user's podman fails on the unreadable cwd (and so did uv on the Python
# release: "failed to open file /root/uv.toml: Permission denied"). update.sh
# does the same. Resolve paths first so an environment override keeps its
# meaning after the cd.
SRC_DIR="$(cd "$SRC_DIR" && pwd)"
# One spelling for root's own paths: no trailing slash (lens_clean_dir).
APP_DIR="$(lens_clean_dir "$APP_DIR")"
INSTALL_SRC_DIR="$(lens_clean_dir "$INSTALL_SRC_DIR")"
for dir in "$APP_DIR" "$INSTALL_SRC_DIR"; do
  [[ "$dir" == /* ]] || { echo "APP_DIR and LENS_SRC_DIR must be absolute paths: $dir" >&2; exit 1; }
done
cd "$SRC_DIR"
ENV_FILE="$APP_DIR/.env"
CLI_TARGET="/usr/local/bin/lens"

if [[ -t 1 && "${TERM:-}" != "dumb" ]]; then
  c_reset=$'\033[0m' c_dim=$'\033[2m' c_red=$'\033[0;31m'
  c_green=$'\033[0;32m' c_yellow=$'\033[0;33m' c_cyan=$'\033[0;36m' c_bold=$'\033[1m'
else
  c_reset='' c_dim='' c_red='' c_green='' c_yellow='' c_cyan='' c_bold=''
fi
say()  { printf '%s\n' "$*"; }
info() { printf '%s» %s%s\n' "$c_dim" "$*" "$c_reset"; }
step() { printf '\n%s▸ %s%s\n' "$c_bold" "$*" "$c_reset"; }
ok()   { printf '%s✓ %s%s\n' "$c_green" "$*" "$c_reset"; }
warn() { printf '%s! %s%s\n' "$c_yellow" "$*" "$c_reset" >&2; }
die()  { printf '%s✗ %s%s\n' "$c_red" "$*" "$c_reset" >&2; exit 1; }
ask()  { printf '%s?%s %s ' "$c_cyan" "$c_reset" "$*" >&2; }

NON_INTERACTIVE="${LENS_BOOTSTRAP_NON_INTERACTIVE:-0}"
prompt() {
  local varname="$1" label="$2" default="${3:-}" answer=""
  if [[ -n "${!varname:-}" ]]; then printf '%s' "${!varname}"; return; fi
  if [[ "$NON_INTERACTIVE" == "1" ]]; then
    [[ -n "$default" || "${4:-}" == optional ]] || die "non-interactive + missing: set $varname"
    printf '%s' "$default"; return
  fi
  if [[ -n "$default" ]]; then ask "$label ${c_dim}[$default]${c_reset}:"
  else ask "$label:"; fi
  read -r answer
  [[ -z "$answer" ]] && answer="$default"
  printf '%s' "$answer"
}
prompt_secret() {
  local varname="$1" label="$2" optional="${3:-}" answer=""
  if [[ -n "${!varname:-}" ]]; then printf '%s' "${!varname}"; return; fi
  if [[ "$NON_INTERACTIVE" == "1" ]]; then
    [[ "$optional" == optional ]] && return 0
    die "non-interactive + missing: set $varname"
  fi
  ask "$label (input hidden):"
  read -r -s answer
  printf '\n' >&2
  [[ -n "$answer" || "$optional" == optional ]] || die "$varname is required"
  printf '%s' "$answer"
}
genbase64() { openssl rand -base64 "$1" | tr -d '=\n' | tr '/+' '_-'; }
genhex()    { openssl rand -hex "$1"; }
# signin_target -> where this box sends browsers to sign in, for the summary.
signin_target() {
  if [[ "${LENS_AUTH_MODE:-}" == central ]]; then
    printf 'central Auth at %s' "${AUTH_ISSUER_URL:-(AUTH_ISSUER_URL unset)}"
  else
    printf 'the auth service at %s' "${AUTH_LOGIN_URL:-${SIGNIN_LOGIN_URL:-https://auth.elcanotek.com}}"
  fi
}

[[ $EUID -eq 0 || "${LENS_UPDATE_TEST_NONROOT:-0}" == 1 ]] || die "run as root: sudo bash scripts/bootstrap.sh"
[[ -f "$SRC_DIR/go.mod" && -d "$SRC_DIR/cmd/lens" ]] || die "not a Lens checkout at $SRC_DIR"
lens_lock "$@"

# The new layout: an installed $APP_DIR that is root's (root-trusted, with
# release folders) stays root's, and a fresh box takes it when this checkout
# says layout 2. Nothing in it is handed to the service; root reaches the
# service's files only by running a process as the service. Every other box
# keeps the old path.
NEW_LAYOUT=0
layout_rc=0
lens_layout2_home "$APP_DIR" || layout_rc=$?
case "$layout_rc" in
  0) NEW_LAYOUT=1 ;;
  1) ;;
  *) die "stopping before $APP_DIR changes" ;;
esac
L2_FRESH=0
if [[ "$NEW_LAYOUT" != 1 ]] && ! lens_home_installed "$APP_DIR" && lens_l2_src_layout "$SRC_DIR"; then
  # A release-folder home is built beside $APP_DIR and renamed into place,
  # which a mount point cannot take (and a fresh ext4 holds lost+found):
  # stop with what to do instead.
  if [[ -d "$APP_DIR" && ! -L "$APP_DIR" ]] && { mountpoint -q -- "$APP_DIR" 2>/dev/null ||
    [[ "$(stat -c %d -- "$APP_DIR")" != "$(stat -c %d -- "$(dirname -- "$APP_DIR")/.")" ]]; }; then
    die "$APP_DIR is a mount point; a release-folder install moves a new home into place by rename, which a mount point cannot take: mount the volume at $(dirname -- "$APP_DIR") instead (or unmount it); nothing changed"
  fi
  # Only a home with nothing in it becomes root's: a Python-era home, or
  # anything else left there, is never taken over or moved here.
  if [[ -e "$APP_DIR" || -L "$APP_DIR" ]] && { [[ ! -d "$APP_DIR" || -L "$APP_DIR" ]] || [[ -n "$(ls -A -- "$APP_DIR")" ]]; }; then
    die "$APP_DIR exists and is not an empty folder; a release-folder install starts from none"
  fi
  NEW_LAYOUT=1
  L2_FRESH=1
fi
if [[ "$NEW_LAYOUT" == 1 ]]; then
  CLI_TARGET="${LENS_CLI_TARGET:-$CLI_TARGET}"
  L2_UNIT="${LENS_L2_UNIT_DIR:-/usr/local/lib/systemd/system}/lens.service"
  MOTD_FILE="${LENS_MOTD_FILE:-/etc/motd}"
  STATE_DIR="${LENS_STATE_DIR:-/var/lib/lens}"
  if [[ "${LENS_BOOTSTRAP_IN_CLONE:-0}" != 1 ]]; then
    # Clone first: root runs only the root-only clone's bootstrap.sh.
    step "0/7  Root-only clone at $INSTALL_SRC_DIR"
    lens_ensure_git || die "git is missing and dnf could not install it"
    lens_prebinary_trusted "$(dirname -- "$INSTALL_SRC_DIR")" \
      || die "$(dirname -- "$INSTALL_SRC_DIR") is not root-trusted; stopping before anything changes"
    reuse=0
    if [[ "$NEW_LAYOUT" == 1 && "$L2_FRESH" != 1 && -d "$INSTALL_SRC_DIR/.git" && ! -L "$INSTALL_SRC_DIR" ]] &&
      [[ "$(stat -c '%u %a' -- "$INSTALL_SRC_DIR")" == "0 700" ]] && cur_bin="$(lens_l2_current_bin "$APP_DIR")" &&
      "$cur_bin" internal check-trusted-tree "$INSTALL_SRC_DIR" >/dev/null && lens_l2_src_layout "$INSTALL_SRC_DIR" &&
      lens_l2_clean_clone "$INSTALL_SRC_DIR"; then
      reuse=1
    fi
    if [[ "$reuse" == 1 ]]; then
      ok "reusing the root-only clone $INSTALL_SRC_DIR"
    else
      new_src="$(mktemp -d "$(dirname -- "$INSTALL_SRC_DIR")/.lens-src-new-XXXXXX")"
      trap 'rm -rf "$new_src"' EXIT
      command git clone --quiet -- "${LENS_REPO_URL:-https://github.com/ElcanoTek/lens.git}" "$new_src" \
        || die "could not clone ${LENS_REPO_URL:-https://github.com/ElcanoTek/lens.git}"
      chmod 0700 "$new_src"
      # Root runs the clone's bootstrap.sh only when it knows release
      # folders: an older one would sync a tree over the home (or hand it to
      # the service), on a re-run as on a fresh box. Checked before the
      # clone takes the old one's place.
      lens_l2_src_layout "$new_src" \
        || die "the clone of ${LENS_REPO_URL:-https://github.com/ElcanoTek/lens.git} does not say layout 2 (deploy/layout); nothing changed"
      if [[ -e "$INSTALL_SRC_DIR" || -L "$INSTALL_SRC_DIR" ]]; then
        lens_l2_retire "$(dirname -- "$INSTALL_SRC_DIR")" "$INSTALL_SRC_DIR" || die "could not retire the old $INSTALL_SRC_DIR"
        info "retired the old $INSTALL_SRC_DIR to $(dirname -- "$INSTALL_SRC_DIR")/.lens-retired"
      fi
      mv -T -- "$new_src" "$INSTALL_SRC_DIR" || die "could not move the new clone into $INSTALL_SRC_DIR"
      trap - EXIT
      ok "cloned $INSTALL_SRC_DIR (root-only)"
    fi
    lens_l2_src_layout "$INSTALL_SRC_DIR" \
      || die "$INSTALL_SRC_DIR does not say layout 2 (deploy/layout); nothing changed"
    exec env -u SRC_DIR LENS_BOOTSTRAP_IN_CLONE=1 bash "$INSTALL_SRC_DIR/scripts/bootstrap.sh" "$@"
  fi
  [[ "$SRC_DIR" -ef "$INSTALL_SRC_DIR" && "$(stat -c '%u %a' -- "$INSTALL_SRC_DIR")" == "0 700" ]] \
    || die "the release-folder install runs only from the root-only clone $INSTALL_SRC_DIR"
  # Every release this box takes must say it is layout 2 (R4).
  export LENS_RELEASE_NEED_LAYOUT2=1
fi

cat <<EOF
${c_bold}Elcano Lens — bootstrap${c_reset}
${c_dim}Fedora / RHEL 9+  •  systemd  •  single Go binary${c_reset}

Safe to re-run: existing .env is preserved; only missing values are prompted.

EOF

step "1/7  Installing system dependencies via dnf"
# When an operator checks out a pinned release tag or commit before running
# bootstrap.sh, honor that checkout instead of jumping to Latest: a tagged
# release uses its signed artifact, and an untagged detached commit builds
# that pinned commit from source.
# On the new layout SRC_DIR is root's clone, whose HEAD is whatever the last
# install, update or failed update left, not the operator's choice: the
# target is --tag, else the latest release, or with --from-source the tip of
# origin's default branch (step 3).
PINNED_SRC_CHECKOUT=0
if [[ "$NEW_LAYOUT" != 1 && "$FROM_SOURCE" != "1" && -z "$RELEASE_TAG" && "$EXPLICIT_ARTIFACT" != "1" && -d "$SRC_DIR/.git" ]]; then
  # version.sh needs git, which the dnf step below installs on a host
  # that lacks it; a checkout copied there gets git now instead.
  lens_ensure_git || die "git is missing and dnf could not install it"
  # Empty means HEAD carries no release tag; a failure stops here rather
  # than reading as "no tag" and building from source.
  _head_tag="$(bash "$SRC_DIR/scripts/version.sh" --repo "$SRC_DIR" released-at HEAD)" || die "could not read HEAD's release tag in $SRC_DIR"
  if [[ -n "$_head_tag" ]]; then
    RELEASE_TAG="$_head_tag"
    PINNED_SRC_CHECKOUT=1
  elif [[ "$(lens_git "$SRC_DIR" rev-parse --abbrev-ref HEAD 2>/dev/null || echo main)" == "HEAD" ]]; then
    FROM_SOURCE=1
    export LENS_FROM_SOURCE=1
    PINNED_SRC_CHECKOUT=1
  fi
fi
# chromium + chromedriver are host packages; the deep scrape itself drives
# the containerised Chrome over WebDriver.
# If the operator runs scrapers headless-only, they can skip those
# packages by exporting LENS_BOOTSTRAP_SKIP_CHROME=1.
# golang + make build bin/lens; any Go >= 1.21 will do because the Makefile
# sets GOTOOLCHAIN=auto and Go fetches go.mod's pinned release itself.
# bind-utils: dig, for the public-DNS check before Let's Encrypt (step 7).
PKGS=(git curl jq rsync openssl util-linux ca-certificates bind-utils)
if [[ "$FROM_SOURCE" == "1" ]]; then
  PKGS+=(golang make)
fi
[[ "${LENS_BOOTSTRAP_SKIP_CHROME:-0}" == "1" ]] || PKGS+=(chromium chromedriver)
# podman drives the deep-scrape headless-Chrome container (auto mode's
# fallback for sites that block the fast crawler).
[[ "${LENS_BOOTSTRAP_SKIP_DEEP:-0}" == "1" ]] || PKGS+=(podman)
dnf install -y "${PKGS[@]}" >/dev/null
if [[ "$FROM_SOURCE" == "1" ]]; then
  command -v go >/dev/null 2>&1 || die "go missing after dnf install"
fi
ok "installed: ${PKGS[*]}"

# The Vultr Fedora image ships Cockpit's root-capable web login on :9090; our boxes are administered over ssh only.
lens_cockpit_uninstall

# Vultr cloud-init leaves sshd taking root passwords; make it key-only unless no
# key is installed yet (scripts/lib/deploy.sh; LENS_KEEP_SSH_PASSWORDS=1 skips).
lens_ssh_key_only

step "2/7  Preparing $APP_DIR + '$APP_USER' user"
if ! id -u "$APP_USER" >/dev/null 2>&1; then
  useradd --system --home-dir "$APP_DIR" --shell /usr/sbin/nologin "$APP_USER"
fi
# On the new layout the home is made in step 3, root's, from release folders.
if [[ "$NEW_LAYOUT" != 1 ]]; then
  mkdir -p "$APP_DIR"
  chown -R "$APP_USER:$APP_USER" "$APP_DIR"
fi

# ── rootless podman for the deep-scrape container ───────────────────────
# System users get no subuid/subgid ranges, so rootless podman can't unpack
# multi-uid images ("potentially insufficient UIDs or GIDs available").
# Lingering keeps /run/user/<uid> (podman's runtime root) alive for the
# systemd services, and pre-pulling images means first use doesn't download
# gigabytes mid-job.
# On the new layout this runs after staging, as the service (step 5).
NEED_PODMAN=0
[[ "${LENS_BOOTSTRAP_SKIP_DEEP:-0}" == "1" || "$NEW_LAYOUT" == 1 ]] || NEED_PODMAN=1
if [[ "$NEED_PODMAN" == "1" ]] && command -v podman >/dev/null 2>&1; then
  app_uid="$(id -u "$APP_USER")"
  if ! grep -q "^${APP_USER}:" /etc/subuid 2>/dev/null; then
    usermod --add-subuids 200000-265535 "$APP_USER"
  fi
  if ! grep -q "^${APP_USER}:" /etc/subgid 2>/dev/null; then
    usermod --add-subgids 200000-265535 "$APP_USER"
  fi
  loginctl enable-linger "$APP_USER" 2>/dev/null || warn "could not enable lingering for $APP_USER"
  # migrate kills any stale pause process so new subuid mappings apply
  runuser -u "$APP_USER" -- env "XDG_RUNTIME_DIR=/run/user/$app_uid" "HOME=$APP_DIR" \
    podman system migrate 2>/dev/null || true

  pull_as_app_user() {
    runuser -u "$APP_USER" -- env "XDG_RUNTIME_DIR=/run/user/$app_uid" "HOME=$APP_DIR" \
      podman pull -q "$1" >/dev/null 2>&1
  }

  if [[ "${LENS_BOOTSTRAP_SKIP_DEEP:-0}" != "1" ]]; then
    CHROME_IMAGE="${LENS_DEEP_SCRAPE_IMAGE:-docker.io/selenium/standalone-chrome:latest}"
    info "pre-pulling $CHROME_IMAGE for deep scrapes (skippable: LENS_BOOTSTRAP_SKIP_DEEP=1)"
    if pull_as_app_user "$CHROME_IMAGE"; then
      ok "deep-scrape image pre-seeded"
    else
      warn "could not pre-pull $CHROME_IMAGE — deep scrapes will pull on first use"
    fi
  fi
fi

if [[ "$NEW_LAYOUT" != 1 ]] && [[ ! -d "$INSTALL_SRC_DIR/.git" || "$PINNED_SRC_CHECKOUT" == "1" || "$FROM_SOURCE" == "1" ]]; then
  # Seed WITH /.git so `lens update` can git fetch/merge later, and so a
  # re-run from a pinned or source-mode checkout updates $INSTALL_SRC_DIR.
  # bin/ is rebuilt into APP_DIR below.
  [[ -d "$SRC_DIR/.git" ]] || die "bootstrap must run from a git checkout (no .git at $SRC_DIR)"
  mkdir -p "$INSTALL_SRC_DIR"
  if [[ "$(cd "$SRC_DIR" && pwd -P)" != "$(cd "$INSTALL_SRC_DIR" && pwd -P)" ]]; then
    rsync -a --delete "${LENS_STATE_EXCLUDES[@]}" "$SRC_DIR/" "$INSTALL_SRC_DIR/"
    # .git is needed for subsequent updates, but local instance data is not.
    rsync -a --delete "$SRC_DIR/.git/" "$INSTALL_SRC_DIR/.git/"
  fi
fi

step "3/7  Building bin/lens"
if [[ "$NEW_LAYOUT" == 1 ]]; then
  # Release folders: the release is staged as a new, sealed
  # releases/<id> (scripts/lib/layout2.sh), on a fresh box inside a root-only
  # /opt/.lens-new-XXXXXX that becomes $APP_DIR by rename once it holds a
  # current release; nothing is synced into the home.
  if [[ "$L2_FRESH" == 1 ]]; then
    [[ ! -e "$APP_DIR" ]] || rmdir -- "$APP_DIR" || die "could not remove the empty $APP_DIR"
    lens_prebinary_trusted "$(dirname -- "$APP_DIR")" || die "$(dirname -- "$APP_DIR") is not root-trusted"
    HOME_DIR="$(mktemp -d "$(dirname -- "$APP_DIR")/.lens-new-XXXXXX")"
    mkdir -m 0755 -- "$HOME_DIR/releases"
  else
    HOME_DIR="$APP_DIR"
    lens_l2_sweep "$APP_DIR"
  fi
  WORK="$(mktemp -d "$HOME_DIR/releases/.build-XXXXXX")"
  trap 'rm -rf "$WORK"; if [[ "$L2_FRESH" == 1 ]]; then rm -rf "$HOME_DIR"; fi' EXIT
  if [[ "$FROM_SOURCE" == "1" ]]; then
    lens_git "$INSTALL_SRC_DIR" fetch --quiet --force origin || die "could not fetch origin into $INSTALL_SRC_DIR"
    default_branch="$(lens_git "$INSTALL_SRC_DIR" rev-parse --abbrev-ref refs/remotes/origin/HEAD)" \
      && default_branch="${default_branch#origin/}" && [[ "$default_branch" =~ ^[A-Za-z0-9._/-]+$ ]] \
      || die "could not tell origin's default branch in $INSTALL_SRC_DIR"
    # Asked of the commit before the clone moves: a refused one never
    # becomes the clone's checkout (nor its bootstrap.sh the one root runs
    # next).
    deploy_sha="$(lens_git "$INSTALL_SRC_DIR" rev-parse --verify "refs/remotes/origin/$default_branch^{commit}")" \
      || die "origin's $default_branch is missing in $INSTALL_SRC_DIR"
    lens_l2_commit_layout "$INSTALL_SRC_DIR" "$deploy_sha" \
      || die "origin's $default_branch (${deploy_sha:0:12}) predates the layout-2 release folders (no deploy/layout saying 2); the clone is unchanged, nothing installed"
    lens_git "$INSTALL_SRC_DIR" checkout --quiet -B "$default_branch" "$deploy_sha" \
      || die "could not check out origin's $default_branch in $INSTALL_SRC_DIR"
    lens_l2_src_layout "$INSTALL_SRC_DIR" || die "this checkout predates the layout-2 release folders (no deploy/layout saying 2)"
    deploy_sha="$(lens_git "$INSTALL_SRC_DIR" rev-parse HEAD)"
    deploy_describe="$(bash "$INSTALL_SRC_DIR/scripts/version.sh" --repo "$INSTALL_SRC_DIR" describe 2>/dev/null || printf '%s' "${deploy_sha:0:12}")"
    rsync -a "${LENS_STATE_EXCLUDES[@]}" "$INSTALL_SRC_DIR/" "$WORK/tree/"
    lens_build "$WORK/tree" "$deploy_sha" "$deploy_describe" || die "build failed"
    staged_bin="$WORK/tree/bin/lens"
    release_id="$(lens_l2_source_id "$deploy_sha")"
  else
    if [[ -z "$RELEASE_TAG" ]]; then
      RELEASE_TAG="$(lens_release_latest_tag)" || die "could not determine latest published release tag from GitHub"
    fi
    [[ "$RELEASE_TAG" =~ ^v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[1-9][0-9]*$ ]] || die "invalid release tag: $RELEASE_TAG"
    lens_git "$INSTALL_SRC_DIR" fetch --quiet --tags --force origin || true
    deploy_sha="$(lens_git "$INSTALL_SRC_DIR" rev-parse --verify "refs/tags/${RELEASE_TAG}^{commit}" 2>/dev/null)" \
      || die "release tag $RELEASE_TAG not found in $INSTALL_SRC_DIR"
    lens_release_verify_manifest "$INSTALL_SRC_DIR" "$RELEASE_TAG" "$deploy_sha" "$LENS_COSIGN_CACHE" \
      || die "release manifest verification failed for $RELEASE_TAG"
    lens_git "$INSTALL_SRC_DIR" checkout --quiet --detach "refs/tags/$RELEASE_TAG"
    staged_bin="$(lens_release_fetch "$INSTALL_SRC_DIR" "$RELEASE_TAG" "$WORK/release" "$LENS_COSIGN_CACHE" "$deploy_sha")" \
      || die "signed release verification failed for $RELEASE_TAG"
    release_id="$RELEASE_TAG"
  fi
  built="$("$staged_bin" --version 2>/dev/null || true)"
  [[ "$built" == *"$deploy_sha"* ]] || die "the staged bin/lens does not report ${deploy_sha:0:12} (got: ${built:-nothing})"
  # The binary root just verified or built re-checks what bash checked
  # before one existed.
  "$staged_bin" internal check-trusted-tree "$INSTALL_SRC_DIR" || die "$INSTALL_SRC_DIR is not root-only (see above)"
  lens_l2_stage "$staged_bin" "$HOME_DIR" "$release_id" "$INSTALL_SRC_DIR" "$deploy_sha" "$staged_bin" \
    || die "could not stage releases/$release_id (see above)"
  rm -rf "$WORK"
  if [[ "$L2_FRESH" == 1 ]]; then
    lens_l2_switch "$HOME_DIR" "$release_id" || die "could not make releases/$release_id current"
    chmod 0755 "$HOME_DIR"
    mv -T -- "$HOME_DIR" "$APP_DIR" || die "could not move the new home into $APP_DIR"
  fi
  trap - EXIT
  LENS_BIN="$APP_DIR/releases/$release_id/bin/lens"
  "$LENS_BIN" internal check-trusted "$APP_DIR" || die "$APP_DIR is not root-trusted (see above)"
  DEPLOY_DIR="$APP_DIR/releases/$release_id/deploy"
  ok "staged releases/$release_id: $built"
else
if [[ "$FROM_SOURCE" != "1" ]]; then
  if [[ -z "$RELEASE_TAG" ]]; then
    RELEASE_TAG="$(lens_release_latest_tag)" || die "could not determine latest published release tag from GitHub"
  fi
  [[ "$RELEASE_TAG" =~ ^v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[1-9][0-9]*$ ]] || die "invalid release tag: $RELEASE_TAG"
  lens_git "$INSTALL_SRC_DIR" fetch --quiet --tags --force origin || true
  deploy_sha="$(lens_git "$INSTALL_SRC_DIR" rev-parse --verify "refs/tags/${RELEASE_TAG}^{commit}" 2>/dev/null)" \
    || die "release tag $RELEASE_TAG not found in $INSTALL_SRC_DIR"
  lens_release_verify_manifest "$INSTALL_SRC_DIR" "$RELEASE_TAG" "$deploy_sha" "$LENS_COSIGN_CACHE" \
    || die "release manifest verification failed for $RELEASE_TAG"
  lens_git "$INSTALL_SRC_DIR" checkout --quiet --detach "refs/tags/$RELEASE_TAG"
fi
deploy_sha="$(lens_git "$INSTALL_SRC_DIR" rev-parse HEAD)"
deploy_describe="$(bash "$INSTALL_SRC_DIR/scripts/version.sh" --repo "$INSTALL_SRC_DIR" describe 2>/dev/null || lens_git "$INSTALL_SRC_DIR" describe --tags --always --dirty 2>/dev/null || printf '%s' "${deploy_sha:0:12}")"
# Build in a root-only tree, never in $APP_DIR: that tree belongs to the
# service user, and on a bootstrap re-run the service is still running, so
# it could swap sources or bin/ while root builds. Root executes this binary
# below (env helpers, migrate-access-db) and installs it as the CLI.
rm -rf "${APP_DIR}".deploybin.* 2>/dev/null || true
PRIV_DIR="$(mktemp -d "${APP_DIR}.deploybin.XXXXXX")"
trap 'rm -rf "$PRIV_DIR"' EXIT
rsync -a "${LENS_STATE_EXCLUDES[@]}" "$INSTALL_SRC_DIR/" "$PRIV_DIR/tree/"
if [[ "$FROM_SOURCE" == "1" ]]; then
  lens_build "$PRIV_DIR/tree" "$deploy_sha" "$deploy_describe" || die "build failed"
  install -o root -g root -m 0755 "$PRIV_DIR/tree/bin/lens" "$PRIV_DIR/lens"
else
  verified_bin="$(lens_release_fetch "$INSTALL_SRC_DIR" "$RELEASE_TAG" "$PRIV_DIR/release" "$LENS_COSIGN_CACHE" "$deploy_sha")" \
    || die "signed release verification failed for $RELEASE_TAG"
  install -o root -g root -m 0755 "$verified_bin" "$PRIV_DIR/lens"
fi

# Keep runtime state out of --delete's reach: uploaded inputs/outputs
# (managed-files), the legacy auth DB during its one-time migration (data),
# and rootless podman's storage/config under the service user's home
# (.local/.config/.cache hold the pre-seeded Chrome image).
# The verified binary confirms step 2's answer about the layout (old, here:
# the new layout takes the branch above).
if lens_new_layout "$PRIV_DIR/lens" "$APP_DIR"; then
  die "the layout checks disagree about $APP_DIR (bash: old layout, binary: release folders)"
fi
rsync -a --delete "${LENS_STATE_EXCLUDES[@]}" \
  "$INSTALL_SRC_DIR/" "$APP_DIR/"
chown -R "$APP_USER:$APP_USER" "$APP_DIR"
# bin/ is root:root (the service only executes it). It is assembled in the
# root-only directory and renamed into place: a rename onto anything the
# service user planted at that name fails instead of writing through it.
install -d -o root -g root -m 0755 "$PRIV_DIR/bin"
install -o root -g root -m 0755 "$PRIV_DIR/lens" "$PRIV_DIR/bin/lens"
rm -rf "${APP_DIR:?}/bin"
mv -T "$PRIV_DIR/bin" "$APP_DIR/bin" || die "could not install $APP_DIR/bin"
if command -v restorecon >/dev/null 2>&1; then
  restorecon -RF "$APP_DIR/bin" || warn "restorecon failed for $APP_DIR/bin"
fi
LENS_BIN="$PRIV_DIR/lens"
ok "built: $("$LENS_BIN" --version 2>/dev/null || echo "$LENS_BIN")"

DEPLOY_DIR="$PRIV_DIR/tree/deploy"
fi

step "4/7  Configuring the instance"
if [[ -f "$ENV_FILE" ]]; then
  info "found existing $ENV_FILE — re-using values"
  # Only the keys this script writes back below (LENS_ENV_KEYS): .env is the
  # service's file, and root's own LENS_* settings must not come from it.
  lens_env_import "$LENS_BIN" "$ENV_FILE"
  SIGNIN_LOGIN_URL="$(lens_env_value "$LENS_BIN" "$ENV_FILE" AUTH_LOGIN_URL)"
fi

# Unified auth: Lens verifies the elcano_auth cookie minted by the auth
# service (the client's auth.<domain>, or auth.elcanotek.com for Elcano's own)
# using that service's Ed25519 PUBLIC key. Get it
# from the auth host with `auth pubkey`. Safe to paste — verify-only, can't
# mint sessions. Without it the app redirects every request to auth.
AUTH_SIGNING_PUBKEY="$(prompt AUTH_SIGNING_PUBKEY "auth service AUTH_SIGNING_PUBKEY (run 'auth pubkey' on the auth host)" "${AUTH_SIGNING_PUBKEY:-}")"
[[ -n "$AUTH_SIGNING_PUBKEY" ]] || die "AUTH_SIGNING_PUBKEY is required"
LENS_AUTH_MODE="$(prompt LENS_AUTH_MODE "Authentication mode: elcano (legacy magic link) or central" "${LENS_AUTH_MODE:-elcano}")"
case "$LENS_AUTH_MODE" in
  elcano) ;;
  central)
    AUTH_ISSUER_URL="$(prompt AUTH_ISSUER_URL "Central Auth issuer origin" "${AUTH_ISSUER_URL:-}")"
    LENS_PUBLIC_URL="$(prompt LENS_PUBLIC_URL "Public Lens origin" "${LENS_PUBLIC_URL:-}")"
    AUTH_CLIENT_ID="$(prompt AUTH_CLIENT_ID "Central Auth client ID" "${AUTH_CLIENT_ID:-lens}")"
    AUTH_CLIENT_SECRET="$(prompt_secret AUTH_CLIENT_SECRET "Central Auth client secret")"
    ;;
  *) die "LENS_AUTH_MODE must be elcano or central" ;;
esac
LENS_SESSION_SECRET="${LENS_SESSION_SECRET:-$(genbase64 32)}"
OPENROUTER_API_KEY="$(prompt_secret OPENROUTER_API_KEY "OpenRouter API key")"
TYPESAFE_API_KEY="$(prompt_secret TYPESAFE_API_KEY "TypeSafe API key: optional direct fallback for Jev custom categories (Enter to skip)" optional)"

# ── Caddy / TLS intent (install happens in step 7) ────────
HOSTNAME_FOR_TLS="$(prompt LENS_BOOTSTRAP_HOSTNAME "Public hostname for TLS (e.g. lens.example.com, blank to skip Caddy)" "${LENS_BOOTSTRAP_HOSTNAME:-}" optional)"
SETUP_CADDY="n"; USE_LETSENCRYPT="n"; LE_EMAIL=""
if [[ -n "$HOSTNAME_FOR_TLS" && "$HOSTNAME_FOR_TLS" != "localhost" ]]; then
  SETUP_CADDY_ANS="$(prompt LENS_BOOTSTRAP_SETUP_CADDY "Set up Caddy + auto-TLS for $HOSTNAME_FOR_TLS? (Y/n)" Y)"
  case "${SETUP_CADDY_ANS,,}" in y|yes) SETUP_CADDY="y" ;; esac
  if [[ "$SETUP_CADDY" == "y" ]]; then
    LE_ANS="$(prompt LENS_BOOTSTRAP_USE_LETSENCRYPT "Use Let's Encrypt (needs public 80/443)? (Y/n)" Y)"
    case "${LE_ANS,,}" in y|yes) USE_LETSENCRYPT="y" ;; esac
    if [[ "$USE_LETSENCRYPT" == "y" ]]; then
      LE_EMAIL="$(prompt LENS_BOOTSTRAP_LE_EMAIL "LE contact email (blank to skip)" "${LENS_BOOTSTRAP_LE_EMAIL:-}" optional)"
    fi
  fi
fi

# A Vultr box comes up as "vultr.guest", so every prompt reads root@vultr.
# Name it after the public hostname, but only from an unset cloud-image
# default (vultr.guest, localhost[.localdomain]); any other name is left alone
# with a hint. LENS_SET_HOSTNAME=1 forces, =0 skips (scripts/lib/hostname.sh).
if [[ -n "$HOSTNAME_FOR_TLS" ]]; then
  lens_set_hostname "$HOSTNAME_FOR_TLS"
fi

umask 077
LENS_ACCESS_DB="${LENS_ACCESS_DB:-/var/lib/lens/access.db}"
export AUTH_SIGNING_PUBKEY LENS_AUTH_MODE LENS_SESSION_SECRET LENS_ACCESS_DB OPENROUTER_API_KEY
export TYPESAFE_API_KEY
export AUTH_ISSUER_URL="${AUTH_ISSUER_URL:-}" LENS_PUBLIC_URL="${LENS_PUBLIC_URL:-}"
export AUTH_CLIENT_ID="${AUTH_CLIENT_ID:-}" AUTH_CLIENT_SECRET="${AUTH_CLIENT_SECRET:-}"
# Merge only the configured keys; retain custom settings and comments on rerun.
# Values travel through the environment, never argv (ps would show them).
# LENS_APP_USER: on the new layout env set makes .env readable by this
# account's group, the one bootstrap selected (APP_USER), not lens.
LENS_APP_USER="$APP_USER" "$LENS_BIN" env set "$ENV_FILE" "${LENS_ENV_KEYS[@]}" || die "could not write $ENV_FILE"
if [[ "$NEW_LAYOUT" != 1 ]]; then
  chown "$APP_USER:$APP_USER" "$ENV_FILE"
  # Owner-only: the file carries the session secret, the central-auth client
  # secret, and the OpenRouter key.
  chmod 0600 "$ENV_FILE"
fi
# On the new layout env set already wrote it root:lens 0640 by rename: root's
# file, which the service reads through its group.
ok "env seeded"

# Persistent auth state must not live beneath APP_DIR: release syncs replace
# that tree. Stop an existing service so no session or allowlist write can land
# between SQLite's online backup and the restart on the new database.
systemctl stop lens.service 2>/dev/null || true
if [[ "$NEW_LAYOUT" == 1 ]]; then
  # Root makes the service's folders and /var/lib/lens when missing (empty,
  # the service's; the unit no longer has systemd make them) and runs the
  # migration as the service, through the runner.
  "$LENS_BIN" internal service-dirs --app-dir "$APP_DIR" --user "$APP_USER" \
    || die "could not make the service's folders in $APP_DIR"
  "$LENS_BIN" internal migrate-access-db --app-dir "$APP_DIR" --state-dir "$STATE_DIR" --user "$APP_USER" \
    || die "could not prepare persistent Lens access database"
else
  "$LENS_BIN" migrate-access-db \
    --legacy "$APP_DIR/data/access.db" \
    --target /var/lib/lens/access.db \
    --env-file "$ENV_FILE" \
    --owner "$APP_USER" \
    || die "could not prepare persistent Lens access database"
fi

# bootstrap_healthy: /health answers 200 within LENS_HEALTH_ATTEMPTS seconds.
bootstrap_healthy() {
  local code
  for _ in $(seq 1 "${LENS_HEALTH_ATTEMPTS:-15}"); do
    code=$(curl -s --connect-timeout 2 --max-time 3 -o /dev/null -w '%{http_code}' http://127.0.0.1:8808/health 2>/dev/null || echo 000)
    if [[ "$code" == "200" ]]; then return 0; fi
    sleep 1
  done
  return 1
}

# l2_bootstrap_switch_back: the EXIT trap of a release-folder re-run between
# switching current and a healthy /health. On a failure it points current,
# previous, the unit and the CLI back at the release that was current and
# starts it again.
l2_bootstrap_switch_back() {
  local status=$?
  trap - EXIT
  if [[ "$status" != 0 ]]; then
    warn "bootstrap failed; switching back to releases/$L2_OLD_CUR"
    systemctl stop lens.service 2>/dev/null || true
    if lens_l2_link "$APP_DIR" current "releases/$L2_OLD_CUR" && lens_l2_set_previous "$APP_DIR" "$L2_OLD_PREV" &&
      lens_l2_write_revision "$APP_DIR" "$(lens_l2_revision "$APP_DIR" "$L2_OLD_CUR")" &&
      lens_l2_install_system "$APP_DIR" "$L2_OLD_CUR" "$L2_UNIT" "$CLI_TARGET" "$MOTD_FILE"; then
      if systemctl start lens.service && bootstrap_healthy; then
        ok "previous Lens release restored (releases/$L2_OLD_CUR); /health → 200"
      else
        warn "switched back to releases/$L2_OLD_CUR, but it is not answering /health; lens logs"
      fi
    else
      warn "could not switch back to releases/$L2_OLD_CUR; lens rollback, or lens logs"
    fi
  fi
  exit "$status"
}

step "5/7  Installing systemd units + CLI"
if [[ "$NEW_LAYOUT" == 1 ]]; then
  # The unit goes to /usr/local/lib/systemd/system, leaving
  # /etc/systemd/system/lens.service free for a mask.
  if lens_l2_unit_shadowed lens.service; then
    die "${LENS_ETC_UNIT_DIR:-/etc/systemd/system}/lens.service would override $L2_UNIT; remove it (or mask the unit with a link to /dev/null)"
  fi
  if [[ "$L2_FRESH" != 1 ]]; then
    # A re-run switches back to the release that was current if anything
    # from here to a healthy /health fails, as update.sh does; older
    # releases are pruned only after that.
    L2_OLD_CUR="$(lens_l2_target "$APP_DIR" current)"
    L2_OLD_PREV="$(lens_l2_target "$APP_DIR" previous)"
    if [[ -n "$L2_OLD_CUR" && "$L2_OLD_CUR" != "$release_id" ]]; then
      trap l2_bootstrap_switch_back EXIT
    fi
    lens_l2_switch "$APP_DIR" "$release_id" || die "could not make releases/$release_id current"
  fi
  lens_l2_install_system "$APP_DIR" "$release_id" "$L2_UNIT" "$CLI_TARGET" "$MOTD_FILE" \
    || die "could not install the unit and CLI from releases/$release_id"
  ok "unit + CLI installed from releases/$release_id"
  # Podman steps run after staging, as the service, through the runner.
  if [[ "${LENS_BOOTSTRAP_SKIP_DEEP:-0}" != "1" ]]; then lens_l2_podman "$LENS_BIN" "$APP_DIR" "$APP_USER"; fi
else
  # From the root-only build tree: $APP_DIR is service-owned, and a unit's
  # directives run as root.
  install -m 0644 "$PRIV_DIR/tree/deploy/lens.service" /etc/systemd/system/lens.service
  # The operator CLI is the binary itself, as a root-owned copy outside the
  # service-owned tree (see lens_install_cli in scripts/lib/deploy.sh).
  lens_install_cli "$LENS_BIN" "$CLI_TARGET" root:root
  systemctl daemon-reload
  ok "units + CLI installed"
fi

step "6/7  Starting lens"
systemctl enable lens.service
systemctl restart lens.service
healthy=0
if bootstrap_healthy; then healthy=1; fi
if [[ "$healthy" == "1" ]]; then
  ok "health check /health → 200"
  if [[ "$NEW_LAYOUT" == 1 ]]; then
    trap - EXIT
    lens_l2_prune "$LENS_BIN" "$APP_DIR" || warn "could not prune every older release"
  fi
  # A re-run over a Python-era install leaves its interpreter behind; the Go
  # release is serving, so it is dead weight now.
  if [[ -d "$APP_DIR/.venv" || -d "$APP_DIR/.venv.old" ]]; then
    rm -rf "$APP_DIR/.venv" "$APP_DIR/.venv.old"
    ok "retired the Python virtualenv"
  fi
else
  systemctl stop lens.service 2>/dev/null || true
  die "lens did not become ready within 15s — check: lens logs"
fi

# ── step 7: Caddy / TLS ─────────────────────────────────────────────────
step "7/7  Reverse proxy / TLS"
if [[ "$SETUP_CADDY" == "y" ]]; then
  # Public DNS, not this box's resolver: /etc/hosts maps the hostname to
  # 127.0.0.1 (lens_set_hostname), which is not what Let's Encrypt sees.
  # shellcheck source=lib/dnscheck.sh
  . "$SRC_DIR/scripts/lib/dnscheck.sh"
  lens_dns_precheck "$HOSTNAME_FOR_TLS" || true

  dnf install -y caddy >/dev/null
  # Use a directory this Caddyfile already imports, including Fedora's default
  # Caddyfile.d/*.caddyfile. Checking only for "any import line" left the site
  # in an unimported conf.d on stock Fedora, so Caddy never served Lens or
  # requested a certificate. Same helper and contract as Explorer
  # (scripts/lib/caddy-site.sh, sourced at the top).
  caddyfile=/etc/caddy/Caddyfile
  lens_caddy_plan "$caddyfile" || die "no safe Caddy site path is available"
  if [[ "$LENS_CADDY_ADD_IMPORT" == 1 ]]; then
    { echo ""; echo "# Managed by Elcano service bootstraps"; echo "import conf.d/*.caddy"; } >> "$caddyfile"
  fi
  # One global options block: the admin API off, HTTP/1.1 + HTTP/2 only (the firewall below opens
  # TCP 443, never UDP 443, so HTTP/3 would only make browsers time out on
  # QUIC first), plus the ACME email. Extends an existing block; idempotent.
  ensure_rc=0
  lens_caddy_ensure_global "$caddyfile" "$LE_EMAIL" || ensure_rc=$?
  case $ensure_rc in
    0) ;;
    3) warn "$caddyfile has a hand-written global 'servers' option without 'protocols'; add 'protocols h1 h2' to it so Caddy stops advertising HTTP/3" ;;
    *) die "could not update the global options block in $caddyfile" ;;
  esac

  tmp=$(lens_mktemp)
  sed "s/{{HOSTNAME}}/$HOSTNAME_FOR_TLS/g" "$DEPLOY_DIR/lens.caddy" > "$tmp"
  if [[ "$USE_LETSENCRYPT" != "y" ]]; then
    awk -v host="$HOSTNAME_FOR_TLS" '$0 == host " {" { print; print "\ttls internal"; next } { print }' "$tmp" > "$tmp.2" && mv "$tmp.2" "$tmp"
  fi
  [[ ! -e $LENS_CADDY_TARGET && ! -L $LENS_CADDY_TARGET ]] ||
    lens_caddy_is_ours "$LENS_CADDY_TARGET" ||
    die "refusing to overwrite an unmarked Caddy site: $LENS_CADDY_TARGET"
  install -d "$(dirname -- "$LENS_CADDY_TARGET")"
  install -m 0644 "$tmp" "$LENS_CADDY_TARGET"; rm -f "$tmp"
  removed=$(lens_caddy_remove_stale "$caddyfile" "$LENS_CADDY_TARGET") ||
    die "could not remove a stale Lens Caddy site"
  if [[ -n $removed ]]; then
    while IFS= read -r stale; do info "removed stale Lens site: $stale"; done <<< "$removed"
  fi

  # The config must parse AND contain this site: a site file that is written
  # but never imported fails silently until someone opens the URL.
  caddy validate --config "$caddyfile" --adapter caddyfile >/dev/null 2>&1 ||
    die "the Caddy configuration does not validate — run: caddy validate --config $caddyfile --adapter caddyfile"
  adapted=$(lens_mktemp)
  caddy adapt --config "$caddyfile" --adapter caddyfile > "$adapted" 2>/dev/null ||
    die "Caddy could not adapt $caddyfile"
  if ! lens_caddy_adapted_has_site "$adapted" "$HOSTNAME_FOR_TLS" "127.0.0.1:8808"; then
    rm -f "$adapted"
    die "Caddy does not load a Lens proxy for $HOSTNAME_FOR_TLS from $LENS_CADDY_TARGET"
  fi
  rm -f "$adapted"
  ok "Caddy site: $LENS_CADDY_TARGET"

  if systemctl is-active --quiet firewalld 2>/dev/null; then
    firewall-cmd --add-service=http --permanent >/dev/null 2>&1 || true
    firewall-cmd --add-service=https --permanent >/dev/null 2>&1 || true
    firewall-cmd --reload >/dev/null 2>&1 || true
    ok "firewalld: http + https opened"
  fi

  systemctl enable caddy >/dev/null 2>&1 || true
  # Restart, not reload: `admin off` (lens_caddy_ensure_global) leaves Caddy
  # no admin API for `caddy reload` to talk to.
  systemctl restart caddy || die "caddy failed to start"
  ok "Caddy running — auto-renews ~30 days before expiry, no cron needed"

  if [[ "$USE_LETSENCRYPT" == "y" ]]; then
    info "waiting for TLS at https://${HOSTNAME_FOR_TLS} (up to 45s)"
    tls_ok=0
    for _ in $(seq 1 45); do
      if curl -fsS --max-time 5 "https://${HOSTNAME_FOR_TLS}/health" -o /dev/null 2>/dev/null; then tls_ok=1; break; fi
      sleep 1
    done
    if [[ "$tls_ok" == "1" ]]; then
      expiry=$(echo | openssl s_client -servername "$HOSTNAME_FOR_TLS" -connect "${HOSTNAME_FOR_TLS}:443" 2>/dev/null | openssl x509 -noout -enddate 2>/dev/null | cut -d= -f2)
      ok "TLS live — cert valid until ${expiry:-unknown}"
    else
      warn "https://${HOSTNAME_FOR_TLS} didn't come up in 45s — check: journalctl -u caddy"
    fi
  fi
else
  info "skipping Caddy — reach lens at http://127.0.0.1:8808 (or via your own proxy)"
fi

# ── motd ─────────────────────────────────────────────────────────────────
# Single source of truth is deploy/motd; update.sh keeps it in sync on
# existing boxes.
# On the new layout step 5 installed the motd and the release switch wrote
# .deployed-revision.
if [[ "$NEW_LAYOUT" != 1 ]]; then
  install -m 0644 "$PRIV_DIR/tree/deploy/motd" /etc/motd
  printf '%s\n' "$deploy_sha" > "$APP_DIR/.deployed-revision"
fi

say
printf '%s═══════════════════════════════════════════════%s\n' "$c_green" "$c_reset"
printf '%s ✓ Lens installed%s\n' "$c_bold" "$c_reset"
printf '%s═══════════════════════════════════════════════%s\n' "$c_green" "$c_reset"
say
if [[ "$SETUP_CADDY" == "y" ]]; then
  say "  URL         ${c_bold}https://$HOSTNAME_FOR_TLS${c_reset}"
else
  say "  URL         ${c_bold}http://127.0.0.1:8808${c_reset}  (front with your reverse proxy for HTTPS)"
fi
say "  Logs        ${c_dim}lens logs${c_reset}"
say "  Diagnose    ${c_dim}lens doctor${c_reset}"
say "  Maintain    ${c_dim}lens update --yes; lens host --help${c_reset}"
say
say "  Sign-in     ${c_dim}via $(signin_target); no local password${c_reset}"
if [[ -z "$AUTH_SIGNING_PUBKEY" ]]; then
  printf '  %s! AUTH_SIGNING_PUBKEY is unset — every request will redirect to auth.%s\n' "$c_yellow" "$c_reset"
  printf '  %s  Set it with: lens env edit  (paste the output of `auth pubkey`), then: lens restart%s\n' "$c_yellow" "$c_reset"
  say
fi
