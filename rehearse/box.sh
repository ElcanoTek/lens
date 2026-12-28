#!/usr/bin/env bash
# SPDX-License-Identifier: BUSL-1.1
# Copyright (c) 2026 ElcanoTek, Inc.
#
# rehearse/box.sh: the `make rehearse` scenario, run as root inside the
# throwaway RHEL 9 container rehearse/rehearse.sh starts (systemd, no
# network). /rehearse (read-only) holds the signed releases, the stand-in
# cosign, the fakes, tags.env and the base release's install.sh.
#
# Never run this on a real machine: it plants files as the service, replaces
# dnf with a check, and writes /etc.
set -euo pipefail
set -o pipefail
umask 022

[[ -f /run/.containerenv && -d /rehearse ]] || { echo "STOP: box.sh runs only inside the rehearsal container" >&2; exit 1; }
# shellcheck source=/dev/null
. /rehearse/tags.env

STEP=""
step() { STEP="$*"; printf '\n==> [box] %s\n' "$*"; }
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

# doctor_clean LABEL: lens doctor exits 0 and its layout, service and
# configuration checks are OK.
doctor_clean() {
  local out rc=0 chk
  out="$($LENS doctor 2>&1)" || rc=$?
  printf '%s\n' "$out" | sed 's/^/        /'
  [[ $rc -eq 0 ]] || fail "$1: lens doctor exited $rc"
  for chk in layout service readiness; do
    grep -Eq "^OK +$chk:" <<<"$out" || fail "$1: doctor check $chk is not OK"
  done
  ok "$1: lens doctor exits 0"
}

# api GET PATH: the API with the rehearsal's read token.
api() { curl -fsS --max-time 10 -H @- "http://127.0.0.1:8808$1" <<<"Authorization: Bearer $TOKEN"; }

# ---- the host --------------------------------------------------------------
step "prepare the host: offline dnf, operator account, fake services"
# dnf without network: bootstrap.sh's `dnf install` passes only for packages
# the image already has, so a new dependency fails the rehearsal instead of
# being skipped silently.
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

# The release server (GitHub Releases' stand-in) serves a writable copy, so
# the replays can tamper with what it serves.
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

# Baseline for the end: the setuid-root set must not change from here on
# (/etc/shadow's is taken once install has added the service account).
find / -xdev \( -path /proc -o -path /sys -o -path /rehearse \) -prune -o -perm -4000 -user root -print 2>/dev/null | sort >/root/setuid.before

# ---- install ---------------------------------------------------------------
step "install $TAG_BASE with install.sh, the latest release"
set_latest "$TAG_BASE"
env LENS_BOOTSTRAP_NON_INTERACTIVE=1 \
  AUTH_SIGNING_PUBKEY="$(head -c 32 /dev/urandom | base64)" \
  OPENROUTER_API_KEY=rehearsal-not-a-real-key \
  LENS_BOOTSTRAP_SKIP_CHROME=1 LENS_KEEP_COCKPIT=1 LENS_KEEP_SSH_PASSWORDS=1 LENS_SET_HOSTNAME=0 \
  LENS_DEEP_SCRAPE_IMAGE=registry.access.redhat.com/ubi9/ubi:latest \
  bash /rehearse/install.sh >/root/install.log 2>&1 || { cat /root/install.log; fail "install.sh failed"; }
sed 's/^/        /' /root/install.log | tail -n 15
on_release "$TAG_BASE"
[[ "$(stat -c '%U:%G %a' "$APP/.env")" == "root:lens 640" ]] || fail ".env is $(stat -c '%U:%G %a' "$APP/.env"), want root:lens 640"
ok ".env is root:lens 0640"

step "rootless podman as the service, through the runner"
$LENS internal podman --app-dir "$APP" --user lens -- load -q -i /rehearse/ubi9.tar >/dev/null ||
  fail "the service could not load an image into its rootless podman"
