#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
# scripts/lib/layout2.sh: release folders on the new layout (F-127 redesign,
# R4 and R8). Sourced after scripts/lib/deploy.sh by update.sh, bootstrap.sh
# and rollback.sh, only on a box whose Lens home is root-trusted.
#
#   $APP_DIR/releases/<id>/   root:root 0755, sealed (internal/release):
#                             bin/lens scripts/ deploy/ REVISION MANIFEST
#   $APP_DIR/current          root's symlink to releases/<id>, replaced by
#                             rename(2), never rewritten in place
#   $APP_DIR/previous         the same, for the release before (optional)
#   $APP_DIR/bin              root's symlink to current/bin, made once
#
# <id> is the release tag. (A box may still hold src-<sha12>-<utc>, built on
# it before releases were binary-only: it can be left or rolled back to, never
# made.) A release is one signed binary: its scripts/ and deploy/ are written
# out of it (lens extract-deploy). Its scripts are also installed as
# /usr/local/lib/lens, so root has them whatever release is current. Nothing
# writes into an existing release folder: a release is assembled in
# releases/.incoming-XXXXXX (0700), sealed, and renamed into place; one that
# exists is reused only when it verifies, and is otherwise retired (moved
# into the root-only $APP_DIR/.lens-retired). Every release says
# it is layout 2 (deploy/layout); no other is staged, switched to or
# installed. Callers provide say/ok/warn.

# lens_l2_retire DIR PATH: move PATH into a fresh root-only folder under
# DIR/.lens-retired, never deleting it: what failed to verify is kept for a
# look, and nothing below it is read. DIR is a directory the caller has
# already found root-trusted, on PATH's filesystem: the Lens home itself for
# a release (so a home that is its own mount, or a root link to one, keeps
# the move inside it). Nothing is resolved
# here: a link at PATH is moved as the link. The move must be a rename: mv
# across filesystems would copy, reading everything below PATH as root.
lens_l2_retire() {
  local dir="$1" path="$2" base dest
  base="$dir/.lens-retired"
  if [[ ! -e "$base" && ! -L "$base" ]]; then mkdir -m 0700 -- "$base" || return; fi
  if [[ -L "$base" || ! -d "$base" || "$(stat -c %u -- "$base")" != "$(id -u)" ]]; then
    echo "$base is not a directory of this user's; not retiring $path" >&2
    return 1
  fi
  chmod 0700 -- "$base" || return
  # "/." so a parent that is a root link to another mount is compared as
  # where it points, as base (inside it) is.
  if [[ ! -L "$path" ]] && [[ "$(stat -c %d -- "$base/.")" != "$(stat -c %d -- "$(dirname -- "$path")/.")" ]]; then
    echo "$path is not on the same filesystem as $base; not moving it (a move there would copy it)" >&2
    return 1
  fi
  dest="$(mktemp -d "$base/$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")" || return
  mv -T -- "$path" "$dest/$(basename -- "$path")"
}

# lens_l2_link APP NAME TARGET: point APP/NAME at TARGET (relative), by
# renaming a fresh symlink over it: never a moment without one, and never a
# write through whatever stood there.
lens_l2_link() {
  local app="$1" name="$2" target="$3" tmp
  tmp="$app/.$name.new.$$"
  rm -f -- "$tmp" && ln -s -- "$target" "$tmp" && mv -T -- "$tmp" "$app/$name"
}

