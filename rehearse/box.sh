#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
#
# rehearse/box.sh MODE: a `make rehearse` scenario, run as root inside a
# throwaway RHEL 9 container rehearse/rehearse.sh starts (systemd, no
# network). /rehearse (read-only) holds the signed releases, the stand-in
# cosign, the fakes, tags.env and both releases' install.sh.
#
#   update  install the base with its install.sh, update to this tree, run the
#           job, podman and attack replays on this tree's release, refuse bad
#           releases, switch back from an unhealthy one, update from this
#           tree's release (its update.sh stages), roll back and forward
#   fresh   install this tree with its own install.sh, re-run its bootstrap.sh
#           on the installed box, run doctor and a job
#
# Never run this on a real machine: it plants files as the service, replaces
# dnf with a check, and writes /etc.
set -euo pipefail
set -o pipefail
umask 022

[[ -f /run/.containerenv && -d /rehearse ]] || { echo "STOP: box.sh runs only inside the rehearsal container" >&2; exit 1; }
# shellcheck source=/dev/null
. /rehearse/tags.env
MODE="${1:-}"
[[ "$MODE" == update || "$MODE" == fresh ]] || { echo "usage: box.sh update|fresh" >&2; exit 2; }

STEP=""
step() { STEP="$*"; printf '\n==> [box %s] %s\n' "$MODE" "$*"; }
ok() { printf '  ok    %s\n' "$*"; }
skip() { printf '  SKIP  %s\n' "$*"; }
fail() {
  printf '  FAIL  %s\n' "$*" >&2
  exit 1
}
on_exit() {
  local rc=$?
  if [[ $rc -ne 0 ]]; then
    echo "--- box failed in step: ${STEP:-setup} (exit $rc); last lens journal lines:" >&2
    journalctl -u lens.service -n 40 --no-pager 2>/dev/null >&2 || true
  fi
}
trap on_exit EXIT

LENS=/usr/local/bin/lens
APP=/opt/lens
REL=http://127.0.0.1:18443
DL=/srv/releases/releases/download
export LENS_RELEASE_BASE_URL="$REL/releases/download"
export LENS_RELEASE_LATEST_URL="$REL/latest.json"
export LENS_COSIGN_URL="$REL/cosign"
export LENS_UPDATE_SKIP_CADDY=1

# version_of TAG: what `lens --version` names for TAG.
version_of() { printf '%s' "${1#v}"; }
set_latest() { printf '{"tag_name": "%s"}\n' "$1" >/srv/releases/latest.json; }
current() { readlink "$APP/current"; }
health() { [[ "$(curl -s --max-time 3 -o /dev/null -w '%{http_code}' http://127.0.0.1:8808/health)" == 200 ]]; }

# expect_refusal LABEL WANT CMD...: CMD must fail, say WANT, and leave the
# current release where it was.
expect_refusal() {
  local label="$1" want="$2" before out rc=0
  shift 2
  before="$(current)"
  out="$("$@" 2>&1)" || rc=$?
  [[ $rc -ne 0 ]] || { printf '%s\n' "$out" >&2; fail "$label: succeeded"; }
  [[ "$out" == *"$want"* ]] || { printf '%s\n' "$out" >&2; fail "$label: refused, but without \"$want\""; }
  [[ "$(current)" == "$before" ]] || fail "$label: current moved from $before to $(current)"
  health || fail "$label: lens stopped answering /health"
  ok "$label: refused: $(grep -m1 -F -- "$want" <<<"$out" | tr -d '\r' | cut -c1-160)"
}