out="$($LENS internal podman --app-dir "$APP" --user lens -- run --rm --network=none \
  registry.access.redhat.com/ubi9/ubi:latest id -u)" || fail "the service could not run a rootless container"
[[ "$out" == 0 ]] || fail "rootless container printed uid \"$out\", want 0 (its own user namespace)"
ok "the service runs a rootless container (root inside its own user namespace)"

step "lens doctor after install"
doctor_clean "after install"

# ---- one job ---------------------------------------------------------------
step "submit one job as an operator (lens submit through sudo) and read it back through the API"
printf 'domain\nexample.com\n' >/home/opsuser/sites.csv
chown opsuser: /home/opsuser/sites.csv
out="$(runuser -u opsuser -- $LENS submit /home/opsuser/sites.csv --name rehearsal 2>&1)" ||
  { printf '%s\n' "$out"; fail "lens submit failed"; }
job="$(sed -nE 's/.* as job ([0-9A-Za-z_-]+).*/\1/p' <<<"$out" | head -n1)"
[[ -n "$job" ]] || { printf '%s\n' "$out"; fail "lens submit did not name a job"; }
ok "queued job $job"
TOKEN="$($LENS token create --label rehearsal --scope jobs:read --json | jq -r .token)"
[[ "$TOKEN" == lens_* ]] || fail "lens token create did not print a token"
status=""
for _ in $(seq 1 120); do
  status="$(api "/api/v1/jobs/$job" | jq -r '[.. | objects | .status? // empty | strings][0] // empty')" || status=""
  [[ "$status" == completed || "$status" == failed || "$status" == cancelled ]] && break
  sleep 1
done
[[ "$status" == completed ]] || { api "/api/v1/jobs/$job" || true; fail "job $job ended as \"${status:-unknown}\", want completed"; }
csv="$(api "/api/v1/jobs/$job/files/output")"
printf '%s\n' "$csv" | sed 's/^/        /'
grep -q '^example.com,' <<<"$csv" || fail "the results CSV has no example.com row"
grep -q 'Technology & Computing' <<<"$csv" || fail "the results CSV lacks the fake model's category"
grep -q ',research,' <<<"$csv" || fail "example.com was not classified from research (no network: the scrape must fail)"
! grep -qi 'Cost_USD' <<<"$csv" || fail "the API download carries Cost_USD"
stats="$(curl -fsS https://openrouter.ai/rehearsal/stats)"
[[ "$(jq -r .research <<<"$stats")" -ge 1 && "$(jq -r .classify <<<"$stats")" -ge 1 ]] ||
  fail "the fake model saw no research or classification request ($stats)"
ok "job $job completed: example.com researched and classified by the fake model ($stats)"

# ---- replays before the update ---------------------------------------------
step "replay: files the service plants for root to run or follow"
stat -c '%u:%g:%a:%i:%s' /etc/shadow >/root/shadow.stat
sha256sum /etc/shadow >/root/shadow.sha256
# What the service can write: managed-files/, .local/, /var/lib/lens. A
# canary records the uid it ran as; root must never run one.
plant() {
  runuser -u lens -- bash -c 'cat >"$1" <<"EOF"
#!/bin/sh
touch "/tmp/ran-as-$(id -u)"
EOF
chmod 0755 "$1"' _ "$1"
}
runuser -u lens -- mkdir -p "$APP/.local/bin" "$APP/managed-files/bin"
for f in "$APP/managed-files/lens" "$APP/managed-files/update.sh" "$APP/managed-files/bin/lens" \
  "$APP/.local/bin/lens" "$APP/.local/bin/podman" /var/lib/lens/lens; do
  plant "$f"
done
runuser -u lens -- ln -sfn /etc/shadow "$APP/managed-files/evil.csv"
runuser -u lens -- ln -sfn /etc/shadow /tmp/lens-shadow.csv
ok "planted canaries and /etc/shadow links in the service's folders"

