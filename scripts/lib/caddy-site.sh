#!/usr/bin/env bash

# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.

# Sourceable Caddy site planning helpers. The primary Caddyfile's import paths
# are relative to that file, not to bootstrap's working directory.
# Compatibility identifier for already-installed site blocks. Do not change:
# bootstrap must recognize and clean up copies written by older releases.
LENS_CADDY_MARKER='# Caddy site block for Lens, imported by /etc/caddy/Caddyfile via'

lens_caddy_is_ours() {
  local path=$1 first
  [[ -f $path && ! -L $path ]] || return 1
  IFS= read -r first < "$path" || true
  [[ $first == "$LENS_CADDY_MARKER" ]]
}

lens_caddy_imports() {
  local file=$1 line rest pattern tail quote
  [[ -f $file ]] || return 0
  while IFS= read -r line || [[ -n $line ]]; do
    [[ $line =~ ^[[:space:]]*import[[:space:]]+(.+)$ ]] || continue
    rest=${BASH_REMATCH[1]}
    if [[ ${rest:0:1} == '"' || ${rest:0:1} == "'" ]]; then
      quote=${rest:0:1}
      rest=${rest:1}
      [[ $rest == *"$quote"* ]] || continue
      pattern=${rest%%"$quote"*}
      tail=${rest#*"$quote"}
      [[ $tail =~ ^[[:space:]]*(#.*)?$ ]] || continue
    else
      pattern=${rest%%[[:space:]]*}
    fi
    [[ -n $pattern ]] && printf '%s\n' "$pattern"
  done < "$file"
}

lens_caddy_candidate() {
  local file=$1 pattern=$2 directory glob name
  directory=$(dirname -- "$pattern")
  glob=$(basename -- "$pattern")
  # We only synthesize names for globs in concrete directories. Unsupported
  # import forms get a separate, explicit import rather than a guessed path.
  case $directory in *'*'*|*'?'*|*'['*) return 1 ;; esac
  case $glob in *'*'*|*'?'*|*'['*) ;; *) return 1 ;; esac
  if [[ $directory != /* ]]; then
    directory=$(dirname -- "$file")/$directory
  fi
  directory=$(realpath -m -- "$directory") || return 1
  name=${glob//\*/lens}
  name=${name//\?/x}
  # A broad '*' can load the conventional .caddy name; a suffix glob such
  # as '*.caddyfile' naturally yields lens.caddyfile instead.
  [[ $glob == '*' ]] && name=lens.caddy
  # This is intentionally a shell glob match, not string equality.
  # shellcheck disable=SC2053
  [[ $name == $glob ]] || return 1
  printf '%s/%s\n' "$directory" "$name"
}

lens_caddy_plan() {
  local file=$1 pattern candidate
  LENS_CADDY_TARGET=''
  LENS_CADDY_ADD_IMPORT=0
  LENS_CADDY_CANDIDATES=()
  while IFS= read -r pattern; do
    candidate=$(lens_caddy_candidate "$file" "$pattern") || continue
    LENS_CADDY_CANDIDATES+=("$candidate")
  done < <(lens_caddy_imports "$file")
  # Keep the already-loaded hand-installed block in preference to creating a
  # second one. An occupied, unmarked candidate is never overwritten.
  for candidate in "${LENS_CADDY_CANDIDATES[@]}"; do
    if lens_caddy_is_ours "$candidate"; then
      LENS_CADDY_TARGET=$candidate
      return 0
    fi
  done
  for candidate in "${LENS_CADDY_CANDIDATES[@]}"; do
    if [[ ! -e $candidate && ! -L $candidate ]]; then
      LENS_CADDY_TARGET=$candidate
      return 0
    fi
  done
  LENS_CADDY_TARGET=$(realpath -m -- "$(dirname -- "$file")/conf.d/lens.caddy") || return 1
  # Read by the sourcing installer (and fixture tests).
  # shellcheck disable=SC2034
  LENS_CADDY_ADD_IMPORT=1
  [[ ! -e $LENS_CADDY_TARGET && ! -L $LENS_CADDY_TARGET ]] ||
    lens_caddy_is_ours "$LENS_CADDY_TARGET"
}

lens_caddy_remove_stale() {
  local file=$1 target=$2 candidate dir path
  local -A directories=()
  for candidate in "${LENS_CADDY_CANDIDATES[@]}" \
    "$(dirname -- "$file")/conf.d/lens.caddy" \
    "$(dirname -- "$file")/Caddyfile.d/lens.caddyfile"; do
    dir=$(dirname -- "$candidate")
    [[ -d $dir && ! -L $dir ]] && directories["$dir"]=1
  done
  for dir in "${!directories[@]}"; do
    while IFS= read -r -d '' path; do
      [[ $path == "$target" ]] && continue
      if lens_caddy_is_ours "$path"; then
        rm -- "$path" || return 1
        printf '%s\n' "$path"
      fi
    done < <(find "$dir" -maxdepth 1 -type f -print0)
  done
}

lens_caddy_adapted_has_site() {
  local json=$1 host=$2 upstream=$3
  jq -e --arg host "$host" --arg upstream "$upstream" '
    any(.apps.http.servers[]?.routes[]?;
      any(.match[]?.host[]?; . == $host) and
      ([.. | objects | select(.handler? == "reverse_proxy") |
        .upstreams[]?.dial] | index($upstream) != null))
  ' "$json" >/dev/null
}

# lens_caddy_ensure_global FILE [EMAIL] keeps one global options block (the
# bare `{ ... }` that must come first in the Caddyfile) holding `admin off`
# and `servers { protocols h1 h2 }`, plus `email EMAIL` when given and no
# email is set yet. `admin off` closes Caddy's unauthenticated admin API
# (localhost:2019 by default, which returns and replaces the whole config):
# nothing here uses it, and anything on the box that can be made to send a
# request to localhost could. Without it there is no live `caddy reload`;
# Caddy picks up a changed Caddyfile on restart. An `admin` option already
# in the block is hand-written and kept. HTTP/1.1 and HTTP/2 only: Caddy
# otherwise advertises HTTP/3 (Alt-Svc h3) on UDP 443, which bootstrap's
# firewall (the https service: TCP 443) never opens, so every browser tries
# QUIC, times out and falls back on each fresh visit. An existing global block is extended, never duplicated (Caddy rejects
# two), and the file is rewritten only when something changes. Returns 3,
# leaving the protocols alone, when the block already has a `servers` option
# without `protocols`: that is hand-written and is not guessed at.
lens_caddy_ensure_global() {
  local file=$1 email=${2:-} out rc=0
  out=$(mktemp "$(dirname -- "$file")/.Caddyfile.XXXXXX") || return 1
  awk -v email="$email" '
    # code: the line without its comment (# at the start or after a space).
    function code(s) { sub(/(^|[[:space:]])#.*$/, "", s); sub(/^[[:space:]]+/, "", s); sub(/[[:space:]]+$/, "", s); return s }
    function block() {
      if (email != "" && !has_email) printf "\temail %s\n", email
      if (!has_admin) printf "\tadmin off\n"
      if (!has_servers) printf "\tservers {\n\t\tprotocols h1 h2\n\t}\n"
    }
    { line[NR] = $0 }
    END {
      first = 0
      for (i = 1; i <= NR; i++) if (code(line[i]) != "") { first = i; break }
      start = 0; end = 0
      if (first && code(line[first]) ~ /^\{[[:space:]]*$/) {
        start = first; depth = 0
        for (i = start; i <= NR; i++) {
          s = code(line[i])
          if (i > start && depth == 1) {
            if (s ~ /^email([[:space:]]|$)/) has_email = 1
            if (s ~ /^admin([[:space:]{]|$)/) has_admin = 1
            if (s ~ /^servers([[:space:]{]|$)/) has_servers = 1
          }
          if (s ~ /^protocols([[:space:]]|$)/) has_protocols = 1
          depth += gsub(/\{/, "{", s) - gsub(/\}/, "}", s)
          if (depth == 0) { end = i; break }
        }
        if (!end) { start = 0 }
      }
      if (has_servers && !has_protocols) exitcode = 3
      if (start) {
        for (i = 1; i < end; i++) print line[i]
        block()
        for (i = end; i <= NR; i++) print line[i]
      } else {
        for (i = 1; i < first; i++) print line[i]
        print "{"; block(); print "}"
        if (first) { print ""; for (i = first; i <= NR; i++) print line[i] }
      }
      exit exitcode
    }
  ' "$file" > "$out" || rc=$?
  if [[ $rc != 0 && $rc != 3 ]]; then rm -f -- "$out"; return 1; fi
  # sha256sum (coreutils), not cmp: a minimal RHEL has no diffutils. A
  # comparison that fails counts as a change (the same bytes are put back).
  local sum_out sum_file
  if sum_out="$(sha256sum < "$out")" && sum_file="$(sha256sum < "$file")" && [[ "$sum_out" == "$sum_file" ]]; then
    rm -f -- "$out"
  else
    # Keep the mode and the owner/group: a root:caddy 0640 file must stay
    # readable by the caddy user after the swap.
    chmod --reference="$file" -- "$out" && chown --reference="$file" -- "$out" &&
      mv -f -- "$out" "$file" || { rm -f -- "$out"; return 1; }
    if command -v restorecon >/dev/null 2>&1; then restorecon -- "$file" >/dev/null 2>&1 || true; fi
  fi
  return "$rc"
}