# on_release TAG: current is TAG's folder, the CLI reports TAG, the service is
# up, and the CLI, bin/lens and unit are the bytes the release's MANIFEST
# lists.
on_release() {
  local tag="$1" rel want_bin want_unit
  [[ "$(current)" == "releases/$tag" ]] || fail "current is $(current), want releases/$tag"
  [[ "$($LENS --version)" == "lens $(version_of "$tag") "* ]] || fail "lens --version is \"$($LENS --version)\", want $(version_of "$tag")"
  [[ "$(systemctl is-active lens.service)" == active ]] || fail "lens.service is not active"
  health || fail "/health does not answer 200"
  rel="$APP/releases/$tag"
  $LENS internal release-verify "$rel" >/dev/null || fail "releases/$tag does not verify against its MANIFEST"
  want_bin="$(awk '$3=="bin/lens"{print $1}' "$rel/MANIFEST")"
  want_unit="$(awk '$3=="deploy/lens-layout2.service"{print $1}' "$rel/MANIFEST")"
  [[ -n "$want_bin" && "$(sha256sum $LENS | cut -d' ' -f1)" == "$want_bin" ]] || fail "/usr/local/bin/lens is not releases/$tag's bin/lens"
  [[ "$(sha256sum "$APP/bin/lens" | cut -d' ' -f1)" == "$want_bin" ]] || fail "$APP/bin/lens is not releases/$tag's bin/lens"
  [[ -n "$want_unit" && "$(sha256sum /usr/local/lib/systemd/system/lens.service | cut -d' ' -f1)" == "$want_unit" ]] ||
    fail "the installed unit is not releases/$tag's"
  $LENS internal check-trusted "$APP" "$rel/bin/lens" /usr/local/bin/lens /usr/local/lib/lens >/dev/null ||
    fail "the home, the release or the CLI is not root-trusted"
  ok "on releases/$tag: CLI, bin/lens and unit match its MANIFEST, root-trusted, /health 200"
}

# The doctor warnings this box always gets, and why: UBI publishes no
# SUPPORT_END, and with no network the deep-scrape Chrome image cannot be
# pre-pulled. Any other warning fails the rehearsal.
DOCTOR_EXPECTED_WARN='os-support|chrome-image'

# doctor_clean LABEL: lens doctor exits 0, warns only about what this box
# always lacks, and its layout, service, readiness and rootless podman checks
# are OK.
doctor_clean() {
  local out rc=0 chk bad
  out="$($LENS doctor 2>&1)" || rc=$?
  printf '%s\n' "$out" | sed 's/^/        /'
  [[ $rc -eq 0 ]] || fail "$1: lens doctor exited $rc"
  bad="$(grep -E '^(WARN|FAIL) ' <<<"$out" | grep -Ev "^WARN +($DOCTOR_EXPECTED_WARN):" || true)"
  [[ -z "$bad" ]] || fail "$1: lens doctor warned or failed: $bad"
  for chk in layout service readiness podman podman-rootless token-db managed-files service-checks; do
    grep -Eq "^OK +$chk:" <<<"$out" || fail "$1: doctor check $chk is not OK"
  done
  ok "$1: lens doctor exits 0, no warning but $DOCTOR_EXPECTED_WARN"
}

# api GET PATH: the API with the rehearsal's read token.
api() { curl -fsS --max-time 10 -H @- "http://127.0.0.1:8808$1" <<<"Authorization: Bearer $TOKEN"; }

# ---- steps -----------------------------------------------------------------

