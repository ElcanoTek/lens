#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
#
# rehearse/selinux.sh START: the rehearsal's SELinux check, run on the host
# after the boxes. SELinux policy is the host kernel's, and so is the audit
# log its denials land in: a box (a container) has neither, so the check
# cannot run inside one. START is the run's start (seconds since the epoch),
# so only denials raised while the rehearsal ran count.
#
# Prints SKIP and exits 0 when the host is not enforcing or its audit log
# cannot be read (rootless users usually cannot: run as a user who can, or
# set REHEARSE_AUDIT_LOG to a readable copy). Exits 1 on any AVC or USER_AVC
# denial naming lens or podman, and on any ausearch error.
set -euo pipefail

start="${1:?usage: selinux.sh START_EPOCH_SECONDS}"
[[ "$start" =~ ^[0-9]+$ ]] || { echo "  FAIL  selinux.sh: START must be seconds since the epoch, got $start" >&2; exit 1; }
log="${REHEARSE_AUDIT_LOG:-/var/log/audit/audit.log}"

mode="$(getenforce 2>/dev/null || echo unavailable)"
if [[ "$mode" != Enforcing ]]; then
  echo "  SKIP  SELinux enforcing: this host is not enforcing (getenforce: $mode); the policy paths are checked only on an enforcing RHEL or Fedora host"
  exit 0
fi
if ! command -v ausearch >/dev/null 2>&1 || [[ ! -r "$log" ]]; then
  echo "  SKIP  SELinux is enforcing but $log cannot be read here (or ausearch is missing); denials not checked"
  exit 0
fi

# ausearch reads -ts in the locale's date format: pin the C locale for both.
rc=0
denials="$(LC_ALL=C ausearch -if "$log" -m AVC,USER_AVC \
  -ts "$(LC_ALL=C date -d "@$start" +%x)" "$(LC_ALL=C date -d "@$start" +%T)" 2>&1)" || rc=$?
# ausearch exits 1 both for no match and for any error: only its own
# "<no matches>" means none.
if [[ $rc -ne 0 ]]; then
  if [[ "$denials" != *"<no matches>"* ]]; then
    printf '%s\n' "$denials"
    echo "  FAIL  ausearch failed (exit $rc), so denials could not be read"
    exit 1
  fi
elif grep -E 'lens|podman' <<<"$denials"; then
  echo "  FAIL  SELinux denied lens or podman during the rehearsal"
  exit 1
fi
echo "  ok    SELinux enforcing: no AVC or USER_AVC denial for lens or podman since the rehearsal started"
