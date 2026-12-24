#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
# scripts/update.sh — staged update for a Lens install on release folders.
#
# A Lens box installs signed CI releases and nothing else: no source checkout,
# no git, no Go or Node (docs/DEPLOYMENT.md). The Lens home is root's
# (root-trusted, F-127 redesign, scripts/lib/layout2.sh) and root reaches the
# service's files only by running a process as the service.
#
# The run has two halves. The first (the current release's copy of this
# script, or the one installed in /usr/local/lib/lens) finds the latest
# published release (or --tag), refuses an automatic downgrade, downloads and
# verifies the release against the cosign pin beside it (lib/release.sh), and
# stages it as a new, sealed releases/<tag>, whose scripts and unit the
# verified binary writes itself (lens extract-deploy). It then re-executes the
# staged release's own copy (LENS_UPDATE_STAGED=<tag>), which switches current
# to it, installs its unit, CLI and /usr/local/lib/lens, restarts and
# health-checks, and on failure switches back. Rollback is a switch between
# release folders. Once healthy it prunes older releases and purges retired
# trees older than 14 days.
#
# A box last updated by a release that still kept a root-only clone
# (/opt/lens-src) needs one update: its update.sh stages this release from the
# clone and re-executes the staged copy, --repo and all, which finishes
# without the clone. Nothing reads /opt/lens-src after that.
#
# A box still on the old layout (the home the service's, `chown -R lens:lens
# /opt/lens`) is refused before any step, with the migration procedure (lens
# migrate-layout). That is all such a box's first update reaches: its old
# update.sh fetches this one into its clone and re-executes it, and this
# copy stops at the refusal below.

set -euo pipefail
# Every root step starts from umask 022, whatever the caller's shell had:
# under 0002 the directories and files it creates would be group-writable
# (and so not root-trusted), under 077 the service could not read them.
umask 022

