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

[[ $EUID -eq 0 ]] || die "run as root: sudo bash scripts/bootstrap.sh"
[[ -f "$SRC_DIR/go.mod" && -d "$SRC_DIR/cmd/lens" ]] || die "not a Lens checkout at $SRC_DIR"
lens_lock "$@"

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
PINNED_SRC_CHECKOUT=0
if [[ "$FROM_SOURCE" != "1" && -z "$RELEASE_TAG" && "$EXPLICIT_ARTIFACT" != "1" && -d "$SRC_DIR/.git" ]]; then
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
# The new layout (F-127 redesign): an installed $APP_DIR that is root's
# (root-trusted) stays root's; an empty one takes the old path. Nothing in it is handed to the service; root
# reaches the service's files only by running a process as the service. The
# verified binary confirms this first answer in step 3. Every other box keeps
# the old path.
NEW_LAYOUT=0
layout_rc=0
lens_layout2_home "$APP_DIR" || layout_rc=$?
case "$layout_rc" in
  0) NEW_LAYOUT=1 ;;
  1) ;;
  *) die "stopping before $APP_DIR changes" ;;
esac
mkdir -p "$APP_DIR"
if [[ "$NEW_LAYOUT" != 1 ]]; then chown -R "$APP_USER:$APP_USER" "$APP_DIR"; fi

# ── rootless podman for the deep-scrape container ───────────────────────
# System users get no subuid/subgid ranges, so rootless podman can't unpack
# multi-uid images ("potentially insufficient UIDs or GIDs available").
# Lingering keeps /run/user/<uid> (podman's runtime root) alive for the
# systemd services, and pre-pulling images means first use doesn't download
# gigabytes mid-job.
NEED_PODMAN=0
[[ "${LENS_BOOTSTRAP_SKIP_DEEP:-0}" == "1" ]] || NEED_PODMAN=1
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

if [[ ! -d "$INSTALL_SRC_DIR/.git" || "$PINNED_SRC_CHECKOUT" == "1" || "$FROM_SOURCE" == "1" ]]; then
  # Seed WITH /.git so `lens update` can git fetch/merge later, and so a
  # re-run from a pinned or source-mode checkout updates $INSTALL_SRC_DIR.
  # bin/ is rebuilt into APP_DIR below.
  [[ -d "$SRC_DIR/.git" ]] || die "bootstrap must run from a git checkout (no .git at $SRC_DIR)"
  mkdir -p "$INSTALL_SRC_DIR"
  if [[ "$(cd "$SRC_DIR" && pwd -P)" != "$(cd "$INSTALL_SRC_DIR" && pwd -P)" ]]; then
    # On the new layout the clone is root's and closed to group and other
    # write, as every tree root copies there is (LENS_LAYOUT2_MODES): root
    # runs scripts/update.sh and git from it, and rsync -a as root would
    # keep the owner of an operator's checkout.
    SEED_MODES=()
    if [[ "${NEW_LAYOUT:-0}" == 1 ]]; then SEED_MODES=(--chown=root:root "${LENS_LAYOUT2_MODES[@]}"); fi
    rsync -a --delete "${SEED_MODES[@]}" "${LENS_STATE_EXCLUDES[@]}" "$SRC_DIR/" "$INSTALL_SRC_DIR/"
    # .git is needed for subsequent updates, but local instance data is not.
    rsync -a --delete "${SEED_MODES[@]}" "$SRC_DIR/.git/" "$INSTALL_SRC_DIR/.git/"
  fi
fi

step "3/7  Building bin/lens"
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
# The verified binary confirms step 2's answer about the layout; a release
# that predates the check reads as the old layout, so it is refused on a new
# one.
built_new=0
if lens_new_layout "$PRIV_DIR/lens" "$APP_DIR"; then built_new=1; fi
[[ "$built_new" == "$NEW_LAYOUT" ]] \
  || die "the layout checks disagree about $APP_DIR (bash: $NEW_LAYOUT, binary: $built_new)"