# lens_l2_target APP NAME: the release id APP/NAME (current or previous)
# points at, or nothing. Only a link this code writes counts:
# releases/<valid id>.
lens_l2_target() {
  local link="$1/$2" t
  [[ -L "$link" ]] || return 0
  t="$(readlink -- "$link")" || return 0
  [[ "$t" == releases/* ]] || return 0
  t="${t#releases/}"
  if lens_l2_valid_id "$t"; then printf '%s' "$t"; fi
}

# lens_l2_current_bin APP: print APP/current/bin/lens when bash can see it
# is root's: every directory to it root-trusted (lens_prebinary_trusted) and
# the file root's, a regular file, not group- or other-writable. That binary
# then answers every finer question (check-trusted, release-verify).
lens_l2_current_bin() {
  local bin="$1/current/bin/lens"
  lens_prebinary_trusted "$1/current/bin" || return 1
  [[ -f "$bin" && ! -L "$bin" ]] || return 1
  [[ "$(stat -c '%u %a' -- "$bin")" =~ ^0\ [0-7]?[0-7][0145][0145]$ ]] || return 1
  printf '%s' "$bin"
}

# lens_l2_revision APP ID: the commit release ID was built from.
lens_l2_revision() {
  tr -d '[:space:]' < "$1/releases/$2/REVISION"
}

# lens_l2_verify BIN APP ID: releases/ID is sealed, root-trusted and layout 2,
# as BIN (a binary root trusts) checks it.
lens_l2_verify() {
  "$1" internal release-verify "$2/releases/$3"
}

# lens_l2_stage BINARY APP ID COMMIT: make releases/ID from BINARY, a
# verified release binary of COMMIT, which writes its own scripts/ and
# deploy/ (extract-deploy) and seals the folder (it refuses a setuid or
# setgid file, a symlink, a release not marked layout 2). An existing
# releases/ID that verifies is reused as it is; one that does not is retired
# once its replacement is sealed, just before the rename, so a failed restage
# leaves it (and a current or previous link to it) in place. Prints nothing;
# fails with the reason on stderr.
lens_l2_stage() {
  local bin="$1" app="$2" id="$3" commit="$4" rel incoming replace=0
  lens_l2_valid_id "$id" || { echo "not a release id: $id" >&2; return 1; }
  rel="$app/releases/$id"
  if [[ -e "$rel" || -L "$rel" ]]; then
    if lens_l2_verify "$bin" "$app" "$id" 2>/dev/null && [[ "$(lens_l2_revision "$app" "$id")" == "$commit" ]]; then
      return 0
    fi
    warn "releases/$id does not verify; retiring it and staging it again"
    replace=1
  fi
  incoming="$(mktemp -d "$app/releases/.incoming-XXXXXX")" || return
  if ! "$bin" extract-deploy "$incoming"; then
    rm -rf -- "$incoming"
    echo "release $id could not write its deploy files: a release from before Lens was binary-only does not carry them, and cannot be installed without a source checkout (lens rollback returns to one that is still on the box)" >&2
    return 1
  fi
  # The copy keeps its mode bits (cp --preserve=mode), so a setuid or setgid
  # binary reaches the seal and fails it, rather than being quietly cleared
  # on the way.
  if ! { mkdir -- "$incoming/bin" &&
    cp --preserve=mode -- "$bin" "$incoming/bin/lens" &&
    printf '%s\n' "$commit" > "$incoming/REVISION" &&
    "$bin" internal release-seal "$incoming"; }; then
    rm -rf -- "$incoming"
    return 1
  fi
  if command -v restorecon >/dev/null 2>&1; then
    restorecon -RF -- "$incoming" || { rm -rf -- "$incoming"; echo "restorecon failed for the staged release" >&2; return 1; }
  fi
  if [[ "$replace" == 1 ]] && ! lens_l2_retire "$app" "$rel"; then
    rm -rf -- "$incoming"
    return 1
  fi
  if ! mv -T -- "$incoming" "$rel"; then
    rm -rf -- "$incoming"
    return 1
  fi
  lens_l2_verify "$bin" "$app" "$id"
}

# lens_l2_sweep APP: remove what a run that died left in releases/ (root's
# own 0700 .incoming-* and .build-* folders, which only root could enter).
lens_l2_sweep() {
  rm -rf -- "$1"/releases/.incoming-* "$1"/releases/.build-* "$1"/.current.new.* "$1"/.previous.new.* "$1"/.bin.new.* \
    "$1"/..deployed-revision.new.*
}

# lens_l2_switch APP ID: make releases/ID current. The release current
# pointed at becomes previous, unless it was built from the same commit (a
# rebuild of the same release keeps the rollback target it had). bin is
# made once, pointing through current. .deployed-revision follows current.
lens_l2_switch() {
  local app="$1" id="$2" cur
  cur="$(lens_l2_target "$app" current)"
  if [[ -n "$cur" && "$cur" != "$id" && -f "$app/releases/$cur/REVISION" ]] &&
    [[ "$(lens_l2_revision "$app" "$cur")" != "$(lens_l2_revision "$app" "$id")" ]]; then
    lens_l2_link "$app" previous "releases/$cur" || return
  fi
  lens_l2_link "$app" current "releases/$id" || return
  if [[ "$(readlink -- "$app/bin" 2>/dev/null)" != current/bin ]]; then
    if [[ -e "$app/bin" && ! -L "$app/bin" ]]; then
      echo "$app/bin exists and is not the link to current/bin" >&2
      return 1
    fi
    lens_l2_link "$app" bin current/bin || return
  fi
  lens_l2_write_revision "$app" "$(lens_l2_revision "$app" "$id")"
}

# lens_l2_set_previous APP ID: point previous at ID, or remove it (ID empty).
lens_l2_set_previous() {
  if [[ -n "$2" ]]; then lens_l2_link "$1" previous "releases/$2"; else rm -f -- "$1/previous"; fi
}

# lens_l2_write_revision APP SHA: .deployed-revision, root's file, by rename.
lens_l2_write_revision() {
  local tmp="$1/..deployed-revision.new.$$"
  rm -f -- "$tmp" && printf '%s\n' "$2" > "$tmp" && chmod 0644 -- "$tmp" && mv -T -- "$tmp" "$1/.deployed-revision"
}

# lens_l2_lib_dir: where a release's scripts are installed for root.
lens_l2_lib_dir() { printf '%s' "${LENS_LIB_DIR:-/usr/local/lib/lens}"; }

# lens_l2_lib_ours: the installed scripts' folder is missing, a link, empty,
# or one lens_l2_install_lib made (it holds lib/deploy.sh). Anything else is
# someone's own folder, which an install would replace: refused, not deleted.
lens_l2_lib_ours() {
  local dir
  dir="$(lens_l2_lib_dir)"
  [[ -L "$dir" || ! -e "$dir" || -f "$dir/lib/deploy.sh" ]] && return 0
  [[ -d "$dir" && -z "$(ls -A -- "$dir")" ]] && return 0
  echo "$dir holds files that are not Lens's scripts; move them away and run this again" >&2
  return 1
}

# lens_l2_binary_only APP ID: releases/ID is a binary-only release (its
# scripts/lib/deploy.sh says so).
lens_l2_binary_only() {
  grep -qx 'LENS_BINARY_ONLY=1' "$1/releases/$2/scripts/lib/deploy.sh" 2>/dev/null
}

# lens_l2_lib_matches APP ID: the installed scripts are releases/ID's.
lens_l2_lib_matches() {
  local src="$1/releases/$2/scripts" dir f
  dir="$(lens_l2_lib_dir)"
  [[ -d "$dir" && ! -L "$dir" ]] || return 1
  while IFS= read -r -d '' f; do
    lens_same_bytes "$src/$f" "$dir/$f" || return 1
  done < <(cd -- "$src" && find . -type f -print0)
}

# lens_l2_install_lib APP ID: install releases/ID's scripts/ (update.sh,
# rollback.sh, bootstrap.sh, host.sh, lib/ and the cosign pin) as
# /usr/local/lib/lens, root's: a copy built beside it, then renamed into its
# place. A release from before Lens was binary-only is left out: its update.sh
# needs the source checkout, so after a rollback to one the newer scripts
# stay, and `sudo bash /usr/local/lib/lens/update.sh` is the way forward.
lens_l2_install_lib() {
  local app="$1" id="$2" dir parent new old=""
  lens_l2_binary_only "$app" "$id" || return 0
  lens_l2_lib_ours || return
  dir="$(lens_l2_lib_dir)"
  parent="$(dirname -- "$dir")"
  install -d -m 0755 -- "$parent" || return
  lens_prebinary_trusted "$parent" || { echo "$parent is not root-trusted; not installing Lens's scripts there" >&2; return 1; }
  # What a run that died here left: root's own names in root's folder.
  rm -rf -- "$parent"/.lens-lib-*
  new="$(mktemp -d "$parent/.lens-lib-new-XXXXXX")" || return
  # The sealed release's modes, whatever the caller's umask.
  if ! { cp -R --preserve=mode -- "$app/releases/$id/scripts/." "$new/" && chmod 0755 -- "$new"; }; then
    rm -rf -- "$new"
    return 1
  fi
  if command -v restorecon >/dev/null 2>&1 && ! restorecon -RF -- "$new"; then
    rm -rf -- "$new"
    return 1
  fi
  if [[ -e "$dir" || -L "$dir" ]]; then
    old="$parent/.lens-lib-old-$$"
    mv -T -- "$dir" "$old" || { rm -rf -- "$new"; return 1; }
  fi
  if ! mv -T -- "$new" "$dir"; then
    [[ -z "$old" ]] || mv -T -- "$old" "$dir"
    rm -rf -- "$new"
    return 1
  fi
  [[ -z "$old" ]] || rm -rf -- "$old"
}

# lens_l2_install_system APP ID UNIT_FILE CLI MOTD: install release ID's unit
# (deploy/lens-layout2.service, as lens.service), CLI (a root-owned copy of
# its bin/lens), scripts (lens_l2_install_lib) and motd, relabel them, and
# reload systemd. Each is copied to a temp name beside its target and renamed
# into place.
lens_l2_install_system() {
  local app="$1" id="$2" unit="$3" cli="$4" motd="$5" rel
  rel="$app/releases/$id"
  install -d -m 0755 -- "$(dirname -- "$unit")" || return
  install -m 0644 -- "$rel/deploy/lens-layout2.service" "$unit.new" && mv -f -- "$unit.new" "$unit" || return
  lens_install_cli "$rel/bin/lens" "$cli" root:root || return
  lens_l2_install_lib "$app" "$id" || return
  if [[ -f "$rel/deploy/motd" ]] && ! lens_same_bytes "$rel/deploy/motd" "$motd"; then
    install -m 0644 -- "$rel/deploy/motd" "$motd.new" && mv -f -- "$motd.new" "$motd" || return
  fi
  if command -v restorecon >/dev/null 2>&1; then
    restorecon -F -- "$unit" "$cli" || return
  fi
  systemctl daemon-reload
}

# lens_l2_activate BIN APP ID MODE [HOOK...]: make releases/ID the running
# release. This is the one place the new layout switches releases: update.sh
# (a new release), bootstrap.sh (a fresh install or a re-run) and rollback.sh
# (back to previous) all come here, so the order rules live only here:
#
#   1. Preflight, changing nothing: BIN, a binary root already trusts,
#      verifies releases/ID; lens.service is not masked (it could not be
#      started); no unit file in /etc/systemd/system shadows the one
#      installed; /usr/local/lib/lens is Lens's to replace; in rollback mode
#      ID must be previous. A failure leaves the service running as it was.
#   2. Only then stop lens.service and run HOOK (the access database step,
#      which needs the service stopped). If HOOK fails, nothing has switched:
#      the release that was current starts again.
#   3. Switch current to ID, keeping the release left reachable as previous
#      (MODE deploy: unless it was built from the same commit, which keeps
#      the previous it had; MODE rollback: the release left becomes previous
#      until ID is healthy), write .deployed-revision, install ID's unit and
#      CLI, start, and health-check.
#   4. Healthy: in rollback mode clear previous, so a second rollback never
#      flips back to the release just left. The caller prunes older releases
#      only after a 0 return, so the release to fall back to is kept until
#      the new one is healthy.
#
# Any failure in 2 or 3, or SIGINT, SIGTERM or SIGHUP, switches back: the
# release that was current is verified again with BIN first (one that no
# longer verifies is never switched back to: the service is left stopped and
# the reason printed), then current, previous, .deployed-revision, unit and
# CLI are put back as they were and it is started and health-checked. With
# no other release to fall back to (a fresh install, or a re-run of the
# current release) the service is stopped. Uses L2_UNIT, CLI_TARGET and
# MOTD_FILE. Returns 0 only when ID is current and answers /health.
lens_l2_activate() {
  local bin="$1" app="$2" id="$3" mode="$4" old_cur old_prev
  shift 4
  case "$mode" in
    deploy|rollback) ;;
    *) echo "lens_l2_activate: unknown mode: $mode" >&2; return 1 ;;
  esac
  lens_l2_valid_id "$id" || { echo "not a release id: $id" >&2; return 1; }
  # Resolved once: a BIN spelled through current/ keeps naming the binary
  # root trusted when it was called, whatever current points at later.
  bin="$(readlink -f -- "$bin")" && [[ -f "$bin" && -x "$bin" ]] \
    || { echo "no trusted binary to verify releases with" >&2; return 1; }
  # 1. Preflight.
  if lens_migration_pending "$app"; then lens_migration_refusal "$app" >&2; return 1; fi
  lens_l2_verify "$bin" "$app" "$id" || { echo "releases/$id does not verify; nothing changed" >&2; return 1; }
  if lens_l2_unit_masked lens.service; then
    echo "lens.service is masked, so it could not start on releases/$id; unmask it (systemctl unmask lens.service) and run this again; nothing changed" >&2
    return 1
  fi
  if lens_l2_unit_shadowed lens.service; then
    echo "${LENS_ETC_UNIT_DIR:-/etc/systemd/system}/lens.service would override $L2_UNIT; remove it and run this again; nothing changed" >&2
    return 1
  fi
  if ! lens_l2_lib_ours; then echo "nothing changed" >&2; return 1; fi
  old_cur="$(lens_l2_target "$app" current)"
  old_prev="$(lens_l2_target "$app" previous)"
  if [[ "$mode" == rollback ]] && [[ -z "$old_cur" || "$old_prev" != "$id" || "$old_cur" == "$id" ]]; then
    echo "releases/$id is not the previous release (current: ${old_cur:-none}, previous: ${old_prev:-none}); nothing changed" >&2
    return 1
  fi
  L2A_BIN="$bin" L2A_APP="$app" L2A_ID="$id" L2A_OLD_CUR="$old_cur" L2A_OLD_PREV="$old_prev" L2A_STAGE=stopped
  trap '_lens_l2_activate_undo; exit 130' INT TERM HUP
  # 2. Stop, and the step that needs the service stopped. The stop fails
  # for a unit that is not loaded yet (a fresh install), so its exit status
  # is not the answer: systemd's is.
  systemctl stop lens.service 2>/dev/null || true
  if ! lens_l2_service_stopped; then
    echo "could not confirm that lens.service stopped (systemctl stop and show did not say it is inactive, failed or not loaded); nothing switched" >&2
    _lens_l2_activate_undo
    return 1
  fi
  if (($#)) && ! "$@"; then
    echo "the step before the switch failed: $*" >&2
    _lens_l2_activate_undo
    return 1
  fi
  # 3. Switch, install, start, health.
  # The switch runs even when current already names ID (lens rebuild, a
  # bootstrap re-run of the same tag): it also puts back the bin link and
  # .deployed-revision, and leaves previous alone in that case.
  L2A_STAGE=switched
  if ! lens_l2_switch "$app" "$id"; then
    echo "could not switch current to releases/$id" >&2
    _lens_l2_activate_undo
    return 1
  fi
  if [[ "$mode" == rollback && -n "$old_cur" ]] && ! lens_l2_set_previous "$app" "$old_cur"; then
    echo "could not keep releases/$old_cur as previous" >&2
    _lens_l2_activate_undo
    return 1
  fi
  if ! lens_l2_install_system "$app" "$id" "$L2_UNIT" "$CLI_TARGET" "$MOTD_FILE"; then
    echo "could not install the unit and CLI from releases/$id" >&2
    _lens_l2_activate_undo
    return 1
  fi
  if ! { systemctl enable lens.service && systemctl start lens.service; }; then
    echo "lens.service did not start on releases/$id" >&2
    _lens_l2_activate_undo
    return 1
  fi
  if ! lens_health; then
    echo "releases/$id did not answer /health" >&2
    _lens_l2_activate_undo
    return 1
  fi
  trap - INT TERM HUP
  L2A_STAGE=
  # 4. Healthy.
  if [[ "$mode" == rollback ]]; then
    lens_l2_set_previous "$app" "" || warn "could not clear previous"
  fi
  return 0
}

# lens_l2_service_stopped: 0 only when systemd answers that lens.service is
# inactive or failed, which is also what it answers for a unit that is not
# loaded (LoadState=not-found, ActiveState=inactive). An error (systemctl
# cannot reach systemd) or any other state (active, deactivating, a unit
# whose file was removed while it runs) is 1: the step before the switch
# needs the service stopped, and "could not ask" is not "stopped".
lens_l2_service_stopped() {
  local out k v load="" active=""
  out="$(systemctl show -p LoadState -p ActiveState lens.service 2>/dev/null)" || return 1
  while IFS='=' read -r k v; do
    case "$k" in
      LoadState) load="$v" ;;
      ActiveState) active="$v" ;;
    esac
  done <<<"$out"
  [[ -n "$load" ]] && [[ "$active" == inactive || "$active" == failed ]]
}

# _lens_l2_activate_undo: lens_l2_activate's way back (see there).
_lens_l2_activate_undo() {
  trap - INT TERM HUP
  local app="$L2A_APP" old="$L2A_OLD_CUR" stage="$L2A_STAGE"
  L2A_STAGE=
  case "$stage" in
    stopped)
      # Nothing switched: the release that was current starts again (a
      # fresh install has no unit yet, and nothing to start).
      if [[ -f "$L2_UNIT" ]]; then
        if systemctl start lens.service && lens_health; then
          ok "lens.service started again on releases/${old:-?}; nothing switched"
        else
          warn "lens.service did not come back on releases/${old:-?}; nothing switched; lens logs"
        fi
      fi
      ;;
    switched)
      # The way back moves current only once systemd says the service is
      # stopped, as the way forward does: a release is never switched under
      # a service that may still run, and "stopped" is never claimed unseen.
      systemctl stop lens.service 2>/dev/null || true
      if ! lens_l2_service_stopped; then
        warn "could not confirm that lens.service stopped; not switching back. current is releases/$L2A_ID: lens status, then lens rollback (to releases/${old:-?}) once systemd answers"
        return 0
      fi
      if [[ -z "$old" || "$old" == "$L2A_ID" ]]; then
        warn "no other release to switch back to; lens.service is stopped on releases/$L2A_ID; lens logs"
        return 0
      fi
      warn "switching back to releases/$old"
      if ! lens_l2_verify "$L2A_BIN" "$app" "$old"; then
        warn "releases/$old does not verify; not switching back to it. current is releases/$L2A_ID and lens.service is stopped: lens logs, then lens update --tag <a release>"
        return 0
      fi
      if lens_l2_link "$app" current "releases/$old" && lens_l2_set_previous "$app" "$L2A_OLD_PREV" &&
        lens_l2_write_revision "$app" "$(lens_l2_revision "$app" "$old")" &&
        lens_l2_install_system "$app" "$old" "$L2_UNIT" "$CLI_TARGET" "$MOTD_FILE"; then
        if systemctl start lens.service && lens_health; then
          ok "previous Lens release restored (releases/$old); /health → 200"
        else
          warn "switched back to releases/$old, but it is not answering /health; lens logs"
        fi
      else
        warn "could not switch back to releases/$old; lens logs"
      fi
      ;;
  esac
  return 0
}

# lens_l2_prune BIN APP: delete every release but current and previous.
# Only a release that is still root-trusted all the way down is deleted; any
# other is retired. Fails only when a removal fails.
lens_l2_prune() {
  local bin="$1" app="$2" cur prev d id n=0
  cur="$(lens_l2_target "$app" current)"
  prev="$(lens_l2_target "$app" previous)"
  for d in "$app"/releases/*; do
    [[ -e "$d" || -L "$d" ]] || continue
    id="$(basename -- "$d")"
    [[ "$id" == "$cur" || "$id" == "$prev" ]] && continue
    if [[ -d "$d" && ! -L "$d" ]] && "$bin" internal check-trusted-tree "$d" >/dev/null 2>&1; then
      rm -rf -- "$d" || return
    else
      lens_l2_retire "$app" "$d" || return
    fi
    n=$((n + 1))
  done
  if (( n )); then say "  pruned $n older release(s); kept current${prev:+ and previous}"; fi
  return 0
}

# lens_l2_unit_masked UNIT_NAME: the unit is masked, so systemctl cannot
# enable or start it: a link to /dev/null in /etc/systemd/system (systemctl
# mask), or systemd answering LoadState=masked (a runtime mask in
# /run/systemd/system, an empty unit file). A switch would stop the service,
# switch and only then fail to start it, so the preflight refuses first.
# systemctl unable to answer is not a mask: the stop step then refuses.
lens_l2_unit_masked() {
  local out
  [[ "$(readlink -- "${LENS_ETC_UNIT_DIR:-/etc/systemd/system}/$1" 2>/dev/null)" == /dev/null ]] && return 0
  out="$(systemctl show -p LoadState "$1" 2>/dev/null)" || return 1
  [[ "$out" == LoadState=masked ]]
}

# lens_l2_unit_shadowed UNIT_NAME: a unit file in /etc/systemd/system would
# take precedence over the one installed in /usr/local/lib/systemd/system (a
# mask there is lens_l2_unit_masked's, asked first).
lens_l2_unit_shadowed() {
  local etc="${LENS_ETC_UNIT_DIR:-/etc/systemd/system}/$1"
  [[ -e "$etc" || -L "$etc" ]]
}

# lens_l2_podman BIN APP USER: rootless podman for deep scrapes on the new
# layout. Root edits only its own files (/etc/subuid, /etc/subgid, linger)
# and starts the service's user manager so /run/user/<uid> exists; every
# podman call runs as the service through the runner (lens internal
# podman, lens internal firecrawl). Skipped with SKIP=1 (LENS_UPDATE_SKIP_DEEP / LENS_BOOTSTRAP_SKIP_DEEP).
lens_l2_podman() {
  local bin="$1" app="$2" user="$3" uid changed=0 image
  local -a pod
  if ! command -v podman >/dev/null 2>&1; then
    dnf install -y podman >/dev/null 2>&1 || { warn "podman unavailable; deep scrapes disabled"; return 0; }
  fi
  uid="$(id -u "$user")" || return 0
  if ! grep -q "^${user}:" /etc/subuid 2>/dev/null; then
    usermod --add-subuids 200000-265535 "$user" && ok "added subuid range for $user"
    changed=1
  fi
  if ! grep -q "^${user}:" /etc/subgid 2>/dev/null; then
    usermod --add-subgids 200000-265535 "$user" && ok "added subgid range for $user"
    changed=1
  fi
  loginctl enable-linger "$user" 2>/dev/null || warn "could not enable lingering for $user"
  # The runner refuses podman without the service's /run/user/<uid>: a
  # rootless podman run without it records a /tmp run root that breaks every
  # later call.
  systemctl start "user@${uid}.service" 2>/dev/null || warn "could not start user@${uid}.service"
  pod=("$bin" internal podman --app-dir "$app" --user "$user" --)
  if [[ "$changed" == 1 ]]; then
    "${pod[@]}" system migrate >/dev/null 2>&1 || warn "podman system migrate failed as $user"
  fi
  # What the retired Firecrawl stack left in the service's podman storage
  # (a box migrated from the old layout carries it in .local), removed as
  # the service; nothing once it is gone.
  "$bin" internal firecrawl --app-dir "$app" --user "$user" ||
    warn "could not remove all of the retired Firecrawl stack as $user (lens doctor lists what is left)"
  image="${LENS_DEEP_SCRAPE_IMAGE:-docker.io/selenium/standalone-chrome:latest}"
  if ! "${pod[@]}" image exists "$image" >/dev/null 2>&1; then
    say "  pre-pulling $image for deep scrapes (one-time, ~1 GB)…"
    if "${pod[@]}" pull -q "$image" >/dev/null 2>&1; then
      ok "deep-scrape image pre-seeded"
    else
      warn "could not pre-pull $image; deep scrapes will pull on first use"
    fi
  fi
  return 0
}
