#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
# install.sh — public entry point: install Elcano Lens on a fresh Fedora or
# RHEL box from a signed release. No git, no source checkout, no build tools.
#
# It downloads the latest published release (or --tag) from GitHub, verifies
# it (the checks of scripts/lib/release.sh, repeated here because no release is
# on the box yet), has the verified binary write out its own scripts, and runs
# that release's bootstrap.sh, which checks the release again and installs it.
#
# Bash parses the complete function before installation; a truncated download
# cannot execute a partial function. Prompts use the TTY.
set -euo pipefail
# Root starts from umask 022 (see scripts/update.sh).
umask 022
main() {
  # The cosign this installer trusts: scripts/cosign.lock's pins
  # (internal/deploytest keeps them equal).
  local cosign_version=v3.1.4
  local cosign_amd64=424e2c97d0b45fd7a6b608a87f090f35633f4c23ece5f092d48bba11aaf4bbfa
  local cosign_arm64=ade83b7aac62e131cacfe96d958948b2150cc9efec46a570a2649b8e27dedad2
  local identity='https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main'
  local issuer='https://token.actions.githubusercontent.com'
  local latest="${LENS_RELEASE_LATEST_URL:-https://api.github.com/repos/ElcanoTek/lens/releases/latest}"
  local base="${LENS_RELEASE_BASE_URL:-https://github.com/ElcanoTek/lens/releases/download}"
  local app="${LENS_APP_DIR:-${APP_DIR:-/opt/lens}}"
  local tmp_root="${LENS_DEPLOY_TMP:-/run/lens-deploy}" cache="${LENS_COSIGN_CACHE:-/var/cache/lens-cosign}"
  local tag="${LENS_UPDATE_TAG:-${LENS_RELEASE_TAG:-}}" arch want got name max cosign file dir json="" rc=0
  local token="${GITHUB_TOKEN:-${GH_TOKEN:-}}"
  local max_meta=$((4 << 20)) max_binary=$((512 << 20))
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --help|-h)
        echo 'Usage: sudo bash install.sh [--tag vYYYY.MM.DD.N] (installs the latest signed release, or --tag)'
        exit 0 ;;
      --tag)
        [[ $# -ge 2 && -n "${2:-}" ]] || { echo '--tag requires a release tag (vYYYY.MM.DD.N)' >&2; exit 2; }
        tag="$2"; shift 2 ;;
      --tag=*) tag="${1#--tag=}"; shift ;;
      *) echo 'Unknown argument; try --help' >&2; exit 2 ;;
    esac
  done
  [[ $EUID == 0 || "${LENS_UPDATE_TEST_NONROOT:-0}" == 1 ]] || { echo 'Run with sudo bash install.sh' >&2; exit 1; }
  command -v dnf >/dev/null || { echo 'Fedora/RHEL with dnf is required' >&2; exit 1; }
  if [[ -e "$app/bin/lens" || -L "$app/current" ]]; then
    echo "Lens is already installed in $app. Use: lens update (or, to change its setup: sudo bash /usr/local/lib/lens/bootstrap.sh)" >&2
    exit 1
  fi
  case "${LENS_RELEASE_ARCH:-$(uname -m)}" in
    x86_64|amd64) arch=amd64; want="$cosign_amd64" ;;
    aarch64|arm64) arch=arm64; want="$cosign_arm64" ;;
    *) echo "no lens release is published for $(uname -m) (amd64 and arm64 are)" >&2; exit 1 ;;
  esac
  dnf install -y curl ca-certificates >/dev/null

  # Root-only folders: nobody else can enter or rename what is checked here.
  mkdir -m 0700 -- "$tmp_root" 2>/dev/null || true
  install -d -m 0700 -- "$cache"
  for dir in "$tmp_root" "$cache"; do
    if [[ -L "$dir" || ! -d "$dir" || ! -O "$dir" ]]; then
      echo "$dir is not a directory this user owns; refusing to use it" >&2
      exit 1
    fi
    chmod 0700 -- "$dir"
  done
  # Not local: the trap runs after main's locals are gone.
  LENS_INSTALL_WORK="$(mktemp -d "$tmp_root/install-XXXXXX")"
  trap 'rm -rf -- "$LENS_INSTALL_WORK"' EXIT
  mkdir -m 0700 -- "$LENS_INSTALL_WORK/release"

  if [[ -z "$tag" ]]; then
    # No token is needed; one that is set raises the API's rate limit. It goes
    # only to api.github.com, on curl's stdin, and a refused one is dropped.
    local -a api=(curl -fsSL --retry 3 --max-filesize "$max_meta" -H 'Accept: application/vnd.github+json')
    if [[ "$token" =~ ^[A-Za-z0-9_.-]+$ && "$latest" == https://api.github.com/* ]]; then
      json="$(printf 'header = "Authorization: Bearer %s"\n' "$token" | "${api[@]}" --config - "$latest")" || json=""
    fi
    [[ -n "$json" ]] || json="$("${api[@]}" "$latest")" \
      || { echo 'could not ask GitHub for the latest release' >&2; exit 1; }
    tag="$(printf '%s' "$json" | grep -o '"tag_name"[[:space:]]*:[[:space:]]*"[^"]*"' | head -n1 | sed 's/.*"\([^"]*\)"$/\1/')" || true
  fi
  [[ "$tag" =~ ^v[0-9]{4}\.[0-9]{2}\.[0-9]{2}\.[1-9][0-9]*$ ]] || { echo "not a release tag: ${tag:-none}" >&2; exit 1; }

  cosign="$cache/cosign-${cosign_version}-linux-${arch}"
  if [[ ! -f "$cosign" || "$(sha256sum "$cosign" | awk '{print $1}')" != "$want" ]]; then
    curl -fsSL --retry 3 --max-filesize "$max_binary" -o "$LENS_INSTALL_WORK/cosign" \
      "${LENS_COSIGN_URL:-https://github.com/sigstore/cosign/releases/download/${cosign_version}}/cosign-linux-${arch}" \
      || { echo 'could not download cosign' >&2; exit 1; }
    [[ "$(sha256sum "$LENS_INSTALL_WORK/cosign" | awk '{print $1}')" == "$want" ]] \
      || { echo "downloaded cosign $cosign_version does not match the digest pinned in this installer; refusing to run it" >&2; exit 1; }
    install -m 0755 -- "$LENS_INSTALL_WORK/cosign" "$cosign.download" && mv -f -- "$cosign.download" "$cosign"
  fi

  echo "Downloading and verifying Lens $tag"
  dir="$LENS_INSTALL_WORK/release"
  for name in SHA256SUMS SHA256SUMS.sigstore.json release.json "lens-linux-$arch" "lens-linux-$arch.sigstore.json"; do
    max="$max_meta"
    [[ "$name" != "lens-linux-$arch" ]] || max="$max_binary"
    curl -fsSL --retry 3 --max-filesize "$max" -o "$dir/$name" "$base/$tag/$name" \
      || { echo "could not download $name for $tag" >&2; exit 1; }
    chmod 0600 -- "$dir/$name"
  done
  local -a root=()
  [[ -z "${LENS_SIGSTORE_TRUSTED_ROOT:-}" ]] || root=(--trusted-root "$LENS_SIGSTORE_TRUSTED_ROOT")
  # The sums' signature first, then what they cover, then the binary's own.
  for file in SHA256SUMS "lens-linux-$arch"; do
    "$cosign" verify-blob --bundle "$dir/$file.sigstore.json" --certificate-identity "$identity" \
      --certificate-oidc-issuer "$issuer" "${root[@]}" "$dir/$file" >/dev/null 2>&1 \
      || { echo "signature verification FAILED for $file (signer must be $identity)" >&2; exit 1; }
    [[ "$file" == SHA256SUMS ]] || continue
    for name in release.json "lens-linux-$arch"; do
      want="$(awk -v n="$name" '$2==n || $2=="*"n {print $1}' "$dir/SHA256SUMS")"
      got="$(sha256sum "$dir/$name" | awk '{print $1}')"
      [[ ${#want} -eq 64 && "$want" == "$got" ]] \
        || { echo "$name does not match the signed SHA256SUMS; refusing it" >&2; exit 1; }
    done
  done
  grep -Eq "\"tag\"[[:space:]]*:[[:space:]]*\"${tag//./\\.}\"" "$dir/release.json" \
    || { echo "release.json does not name $tag; refusing a release served under another tag" >&2; exit 1; }
  grep -Eq '"layout"[[:space:]]*:[[:space:]]*2([^0-9]|$)' "$dir/release.json" \
    || { echo "release $tag predates the release folders (layout 2); refusing it" >&2; exit 1; }

  chmod 0755 -- "$dir/lens-linux-$arch"
  "$dir/lens-linux-$arch" extract-deploy "$LENS_INSTALL_WORK/tree" \
    || { echo "release $tag does not carry its own scripts: it is from before Lens was binary-only; install a newer one" >&2; exit 1; }
  # A child, not exec: this shell removes the work folder when it ends.
  env APP_DIR="$app" LENS_BOOTSTRAP_WORK="$LENS_INSTALL_WORK" LENS_UPDATE_TAG="$tag" \
    bash "$LENS_INSTALL_WORK/tree/scripts/bootstrap.sh" || rc=$?
  exit "$rc"
}
main "$@"