prepare_host() {
  step "prepare the host: offline dnf, operator account, fake services"
  # dnf without network: bootstrap.sh's `dnf install` passes only for
  # packages the image already has, so a new dependency fails the rehearsal
  # instead of being skipped silently.
  cat >/usr/local/bin/dnf <<'EOF'
#!/bin/bash
# The rehearsal's dnf: no network. "install" succeeds only when every package
# named is already installed; anything else is refused.
[[ "${1:-}" == install ]] || { echo "rehearsal dnf: only 'install' is offered (got: $*)" >&2; exit 1; }
shift
missing=()
for p in "$@"; do
  [[ "$p" == -* ]] && continue
  rpm -q --whatprovides "$p" >/dev/null 2>&1 || missing+=("$p")
done
[[ ${#missing[@]} -eq 0 ]] || { echo "rehearsal dnf: not in the rehearsal image (add to PACKAGES in rehearse/rehearse.sh): ${missing[*]}" >&2; exit 1; }
EOF
  chmod 0755 /usr/local/bin/dnf
  # UBI's sudoers leaves /usr/local/bin off secure_path, where the CLI lives.
  echo 'Defaults secure_path = /usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin' >/etc/sudoers.d/00-local-path
  chmod 0440 /etc/sudoers.d/00-local-path
  # The service's subordinate ids must fit inside this container's own map
  # (rootless podman on the host gives it 65536): bootstrap keeps an existing
  # range and adds one only when none is there.
  echo 'lens:10000:50000' >/etc/subuid
  echo 'lens:10000:50000' >/etc/subgid
  systemctl unmask systemd-logind.service >/dev/null 2>&1 || true
  systemctl start systemd-logind.service
  useradd -m opsuser
  echo 'opsuser ALL=(root) NOPASSWD: /usr/local/bin/lens' >/etc/sudoers.d/opsuser
  chmod 0440 /etc/sudoers.d/opsuser

  # The release server (GitHub Releases' stand-in) serves a writable copy,
  # so the replays can tamper with what it serves.
  cp -a /rehearse/srv /srv/releases
  systemd-run --quiet --unit=rehearse-releases /rehearse/bin/fakes serve -addr 127.0.0.1:18443 -dir /srv/releases
  # The fake OpenRouter: openrouter.ai is 127.0.0.1 here (podman --add-host),
  # served over TLS by a CA this box trusts.
  rm -f /etc/pki/ca-trust/source/anchors/lens-rehearsal-model.pem
  systemd-run --quiet --unit=rehearse-model /rehearse/bin/fakes model -addr 127.0.0.1:443 \
    -ca-out /etc/pki/ca-trust/source/anchors/lens-rehearsal-model.pem
  for _ in $(seq 1 50); do
    [[ -s /etc/pki/ca-trust/source/anchors/lens-rehearsal-model.pem ]] && curl -fsS -o /dev/null "$REL/latest.json" 2>/dev/null && break
    sleep 0.2
  done
  update-ca-trust extract
  curl -fsS -o /dev/null https://openrouter.ai/api/v1/models || fail "the fake model is not reachable as https://openrouter.ai"
  ok "release server on $REL, fake model as https://openrouter.ai, dnf offline"
  # The setuid-root set must not change from here on (/etc/shadow's baseline
  # is taken once install has added the service account).
  find / -xdev \( -path /proc -o -path /sys -o -path /rehearse \) -prune -o -perm -4000 -user root -print 2>/dev/null | sort >/root/setuid.before
}

# install_with SCRIPT TAG: a fresh box takes TAG, the latest release, with
# the install.sh SCRIPT, as an operator runs it.
install_with() {
  local script="$1" tag="$2"
  step "install $tag with $(basename -- "$(dirname -- "$script")")'s install.sh, the latest release"
  set_latest "$tag"
  env LENS_BOOTSTRAP_NON_INTERACTIVE=1 \
    AUTH_SIGNING_PUBKEY="$(head -c 32 /dev/urandom | base64)" \
    OPENROUTER_API_KEY=rehearsal-not-a-real-key \
    LENS_BOOTSTRAP_SKIP_CHROME=1 LENS_KEEP_COCKPIT=1 LENS_KEEP_SSH_PASSWORDS=1 LENS_SET_HOSTNAME=0 \
    LENS_DEEP_SCRAPE_IMAGE=registry.access.redhat.com/ubi9/ubi:latest \
    bash "$script" >/root/install.log 2>&1 || { cat /root/install.log; fail "install.sh failed"; }
  sed 's/^/        /' /root/install.log | tail -n 12
  on_release "$tag"
  [[ "$(stat -c '%U:%G %a' "$APP/.env")" == "root:lens 640" ]] || fail ".env is $(stat -c '%U:%G %a' "$APP/.env"), want root:lens 640"
  ok ".env is root:lens 0640"
  stat -c '%u:%g:%a:%i:%s' /etc/shadow >/root/shadow.stat
  sha256sum /etc/shadow >/root/shadow.sha256
  TOKEN="$($LENS token create --label rehearsal --scope jobs:read --json | jq -r .token)"
  [[ "$TOKEN" == lens_* ]] || fail "lens token create did not print a token"
  ok "lens token create minted a read token for the API checks"
}

podman_check() {
  step "rootless podman as the service, through the runner"
  if ! $LENS internal podman --app-dir "$APP" --user lens -- image exists registry.access.redhat.com/ubi9/ubi:latest; then
    $LENS internal podman --app-dir "$APP" --user lens -- load -q -i /rehearse/ubi9.tar >/dev/null ||
      fail "the service could not load an image into its rootless podman"
  fi
  local out
  out="$($LENS internal podman --app-dir "$APP" --user lens -- run --rm --network=none \
    registry.access.redhat.com/ubi9/ubi:latest id -u)" || fail "the service could not run a rootless container"
  [[ "$out" == 0 ]] || fail "rootless container printed uid \"$out\", want 0 (its own user namespace)"
  ok "the service runs a rootless container (root inside its own user namespace) on $(current)"
}

job_status() { api "/api/v1/jobs/$1" | jq -r '[.. | objects | .status? // empty | strings][0] // empty'; }

# run_job DOMAIN: an operator submits a one-row list through sudo; the job
# must complete on the fake model and its CSV come back through the API. Sets
# JOB.
run_job() {
  local domain="$1" out status="" csv before after
  step "submit a job for $domain as an operator (lens submit through sudo) on $(current), read it back through the API"
  before="$(curl -fsS https://openrouter.ai/rehearsal/stats | jq -r .classify)"
  printf 'domain\n%s\n' "$domain" >/home/opsuser/sites.csv
  chown opsuser: /home/opsuser/sites.csv
  out="$(runuser -u opsuser -- $LENS submit /home/opsuser/sites.csv --name "rehearsal $domain" 2>&1)" ||
    { printf '%s\n' "$out"; fail "lens submit failed"; }
  JOB="$(sed -nE 's/.* as job ([0-9A-Za-z_-]+).*/\1/p' <<<"$out" | head -n1)"
  [[ -n "$JOB" ]] || { printf '%s\n' "$out"; fail "lens submit did not name a job"; }
  for _ in $(seq 1 120); do
    status="$(job_status "$JOB")" || status=""
    [[ "$status" == completed || "$status" == failed || "$status" == cancelled ]] && break
    sleep 1
  done
  [[ "$status" == completed ]] || { api "/api/v1/jobs/$JOB" || true; fail "job $JOB ended as \"${status:-unknown}\", want completed"; }
  csv="$(api "/api/v1/jobs/$JOB/files/output")"
  printf '%s\n' "$csv" | sed 's/^/        /'
  grep -q "^$domain," <<<"$csv" || fail "the results CSV has no $domain row"
  grep -q 'Technology & Computing' <<<"$csv" || fail "the results CSV lacks the fake model's category"
  grep -q ',research,' <<<"$csv" || fail "$domain was not classified from research (no network: the scrape must fail)"
  ! grep -qi 'Cost_USD' <<<"$csv" || fail "the API download carries Cost_USD"
  after="$(curl -fsS https://openrouter.ai/rehearsal/stats | jq -r .classify)"
  [[ "$after" -gt "$before" ]] || fail "the fake model saw no classification request for job $JOB"
  ok "job $JOB completed on $(current): $domain researched and classified by the fake model"
}

# plant_canaries: executables and links in what the service can write
# (managed-files/, .local/, /var/lib/lens). A canary records the uid it ran
# as in /tmp; root must never run one. One is run as the service on purpose,
# so the final check proves it can see a marker where they land.
plant_canaries() {
  step "replay: files the service plants for root to run or follow"
  # plant PATH LABEL: the canary at PATH leaves /tmp/ran-as-<uid>-LABEL, so
  # every canary's run is seen, whoever runs it (root, or the service where
  # a root step should have run only a root-trusted binary).
  plant() {
    runuser -u lens -- bash -c 'cat >"$1" <<EOF
#!/bin/sh
touch "/tmp/ran-as-\$(id -u)-$2"
EOF
chmod 0755 "$1"' _ "$1" "$2"
  }
  runuser -u lens -- mkdir -p "$APP/.local/bin" "$APP/managed-files/bin"
  plant "$APP/managed-files/lens" managed-files-lens
  plant "$APP/managed-files/update.sh" managed-files-update.sh
  plant "$APP/managed-files/bin/lens" managed-files-bin-lens
  plant "$APP/.local/bin/lens" local-bin-lens
  plant "$APP/.local/bin/podman" local-bin-podman
  plant /var/lib/lens/lens var-lib-lens-lens
  plant /var/lib/lens/control control
  runuser -u lens -- ln -sfn /etc/shadow "$APP/managed-files/evil.csv"
  runuser -u lens -- ln -sfn /etc/shadow /tmp/lens-shadow.csv
  rm -f /tmp/ran-as-*
  runuser -u lens -- /var/lib/lens/control
  CONTROL="/tmp/ran-as-$(id -u lens)-control"
  [[ -e "$CONTROL" ]] || fail "the control canary left no marker"
  ok "planted canaries and /etc/shadow links; ran only the control as the service ($CONTROL)"
}

submit_replays() {
  step "replay on $(current): lens submit of files the caller must not read, and a spool redirected to /etc"
  expect_refusal "root submits a service-planted link to /etc/shadow" "not by root or you" $LENS submit "$APP/managed-files/evil.csv"
  expect_refusal "operator submits a service-planted link to /etc/shadow" "not by root or you" runuser -u opsuser -- $LENS submit "$APP/managed-files/evil.csv"
  expect_refusal "operator submits a link in sticky /tmp to /etc/shadow" "others can write (sticky)" runuser -u opsuser -- $LENS submit /tmp/lens-shadow.csv
  expect_refusal "operator submits /etc/shadow itself" "permission denied" runuser -u opsuser -- $LENS submit /etc/shadow
  runuser -u lens -- bash -c "mv '$APP/managed-files/spool' '$APP/managed-files/spool.real' && ln -s /etc '$APP/managed-files/spool'"
  printf 'domain\nexample.org\n' >/root/sites.csv
  touch /root/before-spool-replay
  sleep 1
  # The service half, not root, makes the entry: as the service it cannot
  # write in /etc.
  expect_refusal "root submits while the service's spool links to /etc" "permission denied" $LENS submit /root/sites.csv
  local changed
  changed="$(find /etc -newer /root/before-spool-replay -print 2>/dev/null)"
  [[ -z "$changed" ]] || fail "the spool replay changed /etc: $changed"
  ok "nothing anywhere under /etc changed during the spool replay"
  runuser -u lens -- bash -c "rm '$APP/managed-files/spool' && mv '$APP/managed-files/spool.real' '$APP/managed-files/spool'"
  # The control: with the spool back, the same submit by root is queued, so
  # the refusal above was the spool's doing.
  local out first
  out="$($LENS submit /root/sites.csv 2>&1)" || { printf '%s\n' "$out"; fail "root's submit failed with the spool restored"; }
  ok "with the spool restored the same submit by root is queued: $(grep -m1 'as job' <<<"$out")"
  [[ -z "$(find /etc -maxdepth 1 -newer /root/shadow.stat \( -name '*.json' -o -name '*.csv' \) -print -quit)" ]] ||
    fail "a submit wrote into /etc"
  first="$(head -n1 /etc/shadow | cut -d: -f1-2)"
  ! grep -rqF -- "$first" "$APP/managed-files" 2>/dev/null || fail "bytes of /etc/shadow reached managed-files"
}

release_refusals() {
  step "replay: releases the box must refuse"
  expect_refusal "a release from before the release folders" "predates the layout-2" $LENS update --yes --tag "$TAG_NOLAYOUT"
  expect_refusal "a release signed by another key" "signature verification FAILED" $LENS update --yes --tag "$TAG_OTHERKEY"
  expect_refusal "a release signed by another repository's workflow" "signature verification FAILED" $LENS update --yes --tag "$TAG_FORK"
  cp -a "$DL/$TAG_TAMPER/lens-linux-amd64" /root/tamper.orig
  printf 'tampered' >>"$DL/$TAG_TAMPER/lens-linux-amd64"
  expect_refusal "a binary changed after signing" "does not match the signed SHA256SUMS" $LENS update --yes --tag "$TAG_TAMPER"
  cp -a /root/tamper.orig "$DL/$TAG_TAMPER/lens-linux-amd64"
  set_latest "$TAG_BASE"
  expect_refusal "an automatic downgrade (latest names an older release)" "refusing automatic downgrade" $LENS update --yes
  set_latest "$TAG_HEAD"
  cp -a /srv/releases/cosign/cosign-linux-amd64 /root/cosign.orig
  cp /rehearse/bin/unpinned-cosign /srv/releases/cosign/cosign-linux-amd64
  rm -rf /var/cache/lens-cosign
  expect_refusal "a cosign that is not the pinned build" "does not match the digest pinned" $LENS update --yes --tag "$TAG_TAMPER"
  cp -a /root/cosign.orig /srv/releases/cosign/cosign-linux-amd64
}

unhealthy_switch_back() {
  step "replay: a release that fails its health check is switched back"
  cat >/usr/local/bin/curl <<'EOF'
#!/bin/bash
# The rehearsal's curl: /health on the service port answers 500 while the
# count lasts, as a release that never comes up would.
if [[ "$*" == *127.0.0.1:8808/health* && -s /root/fail-health ]]; then
  n="$(cat /root/fail-health)"
  if [[ "$n" -gt 0 ]]; then echo $((n - 1)) >/root/fail-health; printf 500; exit 0; fi
fi
exec /usr/bin/curl "$@"
EOF
  chmod 0755 /usr/local/bin/curl
  echo 3 >/root/fail-health
  local rc=0
  LENS_HEALTH_ATTEMPTS=3 $LENS update --yes --tag "$TAG_HEALTH" >/root/update-health.log 2>&1 || rc=$?
  local left
  left="$(cat /root/fail-health)"
  rm -f /usr/local/bin/curl /root/fail-health
  [[ $rc -ne 0 ]] || { cat /root/update-health.log; fail "an update whose release never answered /health succeeded"; }
  # It must have got as far as switching to the new release and checking its
  # health (every failing answer used), then switched back: not stopped
  # earlier in this tree's staging.
  [[ "$left" == 0 ]] || { cat /root/update-health.log; fail "the update stopped before checking $TAG_HEALTH's health ($left failing answers unused)"; }
  grep -q "releases/$TAG_HEALTH did not answer /health" /root/update-health.log ||
    { cat /root/update-health.log; fail "the log does not show $TAG_HEALTH failing its health check"; }
  grep -q "previous Lens release restored (releases/$TAG_HEAD)" /root/update-health.log ||
    { cat /root/update-health.log; fail "the log does not show $TAG_HEAD restored"; }
  on_release "$TAG_HEAD"
  ok "$TAG_HEALTH was staged, switched to, failed /health and was switched back to $TAG_HEAD"
}

# final_checks [CANARIES]: root ran nothing the service planted (with
# CANARIES, the control marker must be the only one), and root's files are
# unchanged.
final_checks() {
  step "check: root ran nothing the service planted, and root's files are unchanged"
  local ran want=""
  # Not -xdev: /tmp, where markers land, is its own tmpfs under systemd.
  ran="$(find / \( -path /proc -o -path /sys -o -path /rehearse \) -prune -o -name 'ran-as-*' -print 2>/dev/null | sort || true)"
  if [[ "${1:-}" == canaries ]]; then want="$CONTROL"; fi
  [[ "$ran" == "$want" ]] || fail "canary markers are \"$ran\", want only the control \"${want:-none}\""
  [[ "$(stat -c '%u:%g:%a:%i:%s' /etc/shadow)" == "$(cat /root/shadow.stat)" ]] || fail "/etc/shadow's owner, mode or inode changed"
  sha256sum -c --quiet /root/shadow.sha256 || fail "/etc/shadow's contents changed"
  find / -xdev \( -path /proc -o -path /sys -o -path /rehearse \) -prune -o -perm -4000 -user root -print 2>/dev/null | sort >/root/setuid.after
  diff -u /root/setuid.before /root/setuid.after || fail "the set of setuid-root files changed"
  [[ "$(stat -c '%U' "$APP" "$APP/releases" "$APP/$(current)" | sort -u)" == root ]] || fail "the home or a release is not root's"
  [[ "$(stat -c '%U' "$APP/managed-files" /var/lib/lens | sort -u)" == lens ]] || fail "the service's folders are not the service's"
  ok "canary markers: ${ran:-none}${want:+ (the control only)}; /etc/shadow and the setuid-root set unchanged; the home is root's, managed-files and /var/lib/lens the service's"
}

selinux_check() {
  step "SELinux"
  local mode denials rc=0
  mode="$(getenforce 2>/dev/null || echo unavailable)"
  if [[ "$mode" != Enforcing ]]; then
    skip "SELinux enforcing: this container cannot provide it (getenforce: $mode); the policy paths are checked only on a real RHEL or Fedora host"
  elif ! command -v ausearch >/dev/null 2>&1 || [[ ! -r /var/log/audit/audit.log ]]; then
    skip "SELinux is enforcing but this box has no audit log to read denials from (ausearch or /var/log/audit/audit.log missing); not checked"
  else
    denials="$(ausearch -m AVC,USER_AVC -ts boot 2>&1)" || rc=$?
    # ausearch exits 1 both for no match and for any error: only its own
    # "<no matches>" means none.
    if [[ $rc -ne 0 ]]; then
      [[ "$denials" == *"<no matches>"* ]] || { printf '%s\n' "$denials"; fail "ausearch failed (exit $rc), so denials could not be read"; }
    elif grep -E 'lens|podman' <<<"$denials"; then
      fail "SELinux denied lens or podman"
    fi
    ok "SELinux enforcing: no AVC or USER_AVC denial for lens or podman"
  fi
}

# ---- scenarios -------------------------------------------------------------

scenario_update() {
  install_with /rehearse/base/install.sh "$TAG_BASE"
  doctor_clean "after install"
  run_job example.com
  local base_job="$JOB"
  plant_canaries

  step "update to $TAG_HEAD (this tree) with lens update, as root under umask 0002 and LENS_APP_DIR=$APP/"
  set_latest "$TAG_HEAD"
  (umask 0002 && LENS_APP_DIR="$APP/" $LENS update --yes) >/root/update.log 2>&1 ||
    { cat /root/update.log; fail "lens update failed"; }
  tail -n 8 /root/update.log | sed 's/^/        /'
  on_release "$TAG_HEAD"
  [[ "$(readlink "$APP/previous")" == "releases/$TAG_BASE" ]] || fail "previous is $(readlink "$APP/previous"), want releases/$TAG_BASE"
  [[ "$(job_status "$base_job")" == completed ]] || fail "job $base_job is gone after the update"
  ok "previous is releases/$TAG_BASE; job $base_job survived the update"
  doctor_clean "after update"

  # What this tree must do itself, on its own release.
  podman_check
  run_job example.net
  local head_job="$JOB"
  submit_replays
  release_refusals
  unhealthy_switch_back

  # From here on every update and rollback starts from this tree's release,
  # so its own update.sh stages (and hands over) and its rollback.sh switches.
  step "update from $TAG_HEAD to $TAG_NEXT: this tree's update.sh stages the release"
  set_latest "$TAG_NEXT"
  $LENS update --yes >/root/update-next.log 2>&1 || { cat /root/update-next.log; fail "lens update from $TAG_HEAD failed"; }
  on_release "$TAG_NEXT"
  [[ "$(readlink "$APP/previous")" == "releases/$TAG_HEAD" ]] || fail "previous is $(readlink "$APP/previous"), want releases/$TAG_HEAD"
  ok "previous is releases/$TAG_HEAD"
  doctor_clean "after the update from this tree"

  step "lens rollback to $TAG_HEAD, then lens update forward to $TAG_NEXT again"
  $LENS rollback >/root/rollback.log 2>&1 || { cat /root/rollback.log; fail "lens rollback failed"; }
  on_release "$TAG_HEAD"
  doctor_clean "after rollback"
  $LENS update --yes >/root/update2.log 2>&1 || { cat /root/update2.log; fail "lens update after the rollback failed"; }
  on_release "$TAG_NEXT"
  for j in "$base_job" "$head_job"; do
    [[ "$(job_status "$j")" == completed ]] || fail "job $j is gone after rollback and update"
  done
  ok "jobs $base_job and $head_job survived the updates and the rollback"
  doctor_clean "at the end"
  final_checks canaries
}

scenario_fresh() {
  install_with /rehearse/head/install.sh "$TAG_HEAD"
  podman_check
  doctor_clean "after install"
  run_job example.com
  plant_canaries

  step "re-run this tree's bootstrap.sh on the installed box, as an operator changing its setup"
  set_latest "$TAG_HEAD"
  [[ "$(sha256sum /usr/local/lib/lens/bootstrap.sh | cut -d' ' -f1)" == "$(awk '$3=="scripts/bootstrap.sh"{print $1}' "$APP/releases/$TAG_HEAD/MANIFEST")" ]] ||
    fail "/usr/local/lib/lens/bootstrap.sh is not releases/$TAG_HEAD's"
  env LENS_BOOTSTRAP_NON_INTERACTIVE=1 LENS_BOOTSTRAP_SKIP_CHROME=1 LENS_KEEP_COCKPIT=1 LENS_KEEP_SSH_PASSWORDS=1 \
    LENS_SET_HOSTNAME=0 LENS_DEEP_SCRAPE_IMAGE=registry.access.redhat.com/ubi9/ubi:latest \
    bash /usr/local/lib/lens/bootstrap.sh >/root/bootstrap-rerun.log 2>&1 ||
    { cat /root/bootstrap-rerun.log; fail "re-running bootstrap.sh failed"; }
  tail -n 6 /root/bootstrap-rerun.log | sed 's/^/        /'
  on_release "$TAG_HEAD"
  [[ "$(job_status "$JOB")" == completed ]] || fail "job $JOB is gone after the bootstrap re-run"
  ok "the re-run kept releases/$TAG_HEAD, .env and job $JOB"
  doctor_clean "after the bootstrap re-run"
  final_checks canaries
}

prepare_host
"scenario_$MODE"
selinux_check
echo
echo "box $MODE: every check passed"
