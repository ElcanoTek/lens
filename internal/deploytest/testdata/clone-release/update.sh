#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
# scripts/update.sh — staged update for a Lens install on release folders.
#
# The Lens home is root's (root-trusted, F-127 redesign, scripts/lib/layout2.sh)
# and root reaches the service's files only by running a process as the
# service. The run has two halves. The current release's copy of this script
# fetches and verifies the target in the root-only clone (--repo, never this
# script's own location) and stages it as a new, sealed releases/<id>; it
# then re-executes the staged release's own copy (LENS_UPDATE_STAGED=<id>),
# which switches current to it, installs its unit and CLI, restarts and
# health-checks, and on failure switches back. Nothing is rsynced into or out
# of the home and no snapshot of it is taken: rollback is a switch between
# release folders. Once healthy it prunes older releases and purges retired
# trees older than 14 days.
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

SRC_DIR="${SRC_DIR:-${LENS_SRC_DIR:-/opt/lens-src}}"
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
EXPLICIT_ARTIFACT=0
RELEASE_TAG="${LENS_UPDATE_TAG:-${LENS_RELEASE_TAG:-}}"
EXPLICIT_TAG=0
[[ -n "$RELEASE_TAG" ]] && EXPLICIT_TAG=1
ALLOW_DOWNGRADE="${LENS_ALLOW_DOWNGRADE:-0}"
while [[ $# -gt 0 ]]; do
  case "$1" in
    --yes|-y) export LENS_UPDATE_YES=1; shift ;;
    --from-source) FROM_SOURCE=1; EXPLICIT_ARTIFACT=0; export LENS_FROM_SOURCE=1; shift ;;
    --artifact) FROM_SOURCE=0; EXPLICIT_ARTIFACT=1; export LENS_FROM_SOURCE=0; shift ;;
    --allow-downgrade) ALLOW_DOWNGRADE=1; export LENS_ALLOW_DOWNGRADE=1; shift ;;
    --tag)
      [[ $# -ge 2 && -n "${2:-}" ]] || { echo "--tag requires a release tag (vYYYY.MM.DD.N)" >&2; exit 2; }
      RELEASE_TAG="$2"; EXPLICIT_TAG=1; export LENS_UPDATE_TAG="$2"; shift 2 ;;
    --tag=*)
      RELEASE_TAG="${1#--tag=}"; EXPLICIT_TAG=1; export LENS_UPDATE_TAG="$RELEASE_TAG"; shift ;;
    --repo)
      [[ $# -ge 2 && -n "${2:-}" ]] || { echo "--repo requires the source clone's path" >&2; exit 2; }
      SRC_DIR="$2"; shift 2 ;;
    --help|-h) echo 'Usage: lens update [--yes] [--tag vYYYY.MM.DD.N] [--allow-downgrade] [--from-source] (or lens rebuild [--from-source] to deploy the current checkout)'; exit 0 ;;
    *) echo "Unknown argument: $1" >&2; exit 2 ;;
  esac
done
set -- "${ORIG_ARGS[@]}"
# The libraries beside this script: a release folder's (or, on an old-layout
# box that fetched this release, the clone's, which only reaches the refusal).
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/deploy.sh
. "$SCRIPT_DIR/lib/deploy.sh"
# shellcheck source=lib/release.sh
. "$SCRIPT_DIR/lib/release.sh"
# shellcheck source=lib/layout2.sh
. "$SCRIPT_DIR/lib/layout2.sh"
# One spelling for root's own paths: no trailing slash (lens_clean_dir).
SRC_DIR="$(lens_clean_dir "$SRC_DIR")"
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
# deployed_is SHA [ID]: the live install already runs SHA, so there is
# nothing to update: .deployed-revision says so, current names a release
# built from SHA, and bin goes through it (a current an operator pointed back
# by hand, or a bin link that went missing, leaves .deployed-revision
# behind, and the update repairs them). Given ID (a signed release's tag),
# current must be releases/ID too: a source build of the same commit
# (releases/src-<sha12>-<utc>) is not the signed release, and the update
# switches to it.
deployed_is() {
  local cur
  [[ "$(cat "$APP_DIR/.deployed-revision" 2>/dev/null || true)" == "$1" ]] || return 1
  cur="$(lens_l2_target "$APP_DIR" current)"
  [[ -n "$cur" && "$(readlink -- "$APP_DIR/bin" 2>/dev/null)" == current/bin ]] || return 1
  [[ -z "${2:-}" || "$cur" == "$2" ]] || return 1
  [[ "$(lens_l2_revision "$APP_DIR" "$cur" 2>/dev/null)" == "$1" ]]
}

