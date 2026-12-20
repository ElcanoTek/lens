#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
# scripts/rollback.sh: `lens rollback` on the new layout (F-127 redesign,
# R8). Run as root from the current release folder by the operator CLI.
#
# Switches current back to previous (a layout-2 release folder that still
# verifies), installs that release's unit and CLI, restarts and
# health-checks, and clears previous, so a second rollback never flips back
# to the release just left. No snapshot of a live tree is restored. With no
# previous it refuses and changes nothing.

set -euo pipefail
umask 022

APP_DIR="${APP_DIR:-${LENS_APP_DIR:-/opt/lens}}"
CLI_TARGET="${LENS_CLI_TARGET:-/usr/local/bin/lens}"
MOTD_FILE="${LENS_MOTD_FILE:-/etc/motd}"
SERVICE="lens.service"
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

layout_rc=0
lens_layout2_home "$APP_DIR" || layout_rc=$?
[[ "$layout_rc" == 0 ]] || die "$APP_DIR has no release folders to roll back between"
L2_UNIT="${LENS_L2_UNIT_DIR:-/usr/local/lib/systemd/system}/lens.service"
cur="$(lens_l2_target "$APP_DIR" current)"
prev="$(lens_l2_target "$APP_DIR" previous)"
[[ -n "$prev" ]] || die "no previous release to roll back to (current is releases/${cur:-?})"
[[ "$prev" != "$cur" ]] || die "previous is the current release (releases/$cur)"
# The binary that checks previous is one root already trusts: the current
# release's, never previous's own, which runs as root only once it verifies.
CUR_BIN="$(lens_l2_current_bin "$APP_DIR")" \
  || die "$APP_DIR/current/bin/lens is not root-trusted; not rolling back"
lens_l2_verify "$CUR_BIN" "$APP_DIR" "$prev" || die "releases/$prev does not verify; not rolling back to it"
if lens_l2_unit_shadowed lens.service; then
  die "${LENS_ETC_UNIT_DIR:-/etc/systemd/system}/lens.service would override $L2_UNIT; remove it first"
fi

say "▸ Rolling back: releases/$cur → releases/$prev"
systemctl stop "$SERVICE"
lens_l2_link "$APP_DIR" current "releases/$prev" || die "could not switch current to releases/$prev"
lens_l2_set_previous "$APP_DIR" "" || warn "could not clear previous"
lens_l2_write_revision "$APP_DIR" "$(lens_l2_revision "$APP_DIR" "$prev")" || warn "could not write .deployed-revision"
lens_l2_install_system "$APP_DIR" "$prev" "$L2_UNIT" "$CLI_TARGET" "$MOTD_FILE" \
  || die "could not install the unit and CLI from releases/$prev; current is releases/$prev"
systemctl start "$SERVICE"
lens_health || die "Lens readiness failed on releases/$prev; lens logs (releases/$cur is still there: lens update --tag, or lens rebuild)"
ok "rolled back to releases/$prev; lens /health → 200"