# The source checkout boxes had before releases were binary-only. Never read:
# named only to say it can be deleted, and to purge what was retired beside it.
OLD_SRC_DIR="${LENS_SRC_DIR:-/opt/lens-src}"
APP_DIR="${APP_DIR:-${LENS_APP_DIR:-/opt/lens}}"
# The service account: APP_USER, else LENS_APP_USER (the name the operator
# CLI uses and carries across sudo), else lens.
APP_USER="${APP_USER:-${LENS_APP_USER:-lens}}"
# shellcheck disable=SC2034  # read by lens_l2_activate (lib/layout2.sh)
CLI_TARGET="${LENS_CLI_TARGET:-/usr/local/bin/lens}"
# Host locations. The overrides exist for internal/deploytest, which runs
# this script end to end against a scratch tree with stub tools.
STATE_DIR="${LENS_STATE_DIR:-/var/lib/lens}"
# shellcheck disable=SC2034  # read by lens_l2_activate (lib/layout2.sh)
MOTD_FILE="${LENS_MOTD_FILE:-/etc/motd}"
CADDYFILE="${LENS_CADDYFILE:-/etc/caddy/Caddyfile}"
ORIG_ARGS=("$@")
FROM_SOURCE="${LENS_FROM_SOURCE:-0}"
REBUILD="${LENS_UPDATE_NO_PULL:-0}" # lens rebuild: the current release again
RELEASE_TAG="${LENS_UPDATE_TAG:-${LENS_RELEASE_TAG:-}}"
EXPLICIT_TAG=0
[[ -n "$RELEASE_TAG" ]] && EXPLICIT_TAG=1
ALLOW_DOWNGRADE="${LENS_ALLOW_DOWNGRADE:-0}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --yes|-y) export LENS_UPDATE_YES=1; shift ;;
    --from-source) FROM_SOURCE=1; shift ;; # refused below, with the reason
    --artifact) FROM_SOURCE=0; shift ;; # the only way now; kept for scripts that pass it
    --allow-downgrade) ALLOW_DOWNGRADE=1; export LENS_ALLOW_DOWNGRADE=1; shift ;;
    --tag)
      [[ $# -ge 2 && -n "${2:-}" ]] || { echo "--tag requires a release tag (vYYYY.MM.DD.N)" >&2; exit 2; }
      RELEASE_TAG="$2"; EXPLICIT_TAG=1; export LENS_UPDATE_TAG="$2"; shift 2 ;;
    --tag=*)
      RELEASE_TAG="${1#--tag=}"; EXPLICIT_TAG=1; export LENS_UPDATE_TAG="$RELEASE_TAG"; shift ;;
    --repo)
      # What an update.sh from before binary-only releases passes: its clone.
      [[ $# -ge 2 && -n "${2:-}" ]] || { echo "--repo requires a path" >&2; exit 2; }
      OLD_SRC_DIR="$2"; shift 2 ;;
    --help|-h) echo 'Usage: lens update [--yes] [--tag vYYYY.MM.DD.N] [--allow-downgrade] (or lens rebuild, to deploy the current release again)'; exit 0 ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done
set -- "${ORIG_ARGS[@]}"
# The libraries beside this script: a release folder's, /usr/local/lib/lens's
# (or, on an old-layout box that fetched this release, its clone's, which only
# reaches the refusal).
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/deploy.sh
. "$SCRIPT_DIR/lib/deploy.sh"
# shellcheck source=lib/release.sh
. "$SCRIPT_DIR/lib/release.sh"
# shellcheck source=lib/layout2.sh
. "$SCRIPT_DIR/lib/layout2.sh"
# One spelling for root's own paths: no trailing slash (lens_clean_dir).
OLD_SRC_DIR="$(lens_clean_dir "$OLD_SRC_DIR")"
APP_DIR="$(lens_clean_dir "$APP_DIR")"

if [[ -t 1 && "${TERM:-}" != "dumb" ]]; then
  c_reset=$'\033[0m' c_dim=$'\033[2m' c_red=$'\033[0;31m'
  c_green=$'\033[0;32m' c_yellow=$'\033[0;33m' c_cyan=$'\033[0;36m' c_bold=$'\033[1m'
else
  c_reset='' c_dim='' c_red='' c_green='' c_yellow='' c_cyan='' c_bold=''
fi
say()  { printf '%s\n' "$*"; }
step() { printf '\n%s▸ %s%s\n' "$c_bold" "$*" "$c_reset"; }
ok()   { printf '%s✓ %s%s\n' "$c_green" "$*" "$c_reset"; }
warn() { printf '%s! %s%s\n' "$c_yellow" "$*" "$c_reset" >&2; }
die()  { printf '%s✗ %s%s\n' "$c_red" "$*" "$c_reset" >&2; exit 1; }

[[ $EUID -eq 0 || "${LENS_UPDATE_TEST_NONROOT:-0}" == 1 ]] || die "run as root: sudo lens update"
[[ -d "$APP_DIR" ]] || die "no existing install at $APP_DIR"
lens_lock "$@"
# After the lock, which runs $0 again (a relative one still resolves). An
# older update.sh starts this from inside its clone, which can be deleted now.
cd /

# A box lens migrate-layout is part way through is finished by --resume
# alone: an update could prune or replace the release its journal names.
if lens_migration_pending "$APP_DIR"; then
  lens_migration_refusal "$APP_DIR" >&2
  die "not updating a box lens migrate-layout is part way through"
fi
# The layout (F-127 redesign): $APP_DIR must be root's (root-trusted) with
# release folders. bash answers first (no verified binary yet); the staged
# release's binary confirms it below.
NEW_LAYOUT=0
layout_rc=0
lens_layout2_home "$APP_DIR" || layout_rc=$?
case "$layout_rc" in
  0) NEW_LAYOUT=1 ;;
  1) ;;
  *) die "stopping before anything changes" ;;
esac
# An old-layout box (the home is the service's) is moved to the new layout
# once, out of band, by lens migrate-layout: this release updates only
# release folders. Before every other step, the up-to-date check included,
# so an old box never runs a binary from its home as root here.
if [[ "$NEW_LAYOUT" != 1 ]]; then
  lens_migrate_procedure >&2
  die "$APP_DIR is on the old layout; nothing changed. Migrate it as above."