[[ -d "$SRC_DIR/.git" ]] || die "no source checkout at $SRC_DIR"
[[ -d "$APP_DIR" ]]      || die "no existing install at $APP_DIR"
lens_lock "$@"

# A box lens migrate-layout is part way through is finished by --resume
# alone: an update could prune or replace the release its journal names.
if lens_migration_pending "$APP_DIR"; then
  lens_migration_refusal "$APP_DIR" >&2
  die "not updating a box lens migrate-layout is part way through"
fi
# The layout (F-127 redesign): $APP_DIR must be root's (root-trusted) with
# release folders. bash answers first (no verified binary yet); the current
# release's binary checks the clone below.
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
# Set only by this script, when the current release's copy hands the
# install to the copy in the release it just staged.
STAGED_ID="${LENS_UPDATE_STAGED:-}"
# Every release must say it is layout 2 (R4): one published before the
# release folders is refused at its signed release.json.
export LENS_RELEASE_NEED_LAYOUT2=1
# The current release's binary, root's: every directory to it passed the
# root-trusted check, and so must the file itself.
CUR_BIN="$(lens_l2_current_bin "$APP_DIR")" \
  || die "$APP_DIR/current/bin/lens is not root-trusted; stopping before anything changes"
# Root runs git only in a clone nobody but root can write (R5).
if [[ -z "$STAGED_ID" ]]; then
  "$CUR_BIN" internal check-trusted-tree "$SRC_DIR" \
    || die "the source clone $SRC_DIR is not root-only (see above); stopping before anything changes"
fi

if [[ -z "$STAGED_ID" ]]; then # the fetch: the staged release's copy skips it
step "1/4  Fetching latest"
cd "$SRC_DIR"
git() { lens_git "$SRC_DIR" "$@"; }
before_sha="$(git rev-parse HEAD)"
[[ -z "$(git status --porcelain)" ]] || die "source checkout has local changes — commit or stash them first"
if [[ "${LENS_UPDATE_NO_PULL:-0}" == "1" ]]; then
  # lens rebuild rebuilds the current release's commit. The clone's HEAD is
  # whatever the last update left, which after a switch back or lens
  # rollback is the release that failed.
  cur_rev="$(lens_l2_revision "$APP_DIR" "$(lens_l2_target "$APP_DIR" current)")" && [[ "$cur_rev" =~ ^[0-9a-f]{40}$ ]] \
    || die "$APP_DIR/current has no REVISION to rebuild"
  git checkout --quiet --detach "$cur_rev" || die "the current release's commit ${cur_rev:0:12} is not in $SRC_DIR"
fi
# What the box runs is the current release's commit, not the clone's HEAD:
# a switch back or lens rollback leaves the clone on the release that was
# left. "Nothing to update" and the incoming commits are asked of the live
# commit (kept as the clone's HEAD when the clone lacks it).
live_rev="$(lens_l2_revision "$APP_DIR" "$(lens_l2_target "$APP_DIR" current)" 2>/dev/null || true)"
if [[ "$live_rev" =~ ^[0-9a-f]{40}$ ]] && git cat-file -e "$live_rev^{commit}" 2>/dev/null; then
  before_sha="$live_rev"
fi

