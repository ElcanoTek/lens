#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.

# Same exclusions for staging, deployment and rollback. These are instance data,
# never release files. A Python-era .venv is excluded too, so --delete never
# removes the interpreter a first Go migration may still have to roll back to;
# update.sh snapshots it separately and retires it only after a healthy start.
# .env.example is a tracked release file, as .gitignore's !.env.example says:
# rsync stops at the first rule that matches, so its include comes before
# '/.env*'. Without it, a checkout seeded from another one lacks the file and
# `lens update` refuses it for local changes.
LENS_STATE_EXCLUDES=(
  --exclude='/.git' --exclude='/.venv' --exclude='/.venv.old'
  --include='/.env.example' --exclude='/.env*' --exclude='/config.json'
  --exclude='/managed-files' --exclude='/data'
  --exclude='/.local' --exclude='/.config' --exclude='/.cache'
  --exclude='/input.csv' --exclude='/output.csv' --exclude='/progress.json'
  --exclude='/*.log'
)

# Root-owned Go caches for every deploy build: GOPATH, the module cache, the
# build cache and any toolchain GOTOOLCHAIN=auto downloads. Keeping them out
# of $HOME means builds neither litter /root nor depend on HOME being set
# (systemd and sudo -i differ), and reruns reuse the downloaded modules.
LENS_BUILD_CACHE="${LENS_BUILD_CACHE:-/var/cache/lens-build}"

