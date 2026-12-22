#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
# scripts/rollback.sh: `lens rollback` on the new layout (F-127 redesign,
# R8). Run as root from the current release folder by the operator CLI.
#
# Switches current back to previous (a layout-2 release folder that still
# verifies), installs that release's unit and CLI, restarts and
# health-checks, and clears previous, so a second rollback never flips back
# to the release just left. When previous fails its health check the
# release that was current is put back, as after a failed update: the
# switch, its order and the way back are lens_l2_activate's
# (scripts/lib/layout2.sh), shared with update.sh and bootstrap.sh. No
# snapshot of a live tree is restored. With no previous it refuses and
# changes nothing.

set -euo pipefail
umask 022

APP_DIR="${APP_DIR:-${LENS_APP_DIR:-/opt/lens}}"
# shellcheck disable=SC2034  # read by lens_l2_activate (lib/layout2.sh)
CLI_TARGET="${LENS_CLI_TARGET:-/usr/local/bin/lens}"
# shellcheck disable=SC2034  # read by lens_l2_activate (lib/layout2.sh)
MOTD_FILE="${LENS_MOTD_FILE:-/etc/motd}"
case "${1:-}" in
  "") ;;
  --help|-h) echo 'Usage: lens rollback (switch back to the previous release folder and restart)'; exit 0 ;;
  *) echo "Unknown argument: $1" >&2; exit 2 ;;
esac
SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=lib/deploy.sh
. "$SCRIPT_DIR/lib/deploy.sh"
# shellcheck source=lib/layout2.sh
. "$SCRIPT_DIR/lib/layout2.sh"
APP_DIR="$(lens_clean_dir "$APP_DIR")"

say()  { printf '%s\n' "$*"; }
ok()   { printf '✓ %s\n' "$*"; }
warn() { printf '! %s\n' "$*" >&2; }
die()  { printf '✗ %s\n' "$*" >&2; exit 1; }

[[ $EUID -eq 0 || "${LENS_UPDATE_TEST_NONROOT:-0}" == 1 ]] || die "run as root: sudo lens rollback"
lens_lock "$@"

if lens_migration_pending "$APP_DIR"; then
  lens_migration_refusal "$APP_DIR" >&2
  die "not rolling back a box lens migrate-layout is part way through"
fi
layout_rc=0
lens_layout2_home "$APP_DIR" || layout_rc=$?
[[ "$layout_rc" == 0 ]] || die "$APP_DIR has no release folders to roll back between"
# shellcheck disable=SC2034  # read by lens_l2_activate (lib/layout2.sh)
L2_UNIT="${LENS_L2_UNIT_DIR:-/usr/local/lib/systemd/system}/lens.service"
cur="$(lens_l2_target "$APP_DIR" current)"
prev="$(lens_l2_target "$APP_DIR" previous)"
[[ -n "$prev" ]] || die "no previous release to roll back to (current is releases/${cur:-?})"
[[ "$prev" != "$cur" ]] || die "previous is the current release (releases/$cur)"
# The binary that checks previous (and, on the way back, current) is one
# root already trusts: the current release's, never previous's own, which
# runs as root only once it verifies.
CUR_BIN="$(lens_l2_current_bin "$APP_DIR")" \
  || die "$APP_DIR/current/bin/lens is not root-trusted; not rolling back"

say "▸ Rolling back: releases/$cur → releases/$prev"
lens_l2_activate "$CUR_BIN" "$APP_DIR" "$prev" rollback \
  || die "rollback to releases/$prev failed (see above)"
ok "rolled back to releases/$prev; lens /health → 200"