# The new layout's unit has no StateDirectory=.
UNIT_SRC=lens.service
if [[ "$NEW_LAYOUT" == 1 ]]; then UNIT_SRC=lens-layout2.service; fi
[[ -f "$PRIV_DIR/tree/deploy/$UNIT_SRC" ]] || die "this release has no deploy/$UNIT_SRC for this layout"
# On the new layout the home stays root's and closed (root-trusted): rsync -a
# would carry the clone's owner (an operator's, after a --from-source run from
# their own checkout) and group-write bits into it, so the sync makes every
# file it writes or keeps root's and drops group and other write. It also
# leaves bin/ alone (a clone that holds one, from a build in it, does not
# replace it): the release stays installed at every moment, since a home
# without bin/lens is not a new-layout home to the next run's layout check.
SYNC_OPTS=()
if [[ "$NEW_LAYOUT" == 1 ]]; then SYNC_OPTS=(--chown=root:root "${LENS_LAYOUT2_MODES[@]}" --exclude=/bin); fi
rsync -a --delete "${SYNC_OPTS[@]}" "${LENS_STATE_EXCLUDES[@]}" \
  "$INSTALL_SRC_DIR/" "$APP_DIR/"
if [[ "$NEW_LAYOUT" != 1 ]]; then
  chown -R "$APP_USER:$APP_USER" "$APP_DIR"
else
  # rsync -a gives $APP_DIR the clone's own mode (root-only 0700 when the
  # clone is), and the service must still enter its working directory.
  chmod 0755 "$APP_DIR"
fi
# bin/ is root:root (the service only executes it).
if [[ "$NEW_LAYOUT" == 1 ]]; then
  # The home is root's, so nobody else can plant anything at bin/: the new
  # binary is written beside the old one and renamed over it, and bin/lens
  # is never missing, even when bootstrap is stopped part way.
  install -d -o root -g root -m 0755 "$APP_DIR/bin"
  install -o root -g root -m 0755 "$PRIV_DIR/lens" "$APP_DIR/bin/.lens.new"
  mv -fT "$APP_DIR/bin/.lens.new" "$APP_DIR/bin/lens" || die "could not install $APP_DIR/bin/lens"
else
  # The home is the service user's: bin/ is assembled in the root-only
  # directory and renamed into place, and a rename onto anything the
  # service user planted at that name fails instead of writing through it.
  install -d -o root -g root -m 0755 "$PRIV_DIR/bin"
  install -o root -g root -m 0755 "$PRIV_DIR/lens" "$PRIV_DIR/bin/lens"
  rm -rf "${APP_DIR:?}/bin"
  mv -T "$PRIV_DIR/bin" "$APP_DIR/bin" || die "could not install $APP_DIR/bin"
fi
if command -v restorecon >/dev/null 2>&1; then
  restorecon -RF "$APP_DIR/bin" || warn "restorecon failed for $APP_DIR/bin"
fi
LENS_BIN="$PRIV_DIR/lens"
ok "built: $("$LENS_BIN" --version 2>/dev/null || echo "$LENS_BIN")"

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
  # Root makes /var/lib/lens when missing (the unit no longer has systemd
  # make it) and runs the migration as the service, through the runner.
  "$LENS_BIN" internal migrate-access-db --app-dir "$APP_DIR" --state-dir /var/lib/lens --user "$APP_USER" \
    || die "could not prepare persistent Lens access database"
else
  "$LENS_BIN" migrate-access-db \
    --legacy "$APP_DIR/data/access.db" \
    --target /var/lib/lens/access.db \
    --env-file "$ENV_FILE" \
    --owner "$APP_USER" \
    || die "could not prepare persistent Lens access database"
fi

step "5/7  Installing systemd units + CLI"
# From the root-only build tree: $APP_DIR is service-owned, and a unit's
# directives run as root.
install -m 0644 "$PRIV_DIR/tree/deploy/$UNIT_SRC" /etc/systemd/system/lens.service
# The operator CLI is the binary itself, as a root-owned copy outside the
# service-owned tree (see lens_install_cli in scripts/lib/deploy.sh).
lens_install_cli "$LENS_BIN" "$CLI_TARGET" root:root
systemctl daemon-reload
ok "units + CLI installed"

step "6/7  Starting lens"
systemctl enable lens.service
systemctl restart lens.service
healthy=0
for _ in $(seq 1 15); do
  code=$(curl -s --connect-timeout 2 --max-time 3 -o /dev/null -w '%{http_code}' http://127.0.0.1:8808/health 2>/dev/null || echo 000)
  if [[ "$code" == "200" ]]; then healthy=1; break; fi
  sleep 1
done
if [[ "$healthy" == "1" ]]; then
  ok "health check /health → 200"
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
  sed "s/{{HOSTNAME}}/$HOSTNAME_FOR_TLS/g" "$PRIV_DIR/tree/deploy/lens.caddy" > "$tmp"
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
install -m 0644 "$PRIV_DIR/tree/deploy/motd" /etc/motd
printf '%s\n' "$deploy_sha" > "$APP_DIR/.deployed-revision"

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