fi
# Set only by this script (or the update.sh of the release before), when the
# running copy hands the install to the copy in the release it just staged.
STAGED_ID="${LENS_UPDATE_STAGED:-}"
if [[ "$FROM_SOURCE" == 1 || "$STAGED_ID" == src-* ]]; then
  die "Lens installs signed CI releases only: a box has no source checkout and builds nothing, so --from-source is gone. Merge to main, let CI publish the release, then run: lens update (or lens update --tag vYYYY.MM.DD.N). Live install untouched"
fi
# The current release's binary, root's: every directory to it passed the
# root-trusted check, and so must the file itself.
CUR_BIN="$(lens_l2_current_bin "$APP_DIR")" \
  || die "$APP_DIR/current/bin/lens is not root-trusted; stopping before anything changes"

# deployed_is TAG: the live install already runs TAG whole, so there is
# nothing to update: current is releases/TAG, bin goes through it,
# .deployed-revision names its commit, and /usr/local/lib/lens holds its
# scripts. Anything short of that (a current an operator pointed back by hand,
# a bin link or a script folder that went missing) is repaired by the update.
deployed_is() {
  local rev
  [[ "$(lens_l2_target "$APP_DIR" current)" == "$1" ]] || return 1
  [[ "$(readlink -- "$APP_DIR/bin" 2>/dev/null)" == current/bin ]] || return 1
  rev="$(lens_l2_revision "$APP_DIR" "$1" 2>/dev/null)" && [[ -n "$rev" ]] || return 1
  [[ "$(cat "$APP_DIR/.deployed-revision" 2>/dev/null || true)" == "$rev" ]] || return 1
  lens_l2_lib_matches "$APP_DIR" "$1"
}

if [[ -z "$STAGED_ID" ]]; then # the staged release's copy skips it
  step "1/4  Finding the release"
  cur_id="$(lens_l2_target "$APP_DIR" current)"
  if [[ "$REBUILD" == 1 ]]; then
    # lens rebuild deploys the current release again, from its signed files.
    lens_release_valid_tag "$cur_id" \
      || die "the current release (${cur_id:-none}) was built on this box, which Lens no longer does; run: lens update"
    [[ -z "$RELEASE_TAG" || "$RELEASE_TAG" == "$cur_id" ]] \
      || die "lens rebuild deploys the current release ($cur_id) again; for $RELEASE_TAG run: lens update --tag $RELEASE_TAG"
    RELEASE_TAG="$cur_id"
    ok "deploying the current release $RELEASE_TAG again"
  else
    if [[ -z "$RELEASE_TAG" ]]; then
      RELEASE_TAG="$(lens_release_latest_tag)" || die "could not determine the latest published release from GitHub; live install untouched"
    fi
    lens_release_valid_tag "$RELEASE_TAG" || die "invalid release tag: $RELEASE_TAG; live install untouched"
    # What the box runs: the current release's tag, or, for one built here
    # before releases were binary-only, the version its binary reports.
    cur_version="$cur_id"
    lens_release_valid_tag "$cur_id" || cur_version="$("$CUR_BIN" --version 2>/dev/null | awk '{print $2}' || true)"
    if [[ "$EXPLICIT_TAG" == 1 || "$ALLOW_DOWNGRADE" == 1 ]]; then
      if lens_release_older "$RELEASE_TAG" "$cur_version"; then warn "going back from ${cur_version#v} to older release $RELEASE_TAG"; fi
    else
      lens_release_refuse_downgrade "$RELEASE_TAG" "$cur_version" || die "live install untouched"
    fi
    if deployed_is "$RELEASE_TAG"; then
      ok "already on $RELEASE_TAG — nothing to update"
      exit 0
    fi
    say "  ${c_dim}current:${c_reset} ${cur_id:-none}"
    say "  ${c_dim}release:${c_reset} $RELEASE_TAG  ${c_dim}https://github.com/${LENS_RELEASE_REPO}/releases/tag/${RELEASE_TAG}${c_reset}"
    if [[ "${LENS_UPDATE_YES:-0}" != "1" ]]; then
      printf '%s?%s Deploy signed release %s%s%s? %s(y/N)%s ' \
        "$c_cyan" "$c_reset" "$c_bold" "$RELEASE_TAG" "$c_reset" "$c_dim" "$c_reset"
      answer=""
      read -r answer || true
      case "${answer,,}" in y|yes) ;; *) warn "cancelled"; exit 1 ;; esac
    fi
  fi
