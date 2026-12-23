#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.

# root-gate.sh [DIR]: the F-127 redesign's grep gate over what root runs on a
# box (install.sh, scripts/*.sh, scripts/lib/*.sh) and what root installs
# (deploy/*), in DIR (default: this checkout). Run by `make ci`.
#
# Root acts on the service's files (S: managed-files, data, .local, .config,
# .cache, /var/lib/lens, the spool) only by running a process as the service,
# and writes only where nobody else can (T). These shapes break that, so any
# of them in code (comment lines are skipped) fails the gate:
#   chown -R                      follows what the service planted (R1)
#   chown of .env, or a shell     root writes .env only through lens env set,
#     redirection or tee into it  by rename in a root-trusted folder (R9)
#   rsync into $APP_DIR           the home is release folders, switched by
#                                 rename, never synced over (R4)
#   StateDirectory= (and Cache-,  systemd chowns them recursively as root on
#     Logs-, Configuration-,      every start (R2)
#     Runtime-)
#   cp or rm on an S path         root never reads, copies or deletes the
#                                 service's files (R2; the purge of retired
#                                 trees is Go, by descriptor)
#   mktemp without a T parent     a template under a named folder (or
#                                 lens_mktemp, in root-only /run/lens-deploy),
#                                 never /tmp, $TMPDIR, mktemp's default, the
#                                 working directory or an S path (R1)
# A check that is right to fail on a line is not silenced here: change the
# line, or, if the rule is wrong, the rule and its test
# (internal/deploytest/rootgate_test.go).
set -euo pipefail

dir="${1:-$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)}"
cd -- "$dir"

# CI-only helpers, the vendored shared scripts and this gate (whose rules
# name what they match): root never runs them on a box. Every other script
# is gated, so a new root script is covered by default.
skip='^scripts/(flag-sync|stack-check|retry-transient|release-[a-z-]+|bsl-change-date|root-gate)\.sh$'

files=()
for f in install.sh scripts/*.sh scripts/lib/*.sh deploy/*; do
  [[ -f "$f" ]] || continue
  [[ "$f" =~ $skip ]] && continue
  files+=("$f")
done
[[ ${#files[@]} -gt 0 ]] || { echo "root-gate: nothing to check in $dir" >&2; exit 1; }

# code: every line of every file as FILE:LINE:TEXT, backslash continuations
# joined onto the line they start on, comment-only lines dropped.
code() {
  awk '
    FNR == 1 { buf = ""; start = 0 }
    {
      line = $0
      if (buf == "") {
        start = FNR
        t = line; sub(/^[ \t]+/, "", t)
        if (substr(t, 1, 1) == "#") next   # a comment never continues
      }
      if (line ~ /\\$/) { buf = buf substr(line, 1, length(line) - 1) " "; next }
      line = buf line; buf = ""
      t = line; sub(/^[ \t]+/, "", t)
      if (t == "" || substr(t, 1, 1) == "#") next
      print FILENAME ":" start ":" line
    }' "${files[@]}"
}

S='(managed-files|/data([/"[:space:]]|$)|/\.local([/"[:space:]]|$)|/\.config([/"[:space:]]|$)|/\.cache([/"[:space:]]|$)|/var/lib/lens|STATE_DIR|/spool([/"[:space:]]|$))'
# mktemp's options that name no folder: -d, -q, -u, alone or together, and
# their long forms, --suffix included.
MKFLAGS='[[:space:]]+(-[dqu]+|--(directory|quiet|dry-run|suffix(=[^[:space:]]*)?))'
rules=(
  'chown -R|\bchown\b[^;&|]*[[:space:]](-[a-zA-Z]*R[a-zA-Z]*|--recursive)\b'
  'chown of .env|\bchown\b[^;&|]*(\.env|ENV_FILE)\b'
  'shell redirection into .env|[^0-9&]>>?[[:space:]]*"?[^[:space:];&|]*(\.env|ENV_FILE)\b'
  'tee into .env|\btee\b[^;&|]*(\.env|ENV_FILE)\b'
  'rsync into $APP_DIR|\brsync\b[^;&|]*(\$\{?APP_DIR|\$\{?HOME_DIR|/opt/lens([/"[:space:]]|$))'
  '*Directory= in a unit|(State|Cache|Logs|Configuration|Runtime)Directory='
  'cp on an S path|(^|[^[:alnum:]_.-])cp[[:space:]][^;&|]*'"$S"
  'rm -r on an S path|(^|[^[:alnum:]_.-])rm[[:space:]]([^;&|]*[[:space:]])?(-[a-zA-Z]*[rR][a-zA-Z]*|--recursive)([[:space:]][^;&|]*)?'"$S"
  'rm -r on an S path|(^|[^[:alnum:]_.-])rm[[:space:]][^;&|]*'"$S"'[^;&|]*[[:space:]](-[a-zA-Z]*[rR][a-zA-Z]*|--recursive)([[:space:];&|)]|$)'
  'mktemp in /tmp or $TMPDIR|(^|[^[:alnum:]_])mktemp\b[^;&|)]*(/tmp|/var/tmp|TMPDIR|--tmpdir|[[:space:]]-t\b)'
  'mktemp without a T parent|(^|[^[:alnum:]_])mktemp('"$MKFLAGS"')*[[:space:]]*($|[;&|)])'
  'mktemp outside a named folder|(^|[^[:alnum:]_])mktemp('"$MKFLAGS"')*[[:space:]]+(--[[:space:]]+)?["'"'"']?[^"'"'"'$/[:space:]-]'
  'mktemp in an S path|(^|[^[:alnum:]_])mktemp\b[^;&|)]*'"$S"
)
# The one sanctioned default: lens_mktemp's own definition, which names its
# root-only folder with -p.
allow='^scripts/lib/deploy\.sh:[0-9]+:[[:space:]]*mktemp -p "\$LENS_DEPLOY_TMP" "\$@"$'

lines="$(code)"
fail=0

# check NAME RE: report every line RE matches. grep's 1 (no match) is the
# only status taken as "nothing found": anything else (a bad pattern, grep
# missing or failing) stops the gate, so a rule that was not evaluated can
# never pass.
check() {
  local name="$1" re="$2" hits rc=0 hit
  hits="$(grep -E -- "$re" <<<"$lines")" || rc=$?
  if [[ "$rc" -gt 1 ]]; then
    echo "root-gate: grep failed (exit $rc) on rule: $name" >&2
    exit 2
  fi
  while IFS= read -r hit; do
    [[ -n "$hit" ]] || continue
    [[ "$hit" =~ $allow ]] && continue
    printf 'root-gate: %s: %s\n' "$name" "$hit" >&2
    fail=1
  done <<<"$hits"
}

for rule in "${rules[@]}"; do
  check "${rule%%|*}" "${rule#*|}"
done
# A mktemp -p must name the deploy folder: lens_mktemp is the way to it.
check 'mktemp -p outside lens_mktemp' '(^|[^[:alnum:]_])mktemp\b[^;&|)]*[[:space:]]-p\b'

if [[ "$fail" != 0 ]]; then
  echo "root-gate: FAILED (see scripts/root-gate.sh for what each rule protects)" >&2
  exit 1
fi
echo "root-gate: ok (${#files[@]} files)"