# Root runs git in the source checkout: through lens_git, and inside
# scripts/version.sh. A checkout's own config can name programs for git to
# run, so these settings are fixed for every git this deploy starts, through
# the environment: command scope, which overrides every config file.
#   - core.hooksPath=/dev/null, core.fsmonitor=false: never run the
#     checkout's hooks or its file-system monitor;
#   - gc.auto=0, maintenance.auto=false: no background gc or maintenance;
#   - merge.stat=false: no diffstat after a merge (a diff root does not
#     need, and one more place a checkout's diff drivers could be asked);
#   - https only: protocol.allow=never with protocol.https.allow=always, and
#     GIT_ALLOW_PROTOCOL=https, which also overrides a protocol.<name>.allow
#     in the checkout's config (protocol.allow alone loses to a
#     protocol.ext.allow=always there, and an ext:: remote runs a command).
#     LENS_GIT_TEST_FILE_PROTOCOL=1 adds file, for tests whose origin is a
#     local path; it never crosses sudo.
# Diff and log calls also pass --no-ext-diff --no-textconv, which only those
# subcommands accept, and the merge passes --no-stat.
# These settings are defence in depth, not the boundary: a checkout's config
# can still name programs no setting turns off as a class (filter drivers,
# credential helpers, alternateRefsCommand, a gpg.program for signed logs).
# Nobody but root may therefore write a checkout root runs git in: on the new
# layout the root-only clone must pass `lens internal check-trusted-tree`
# first. A box on the old layout keeps main's behaviour until it migrates.
lens_git_harden() {
  local -a kv=(
    core.hooksPath /dev/null core.fsmonitor false
    gc.auto 0 maintenance.auto false merge.stat false
    protocol.allow never protocol.https.allow always
  )
  local allow=https i
  if [[ "${LENS_GIT_TEST_FILE_PROTOCOL:-0}" == 1 ]]; then
    kv+=(protocol.file.allow always)
    allow=https:file
  fi
  export GIT_CONFIG_COUNT=$(( ${#kv[@]} / 2 )) GIT_ALLOW_PROTOCOL="$allow"
  for (( i = 0; i < ${#kv[@]}; i += 2 )); do
    export "GIT_CONFIG_KEY_$(( i / 2 ))=${kv[i]}" "GIT_CONFIG_VALUE_$(( i / 2 ))=${kv[i + 1]}"
  done
}
lens_git_harden

lens_git() {
  local source="$1" real; shift
  # Legacy installs have a service-owned checkout. Scope trust to this command
  # instead of writing root's global config (HOME may be unset under systemd).
  # git compares safe.directory with the checkout's real path (git before
  # 2.46 literally), so name it resolved: no symlink, no relative path.
  real="$(CDPATH='' cd -P -- "$source" 2>/dev/null && pwd -P)" || real="$source"
  command git -c "safe.directory=$real" -C "$real" "$@"
}

# lens_clean_dir PATH — PATH spelled as Go's filepath.Clean spells it, which
# is what opscli and doctor use: no repeated, trailing or "." components, and
# ".." applied to the component before it ("/.." stays "/"). Root's own
# paths (APP_DIR, SRC_DIR) take this one spelling: ${APP_DIR}.staging.* must
# sit beside APP_DIR, not inside it, so /opt/lens/ and /opt/lens/. must both
# name /opt/lens. Lexical only: symlinks are not resolved.
lens_clean_dir() {
  local p="$1" lead="" part
  local -a parts out=()
  [[ "$p" == /* ]] && lead=/
  IFS=/ read -r -a parts <<<"$p"
  for part in "${parts[@]}"; do
    case "$part" in
      "" | .) ;;
      ..)
        if ((${#out[@]})) && [[ "${out[-1]}" != .. ]]; then
          unset 'out[-1]'
        elif [[ -z "$lead" ]]; then
          out+=(..)
        fi
        ;;
      *) out+=("$part") ;;
    esac
  done
  local IFS=/
  p="$lead${out[*]}"
  printf '%s' "${p:-.}"
}

# Root's temp files live in LENS_DEPLOY_TMP (/run/lens-deploy), never the
# shared /tmp: only root can create a name in /run, and only root can enter
# the 0700 directory, so no other account can take a temp name first or
# point it elsewhere. The override is for internal/deploytest.
LENS_DEPLOY_TMP="${LENS_DEPLOY_TMP:-/run/lens-deploy}"

# lens_deploy_dir: make $LENS_DEPLOY_TMP 0700 when missing; refuse it when
# it is a symlink, not a directory, or not this user's.
lens_deploy_dir() {
  local dir="$LENS_DEPLOY_TMP"
  mkdir -m 0700 -- "$dir" 2>/dev/null || true
  if [[ -L "$dir" || ! -d "$dir" || ! -O "$dir" ]]; then
    echo "$dir is not a directory this user owns; refusing to use it" >&2
    return 1
  fi
  chmod 0700 -- "$dir"
}

# lens_mktemp [-d]: mktemp inside $LENS_DEPLOY_TMP (lens_deploy_dir).
# shellcheck disable=SC2120 # release.sh passes -d
lens_mktemp() {
  lens_deploy_dir || return
  mktemp -p "$LENS_DEPLOY_TMP" "$@"
}

# lens_prebinary_trusted PATH: the root-trusted check (internal/trust) in
# bash, for the moment before a verified binary exists to ask: every
# directory from / to PATH is a directory owned by uid 0, not writable by
# group or others, without an ACL (the "+" ls -ld prints). A symlink on the
# way is followed, as the Go check follows it, only when root owns it, and
# its target is checked the same way. Only ever a first answer: the scripts
# confirm it with `lens internal check-trusted` once they have a binary, and
# stop when the two disagree.
lens_prebinary_trusted() {
  local path cur="" part next target links=0
  local -a parts tparts
  path="$(lens_clean_dir "$1")"
  [[ "$path" == /* ]] || return 1
  lens_trusted_dir / || return 1
  IFS=/ read -r -a parts <<<"${path#/}"
  while ((${#parts[@]})); do
    part="${parts[0]}"
    parts=("${parts[@]:1}")
    case "$part" in
      "" | .) continue ;;
      # cur is a resolved directory, so its parent is a lexical step.
      ..) cur="${cur%/*}"; continue ;;
    esac
    next="$cur/$part"
    if [[ -L "$next" ]]; then
      ((++links <= 40)) || return 1
      [[ "$(stat -c %u -- "$next")" == 0 ]] || return 1
      target="$(readlink -- "$next")" || return 1
      [[ -n "$target" && "$target" != *$'\n'* ]] || return 1
      [[ "$target" == /* ]] && cur=""
      IFS=/ read -r -a tparts <<<"${target#/}"
      parts=("${tparts[@]}" "${parts[@]}")
      continue
    fi
    lens_trusted_dir "$next" || return 1
    cur="$next"
  done
}

# lens_trusted_dir DIR: DIR itself (not a symlink) is a directory owned by
# uid 0, not writable by group or others, without an ACL.
lens_trusted_dir() {
  local owner perm
  [[ -d "$1" && ! -L "$1" ]] || return 1
  read -r owner perm < <(stat -c '%u %a' -- "$1") || return 1
  [[ "$owner" == 0 ]] || return 1
  (( (8#$perm & 8#022) == 0 )) || return 1
  [[ "$(ls -ld -- "$1" | cut -c11)" != "+" ]]
}

# lens_home_installed APP_DIR: whether a Lens release is installed in
# APP_DIR (bin/lens, which only a completed install puts there). A root-owned
# APP_DIR without one (someone ran mkdir, or a volume is mounted there) is
# not a new-layout home: nothing has made the service's folders in it, so it
# takes the old path, as a missing APP_DIR does.
lens_home_installed() {
  [[ -f "$1/bin/lens" && -x "$1/bin/lens" ]]
}

# lens_home_holds_files APP_DIR: whether APP_DIR has anything in it besides
# the lost+found a fresh filesystem carries. -H follows APP_DIR itself when it
# is a symlink (/opt/lens -> /srv/lens, which the layout check follows too),
# so the home's own entries are listed, not the link's.
lens_home_holds_files() {
  [[ -n "$(find -H "$1" -mindepth 1 -maxdepth 1 ! -name lost+found -print -quit 2>/dev/null)" ]]
}

# lens_l2_valid_id ID: an id this code makes (a tag or a source id), so it
# is always one plain path component.
lens_l2_valid_id() {
  [[ "$1" =~ ^v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[1-9][0-9]*$ || "$1" =~ ^src-[0-9a-f]{12}-[0-9]{8}T[0-9]{6}Z$ ]]
}

# lens_l2_installed APP_DIR: APP_DIR holds a release-folder install (the new
# layout, scripts/lib/layout2.sh): current is a symlink spelled exactly as the
# scripts write it, releases/<id> with a valid id (not an absolute path, not
# a trailing slash: the switch, the switch back and pruning all read the
# link that way), and its bin/lens is there. Only the new layout's scripts
# make one.
lens_l2_installed() {
  local t
  [[ -L "$1/current" ]] || return 1
  t="$(readlink -- "$1/current")" || return 1
  [[ "$t" == releases/* ]] && lens_l2_valid_id "${t#releases/}" || return 1
  [[ -f "$1/current/bin/lens" && -x "$1/current/bin/lens" ]]
}

# lens_migration_pending APP: true while lens migrate-layout has started on
# APP and not finished: its journal (root's, beside the home, retired when
# the migration ends) is there. Every release switch refuses then: only
# migrate-layout --resume carries on from the journal, and an update or a
# rollback in between could prune or replace the release it names.
lens_migration_pending() {
  local journal
  journal="$(dirname -- "$1")/.lens-migrate/state.json"
  [[ -e "$journal" || -L "$journal" ]]
}

# lens_migration_refusal APP: the message for a refused step.
lens_migration_refusal() {
  printf '%s\n' "lens migrate-layout has not finished on $1 (journal in $(dirname -- "$1")/.lens-migrate); nothing changed." \
    "Finish it first: run the binary you migrated with again as root with --resume" \
    "(./lens-linux-<arch> migrate-layout --resume, or lens migrate-layout --resume once lens --version names that release)."
}

# lens_migrate_procedure: what update.sh and bootstrap.sh print, and stop
# with, on a box still on the old layout (a Lens home the service account
# owns): releases from now on install only on the new layout, and the move is
# made once, out of band, by the verified binary of the release it moves to
# (lens migrate-layout, internal/migrate). The text is migrate.Procedure's;
# TestMigrateProcedureMatchesTheGoText keeps them the same.
lens_migrate_procedure() {
  cat <<'PROCEDURE'
This box is on the old layout: /opt/lens belongs to the lens service account.
Releases from now on install only on the new layout, so it is migrated once,
out of band. Until then do not run lens update, lens rebuild, lens doctor or
bootstrap.sh on it: each of them runs /opt/lens/bin/lens as root.
As root, in a new folder only root can enter (mkdir -m 0700 /root/lens-migrate):
  1. Download lens-linux-<arch>, lens-linux-<arch>.sigstore.json, SHA256SUMS,
     SHA256SUMS.sigstore.json and release.json from the release you migrate
     to, and the cosign release that release's scripts/cosign.lock names.
  2. Check cosign's sha256 against cosign.lock.
  3. Verify the downloads: cosign verify-blob --bundle FILE.sigstore.json FILE
     for SHA256SUMS and lens-linux-<arch> (identity
     https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main,
     issuer https://token.actions.githubusercontent.com), then
     sha256sum -c --ignore-missing SHA256SUMS (lens-linux-<arch> and
     release.json must both say OK), and check release.json says "layout": 2.
  4. chmod 0755 lens-linux-<arch> && ./lens-linux-<arch> migrate-layout --tag <that tag>
If it stops, fix what it says and run the same binary again as root:
  ./lens-linux-<arch> migrate-layout --resume
See docs/DEPLOYMENT.md, "Migrating a box to the new layout".
PROCEDURE
}

# lens_layout2_home APP_DIR: bash's answer, before a verified binary exists,
# to whether APP_DIR is on the new layout (F-127 redesign: root's home,
# root-trusted, with release folders). Exit 0 for the new layout, 1 for the
# old, and 2, with the reason on stderr, for a home that is neither:
#   - root's, with a release installed, but on a path that is not
#     root-trusted (a new-layout home whose path was loosened, or reached
#     through a link root does not own) or without release folders (a shape
#     nothing installs);
#   - root's, with release folders but no current release (a missing or
#     dangling current link, one not spelled releases/<id>, a
#     current/bin/lens that is gone or not executable);
#   - root's, holding files but no release at all, on any path: a new-layout
#     home whose release went missing, not an empty directory made by hand.
#     An old-layout home is the service's from bootstrap's first step on, so
#     it never looks like this.
# The old path would hand that tree, .env included, to the service (rsync
# --delete and chown -R before any binary is asked), so the scripts stop
# there. A home the service owns is the old layout whatever it holds: the
# service can make a current link itself.
lens_layout2_home() {
  local installed=0
  if lens_l2_installed "$1"; then
    installed=2
  elif lens_home_installed "$1"; then
    installed=1
  fi
  if [[ "$installed" != 2 ]] && [[ "$(stat -L -c %u -- "$1" 2>/dev/null)" == 0 ]] &&
    [[ -e "$1/releases" || -L "$1/releases" || -L "$1/current" || -L "$1/previous" ]]; then
    echo "$1 is root's and has release folders, but no current release (current must be" \
      "a link to releases/<id> whose bin/lens is there); stopping before anything changes:" \
      "point current at a release that verifies (ln -sfnT releases/<id> $1/current, with" \
      "no trailing slash and no absolute path)" >&2
    return 2
  fi
  if [[ "$installed" == 0 ]]; then
    [[ "$(stat -L -c %u -- "$1" 2>/dev/null)" == 0 ]] || return 1
    lens_home_holds_files "$1" || return 1
    echo "$1 is root's and holds files but no bin/lens: a new-layout home whose" \
      "release is missing (an install that stopped part way). Move the home aside" \
      "and re-run bootstrap, after making sure every directory on its path is" \
      "root's without group or other write" >&2
    return 2
  fi
  [[ "$(stat -L -c %u -- "$1" 2>/dev/null)" == 0 ]] || return 1
  if lens_prebinary_trusted "$1"; then
    [[ "$installed" == 2 ]] && return 0
    echo "$1 is root's and has a release installed in bin/, but no release folders" \
      "(current, releases/); nothing installs that shape, so stopping" >&2
    return 2
  fi
  echo "$1 is root's and has a release installed, but its path is not root-trusted" \
    "(every directory on the way must be root's, without group or other write" \
    "or an ACL, and every symlink on the way root's); fix the path" >&2
  return 2
}

# lens_new_layout BIN APP_DIR: the same question asked of the verified binary
# BIN. A binary that predates the check exits 2, which reads as the old
# layout.
lens_new_layout() {
  lens_l2_installed "$2" && "$1" internal check-trusted "$2" >/dev/null 2>&1
}

# The .env keys bootstrap writes, and the only ones a re-run reads back
# (F-127 redesign R7). .env is the service's file, and root's own settings
# share its LENS_ prefix (LENS_DEPLOY_TMP, LENS_HOSTS_FILE, LENS_CADDY_TARGET,
# LENS_RELEASE_*, ...), so root never imports that namespace: a key this
# list does not name is never taken from .env, however it is spelled.
LENS_ENV_KEYS=(AUTH_SIGNING_PUBKEY LENS_AUTH_MODE LENS_SESSION_SECRET LENS_ACCESS_DB
  OPENROUTER_API_KEY TYPESAFE_API_KEY AUTH_ISSUER_URL LENS_PUBLIC_URL
  AUTH_CLIENT_ID AUTH_CLIENT_SECRET)

# lens_env_import LENS_BIN FILE: export FILE's values for LENS_ENV_KEYS, read
# with `lens env dump0` (KEY\0VALUE\0, so .env is never run as a root shell
# script). Every other key is ignored.
lens_env_import() {
  local bin="$1" file="$2" key value known
  while IFS= read -r -d '' key && IFS= read -r -d '' value; do
    for known in "${LENS_ENV_KEYS[@]}"; do
      if [[ "$key" == "$known" ]]; then export "$known=$value"; break; fi
    done
  done < <("$bin" env dump0 "$file")
  return 0
}

# lens_env_value LENS_BIN FILE KEY: print FILE's value for KEY without
# putting it in the environment (bootstrap's summary names the sign-in URL).
lens_env_value() {
  local bin="$1" file="$2" want="$3" key value
  while IFS= read -r -d '' key && IFS= read -r -d '' value; do
    if [[ "$key" == "$want" ]]; then printf '%s' "$value"; return 0; fi
  done < <("$bin" env dump0 "$file")
  return 0
}

lens_lock() {
  # flock's parent owns the lock across update.sh's self-exec; no inheritable
  # descriptor leaks into systemd or long-lived child processes. The lock
  # lives in root's own 0700 deploy directory: in /run/lock (world-writable
  # on some distributions) another account could create the lock file first,
  # or hold it, and so block every update. LENS_DEPLOY_LOCKED names the lock
  # file held, and only this one counts: an update started by an older
  # update.sh holds its lock in /run/lock and re-execs this script with
  # LENS_DEPLOY_LOCKED=1, which must still take this lock, or a second update
  # started meanwhile by this script could take it and run alongside.
  local lock="$LENS_DEPLOY_TMP/deploy.lock"
  if [[ "${LENS_DEPLOY_LOCKED:-}" != "$lock" ]]; then
    lens_deploy_dir || exit 1
    exec flock --nonblock --conflict-exit-code 75 --close "$lock" \
      env LENS_DEPLOY_LOCKED="$lock" bash "$0" "$@"
  fi
}

lens_health() {
  local _attempt attempts="${LENS_HEALTH_ATTEMPTS:-15}"
  for (( _attempt = 0; _attempt < attempts; _attempt++ )); do
    if [[ "$(curl -s --connect-timeout 2 --max-time 3 -o /dev/null -w '%{http_code}' \
        http://127.0.0.1:8808/health)" == 200 ]]; then return 0; fi
    sleep 1
  done
  return 1
}

# lens_build TREE [COMMIT] [VERSION] — `make build` in TREE, emitting
# TREE/bin/lens. Staging trees carry no .git, so the caller passes the
# revision and describe string the Makefile would otherwise ask git for.
# GOTOOLCHAIN=auto (also the Makefile default) lets a lagging distro golang
# fetch go.mod's pinned toolchain; GOENV=off ignores any per-user go env file
# and the module proxy/sumdb are the upstream defaults unless the caller set
# them (Fedora's go.env says GOPROXY=direct, which is slower and needs every
# origin reachable).
lens_build() {
  local tree="$1" commit="${2:-}" version="${3:-}" cache="$LENS_BUILD_CACHE"
  local -a vars=()
  [[ -n "$commit" ]] && vars+=("COMMIT=$commit")
  [[ -n "$version" ]] && vars+=("VERSION=$version")
  install -d -m 0700 "$cache" || return
  env GOTOOLCHAIN="${GOTOOLCHAIN:-auto}" GOENV=off \
    GOPATH="$cache/gopath" GOMODCACHE="$cache/gomod" GOCACHE="$cache/gocache" \
    GOPROXY="${GOPROXY:-https://proxy.golang.org,direct}" GOSUMDB="${GOSUMDB:-sum.golang.org}" \
    HOME="$cache" make -C "$tree" --no-print-directory build "${vars[@]}" || return
  [[ -x "$tree/bin/lens" ]] || { echo "make build did not emit $tree/bin/lens" >&2; return 1; }
}

# lens_ensure_go — install the distro Go toolchain (plus make) when missing.
# Any Go >= 1.21 is enough: GOTOOLCHAIN=auto downloads the pinned release.
# lens_ensure_git — install git when it is missing. Bootstrap reads the
# checkout's release tag before its dnf step, and a checkout copied to a
# host without git must get git first, not fail (or read as untagged).
lens_ensure_git() {
  command -v git >/dev/null 2>&1 && return 0
  dnf install -y git >/dev/null || return
  command -v git >/dev/null 2>&1
}

lens_ensure_go() {
  local -a missing=()
  command -v go >/dev/null 2>&1 || missing+=(golang)
  command -v make >/dev/null 2>&1 || missing+=(make)
  (( ${#missing[@]} )) || return 0
  dnf install -y "${missing[@]}" >/dev/null || return
  command -v go >/dev/null 2>&1 && command -v make >/dev/null 2>&1
}

# lens_install_cli SRC CLI OWNER — install the operator CLI as a copy of
# SRC owned by OWNER (root:root in production). Never a symlink into the
# release tree: /opt/lens belongs to the service user, who could rename the
# root-owned bin/ out of the way and plant a binary that root then runs on
# the next `lens update`. rm first so a previous symlink is not written
# through; install to a temp name and rename so the CLI is never half-written.
lens_install_cli() {
  local src="$1" cli="$2" owner="$3"
  install -m 0755 "$src" "$cli.new" || return
  chown "$owner" "$cli.new" || { rm -f "$cli.new"; return 1; }
  rm -f "$cli" || return
  mv "$cli.new" "$cli"
}

# lens_restore_release APP BACKUP UNIT CLI — put a snapshot taken by
# update.sh back in place: code, the Python venv when the snapshot has one (a
# failed first Go migration restores the Python release), the systemd unit and
# the operator CLI. The CLI is a copy of deploy/lens-cli on Python releases and
# a root-owned copy of bin/lens on Go releases (a symlink on the first Go
# builds); lens-cli.previous holds whichever it was. Snapshots written by the Python-era update.sh have no lens-cli.previous,
# so fall back to what the restored tree ships.
lens_restore_release() {
  local app="$1" backup="$2" unit="$3" cli="$4"
  rsync -a --checksum --delete "${LENS_STATE_EXCLUDES[@]}" \
    --exclude='/lens.service.previous' --exclude='/lens-cli.previous' \
    "$backup/" "$app/" || return
  rm -rf "$app/.venv" || return
  if [[ -d "$backup/.venv" ]]; then
    cp -a "$backup/.venv" "$app/.venv" || return
  fi
  install -m 0644 "$backup/lens.service.previous" "$unit" || return
  # rm first: install/cp onto a symlink would write through it into bin/lens.
  rm -f "$cli" || return
  if [[ -L "$backup/lens-cli.previous" && -f "$app/bin/lens" ]]; then
    # The first Go releases linked the CLI into the service-owned tree;
    # restore it as a root-owned copy instead of reinstating the link.
    lens_install_cli "$app/bin/lens" "$cli" "${LENS_BIN_OWNER:-root:root}"
  elif [[ -e "$backup/lens-cli.previous" || -L "$backup/lens-cli.previous" ]]; then
    cp -a "$backup/lens-cli.previous" "$cli"
  elif [[ -x "$app/bin/lens" ]]; then
    lens_install_cli "$app/bin/lens" "$cli" "${LENS_BIN_OWNER:-root:root}"
  else
    install -m 0755 "$app/deploy/lens-cli" "$cli"
  fi
}

# lens_latest_fedora — read Fedora's releases.json on stdin and print the
# newest stable release number. Betas ("45 Beta") and rawhide are not
# numbers, so they never qualify; no numeric release at all fails closed.
lens_latest_fedora() {
  jq -er '[.[]? | .version? | strings | select(test("^[0-9]+$")) | tonumber] | max'
}

# Keep the newest KEEP (default 2, minimum 1) <app_dir>.rollback.* snapshots
# and delete the rest. Older snapshots are never restore candidates.
lens_prune_rollbacks() {
  local app_dir="$1" keep="${2:-2}"
  [[ "$keep" =~ ^[0-9]+$ && "$keep" -ge 1 ]] || keep=2
  local old=()
  mapfile -t old < <(ls -1dt "${app_dir}".rollback.* 2>/dev/null | tail -n +"$((keep + 1))")
  (( ${#old[@]} )) || return 0
  rm -rf -- "${old[@]}"
  printf 'pruned %d older rollback snapshot(s); kept the newest %d\n' "${#old[@]}" "$keep"
}

# The Vultr Fedora image ships Cockpit's root-capable web login on :9090; our boxes are administered over ssh only.
# Bootstrap only: remove every cockpit package when cockpit-ws is installed.
# LENS_KEEP_COCKPIT=1 skips it; silent without rpm or cockpit; never touches
# firewalld; honours DRY_RUN=1; warns and continues on failure. Uses the
# caller's info/ok/warn.
lens_cockpit_uninstall() {
  if [[ "${LENS_KEEP_COCKPIT:-0}" == 1 ]]; then
    info "LENS_KEEP_COCKPIT=1 — leaving Cockpit installed"
    return 0
  fi
  command -v rpm >/dev/null 2>&1 && rpm -q cockpit-ws >/dev/null 2>&1 || return 0
  if [[ "${DRY_RUN:-0}" == 1 ]]; then
    info "[dry-run] dnf -y remove 'cockpit*'"
  elif dnf -y remove 'cockpit*' >/dev/null; then
    ok "removed Cockpit — no web console on :9090"
  else
    warn "could not remove Cockpit — run: dnf -y remove 'cockpit*'"
  fi
  return 0
}

# Vultr's cloud-init writes /etc/ssh/sshd_config.d/50-cloud-init.conf with
# `PasswordAuthentication yes`, so a fresh box takes root password guesses all
# day. The Vultr startup script "elcano-key-only-ssh" fixes that at first boot;
# this is the net for when nobody selected it. Same drop-in, same name.
SSH_KEY_ONLY_CONF="# Key-only SSH: no passwords, root by key only. Sorts before cloud-init's
# 50-cloud-init.conf so it wins (sshd keeps the first value it reads).
PasswordAuthentication no
KbdInteractiveAuthentication no
PermitRootLogin prohibit-password"

# lens_count_authorized_keys — how many public keys sshd would accept for root
# and /home/* users, honouring the effective AuthorizedKeysFile from `sshd -T`
# (keel's deploy/harden-host.sh count_authorized_keys). The lockout guard.
# SSH_KEY_ONLY_ROOT prefixes every path (tests only).
lens_count_authorized_keys() {
  local root="${SSH_KEY_ONLY_ROOT:-}" line home rel f path count=0
  local -a files=()
  line="$(sshd -T 2>/dev/null | grep -i '^authorizedkeysfile ' || true)"
  [[ -n "$line" ]] && read -ra files <<<"${line#* }"
  [[ ${#files[@]} -eq 0 ]] && files=(.ssh/authorized_keys .ssh/authorized_keys2)
  for home in "$root"/root "$root"/home/*; do
    [[ -d "$home" ]] || continue
    rel="${home#"$root"}"
    for f in "${files[@]}"; do
      [[ "$f" == none ]] && continue
      path="${f//%h/$rel}"
      path="${path//%u/${rel##*/}}"
      [[ "$path" != /* ]] && path="$rel/$path"
      path="$root$path"
      [[ -r "$path" ]] || continue
      count=$(( count + $(grep -cE '^[[:space:]]*(ssh-|ecdsa-|sk-)' "$path" || true) ))
    done
  done
  printf '%s' "$count"
}

# lens_same_bytes A B: whether A and B hold the same bytes ("-" as A reads
# stdin). sha256sum (coreutils), not cmp: a minimal RHEL has no diffutils,
# and a missing cmp would read every file as changed. A file that cannot be
# read is never the same.
lens_same_bytes() {
  local a b
  if [[ "$1" == - ]]; then
    a="$(sha256sum)" || return 1
  else
    a="$({ sha256sum < "$1"; } 2>/dev/null)" || return 1
  fi
  b="$({ sha256sum < "$2"; } 2>/dev/null)" || return 1
  [[ -n "$a" && "$a" == "$b" ]]
}

# Bootstrap only: install /etc/ssh/sshd_config.d/01-no-password-login.conf
# (passwords off, root by key only), check it with `sshd -t`, reload sshd.
# LENS_KEEP_SSH_PASSWORDS=1 skips it. Silent without sshd or sshd_config.d;
# a no-op when the file already has this content; skips with a warning when
# no authorized key is installed (it would lock everyone out). Honours
# DRY_RUN; never fails the caller. Uses the caller's info/ok/warn.
lens_ssh_key_only() {
  if [[ "${LENS_KEEP_SSH_PASSWORDS:-0}" == 1 ]]; then
    info "LENS_KEEP_SSH_PASSWORDS=1 — leaving sshd's password settings alone"
    return 0
  fi
  local dir="${SSH_KEY_ONLY_ROOT:-}/etc/ssh/sshd_config.d"
  local conf="$dir/01-no-password-login.conf" keys tmp prev="" eff
  command -v sshd >/dev/null 2>&1 && [[ -d "$dir" ]] || return 0
  if [[ -f "$conf" ]] && printf '%s\n' "$SSH_KEY_ONLY_CONF" | lens_same_bytes - "$conf"; then
    return 0
  fi
  keys="$(lens_count_authorized_keys)"
  if [[ "${keys:-0}" -lt 1 ]]; then
    warn "no SSH authorized keys found — leaving password login on so nobody is locked out; add a key, then re-run bootstrap"
    return 0
  fi
  # A key only helps if sshd will take it: with public-key login off, turning
  # passwords off locks everyone out too.
  # Capture sshd -T first: under pipefail, grep -q exiting early can SIGPIPE
  # sshd and the pipeline then reads as "no match".
  eff="$(sshd -T 2>/dev/null || true)"
  if ! grep -qix 'pubkeyauthentication yes' <<<"$eff"; then
    warn "sshd does not accept public keys (PubkeyAuthentication) — leaving password login on so nobody is locked out"
    return 0
  fi
  if [[ "${DRY_RUN:-0}" == 1 ]]; then
    info "[dry-run] would write $conf (key-only SSH), check it with sshd -t and reload sshd"
    return 0
  fi
  tmp="$(lens_mktemp)" || { warn "could not write $conf — SSH still accepts passwords"; return 0; }
  # Keep a differing hand-made copy so a failed sshd -t puts it back.
  if [[ -f "$conf" ]]; then prev="$(lens_mktemp)" && cp -p "$conf" "$prev" || prev=""; fi
  printf '%s\n' "$SSH_KEY_ONLY_CONF" >"$tmp"
  if ! install -m 0600 "$tmp" "$conf"; then
    rm -f "$tmp" ${prev:+"$prev"}
    warn "could not write $conf — SSH still accepts passwords"
    return 0
  fi
  rm -f "$tmp"
  if ! sshd -t >/dev/null 2>&1; then
    # cp onto the new inode, not mv: mv would carry the temp dir's SELinux label along.
    if [[ -n "$prev" ]]; then cp "$prev" "$conf"; rm -f "$prev"; else rm -f "$conf"; fi
    warn "sshd -t rejected the key-only drop-in — reverted $conf; sshd left as it was"
    return 0
  fi
  [[ -n "$prev" ]] && rm -f "$prev"
  if systemctl reload sshd >/dev/null 2>&1 || systemctl reload ssh >/dev/null 2>&1; then
    ok "SSH is key-only: passwords off, root by key ($conf)"
  else
    warn "wrote $conf but could not reload sshd — run: systemctl reload sshd"
  fi
  eff="$(sshd -T 2>/dev/null || true)"
  if grep -qiE '^(passwordauthentication|permitrootlogin) yes$' <<<"$eff"; then
    warn "sshd still accepts passwords: an earlier directive wins (e.g. 'PermitRootLogin yes' above the Include line in /etc/ssh/sshd_config) — fix it by hand"
  fi
  return 0
}