fi

# ── 1b. unified-auth key ─────────────────────────────────────────────────
# Lens verifies the elcano_auth cookie with the auth service's PUBLIC key
# (AUTH_SIGNING_PUBKEY). Without it every request bounces to auth in a
# redirect loop, so make sure it is set before restarting. .env is root's:
# read it with the verified binary BIN, and write it the one way root writes
# configuration (lens env set: a temp file in $APP_DIR, root:lens 0640,
# renamed into place).
ensure_auth_pubkey_root() {
  local bin="$1" found="" f v pubkey_in
  for f in "$APP_DIR/.env.shared" "$APP_DIR/.env"; do
    [[ -f "$f" ]] || continue
    v="$(lens_env_value "$bin" "$f" AUTH_SIGNING_PUBKEY)"
    [[ -n "$v" ]] && found="$v"
  done
  [[ -n "$found" ]] && return 0
  warn "AUTH_SIGNING_PUBKEY is not set: Lens can't verify the elcano_auth"
  warn "cookie, so every request will redirect to auth in a loop until it is."
  if [[ -t 0 ]]; then
    printf '%s?%s Paste it now (run `auth pubkey` on the auth host; blank to skip): ' "$c_cyan" "$c_reset"
    read -r pubkey_in
    if [[ -n "$pubkey_in" ]]; then
      AUTH_SIGNING_PUBKEY="$pubkey_in" LENS_APP_USER="$APP_USER" "$bin" env set "$APP_DIR/.env" AUTH_SIGNING_PUBKEY \
        || die "could not write AUTH_SIGNING_PUBKEY to $APP_DIR/.env; live install untouched"
      ok "AUTH_SIGNING_PUBKEY written to $APP_DIR/.env"
    else
      warn "skipped; set it later with: lens env edit   (then: lens restart)"
    fi
  else
    warn "non-interactive; set it with: lens env edit   (then: lens restart)"
  fi
}

