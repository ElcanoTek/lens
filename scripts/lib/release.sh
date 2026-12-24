#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
# scripts/lib/release.sh — signed release download and verification for
# Elcano Lens. Sourced by bootstrap.sh and update.sh, after
# scripts/lib/deploy.sh (lens_mktemp).
#
# Releases are public: everything comes over HTTPS from the GitHub Releases
# of ElcanoTek/lens, with no token, SSH key or git. GITHUB_TOKEN (or
# GH_TOKEN), when set, only raises the API's rate limit.
#
# Checks, in order, before a release binary is used (it is not even chmod +x
# until they pass):
#   1. The cosign binary matches the SHA-256 digest pinned in cosign.lock, the
#      one beside this library: the current release's scripts/cosign.lock, or
#      /usr/local/lib/lens/cosign.lock. Never one from a release that has not
#      passed yet (a bootstrap.sh handed a verified release checks it again
#      with that release's own pin).
#   2. SHA256SUMS carries a valid keyless Sigstore bundle signed by Lens's
#      release workflow on main.
#   3. The binary (lens-linux-${arch}) and release.json match the signed sums.
#   4. release.json names the requested tag, a commit, and layout 2.
#   5. The binary itself carries a valid keyless Sigstore bundle signed by
#      Lens's release workflow on main.
#   6. Everything is staged and verified inside a private 0700 directory whose
#      parent chain cannot be written or renamed by unprivileged users: root's
#      deploy temp dir (lens_mktemp), never the shared /tmp.
#
# install.sh, which runs before any release is on the box, makes the same
# checks on its own (internal/deploytest keeps its pins equal to these).
#
# Needs: curl, sha256sum, awk. Not git, not Go, not Make.

LENS_RELEASE_REPO="${LENS_RELEASE_REPO:-ElcanoTek/lens}"
LENS_RELEASE_IDENTITY="${LENS_RELEASE_IDENTITY:-https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main}"
LENS_RELEASE_ISSUER="${LENS_RELEASE_ISSUER:-https://token.actions.githubusercontent.com}"
LENS_COSIGN_CACHE="${LENS_COSIGN_CACHE:-/var/cache/lens-cosign}"
# The pin this library trusts: scripts/cosign.lock beside scripts/lib.
LENS_COSIGN_LOCK="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)/cosign.lock"

# Download ceilings: a hostile or broken server cannot fill the disk.
LENS_RELEASE_MAX_META=$((4 << 20))
LENS_RELEASE_MAX_BINARY=$((512 << 20))

# lens_release_get URL OUT MAX — download URL to OUT (0600) under a size
# ceiling; a failed or oversized transfer leaves no partial file behind.
lens_release_get() {
  local url="$1" out="$2" max="$3"
  rm -f "$out"
  if ! curl -fsSL --retry 3 --max-filesize "$max" -o "$out" "$url"; then
    rm -f "$out"
    return 1
  fi
  if [[ "$(stat -c %s "$out" 2>/dev/null || echo 0)" -gt "$max" ]]; then
    rm -f "$out"
    echo "${url##*/} is larger than ${max} bytes — refusing it" >&2
    return 1
  fi
  chmod 0600 "$out"
}

# lens_release_arch — this box's release architecture (amd64|arm64), or fail.
lens_release_arch() {
  case "${LENS_RELEASE_ARCH:-$(uname -m)}" in
    x86_64|amd64)  printf 'amd64' ;;
    aarch64|arm64) printf 'arm64' ;;
    *) echo "no lens release is published for $(uname -m) (amd64 and arm64 are)" >&2; return 1 ;;
  esac
}

lens_release_base_url() {
  printf '%s' "${LENS_RELEASE_BASE_URL:-https://github.com/${LENS_RELEASE_REPO}/releases/download}"
}

# lens_release_valid_tag TAG: TAG is spelled as a release tag.
lens_release_valid_tag() {
  [[ "$1" =~ ^v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[1-9][0-9]*$ ]]
}