step "replay: lens submit of files the caller must not read, and a spool redirected to /etc"
expect_refusal "root submits a service-planted link to /etc/shadow" "not by root or you" $LENS submit "$APP/managed-files/evil.csv"
expect_refusal "operator submits a service-planted link to /etc/shadow" "not by root or you" runuser -u opsuser -- $LENS submit "$APP/managed-files/evil.csv"
expect_refusal "operator submits a link in sticky /tmp to /etc/shadow" "others can write (sticky)" runuser -u opsuser -- $LENS submit /tmp/lens-shadow.csv
expect_refusal "operator submits /etc/shadow itself" "permission denied" runuser -u opsuser -- $LENS submit /etc/shadow
runuser -u lens -- bash -c "mv '$APP/managed-files/spool' '$APP/managed-files/spool.real' && ln -s /etc '$APP/managed-files/spool'"
printf 'domain\nexample.org\n' >/root/sites.csv
expect_refusal "root submits while the service's spool links to /etc" "spool" $LENS submit /root/sites.csv
runuser -u lens -- bash -c "rm '$APP/managed-files/spool' && mv '$APP/managed-files/spool.real' '$APP/managed-files/spool'"
# The control: with the spool back, the same submit by root is queued, so
# the refusal above was the spool's doing.
out="$($LENS submit /root/sites.csv 2>&1)" || { printf '%s\n' "$out"; fail "root's submit failed with the spool restored"; }
ok "with the spool restored the same submit by root is queued: $(grep -m1 'as job' <<<"$out")"
[[ -z "$(find /etc -maxdepth 1 -newer /root/shadow.stat \( -name '*.json' -o -name '*.csv' \) -print -quit)" ]] ||
  fail "a submit wrote into /etc"
first="$(head -n1 /etc/shadow | cut -d: -f1-2)"
! grep -rqF -- "$first" "$APP/managed-files" 2>/dev/null || fail "bytes of /etc/shadow reached managed-files"

# ---- update ----------------------------------------------------------------
step "update to $TAG_HEAD (this tree) with lens update, as root under umask 0002 and LENS_APP_DIR=$APP/"
set_latest "$TAG_HEAD"
(umask 0002 && LENS_APP_DIR="$APP/" $LENS update --yes) >/root/update.log 2>&1 ||
  { cat /root/update.log; fail "lens update failed"; }
tail -n 8 /root/update.log | sed 's/^/        /'
on_release "$TAG_HEAD"
[[ "$(readlink "$APP/previous")" == "releases/$TAG_BASE" ]] || fail "previous is $(readlink "$APP/previous"), want releases/$TAG_BASE"
[[ "$(api "/api/v1/jobs/$job" | jq -r '[.. | objects | .status? // empty | strings][0]')" == completed ]] ||
  fail "job $job is gone after the update"
ok "previous is releases/$TAG_BASE; job $job survived the update"
doctor_clean "after update"