if [[ "$FROM_SOURCE" != "1" ]]; then
  if [[ "${LENS_UPDATE_NO_PULL:-0}" == "1" ]]; then
    after_sha="$before_sha"
    if [[ -z "${RELEASE_TAG:-}" ]]; then
      # Empty means HEAD carries no release tag; a failure stops here
      # rather than reading as "no tag" and skipping the signed release.
      RELEASE_TAG="$(bash "$SRC_DIR/scripts/version.sh" --repo "$SRC_DIR" released-at HEAD)" || die "could not read HEAD's release tag in $SRC_DIR"
    fi
    if [[ -z "$RELEASE_TAG" ]]; then
      if [[ "$EXPLICIT_ARTIFACT" == "1" ]]; then
        die "HEAD (${after_sha:0:12}) has no release tag — pass --from-source or run: lens update"
      fi
      FROM_SOURCE=1
      export LENS_FROM_SOURCE=1
      ok "rebuild-only mode — HEAD (${after_sha:0:12}) has no release tag; building current checkout from source"
      say
    else
      tag_sha="$(git rev-parse --verify "refs/tags/${RELEASE_TAG}^{commit}" 2>/dev/null || true)"
      [[ "$tag_sha" == "$after_sha" ]] || die "tag $RELEASE_TAG (${tag_sha:0:12}) does not match HEAD (${after_sha:0:12})"
      lens_release_verify_manifest "$SRC_DIR" "$RELEASE_TAG" "$after_sha" "$LENS_COSIGN_CACHE" \
        || die "release manifest verification failed for $RELEASE_TAG (if this release was pruned on GitHub, run: lens rebuild --from-source) — live install untouched"
      ok "rebuild-only mode — skipping fetch, verifying signed release $RELEASE_TAG (${after_sha:0:12})"
      say
    fi
  else
    # A signed-release update: resolve the published release tag, fetch
    # tags, verify the signed manifest, and check out the tag.
    if [[ -z "$RELEASE_TAG" ]]; then
      RELEASE_TAG="$(lens_release_latest_tag)" || die "could not determine latest published release tag from GitHub"
    fi
    [[ "$RELEASE_TAG" =~ ^v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[1-9][0-9]*$ ]] || die "invalid release tag: $RELEASE_TAG"
    if [[ -x "$APP_DIR/bin/lens" ]]; then
      current_ver="$("$APP_DIR/bin/lens" --version 2>/dev/null | awk '{print $2}' || true)"
      if [[ -n "$current_ver" ]] && lens_release_older "$RELEASE_TAG" "$current_ver"; then
        if [[ "$EXPLICIT_TAG" != "1" && "$ALLOW_DOWNGRADE" != "1" ]]; then
          die "refusing automatic downgrade from $current_ver to older release $RELEASE_TAG (pass --tag $RELEASE_TAG or --allow-downgrade to roll back)"
        fi
        warn "rolling back from $current_ver to older release $RELEASE_TAG"
      fi
    fi
    git fetch --quiet --tags --force origin
    after_sha="$(git rev-parse --verify "refs/tags/${RELEASE_TAG}^{commit}" 2>/dev/null)" \
      || die "release tag $RELEASE_TAG not found in origin"
    deployed_sha="$(tr -d '[:space:]' < "$APP_DIR/.deployed-revision" 2>/dev/null || true)"
    if [[ -n "$deployed_sha" && "$deployed_sha" != "$after_sha" ]] && git merge-base --is-ancestor "$after_sha" "$deployed_sha" 2>/dev/null; then
      if [[ "$EXPLICIT_TAG" != "1" && "$ALLOW_DOWNGRADE" != "1" ]]; then
        die "refusing automatic downgrade from deployed commit ${deployed_sha:0:12} to ancestor release $RELEASE_TAG (${after_sha:0:12}) (pass --tag $RELEASE_TAG or --allow-downgrade to roll back)"
      fi
      warn "rolling back from deployed commit ${deployed_sha:0:12} to ancestor release $RELEASE_TAG (${after_sha:0:12})"
    fi

    if [[ "$before_sha" == "$after_sha" ]] && deployed_is "$after_sha" "$RELEASE_TAG"; then
      ok "already on $RELEASE_TAG (${after_sha:0:12}) — nothing to update"; exit 0
    fi
    if [[ "$before_sha" != "$after_sha" ]]; then
      say; printf '%s  incoming commits (%s):%s\n' "$c_dim" "$RELEASE_TAG" "$c_reset"
      git --no-pager log --no-ext-diff --no-textconv --oneline --no-decorate "${before_sha}..${after_sha}" | sed 's/^/    /' || true; say
    fi

    if [[ "${LENS_UPDATE_YES:-0}" != "1" ]]; then
      count="$(git rev-list --count "${before_sha}..${after_sha}" 2>/dev/null || echo 1)"
      printf '%s?%s Deploy signed release %s%s%s (%s%d%s commits — %s..%s)? %s(y/N)%s ' \
        "$c_cyan" "$c_reset" "$c_bold" "$RELEASE_TAG" "$c_reset" "$c_bold" "$count" "$c_reset" \
        "${before_sha:0:12}" "${after_sha:0:12}" "$c_dim" "$c_reset"
      read -r answer
      case "${answer,,}" in y|yes) ;; *) warn "cancelled"; exit 1 ;; esac
    fi

    lens_release_verify_manifest "$SRC_DIR" "$RELEASE_TAG" "$after_sha" "$LENS_COSIGN_CACHE" \
      || die "release manifest verification failed for $RELEASE_TAG — live install untouched"

    git checkout --quiet --detach "refs/tags/$RELEASE_TAG"
    ok "checked out verified release $RELEASE_TAG (${after_sha:0:12})"
    # The staged release's own copy of this script takes over after staging.
  fi