# ── 1c. Caddy's global options ───────────────────────────────────────────
# Bootstrap writes `admin off` and `servers { protocols h1 h2 }` into the
# Caddyfile's global block (lens_caddy_ensure_global). A box bootstrapped
# before either existed kept Caddy's unauthenticated admin API on
# localhost:2019 (and HTTP/3) through every update, so each update applies
# the same idempotent helper: an existing `admin` option is kept, and the
# file changes only when something is missing. Caddy has no admin API to
# `caddy reload` through, so a changed file takes effect by restart: only
# then, and only for a Caddy that is running (one someone stopped stays
# stopped and reads the file when it next starts). Nothing has been stopped
# yet and this fails closed, with the live install untouched:
#   - the helper edits a copy beside the Caddyfile, and only a copy Caddy
#     validates is renamed over it, so the live file is never unvalidated;
#   - from that rename until Caddy is seen running on the new file, an exit
#     trap puts the previous file back, so an update killed in between
#     (Ctrl-C, SIGTERM, a dropped SSH session) leaves a change the retry
#     sees, validates and restarts for, not identical bytes it skips;
#   - a checksum or a Caddy state systemctl cannot give is an error, never
#     "unchanged" or "stopped".
# SIGKILL or power loss in that window still needs a manual look, as for
# the rest of the update. Skippable with LENS_UPDATE_SKIP_CADDY=1.
#
# caddy_active_state prints Caddy's ActiveState (active, inactive, failed,
# ...) and fails when systemctl cannot say.
caddy_active_state() {
  local state
  state="$(systemctl show -p ActiveState --value caddy.service)" && [[ -n "$state" ]] || return 1
  printf '%s\n' "$state"
}
# caddy_restart restarts Caddy and checks it is still running a few seconds
# later: Caddy tells systemd it is ready before its config has finished
# loading (2.11.9 logs "Started Caddy." after a bind error and then exits),
# so the exit status of `systemctl restart` alone does not show it serves.
# LENS_CADDY_SETTLE_SECONDS (3 by default) is how long it must stay up;
# internal/deploytest sets 0.
caddy_restart() {
  local _i
  systemctl restart caddy.service || return
  for (( _i = 0; _i < ${LENS_CADDY_SETTLE_SECONDS:-3}; _i++ )); do
    sleep 1
    [[ "$(caddy_active_state)" == active ]] || return 1
  done
  [[ "$(caddy_active_state)" == active ]]
}
# State for the restore below and its exit trap: the saved previous file,
# the edited copy not yet renamed in, whether the live file was replaced,
# and whether Caddy was running before it was.
CADDY_SAVED="" CADDY_CANDIDATE="" CADDY_SWAPPED=0 CADDY_WAS_RUNNING=0
# caddy_relabel gives the Caddyfile its SELinux label: a file renamed in
# from a temp copy keeps the copy's, which Caddy may be refused. Without
# SELinux, restorecon succeeds doing nothing, so a failure is real.
caddy_relabel() {
  command -v restorecon >/dev/null 2>&1 || return 0
  restorecon -- "$CADDYFILE"
}
# caddy_restore puts the saved previous Caddyfile back if the live one was
# replaced; a no-op otherwise, so the trap and an explicit call never both
# move it. It fails, saying what is left to do, when either step fails.
caddy_restore() {
  [[ "$CADDY_SWAPPED" == 1 ]] || return 0
  CADDY_SWAPPED=0
  if ! mv -f -- "$CADDY_SAVED" "$CADDYFILE"; then
    warn "could not put $CADDYFILE back; its previous version is $CADDY_SAVED"
    CADDY_SAVED=""
    return 1
  fi
  CADDY_SAVED=""
  if ! caddy_relabel; then
    warn "the previous $CADDYFILE is back, but its SELinux label could not be restored; run: restorecon -v $CADDYFILE"
    return 1
  fi
}
# caddy_on_exit (the step's exit trap) puts the previous file back when the
# update ends between the swap and a Caddy seen running on the new file.
# Caddy may already have been restarted onto the new file and failed (a
# signal can land inside caddy_restart's settle loop, before the failure
# path runs), so a Caddy that was running before the update is restarted
# on the restored file rather than left down.
caddy_on_exit() {
  if [[ "$CADDY_SWAPPED" == 1 ]]; then
    caddy_restore && warn "update stopped before Caddy was seen running on the new $CADDYFILE — put the previous file back"
    if [[ "$CADDY_WAS_RUNNING" == 1 ]]; then
      if caddy_restart; then
        warn "restarted Caddy on the previous $CADDYFILE"
      else
        warn "Caddy did not come back on the previous $CADDYFILE — journalctl -u caddy, then: systemctl restart caddy"
      fi
    fi
  fi
  rm -f -- ${CADDY_CANDIDATE:+"$CADDY_CANDIDATE"} ${CADDY_SAVED:+"$CADDY_SAVED"}
}
# caddy_done ends the step: removes the copies and drops the traps.
caddy_done() {
  rm -f -- ${CADDY_CANDIDATE:+"$CADDY_CANDIDATE"} ${CADDY_SAVED:+"$CADDY_SAVED"}
  CADDY_SAVED="" CADDY_CANDIDATE="" CADDY_SWAPPED=0 CADDY_WAS_RUNNING=0
  trap - EXIT HUP INT TERM
}
ensure_caddy_global() {
  [[ "${LENS_UPDATE_SKIP_CADDY:-0}" == "1" ]] && return 0
  if [[ ! -e "$CADDYFILE" && ! -L "$CADDYFILE" ]] || ! command -v caddy >/dev/null 2>&1; then
    return 0
  fi
  if [[ -L "$CADDYFILE" || ! -f "$CADDYFILE" ]]; then
    warn "$CADDYFILE is not a regular file — left alone; lens doctor shows what its global block needs"
    return 0
  fi
  # The staged release's own helper.
  # shellcheck source=lib/caddy-site.sh
  . "$CADDY_SITE_LIB"
  local dir rc=0 out line before after state running
  local skip="(LENS_UPDATE_SKIP_CADDY=1 skips this step)"
  # The exit trap from here on; a signal exits through it too.
  trap caddy_on_exit EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
  # Beside the Caddyfile: the same directory resolves its relative imports
  # when Caddy validates the copy, the same filesystem makes each swap one
  # rename, and no Caddyfile import glob matches the dot-names.
  dir="$(dirname -- "$CADDYFILE")"
  CADDY_SAVED="$(mktemp "$dir/.Caddyfile.lens-update.XXXXXX")" &&
    CADDY_CANDIDATE="$(mktemp "$dir/.Caddyfile.lens-update.XXXXXX")" &&
    cp -p -- "$CADDYFILE" "$CADDY_SAVED" && cp -p -- "$CADDYFILE" "$CADDY_CANDIDATE" ||
    die "could not copy $CADDYFILE to edit it — live install untouched $skip"
  lens_caddy_ensure_global "$CADDY_CANDIDATE" || rc=$?
  if [[ $rc != 0 && $rc != 3 ]]; then
    die "could not update the global options block of $CADDYFILE; it is unchanged — live install untouched $skip"
  fi
  if [[ $rc == 3 ]]; then
    warn "$CADDYFILE has a hand-written global 'servers' option without 'protocols'; add 'protocols h1 h2' to it so Caddy stops advertising HTTP/3"
  fi
  # sha256sum (coreutils), not cmp: a box without diffutils would read every
  # run as a change and restart Caddy on each update.
  before="$(sha256sum < "$CADDY_SAVED")" && after="$(sha256sum < "$CADDY_CANDIDATE")" &&
    [[ -n "$before" && -n "$after" ]] ||
    die "could not compare $CADDYFILE with its edited copy (sha256sum); it is unchanged — live install untouched $skip"
  if [[ "$before" == "$after" ]]; then
    caddy_done
    return 0
  fi
  if ! out="$(caddy validate --config "$CADDY_CANDIDATE" --adapter caddyfile 2>&1)"; then
    # Caddy's reason: an "Error:" line, or (2.11) a JSON log line at level
    # error; it names the copy, so name the Caddyfile instead.
    while IFS= read -r line; do
      line="${line//"$CADDY_CANDIDATE"/"$CADDYFILE"}"
      printf '    %s\n' "$(sed -E 's/^.*"msg":"([^"]*)".*$/\1/' <<<"$line")" >&2
    done < <(grep -m 3 -E '^Error|"level":"error"' <<<"$out" || true)
    die "$CADDYFILE does not validate with Caddy's global options added; it is unchanged and Caddy was not restarted — live install untouched. Fix it (caddy validate --adapter caddyfile --config $CADDYFILE), or skip this step with LENS_UPDATE_SKIP_CADDY=1"
  fi
  # Whether to restart, asked before the file changes: "could not ask" (no
  # answer from systemd, whose bus can drop during a dnf upgrade) is not
  # "stopped", which would skip the restart now and on every later update.
  state="$(caddy_active_state)" ||
    die "could not tell whether Caddy is running (systemctl show caddy.service failed); $CADDYFILE is unchanged — live install untouched $skip"
  case "$state" in
    active|activating|reloading) running=1 ;;
    inactive|failed) running=0 ;;
    *) die "could not tell whether Caddy is running (it is $state); $CADDYFILE is unchanged — live install untouched $skip" ;;
  esac
  CADDY_WAS_RUNNING=$running
  CADDY_SWAPPED=1
  mv -f -- "$CADDY_CANDIDATE" "$CADDYFILE" || die "could not replace $CADDYFILE — live install untouched $skip"
  CADDY_CANDIDATE=""
  # Before Caddy (now or at its next start) reads it.
  if ! caddy_relabel; then
    caddy_restore || die "could not restore the SELinux label of the updated $CADDYFILE, nor put the previous file back cleanly (see above); Caddy was not restarted — live install untouched $skip"
    die "could not restore the SELinux label of the updated $CADDYFILE (restorecon); the previous file is back and Caddy was not restarted — live install untouched $skip"
  fi
  if [[ $running == 0 ]]; then
    caddy_done
    ok "Caddy: admin API off and HTTP/1.1 + HTTP/2 only in $CADDYFILE's global block (Caddy is $state; applied when it starts)"
    return 0
  fi
  if ! caddy_restart; then
    caddy_restore || die "Caddy did not restart on the updated $CADDYFILE, and the previous file could not be put back cleanly (see above) — journalctl -u caddy; live install untouched $skip"
    caddy_restart || warn "Caddy did not come back on the previous $CADDYFILE either — journalctl -u caddy"
    die "Caddy did not restart on the updated $CADDYFILE; the previous file is back (journalctl -u caddy) — live install untouched $skip"
  fi
  caddy_done
  ok "Caddy: admin API off and HTTP/1.1 + HTTP/2 only in $CADDYFILE's global block; Caddy restarted"
}