# ---- signed-release refusals -----------------------------------------------
step "replay: releases the box must refuse"
expect_refusal "a release from before the release folders" "predates the layout-2" $LENS update --yes --tag "$TAG_NOLAYOUT"
expect_refusal "a release signed by another key" "signature verification FAILED" $LENS update --yes --tag "$TAG_OTHERKEY"
expect_refusal "a release signed by another repository's workflow" "signature verification FAILED" $LENS update --yes --tag "$TAG_FORK"
cp -a "/srv/releases/releases/download/$TAG_TAMPER/lens-linux-amd64" /root/tamper.orig
printf 'tampered' >>"/srv/releases/releases/download/$TAG_TAMPER/lens-linux-amd64"
expect_refusal "a binary changed after signing" "does not match the signed SHA256SUMS" $LENS update --yes --tag "$TAG_TAMPER"
cp -a /root/tamper.orig "/srv/releases/releases/download/$TAG_TAMPER/lens-linux-amd64"
set_latest "$TAG_BASE"
expect_refusal "an automatic downgrade (latest names an older release)" "refusing automatic downgrade" $LENS update --yes
set_latest "$TAG_HEAD"
cp -a /srv/releases/cosign/cosign-linux-amd64 /root/cosign.orig
cp /rehearse/bin/unpinned-cosign /srv/releases/cosign/cosign-linux-amd64
rm -rf /var/cache/lens-cosign
expect_refusal "a cosign that is not the pinned build" "does not match the digest pinned" $LENS update --yes --tag "$TAG_TAMPER"
cp -a /root/cosign.orig /srv/releases/cosign/cosign-linux-amd64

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
rc=0
LENS_HEALTH_ATTEMPTS=3 $LENS update --yes --tag "$TAG_HEALTH" >/root/update-health.log 2>&1 || rc=$?
rm -f /usr/local/bin/curl /root/fail-health
[[ $rc -ne 0 ]] || { cat /root/update-health.log; fail "an update whose release never answered /health succeeded"; }
on_release "$TAG_HEAD"
ok "the unhealthy $TAG_HEALTH was switched back to $TAG_HEAD"

# ---- rollback and forward again --------------------------------------------
step "lens rollback to $TAG_BASE, then lens update forward to $TAG_HEAD"
$LENS rollback >/root/rollback.log 2>&1 || { cat /root/rollback.log; fail "lens rollback failed"; }
on_release "$TAG_BASE"
doctor_clean "after rollback"
$LENS update --yes >/root/update2.log 2>&1 || { cat /root/update2.log; fail "lens update after the rollback failed"; }
on_release "$TAG_HEAD"
[[ "$(api "/api/v1/jobs/$job" | jq -r '[.. | objects | .status? // empty | strings][0]')" == completed ]] ||
  fail "job $job is gone after rollback and update"
ok "job $job survived rollback and update"
doctor_clean "at the end"

# ---- what must never have happened -----------------------------------------
step "check: root ran nothing the service planted, and root's files are unchanged"
ran="$(find / -xdev -path /proc -prune -o -name 'ran-as-*' -print 2>/dev/null || true)"
[[ -z "$ran" ]] || fail "a planted canary ran: $ran"
[[ "$(stat -c '%u:%g:%a:%i:%s' /etc/shadow)" == "$(cat /root/shadow.stat)" ]] || fail "/etc/shadow's owner, mode or inode changed"
sha256sum -c --quiet /root/shadow.sha256 || fail "/etc/shadow's contents changed"
find / -xdev \( -path /proc -o -path /sys -o -path /rehearse \) -prune -o -perm -4000 -user root -print 2>/dev/null | sort >/root/setuid.after
diff -u /root/setuid.before /root/setuid.after || fail "the set of setuid-root files changed"
[[ "$(stat -c '%U' "$APP" "$APP/releases" "$APP/releases/$TAG_HEAD" | sort -u)" == root ]] || fail "the home or a release is not root's"
[[ "$(stat -c '%U' "$APP/managed-files" /var/lib/lens | sort -u)" == lens ]] || fail "the service's folders are not the service's"
ok "no canary ran; /etc/shadow and the setuid-root set are unchanged; the home is root's, managed-files and /var/lib/lens the service's"

step "SELinux"
if command -v getenforce >/dev/null 2>&1 && [[ "$(getenforce 2>/dev/null)" == Enforcing ]]; then
  denials="$(ausearch -m AVC -ts boot 2>/dev/null | grep -E 'lens|podman' || true)"
  [[ -z "$denials" ]] || { printf '%s\n' "$denials"; fail "SELinux denied lens or podman"; }
  ok "SELinux enforcing: no AVC denial for lens or podman"
else
  skip "SELinux enforcing: this container cannot provide it (getenforce: $(getenforce 2>/dev/null || echo unavailable)); the policy paths are checked only on a real RHEL or Fedora host"
fi
echo
echo "box: every check passed"