elif [[ "${LENS_UPDATE_NO_PULL:-0}" == "1" ]]; then
  after_sha="$before_sha"
  ok "rebuild-only mode — skipping fetch, building ${after_sha:0:12}"
  say
else
  git fetch --quiet --tags --force origin

  # Resolve target branch.  If HEAD is attached we simply follow it.
  # If detached, try to recover from a local branch at this commit;
  # otherwise fall back to the repo's default branch (origin/HEAD).
  current_branch="$(git rev-parse --abbrev-ref HEAD)"
  if [[ -n "${LENS_UPDATE_BRANCH:-}" ]]; then
    target_branch="$LENS_UPDATE_BRANCH"
  elif [[ "$current_branch" != "HEAD" ]]; then
    target_branch="$current_branch"
  else
    # Local branches only: `git branch --points-at` also lists the detached
    # HEAD itself, as "(HEAD detached at …)".
    mapfile -t matching < <(git for-each-ref --points-at HEAD --format='%(refname:short)' refs/heads/)
    if [[ ${#matching[@]} -eq 1 ]]; then
      target_branch="${matching[0]}"
      warn "HEAD is detached — recovering tracked branch '$target_branch'"
    elif [[ ${#matching[@]} -gt 1 ]]; then
      target_branch="${matching[0]}"
      warn "HEAD is detached — multiple local branches match; using '$target_branch'"
    else
      target_branch="$(git rev-parse --abbrev-ref origin/HEAD | sed 's|^origin/||')"
      warn "HEAD is detached — defaulting to '$target_branch'"
      warn "  (set LENS_UPDATE_BRANCH to override)"
    fi
  fi
  target_ref="origin/$target_branch"
  after_sha="$(git rev-parse "$target_ref")"
  # On the release folders the target must know them, asked of the commit
  # before the clone moves to it: a refused branch never becomes the one
  # later updates follow, nor its bootstrap.sh the clone's.
  if ! lens_l2_commit_layout "$SRC_DIR" "$after_sha"; then
    die "$target_ref (${after_sha:0:12}) predates the layout-2 release folders (no deploy/layout saying 2); the clone is unchanged, live install untouched"
  fi

  if [[ "$before_sha" == "$after_sha" ]] && deployed_is "$after_sha"; then
    ok "already on ${after_sha:0:12} — nothing to update"; exit 0
  fi
  say; printf '%s  incoming commits:%s\n' "$c_dim" "$c_reset"
  git --no-pager log --no-ext-diff --no-textconv --oneline --no-decorate "${before_sha}..${after_sha}" | sed 's/^/    /'; say

  if [[ "${LENS_UPDATE_YES:-0}" != "1" ]]; then
    count="$(git rev-list --count "${before_sha}..${after_sha}")"
    printf '%s?%s Apply %s%d%s commits — %s..%s? %s(y/N)%s ' \
      "$c_cyan" "$c_reset" "$c_bold" "$count" "$c_reset" \
      "${before_sha:0:12}" "${after_sha:0:12}" "$c_dim" "$c_reset"
    read -r answer
    case "${answer,,}" in y|yes) ;; *) warn "cancelled"; exit 1 ;; esac
  fi

  # Stay on a local branch — never detach HEAD.  If the branch already
  # exists, fast-forward it; otherwise create it from the fetched ref.
  if git show-ref --quiet --verify "refs/heads/$target_branch"; then
    git checkout --quiet "$target_branch"
    git merge --no-stat --ff-only "$target_ref" || die "$target_branch has diverged from $target_ref — resolve manually"
  else
    git checkout --quiet -b "$target_branch" "$target_ref"
  fi
fi
fi # end of the fetch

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
  # The checked-out release's helper: sourced here, after the checkout (on
  # the new layout, the staged release's own).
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
  # Root-only work space inside releases/ (0700): the signed download or
  # the source build; never a path the service can reach.
  WORK="$(mktemp -d "$APP_DIR/releases/.build-XXXXXX")"
  trap 'rm -rf "$WORK"' EXIT
  if [[ "$FROM_SOURCE" == "1" ]]; then
    lens_l2_src_layout "$SRC_DIR" \
      || die "${after_sha:0:12} predates the layout-2 release folders (no deploy/layout saying 2); refusing to build it here; live install untouched"
    lens_ensure_go || die "could not install the Go toolchain (dnf install golang make); live install untouched"
    describe="$(bash "$SRC_DIR/scripts/version.sh" --repo "$SRC_DIR" describe 2>/dev/null || git describe --tags --always --dirty 2>/dev/null || printf '%s' "${after_sha:0:12}")"
    rsync -a "${LENS_STATE_EXCLUDES[@]}" "$SRC_DIR/" "$WORK/tree/"
    lens_build "$WORK/tree" "$after_sha" "$describe" || die "build failed; live install untouched"
    staged_bin="$WORK/tree/bin/lens"
    release_id="$(lens_l2_source_id "$after_sha")"
  else
    staged_bin="$(lens_release_fetch "$SRC_DIR" "$RELEASE_TAG" "$WORK/release" "$LENS_COSIGN_CACHE" "$after_sha")" \
      || die "signed release verification failed for $RELEASE_TAG; live install untouched"
    release_id="$RELEASE_TAG"
  fi
  # Both must hold: the binary exits 0 and names the commit.
  built="$("$staged_bin" --version 2>/dev/null)" || die "staged bin/lens --version failed (printed: ${built:-nothing}); live install untouched"
  [[ "$built" == *"$after_sha"* ]] || die "staged bin/lens does not report ${after_sha:0:12} (got: ${built:-nothing}); live install untouched"
  lens_l2_stage "$staged_bin" "$APP_DIR" "$release_id" "$SRC_DIR" "$after_sha" "$staged_bin" \
    || die "could not stage releases/$release_id (see above); live install untouched"
  rm -rf "$WORK"
  trap - EXIT
  ok "staged releases/$release_id: $built"
  # The rest runs from the staged release's own, sealed copy. The summary
  # starts from what is deployed, whatever the clone held before the fetch.
  exec env LENS_UPDATE_STAGED="$release_id" \
    LENS_UPDATE_BASE_SHA="$(lens_l2_revision "$APP_DIR" "$(lens_l2_target "$APP_DIR" current)" 2>/dev/null || printf '%s' "$before_sha")" \
    bash "$APP_DIR/releases/$release_id/scripts/update.sh" --repo "$SRC_DIR"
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
# and data, the old clone, releases that no longer verified) are kept 14
# days for a look, then deleted by descriptor (R2's exception (b)).
"$NEW_BIN" internal purge-retired --app-dir "$APP_DIR" --state-dir "$STATE_DIR" --src-dir "$SRC_DIR" \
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
say "  Logs:      ${c_dim}lens logs${c_reset}"
say "  Diagnose:  ${c_dim}lens doctor${c_reset}"
exit 0