# ── 2. staging ───────────────────────────────────────────────────────────
if [[ -z "$STAGED_ID" ]]; then
  step "2/4  Staging release"
  lens_l2_sweep "$APP_DIR"
  [[ -d "$APP_DIR/releases" && ! -L "$APP_DIR/releases" ]] || die "$APP_DIR/releases is missing"
  # Root-only work space inside releases/ (0700) for the signed download;
  # never a path the service can reach.
  WORK="$(mktemp -d "$APP_DIR/releases/.build-XXXXXX")"
  trap 'rm -rf "$WORK"' EXIT
  gone=""
  [[ "$REBUILD" != 1 ]] || gone=" (GitHub keeps the 20 newest releases; if $RELEASE_TAG is no longer there, run: lens update)"
  staged_bin="$(lens_release_fetch "$RELEASE_TAG" "$WORK/release" "$LENS_COSIGN_CACHE")" \
    || die "signed release verification failed for $RELEASE_TAG$gone; live install untouched"
  after_sha="$(lens_release_commit "$WORK/release")" || die "release.json for $RELEASE_TAG names no commit; live install untouched"
  # Both must hold: the binary exits 0 and names the signed commit.
  built="$("$staged_bin" --version 2>/dev/null)" || die "staged bin/lens --version failed (printed: ${built:-nothing}); live install untouched"
  [[ "$built" == *"$after_sha"* ]] || die "staged bin/lens does not report ${after_sha:0:12} (got: ${built:-nothing}); live install untouched"
  lens_l2_stage "$staged_bin" "$APP_DIR" "$RELEASE_TAG" "$after_sha" \
    || die "could not stage releases/$RELEASE_TAG (see above); live install untouched"
  rm -rf "$WORK"
  trap - EXIT
  ok "verified and staged releases/$RELEASE_TAG: $built"
  # The rest runs from the staged release's own, sealed copy.
  exec env LENS_UPDATE_STAGED="$RELEASE_TAG" \
    LENS_UPDATE_BASE_SHA="$(lens_l2_revision "$APP_DIR" "$(lens_l2_target "$APP_DIR" current)" 2>/dev/null || true)" \
    bash "$APP_DIR/releases/$RELEASE_TAG/scripts/update.sh"
