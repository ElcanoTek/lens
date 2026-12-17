#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.

# Same exclusions for staging, deployment and rollback. These are instance data,
# never release files. A Python-era .venv is excluded too, so --delete never
# removes the interpreter a first Go migration may still have to roll back to;
# update.sh snapshots it separately and retires it only after a healthy start.
LENS_STATE_EXCLUDES=(
  --exclude='/.git' --exclude='/.venv' --exclude='/.venv.old'
  --exclude='/.env*' --exclude='/config.json'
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
# scripts/version.sh. Hooks and core.fsmonitor are programs the checkout
# names, so they are off for every git this deploy starts, not only lens_git's.
export GIT_CONFIG_COUNT=2 \
  GIT_CONFIG_KEY_0=core.hooksPath GIT_CONFIG_VALUE_0=/dev/null \
  GIT_CONFIG_KEY_1=core.fsmonitor GIT_CONFIG_VALUE_1=false

lens_git() {
  local source="$1"; shift
  # Scope trust to this command instead of writing root's global config (HOME
  # may be unset under systemd); lens_require_owned_tree is what makes the
  # checkout trustworthy. Never run the checkout's hooks or fsmonitor.
  command git -c "safe.directory=$source" -c core.hooksPath=/dev/null -c core.fsmonitor=false \
    -C "$source" "$@"
}

# lens_require_owned_tree DIR — succeed only when the user running the deploy
# (root in production) owns DIR and everything in it, and nothing in it is
# writable by anyone else (world-writable, or group-writable by a group other
# than the runner's). Root builds from, runs scripts from and runs git in the
# source checkout, so a file the service user could write there is a file it
# could make root execute. Symlinks' own modes do not matter and are skipped.
lens_require_owned_tree() {
  local dir="$1" uid gid found
  uid="$(id -u)" && gid="$(id -g)" || return
  if [[ -L "$dir" || ! -d "$dir" ]]; then
    echo "$dir is not a directory" >&2
    return 1
  fi
  found="$(find -P "$dir" \( ! -uid "$uid" -o \( ! -type l \( -perm -0002 -o \( -perm -0020 ! -gid "$gid" \) \) \) \) \
    -print -quit)" || { echo "could not check the ownership of $dir" >&2; return 1; }
  if [[ -n "$found" ]]; then
    printf '%s holds files another account owns or can write (first: %s); check nothing in it was changed, then run: chown -R %s:%s %s && chmod -R go-w %s\n' \
      "$dir" "$found" "$(id -un)" "$(id -gn)" "$dir" "$dir" >&2
    return 1
  fi
}

# lens_claim_source_tree DIR USER — make the source checkout the runner's
# (root's) before root runs anything from it. Fails, changing nothing, when
# USER (the service account) owns anything in DIR or could write it (world-
# writable, or group-writable by one of USER's groups): a file there could
# have been changed to run as root, so an operator has to look first.
# Otherwise (a checkout an operator's sudo account seeded with rsync -a, as
# bootstrap did before) it chowns DIR to the runner and drops group and world
# write, without following links, then checks with lens_require_owned_tree.
# A tree that is already the runner's is left alone.
lens_claim_source_tree() {
  local dir="$1" user="$2" uid g found
  lens_require_owned_tree "$dir" 2>/dev/null && return 0
  if [[ -L "$dir" || ! -d "$dir" ]]; then
    echo "$dir is not a directory" >&2
    return 1
  fi
  uid="$(id -u "$user")" || return
  local writable=(-perm -0002)
  for g in $(id -G "$user"); do writable+=(-o \( -perm -0020 -gid "$g" \)); done
  found="$(find -P "$dir" \( -uid "$uid" -o \( ! -type l \( "${writable[@]}" \) \) \) -print -quit)" \
    || { echo "could not check the ownership of $dir" >&2; return 1; }
  if [[ -n "$found" ]]; then
    printf '%s holds files the service account %s owns or can write (first: %s); check nothing in it was changed, then run: chown -R root:root %s && chmod -R go-w %s\n' \
      "$dir" "$user" "$found" "$dir" "$dir" >&2
    return 1
  fi
  chown -R -P "$(id -u):$(id -g)" -- "$dir" && chmod -R go-w -- "$dir" || return
  lens_require_owned_tree "$dir"
}

# What the service writes under $APP_DIR, which is also its $HOME: uploads,
# outputs, the job state and the `lens submit` spool (managed-files), and
# rootless Podman's storage, config and cache. Everything else under $APP_DIR
# belongs to root; see lens_secure_app_dir.
LENS_SERVICE_DIRS=(managed-files .local .config .cache)

# lens_strip_slashes PATH: PATH without trailing slashes (/ stays /), the
# spelling find uses for the entries under it.
lens_strip_slashes() {
  local p="$1"
  while [[ "$p" == */ && "$p" != / ]]; do p="${p%/}"; done
  printf '%s\n' "$p"
}

# lens_secure_app_dir APP USER OWNER — make $APP_DIR root's: APP itself OWNER
# (root:root in production), mode 0755, so the service user can no longer
# add, rename or replace anything directly in it, and root can then open
# APP/<name> without following a link the service planted. The service keeps
# its own directories (LENS_SERVICE_DIRS, created USER-owned when missing) and
# reads .env through its group (lens_secure_env_file). Never chown -R to the
# service user: it owns those trees, and root changes nothing inside them.
# The release files (code, bin/, the Python venv) become OWNER's too
# (lens_take_release_files), so root never reads or copies a file there the
# service could swap for a link while it does. Refuses (fails) when one of
# those names is a symlink or not a directory. Idempotent; bootstrap.sh and
# update.sh run it before anything else touches $APP_DIR.
lens_secure_app_dir() {
  local app user="$2" owner="$3" gid name path bin_trusted=1
  app="$(lens_strip_slashes "$1")"
  gid="$(id -g "$user")" || return
  if [[ -L "$app" || ! -d "$app" ]]; then
    echo "$app is not a directory" >&2
    return 1
  fi
  # Decided before anything changes owner: taking bin/ below makes it look
  # root's whatever it holds.
  lens_release_bin_trusted "$app" "$owner" || bin_trusted=0
  chown "$owner" "$app" && chmod 0755 "$app" || return
  for name in "${LENS_SERVICE_DIRS[@]}"; do
    path="$app/$name"
    if [[ -L "$path" ]] || [[ -e "$path" && ! -d "$path" ]]; then
      echo "refusing to continue: $path is not a directory (a symlink or file stands in its place); inspect and remove it" >&2
      return 1
    fi
    if [[ ! -d "$path" ]]; then
      local mode=0700
      [[ "$name" == managed-files ]] && mode=0755
      install -d -o "$user" -g "$gid" -m "$mode" "$path" || return
    fi
  done
  lens_take_release_files "$app" "$owner" || return
  if [[ "$bin_trusted" == 0 && -d "$app/bin" && ! -L "$app/bin" ]]; then
    lens_mark_bin_service_owned "$app/bin" || return
  fi
  lens_secure_env_file "$app/.env" "${owner%%:*}" "$gid"
}

# The file in bin/ that says its binary was another account's before root
# took bin/ (lens_take_release_files): root never runs a bin/lens beside it
# (update.sh's version check, lens doctor, rollback's CLI install). Replacing
# bin/ (update's swap, bootstrap) drops it. internal/doctor names it too.
LENS_SERVICE_OWNED_MARKER=.service-owned

# lens_release_bin_trusted APP OWNER: true when APP/bin/lens can only have
# come from OWNER: APP, bin/ and everything in bin/ are OWNER's, nothing in
# bin/ is a link or writable by group or world, and no marker says otherwise.
# No bin/ at all is trusted: there is nothing to run.
lens_release_bin_trusted() {
  local app="$1" owner="$2" uid gid found
  uid="$(id -u "${owner%%:*}")" && gid="$(id -g "${owner%%:*}")" || return
  [[ -e "$app/bin" || -L "$app/bin" ]] || return 0
  [[ ! -L "$app/bin" && -d "$app/bin" ]] || return 1
  [[ ! -e "$app/bin/$LENS_SERVICE_OWNED_MARKER" && ! -L "$app/bin/$LENS_SERVICE_OWNED_MARKER" ]] || return 1
  # Group write counts only for a group other than OWNER's own (root's, in
  # production), the same rule lens_take_release_files checks by: a release
  # root built or unpacked under umask 0002 is 0775 and still root's alone.
  found="$(find -P "$app" -maxdepth 0 \( ! -uid "$uid" -o -perm -0002 -o \( -perm -0020 ! -gid "$gid" \) \) -print -quit)" || return 1
  [[ -z "$found" ]] || return 1
  found="$(find -P "$app/bin" \( ! -uid "$uid" -o -type l -o -perm -0002 -o \( -perm -0020 ! -gid "$gid" \) \) -print -quit)" || return 1
  [[ -z "$found" ]]
}

# lens_mark_bin_service_owned BIN: leave the marker in BIN, which must
# already be root's (lens_take_release_files), so nothing can swap the name
# between the rm and the exclusive create.
lens_mark_bin_service_owned() {
  local marker="$1/$LENS_SERVICE_OWNED_MARKER"
  rm -f -- "$marker" && (set -C; : > "$marker")
}

# lens_take_release_files APP OWNER: give every entry directly in APP but
# the service's directories and the instance state (LENS_STATE_EXCLUDES:
# .env, config.json, data/, run files and logs the service writes) to OWNER,
# without group or world write and without following links, then check
# nothing there is left another account's. Releases before lens_secure_app_dir
# gave the service user all of APP; update.sh snapshots these files for
# rollback, and rollback installs the snapshot's bin/lens as root's CLI.
# Call it only once APP itself is OWNER's, so no name in it can be swapped.
#
# The service is still running when update.sh calls this, so the order
# matters. Directories go first, each parent before its children, so the
# service can no longer add, rename or replace a name in any of them before
# their files are looked at. Then a file with another hard link is refused:
# chown and chmod would change that inode wherever its other name is (a file
# the service linked in from its own directories, or a host file where
# fs.protected_hardlinks is off), and no release ships one. The one
# exception is a Python-era .venv, which uv built by hard-linking files from
# the service's cache: each of those gets a fresh copy of its own, and the
# other name is never touched.
lens_take_release_files() {
  local app owner="$2" uid gid found name f
  # find names children "$app/x" whatever slashes "$app" ends in, so the
  # prune patterns below must be built from the same spelling.
  app="$(lens_strip_slashes "$1")"
  uid="$(id -u "${owner%%:*}")" && gid="$(id -g "${owner%%:*}")" || return
  local release=(-mindepth 1 -maxdepth 1) state=()
  for name in "${LENS_SERVICE_DIRS[@]}" '.env*' config.json data input.csv output.csv progress.json '*.log'; do
    release+=(! -name "$name")
    state+=(-o -path "$app/$name")
  done
  local walk=(-mindepth 1 \( -false "${state[@]}" \) -prune -o)
  # No release ships a link directly in APP. One there (bin/ -> a directory
  # the service filled, .venv -> /root) was planted: root would install
  # through it (rollback's CLI copy of bin/lens) or copy through it (the
  # snapshot of .venv/), so refuse before changing anything in APP.
  found="$(find -P "$app" "${release[@]}" -type l -print -quit)" \
    || { echo "could not check the release files in $app" >&2; return 1; }
  if [[ -n "$found" ]]; then
    echo "refusing to continue: $found is a symlink, which no release ships; inspect and remove it" >&2
    return 1
  fi
  # Directories, parent first (find visits a directory before it reads it).
  # A directory's name cannot be swapped once its parent is OWNER's, so
  # chmod, which follows a link it is handed, only ever sees a directory.
  find -P "$app" "${walk[@]}" -type d -exec chown -h -- "$owner" {} \; -exec chmod go-w -- {} \; \
    || { echo "could not take the release directories in $app" >&2; return 1; }
  # Every directory is OWNER's now, so what this finds is what changes.
  if [[ -d "$app/.venv" ]]; then
    while IFS= read -r -d '' f; do
      lens_unshare_file "$f" || { echo "could not copy hard-linked $f" >&2; return 1; }
    done < <(find -P "$app/.venv" -type f -links +1 -print0)
  fi
  found="$(find -P "$app" "${walk[@]}" ! -type d -links +1 -print -quit)" \
    || { echo "could not check the release files in $app for hard links" >&2; return 1; }
  if [[ -n "$found" ]]; then
    echo "refusing to continue: $found has another hard link, which no release file has; inspect it and remove the other name" >&2
    return 1
  fi
  # Links get only the chown (-h): chmod would follow one. A file the
  # service wrote never keeps a setuid, setgid or sticky bit once it is
  # root's: the kernel clears setuid on chown only when the owner changes.
  find -P "$app" "${walk[@]}" ! -type d -exec chown -h -- "$owner" {} + || return
  find -P "$app" "${walk[@]}" ! -type d ! -type l -exec chmod go-w,ug-s,-t -- {} + || return
  found="$(find -P "$app" "${walk[@]}" \
    \( ! -uid "$uid" -o \( ! -type l \( -perm -0002 -o \( -perm -0020 ! -gid "$gid" \) \) \) \
       -o \( ! -type d ! -type l -perm /7000 \) \) -print -quit)" \
    || { echo "could not check the ownership of the release files in $app" >&2; return 1; }
  if [[ -n "$found" ]]; then
    echo "refusing to continue: $found in $app is still another account's or writable by one; inspect it" >&2
    return 1
  fi
}

# lens_unshare_file FILE: replace FILE with a copy of its own (same content
# and times; owner the caller), leaving the inode its other names share
# untouched. The content is another account's, so the copy never carries a
# setuid, setgid or sticky bit or group/other write, not even for a moment:
# it is created 0600 (mktemp), filled without copying the mode, and only then
# given the original's permission bits masked to 0755. Only in a directory
# the caller alone can write: the copy's name is created exclusively and
# renamed over FILE there.
lens_unshare_file() {
  local file="$1" copy mode
  mode="$(stat -c %a -- "$file")" || return
  copy="$(mktemp -- "$file.unshare.XXXXXX")" || return
  if cp --preserve=timestamps --no-preserve=mode -- "$file" "$copy" &&
     chmod "$(printf '%o' $(( 8#$mode & 8#0755 )))" -- "$copy" &&
     mv -fT -- "$copy" "$file"; then
    return 0
  fi
  rm -f -- "$copy"
  return 1
}

# lens_secure_env_file ENV OWNER GID — .env is OWNER:GID mode 0640: root
# writes it, the service group reads it (each job loads it as the service
# user). Refuses a symlink, a non-regular file or a file with other hard
# links: chown or chmod would act on whatever it points at. Call it only once
# the directory holding ENV is root's (lens_secure_app_dir). Absent is fine.
lens_secure_env_file() {
  local env="$1" owner="$2" gid="$3" links
  [[ -e "$env" || -L "$env" ]] || return 0
  if [[ -L "$env" || ! -f "$env" ]]; then
    echo "refusing to continue: $env is not a regular file (a symlink or something else stands in its place); inspect and replace it" >&2
    return 1
  fi
  links="$(stat -c %h -- "$env")" || return
  if [[ "$links" != 1 ]]; then
    echo "refusing to continue: $env has $links hard links; copy it to a fresh file first" >&2
    return 1
  fi
  chown "$owner:$gid" -- "$env" && chmod 0640 -- "$env"
}

lens_lock() {
  # flock's parent owns the lock across update.sh's self-exec; no inheritable
  # descriptor leaks into systemd or long-lived child processes.
  if [[ "${LENS_DEPLOY_LOCKED:-0}" != 1 ]]; then
    exec flock --nonblock --conflict-exit-code 75 --close /run/lock/lens-deploy.lock \
      env LENS_DEPLOY_LOCKED=1 bash "$0" "$@"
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
  # make runs the tree's Makefile as root: never one the service could write.
  lens_require_owned_tree "$tree" || return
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
# release tree: on releases before lens_secure_app_dir the service user owned
# /opt/lens and could rename the root-owned bin/ out of the way and plant a
# binary that root then ran on the next `lens update`. rm first so a previous symlink is not written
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
  local app="$1" backup="$2" unit="$3" cli="$4" binary_ok=1
  # Root installs the snapshot's unit (run by systemd as root) and maybe its
  # bin/lens as the CLI, so only a snapshot nobody else could have changed:
  # update.sh takes them root's with no group or world write. A snapshot
  # taken before that (the service user owned it) is refused.
  if ! lens_require_owned_tree "$backup"; then
    echo "refusing to restore $backup: another account could have changed it" >&2
    return 1
  fi
  rsync -a --no-owner --no-group --chmod=go-w --checksum --delete "${LENS_STATE_EXCLUDES[@]}" \
    --exclude='/lens.service.previous' --exclude='/lens-cli.previous' \
    "$backup/" "$app/" || return
  rm -rf "$app/.venv" || return
  if [[ -d "$backup/.venv" ]]; then
    rsync -a --no-owner --no-group --chmod=go-w "$backup/.venv/" "$app/.venv/" || return
  fi
  install -m 0644 "$backup/lens.service.previous" "$unit" || return
  # rm first: install/cp onto a symlink would write through it into bin/lens.
  rm -f "$cli" || return
  # A binary the service owned before root took bin/ never becomes root's
  # CLI, and neither does one reached through a link.
  if [[ -e "$app/bin/$LENS_SERVICE_OWNED_MARKER" || -L "$app/bin/$LENS_SERVICE_OWNED_MARKER" ||
        -L "$app/bin" || -L "$app/bin/lens" ]]; then
    binary_ok=0
  fi
  if [[ -L "$backup/lens-cli.previous" && "$binary_ok" == 0 ]] ||
     [[ ! -e "$backup/lens-cli.previous" && ! -L "$backup/lens-cli.previous" && -x "$app/bin/lens" && "$binary_ok" == 0 ]]; then
    echo "not restoring $cli: the restored bin/lens was the service account's; run bash /opt/lens-src/scripts/update.sh to install a verified release and its CLI" >&2
  elif [[ -L "$backup/lens-cli.previous" && -f "$app/bin/lens" ]]; then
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
# and delete the rest. Older snapshots are never restore candidates. Only
# snapshots the runner (root) owns count: one another account owns (taken
# before update.sh made them root's) is never restored (lens_restore_release
# refuses it), and its owner could keep it "newest" by touching it, so it is
# removed (rm -r never follows a link inside it).
lens_prune_rollbacks() {
  local app_dir="$1" keep="${2:-2}" snap
  [[ "$keep" =~ ^[0-9]+$ && "$keep" -ge 1 ]] || keep=2
  local untrusted=()
  for snap in "${app_dir}".rollback.*; do
    [[ -e "$snap" || -L "$snap" ]] || continue
    if [[ -L "$snap" || ! -O "$snap" ]]; then untrusted+=("$snap"); fi
  done
  if (( ${#untrusted[@]} )); then
    rm -rf -- "${untrusted[@]}"
    printf 'removed %d rollback snapshot(s) another account owned and could have changed\n' "${#untrusted[@]}"
  fi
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
  if [[ -f "$conf" ]] && printf '%s\n' "$SSH_KEY_ONLY_CONF" | cmp -s - "$conf"; then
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
  tmp="$(mktemp)" || { warn "could not write $conf — SSH still accepts passwords"; return 0; }
  # Keep a differing hand-made copy so a failed sshd -t puts it back.
  if [[ -f "$conf" ]]; then prev="$(mktemp)" && cp -p "$conf" "$prev" || prev=""; fi
  printf '%s\n' "$SSH_KEY_ONLY_CONF" >"$tmp"
  if ! install -m 0600 "$tmp" "$conf"; then
    rm -f "$tmp" ${prev:+"$prev"}
    warn "could not write $conf — SSH still accepts passwords"
    return 0
  fi
  rm -f "$tmp"
  if ! sshd -t >/dev/null 2>&1; then
    # cp onto the new inode, not mv: mv would carry /tmp's SELinux label along.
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