# lens_release_api URL: GET a GitHub API URL; the body on stdout. The token
# goes only to https://api.github.com, on curl's stdin (never argv, which ps
# shows). A token GitHub refuses (expired, revoked) is not needed for a public
# repository, so the request is made again without it.
lens_release_api() {
  local url="$1" token="${GITHUB_TOKEN:-${GH_TOKEN:-}}"
  local -a get=(curl -fsSL --retry 3 --max-filesize "$LENS_RELEASE_MAX_META" -H 'Accept: application/vnd.github+json')
  if [[ -n "$token" && "$url" == https://api.github.com/* ]]; then
    if [[ "$token" =~ ^[A-Za-z0-9_.-]+$ ]]; then
      if printf 'header = "Authorization: Bearer %s"\n' "$token" | "${get[@]}" --config - "$url"; then return 0; fi
      echo "GitHub refused the request with GITHUB_TOKEN/GH_TOKEN; trying without it" >&2
    else
      echo "ignoring GITHUB_TOKEN/GH_TOKEN: it is not spelled as a GitHub token" >&2
    fi
  fi
  "${get[@]}" "$url"
}

# lens_release_latest_tag — the newest PUBLISHED release (its assets are
# uploaded before the release object is published, so this never names a
# release that is still building).
lens_release_latest_tag() {
  local json tag
  json="$(lens_release_api "${LENS_RELEASE_LATEST_URL:-https://api.github.com/repos/${LENS_RELEASE_REPO}/releases/latest}")" || return 1
  tag="$(printf '%s' "$json" | grep -o '"tag_name"[[:space:]]*:[[:space:]]*"[^"]*"' | head -n1 | sed 's/.*"\([^"]*\)"$/\1/')"
  lens_release_valid_tag "$tag" || { echo "unexpected latest release tag: ${tag:-none}" >&2; return 1; }
  printf '%s' "$tag"
}

# lens_release_private_dir DIR — DIR is a directory owned by this user, mode
# 0700, and every directory above it is owned by root or this user and is
# either closed to group/other writes or sticky (others cannot rename an entry
# they do not own).
lens_release_private_dir() {
  local dir me owner mode p
  dir="$(readlink -f "$1")" || return 1
  me="$(id -u)"
  read -r owner mode < <(stat -c '%u %a' "$dir") || return 1
  if [[ ! -d "$dir" || -L "$dir" || "$owner" != "$me" || "$mode" != "700" ]]; then
    echo "staging dir $dir must be a directory owned by uid $me with mode 0700 — refusing it" >&2
    return 1
  fi
  p="$dir"
  while [[ "$p" != "/" ]]; do
    p="$(dirname "$p")"
    read -r owner mode < <(stat -c '%u %a' "$p") || return 1
    if [[ "$owner" != "0" && "$owner" != "$me" ]]; then
      echo "staging dir $dir sits under $p, owned by uid $owner — another user could replace it" >&2
      return 1
    fi
    # %a is octal: 4 digits when a special bit is set (1777 = sticky).
    if (( (8#$mode & 8#022) != 0 && (8#$mode & 8#1000) == 0 )); then
      echo "staging dir $dir sits under $p (mode $mode), which others can write to — they could replace it" >&2
      return 1
    fi
  done
}

# lens_release_cosign [CACHE_DIR] — print the path of the pinned cosign,
# downloading it when the cached copy is absent or not the pinned bytes. The
# digest in cosign.lock is checked on every call.
lens_release_cosign() {
  local cache="${1:-$LENS_COSIGN_CACHE}" lock="$LENS_COSIGN_LOCK" arch ver want path tmp
  [[ -r "$lock" ]] || { echo "missing $lock" >&2; return 1; }
  arch="$(lens_release_arch)" || return 1
  ver="$(awk '$1=="version"{print $2}' "$lock")"
  want="$(awk -v k="linux/$arch" '$1==k{print $2}' "$lock")"
  [[ -n "$ver" && ${#want} -eq 64 ]] || { echo "cosign.lock has no pin for linux/$arch" >&2; return 1; }
  install -d -m 0700 "$cache" && chmod 0700 "$cache" || return 1
  lens_release_private_dir "$cache" || return 1
  path="$cache/cosign-${ver}-linux-${arch}"
  if [[ -f "$path" ]] && [[ "$(sha256sum "$path" | awk '{print $1}')" == "$want" ]]; then
    printf '%s' "$path"; return 0
  fi
  tmp="${path}.download"
  lens_release_get "${LENS_COSIGN_URL:-https://github.com/sigstore/cosign/releases/download/${ver}}/cosign-linux-${arch}" "$tmp" "$LENS_RELEASE_MAX_BINARY" || return 1
  if [[ "$(sha256sum "$tmp" | awk '{print $1}')" != "$want" ]]; then
    rm -f "$tmp"
    echo "downloaded cosign ${ver} does not match the digest pinned in cosign.lock — refusing to run it" >&2
    return 1
  fi
  chmod 0755 "$tmp" && mv -f "$tmp" "$path" && printf '%s' "$path"
}

# lens_release_verify_blob COSIGN FILE — FILE's .sigstore.json bundle must be
# a signature by the release identity.
lens_release_verify_blob() {
  local cosign="$1" file="$2" extra=()
  [[ -f "${file}.sigstore.json" ]] || { echo "no signature for ${file##*/} — refusing an unsigned release" >&2; return 1; }
  [[ -n "${LENS_SIGSTORE_TRUSTED_ROOT:-}" ]] && extra=(--trusted-root "$LENS_SIGSTORE_TRUSTED_ROOT")
  "$cosign" verify-blob --bundle "${file}.sigstore.json" \
    --certificate-identity "$LENS_RELEASE_IDENTITY" \
    --certificate-oidc-issuer "$LENS_RELEASE_ISSUER" "${extra[@]}" "$file" >/dev/null 2>&1 \
    || { echo "signature verification FAILED for ${file##*/} (signer must be ${LENS_RELEASE_IDENTITY})" >&2; return 1; }
}

# lens_release_older TAG VERSION — TAG (vYYYY.MM.DD.N) is older than the
# stamped VERSION a lens binary reports (YYYY.MM.DD.N[+…]). A source build
# ahead of a tag (YYYY.MM.DD.N+M.g<sha>) is newer than that tag itself. An
# unstamped version (dev…) compares as nothing: not a downgrade.
lens_release_older() {
  local t="${1#v}" raw="${2#v}" c
  raw="${raw%% *}"
  c="${raw%%+*}"
  [[ "$c" =~ ^[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[0-9]+$ ]] || return 1
  if [[ "$t" == "$c" ]]; then
    [[ "$raw" =~ \+[1-9][0-9]*\.g ]]
    return
  fi
  [[ "$(printf '%s\n%s\n' "$t" "$c" | sort -V | head -n1)" == "$t" ]]
}

# lens_release_refuse_downgrade TAG CURRENT: fail, saying so, when TAG is
# older than CURRENT, what the box runs: the current release's tag, or for a
# release built from source the version its binary reports. "Latest" is only
# what GitHub's API answers, so without this a stale or replayed answer could
# take a box back to a release with known holes. The callers skip it for a
# tag the operator named (--tag) or --allow-downgrade.
lens_release_refuse_downgrade() {
  lens_release_older "$1" "$2" || return 0
  echo "refusing automatic downgrade from ${2#v} to older release $1 (pass --tag $1 or --allow-downgrade to go back)" >&2
  return 1
}

# lens_release_layout_ok TAG RELEASE_JSON: the signed release.json must say
# "layout": 2. Every release published before the release folders does not,
# and its CLI, unit and scripts must never come back to such a box.
lens_release_layout_ok() {
  grep -Eq '"layout"[[:space:]]*:[[:space:]]*2([^0-9]|$)' "$2" && return 0
  echo "release $1 predates the layout-2 release folders (its signed release.json does not say \"layout\": 2); refusing it" >&2
  return 1
}

# lens_release_commit DIR: the commit DIR/release.json (verified) names.
lens_release_commit() {
  local sha
  sha="$(grep -oE '"commit"[[:space:]]*:[[:space:]]*"[0-9a-f]{40}"' "$1/release.json" | grep -oE '[0-9a-f]{40}')" || return 1
  [[ "$sha" =~ ^[0-9a-f]{40}$ ]] && printf '%s' "$sha"
}

# lens_release_files ARCH: the files of a release a box downloads.
lens_release_files() {
  printf '%s\n' SHA256SUMS SHA256SUMS.sigstore.json release.json "lens-linux-$1" "lens-linux-$1.sigstore.json"
}

# lens_release_verify_dir TAG DIR [CACHE] — the release files in DIR (a
# private dir) are TAG's, signed by the release identity: checks 1 to 5 above.
# Downloads nothing but a missing cosign; changes nothing in DIR.
lens_release_verify_dir() {
  local tag="$1" dir="$2" cache="${3:-$LENS_COSIGN_CACHE}" arch cosign name want got
  lens_release_valid_tag "$tag" || { echo "not a release tag: $tag" >&2; return 1; }
  arch="$(lens_release_arch)" || return 1
  lens_release_private_dir "$dir" || return 1
  cosign="$(lens_release_cosign "$cache")" || return 1
  lens_release_verify_blob "$cosign" "$dir/SHA256SUMS" || return 1
  for name in release.json "lens-linux-${arch}"; do
    want="$(awk -v n="$name" '$2==n || $2=="*"n {print $1}' "$dir/SHA256SUMS")"
    got="$(sha256sum "$dir/$name" | awk '{print $1}')"
    if [[ ${#want} -ne 64 || "$want" != "$got" ]]; then
      echo "${name} does not match the signed SHA256SUMS — refusing it" >&2
      return 1
    fi
  done
  grep -Eq "\"tag\"[[:space:]]*:[[:space:]]*\"${tag//./\\.}\"" "$dir/release.json" \
    || { echo "release.json does not name ${tag} — refusing a release served under another tag" >&2; return 1; }
  lens_release_commit "$dir" >/dev/null \
    || { echo "the signed release.json for ${tag} names no commit — refusing it" >&2; return 1; }
  lens_release_layout_ok "$tag" "$dir/release.json" || return 1
  lens_release_verify_blob "$cosign" "$dir/lens-linux-${arch}"
}

# lens_release_fetch TAG DIR [CACHE] — download and verify TAG's files for
# this box into DIR (a private dir, see lens_release_private_dir) and print
# the verified binary's path there. Everything is downloaded and checked in a
# fresh private temp dir first; only bytes that passed are copied out, and
# the binary is checked again where it lands.
lens_release_fetch() {
  local tag="$1" dir="$2" cache="${3:-$LENS_COSIGN_CACHE}" arch base name max tmp want
  lens_release_valid_tag "$tag" || { echo "not a release tag: $tag" >&2; return 1; }
  arch="$(lens_release_arch)" || return 1
  install -d -m 0700 "$dir" && chmod 0700 "$dir" || return 1
  lens_release_private_dir "$dir" || return 1
  # Before the download: a box that cannot get the pinned cosign stops here.
  lens_release_cosign "$cache" >/dev/null || return 1
  tmp="$(lens_mktemp -d)" || return 1
  base="$(lens_release_base_url)/${tag}"
  while IFS= read -r name; do
    max="$LENS_RELEASE_MAX_META"
    [[ "$name" == "lens-linux-${arch}" ]] && max="$LENS_RELEASE_MAX_BINARY"
    if ! lens_release_get "$base/$name" "$tmp/$name" "$max"; then
      echo "could not download ${name} for ${tag}" >&2
      rm -rf -- "$tmp"
      return 1
    fi
  done < <(lens_release_files "$arch")
  if ! lens_release_verify_dir "$tag" "$tmp" "$cache"; then
    rm -rf -- "$tmp"
    return 1
  fi
  while IFS= read -r name; do
    if ! install -m 0600 -- "$tmp/$name" "$dir/$name"; then
      rm -rf -- "$tmp"
      return 1
    fi
  done < <(lens_release_files "$arch")
  want="$(awk -v n="lens-linux-${arch}" '$2==n || $2=="*"n {print $1}' "$tmp/SHA256SUMS")"
  rm -rf -- "$tmp"
  [[ "$(sha256sum "$dir/lens-linux-${arch}" | awk '{print $1}')" == "$want" ]] || return 1
  lens_release_private_dir "$dir" && chmod 0755 "$dir/lens-linux-${arch}" || return 1
  printf '%s' "$dir/lens-linux-${arch}"
}