fi
# ── 3. the staged release's own copy: switch, start, health ──────────────
lens_l2_valid_id "$STAGED_ID" || die "not a release id: $STAGED_ID"
REL="$APP_DIR/releases/$STAGED_ID"
[[ "$SCRIPT_DIR" -ef "$REL/scripts" ]] || die "the install half must run from $REL/scripts"
NEW_BIN="$REL/bin/lens"
lens_l2_verify "$CUR_BIN" "$APP_DIR" "$STAGED_ID" || die "releases/$STAGED_ID does not verify; live install untouched"
"$NEW_BIN" internal check-trusted "$APP_DIR" \
  || die "the layout checks disagree about $APP_DIR (releases/$STAGED_ID does not trust it); live install untouched"
after_sha="$(lens_l2_revision "$APP_DIR" "$STAGED_ID")"
before_sha="${LENS_UPDATE_BASE_SHA:-$after_sha}"
# shellcheck disable=SC2034  # read by lens_l2_activate (lib/layout2.sh)
L2_UNIT="${LENS_L2_UNIT_DIR:-/usr/local/lib/systemd/system}/lens.service"
ensure_auth_pubkey_root "$NEW_BIN"
CADDY_SITE_LIB="$SCRIPT_DIR/lib/caddy-site.sh"
ensure_caddy_global
# Podman steps run after staging, as the service, through the runner,
# once the service's folders exist: its HOME is root's, so podman could
# not make .local, .config or .cache itself.
"$NEW_BIN" internal service-dirs --app-dir "$APP_DIR" --user "$APP_USER" \
  || die "could not make the service's folders; live install untouched"
if [[ "${LENS_UPDATE_SKIP_DEEP:-0}" != "1" ]]; then lens_l2_podman "$NEW_BIN" "$APP_DIR" "$APP_USER"; fi

step "3/4  Switching + restarting + health check"
# lens_l2_activate (scripts/lib/layout2.sh) holds the order: preflight,
# then stop and the access database step (as the service), switch, start,
# health check, and on any failure a switch back to the release that was
# current, verified first.
[[ -n "$(lens_l2_target "$APP_DIR" current)" ]] || die "$APP_DIR/current does not name a release; live install untouched"
lens_l2_activate "$CUR_BIN" "$APP_DIR" "$STAGED_ID" deploy \
  "$NEW_BIN" internal migrate-access-db --app-dir "$APP_DIR" --state-dir "$STATE_DIR" --user "$APP_USER" \
  || die "update to releases/$STAGED_ID failed (see above)"
ok "lens /health → 200 on releases/$STAGED_ID"

step "4/4  Pruning older releases and retired trees"
lens_l2_prune "$NEW_BIN" "$APP_DIR" || warn "could not prune every older release"
# Trees retired into the root-only .lens-retired folders (the legacy home
# and data, an old source checkout, releases that no longer verified) are kept 14
# days for a look, then deleted by descriptor (R2's exception (b)).
"$NEW_BIN" internal purge-retired --app-dir "$APP_DIR" --state-dir "$STATE_DIR" --src-dir "$OLD_SRC_DIR" \
  || warn "could not purge every retired tree (see above); the next update tries again"

say
printf '%s═══════════════════════════════════════════════%s\n' "$c_green" "$c_reset"
printf '%s ✓ Updated %s → %s%s\n' "$c_bold" "${before_sha:0:12}" "${after_sha:0:12}" "$c_reset"
printf '%s═══════════════════════════════════════════════%s\n' "$c_green" "$c_reset"
say
say "  Release:   ${c_dim}$APP_DIR/releases/$STAGED_ID${c_reset}"
if [[ -n "$(lens_l2_target "$APP_DIR" previous)" ]]; then
  say "  Previous:  ${c_dim}$APP_DIR/releases/$(lens_l2_target "$APP_DIR" previous) (lens rollback)${c_reset}"
fi
say "  Scripts:   ${c_dim}$(lens_l2_lib_dir)${c_reset}"
say "  Logs:      ${c_dim}lens logs${c_reset}"
say "  Diagnose:  ${c_dim}lens doctor${c_reset}"
if [[ -e "$OLD_SRC_DIR" || -L "$OLD_SRC_DIR" ]]; then
  say
  warn "$OLD_SRC_DIR is no longer used: Lens updates from signed releases alone. Delete it: sudo rm -rf $OLD_SRC_DIR"
fi
exit 0
