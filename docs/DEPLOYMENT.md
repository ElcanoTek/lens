# Deploying Lens

The authoritative guide to running the Lens dashboard as a service. Everything
here is verified against `scripts/bootstrap.sh`, `scripts/update.sh`,
`scripts/lib/deploy.sh`, the operator commands (`internal/opscli`,
`internal/doctor`) and the units in `deploy/`.

You do **not** need any of this to use the CLI. `make build` and
`./bin/lens run` on a laptop with an OpenRouter key is the whole story — see the
[README quick start](../README.md#quick-start). This document is about the
long-running web dashboard.

> **Licence note.** Lens is source-available under BSL 1.1 with **no
> Additional Use Grant**, so a production deployment needs a commercial
> licence. Non-production use — evaluation, development, testing — is granted
> by the licence itself. See [LICENSING.md](LICENSING.md).

---

## Contents

- [Prerequisites](#prerequisites)
- [Install](#install)
- [What bootstrap.sh does](#what-bootstrapsh-does)
- [Layout and identity](#layout-and-identity)
- [Configuration reference](#configuration-reference)
- [TLS and reverse proxy](#tls-and-reverse-proxy)
- [Deep scraping (headless Chrome)](#deep-scraping-headless-chrome)
- [Service management and the operator CLI](#service-management-and-the-operator-cli)
- [Updating and rolling back](#updating-and-rolling-back)
- [Migrating a box to the new layout](#migrating-a-box-to-the-new-layout)
- [Upgrading from the Python release](#upgrading-from-the-python-release)
- [Doctor and host maintenance](#doctor-and-host-maintenance)
- [Run artifacts and backup](#run-artifacts-and-backup)
- [Health checks and monitoring](#health-checks-and-monitoring)
- [Troubleshooting](#troubleshooting)

---

## Prerequisites

**Supported OS: Fedora, RHEL 9+, and RHEL rebuilds (Rocky, Alma).**
`bootstrap.sh` installs packages with `dnf` and assumes systemd, SELinux and
`firewalld` conventions. It has no apt path; on Debian/Ubuntu, build and run
the dashboard by hand (`make build && ./bin/lens serve --addr 127.0.0.1:8808`
from the Lens home) or adapt the script.

| Requirement | Notes |
|---|---|
| Root access | `bootstrap.sh` refuses to run as a non-root user |
| curl | The public installer downloads the signed release over HTTPS; no GitHub credentials, Git or build tools needed |
| An OpenRouter API key | Every classification is an OpenRouter call. Runs cost real money — budget before pointing it at a large list. |
| Outbound HTTPS | To `openrouter.ai`, the sites being crawled, the iTunes Search API, the Google Play Store, and GitHub (`github.com`, `api.github.com`, `raw.githubusercontent.com`, `objects.githubusercontent.com`, `release-assets.githubusercontent.com`) for the installer and signed release binaries |
| 1 vCPU / 2 GB RAM | Enough for the direct crawl and research fallback. The deep crawler's Chrome container wants ~2 GB more RAM. |
| ~2 GB free disk | For the Selenium Chrome image (optional, deep crawl only), the pinned `cosign` cache (`/var/cache/lens-cosign`) and whatever run output you keep |
| A public DNS record | Only if you want Caddy to obtain a Let's Encrypt certificate |

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/ElcanoTek/lens/main/install.sh | sudo bash
```

A Lens box runs signed releases and nothing else: there is no source checkout,
no Git, and no Go or Node on it, and nothing is ever built there. The binary
carries its own unit, proxy configs and operator scripts (`lens
extract-deploy`), so one signature covers everything root installs.

The installer function is parsed in full before it runs. In a root SSH shell,
use `bash` instead of `sudo bash`. `install.sh` downloads the latest published
release (or `--tag vYYYY.MM.DD.N`), checks the cosign it uses against the
digest pinned in the script, verifies the release's Sigstore signatures and
checksums, and runs that release's own `bootstrap.sh`. It refuses a box that
already has Lens: use `lens update` for upgrades, or
`sudo bash /usr/local/lib/lens/bootstrap.sh` to reconfigure. For a reviewed
install, read `install.sh` and `scripts/` at the release's tag on GitHub, then
run the `install.sh` you read with that `--tag`.

Releases are public. `GITHUB_TOKEN` (or `GH_TOKEN`), when set, is used only to
ask `api.github.com` for the latest release under a higher rate limit; an
expired one is ignored.

The installer prompts for:

1. **`AUTH_SIGNING_PUBKEY`** — the Ed25519 *public* key of the auth service
   that mints the session cookie. Required by startup validation.
2. **Authentication mode** — legacy `elcano`, or `central` with issuer URL,
   public Lens URL, client ID and client secret.
3. **OpenRouter API key** — required; input is hidden.
4. **Public hostname** — blank skips Caddy entirely.
5. **Let's Encrypt** — yes/no, plus an optional contact email.

Existing `/opt/lens/.env` values are parsed as data, and custom keys/comments
are preserved. Reconfiguration restarts the application; finish active jobs first.

### Unattended install

```bash
sudo env \
  LENS_BOOTSTRAP_NON_INTERACTIVE=1 \
  AUTH_SIGNING_PUBKEY="<base64 ed25519 public key>" \
  OPENROUTER_API_KEY="sk-or-v1-..." \
  LENS_BOOTSTRAP_HOSTNAME="lens.example.com" \
  LENS_BOOTSTRAP_SETUP_CADDY=Y \
  LENS_BOOTSTRAP_USE_LETSENCRYPT=Y \
  LENS_BOOTSTRAP_LE_EMAIL="ops@example.com" \
  bash /usr/local/lib/lens/bootstrap.sh
```

In non-interactive mode any prompt without an environment value **and** without
a default aborts the run, except the optional hostname, contact email and TypeSafe fallback key.
For a fresh unattended host, download `install.sh` to a private temporary file,
then pass these same variables to `bash` with that file.

### Bootstrap environment variables

| Variable | Default | Purpose |
|---|---|---|
| `LENS_BOOTSTRAP_NON_INTERACTIVE` | `0` | Never prompt; fail on a missing required value |
| `TYPESAFE_API_KEY` | — | Optional direct fallback for Jev custom categories when OpenRouter fails; hidden prompt interactively, skipped if absent in unattended installs; existing `.env` value preserved |
| `LENS_BOOTSTRAP_SKIP_CHROME` | `0` | Skip the `chromium` + `chromedriver` packages |
| `LENS_BOOTSTRAP_SKIP_DEEP` | `0` | Skip podman and the Selenium Chrome image |
| `LENS_BOOTSTRAP_HOSTNAME` | — | Public hostname for TLS; blank skips Caddy |
| `LENS_SET_HOSTNAME` | — | `1` renames the box to the public hostname whatever its current name; `0` never renames. Unset renames only from `vultr.guest`/`localhost`/`localhost.localdomain` |
| `LENS_BOOTSTRAP_SETUP_CADDY` | `Y` | Install and configure Caddy (only asked when a hostname is given) |
| `LENS_BOOTSTRAP_USE_LETSENCRYPT` | `Y` | `n` uses Caddy's `tls internal` self-signed certificate instead |
| `LENS_BOOTSTRAP_LE_EMAIL` | — | ACME contact address, written into the global Caddyfile |
| `LENS_DEEP_SCRAPE_IMAGE` | `docker.io/selenium/standalone-chrome:latest` | Chrome image to pre-pull |
| `APP_DIR` | `/opt/lens` | Runtime install directory |
| `APP_USER` | `lens` | Service account |
| `LENS_UPDATE_TAG` | latest release | The release to install (as `--tag`) |

## What bootstrap.sh does

First (step 0) it downloads the signed release (the latest, or `--tag`) into a
root-only folder, verifies it with the `cosign` pinned in the `cosign.lock`
beside it (cached under `/var/cache/lens-cosign`), has the verified binary
write out the scripts it carries, and runs that copy of `bootstrap.sh`, which
verifies the release again. `install.sh` does the same on a fresh box. A
re-run refuses to go back to an older release unless you name it with `--tag`
(or pass `--allow-downgrade`). Then seven steps, in order:

1. **`dnf install`** — `curl jq openssl util-linux ca-certificates
   bind-utils`, plus `chromium chromedriver` (unless `SKIP_CHROME`) and
   `podman` (unless `SKIP_DEEP`). Then, when `cockpit-ws` is installed, it
   removes Cockpit with
   `dnf -y remove 'cockpit*'`: the Vultr Fedora image ships Cockpit's
   root-capable web login on :9090, and Lens hosts are administered over ssh
   only. `LENS_KEEP_COCKPIT=1` keeps it; a failed removal only warns.
   Next it makes SSH key-only: Vultr's cloud-init leaves
   `PasswordAuthentication yes` in `50-cloud-init.conf`, so bootstrap writes
   `/etc/ssh/sshd_config.d/01-no-password-login.conf` (passwords off, root by
   key only; it sorts first, and sshd keeps the first value it reads), checks
   it with `sshd -t` and reloads sshd. It is the safety net for a box created
   without the `elcano-key-only-ssh` startup script. It skips with a warning
   when root and `/home/*` have no authorized key (that would lock everyone
   out), does nothing when the file is already in place, removes the file
   again if `sshd -t` rejects it, and never fails the install. It also skips
   when `sshd -T` shows public-key login off.
   `LENS_KEEP_SSH_PASSWORDS=1` skips it.
2. **User** — creates the `lens` *system* user with home `/opt/lens` and
   shell `/usr/sbin/nologin`.
3. **Release** — stages the verified binary, with the `scripts/` and
   `deploy/` it carries, sealed as `releases/<tag>`. The binary is static
   (`CGO_ENABLED=0`) and carries the dashboard assets and taxonomy too. On a
   fresh box the whole home is built in a root-only `/opt/.lens-new-XXXXXX`
   and renamed to `/opt/lens`.
4. **Configuration** — writes `.env` with `lens env set` (values travel
   through the environment, never argv), `root:lens 0640`, by rename, and
   makes the service's folders (`managed-files`, `.local`, `.config`,
   `.cache`) empty and the service's when missing.
5. **Rootless podman** — as the service, through the runner: subuid/subgid
   ranges `200000-265535` (root edits `/etc/subuid` and `/etc/subgid`),
   `loginctl enable-linger lens` so `/run/user/<uid>` survives without a
   login session, `podman system migrate` and a pre-pull of the Chrome image
   so the first deep crawl doesn't stall (unless `SKIP_DEEP`).
6. **Start** — switches to the release (`lens_l2_activate`, as an update
   does): the access database is migrated to `/var/lib/lens` as the service
   (a custom `LENS_ACCESS_DB` is never moved or rewritten), the unit
   (`/usr/local/lib/systemd/system/lens.service`), `/usr/local/bin/lens` (a
   root-owned copy of the binary), the operator scripts
   (`/usr/local/lib/lens`) and `/etc/motd` are installed from the release, and the service is started and must answer
   `http://127.0.0.1:8808/health`. On a re-run a new release that does not
   answer is switched away from. Then older releases and retired trees older
   than 14 days are pruned.
7. **TLS** — optionally installs Caddy, opens http/https in firewalld and
   waits up to 45 s for TLS.

Given a public hostname (step 4), bootstrap also names the box after it, so
prompts stop reading `root@vultr`. It renames only when the current static
hostname is an unset cloud-image default (`vultr.guest`, `localhost`,
`localhost.localdomain`); any other name, short ones included, is left alone and
bootstrap prints the `hostnamectl set-hostname <fqdn>` to run.
`LENS_SET_HOSTNAME=1` forces the rename, `LENS_SET_HOSTNAME=0` skips the step.
A rename runs `hostnamectl set-hostname`, writes
`/etc/cloud/cloud.cfg.d/99-preserve-hostname.cfg` (`preserve_hostname: true`,
`manage_etc_hosts: false`) when `/etc/cloud` exists, and replaces the old hostname on the `127.0.0.1`/`::1` lines in `/etc/hosts`
with `<fqdn> <short>`, keeping every other alias on the line (localhost names
are never replaced). When no line names the FQDN, it appends both loopback lines. It is idempotent, never fails the
install, and `lens update` never renames a box (`scripts/lib/hostname.sh`).

Bootstrap, deploys and host-changing operations share a non-blocking lock
(`/run/lens-deploy/deploy.lock`, in root's own 0700 deploy directory, so no
other account can create or hold it); a concurrent operation exits 75. Run bootstrap
again to fill missing configuration; use `lens env edit` to change existing values.

## Layout and identity

```
/opt/lens/              the Lens home, root's (0755); see "The new layout" below
  ├── releases/<id>/    sealed releases: bin/lens scripts/ deploy/ REVISION MANIFEST
  ├── current, previous links to releases/<id>; bin -> current/bin
  ├── .env              secrets, root:lens 0640 (written by root, by rename)
  ├── config.json       root:lens 0640
  ├── managed-files/    the service's
  │   ├── inputs/       uploaded CSV/XLSX lists
  │   ├── outputs/      per-job output.csv, progress.json, .log, plus _jobs.json
  │   └── spool/        lens submit hand-off (0700)
  └── .local/ .config/ .cache/   the service's rootless podman storage (holds the pulled images)
/var/lib/lens/          persistent application state (owned by lens:lens, 0750)
  ├── access.db         central allowlist, hashed sessions and revocation state, 0600
  └── api_tokens.db     API token hashes and the download-link key (once minted)
/var/cache/lens-build/  root-owned Go module/build cache and toolchain (disposable)
/usr/local/lib/systemd/system/lens.service   the current release's deploy/lens-layout2.service
/usr/local/bin/lens                     operator CLI: root-owned copy of bin/lens
/etc/caddy/Caddyfile.d/lens.caddyfile   (optional; or conf.d/lens.caddy)
/etc/motd
```

The `lens` account is a system user with no login shell. `lens.service` runs
`/opt/lens/bin/lens serve --addr 127.0.0.1:8808` with `WorkingDirectory=/opt/lens`
(the Lens home: `.env`, `config.json`, `managed-files/`) — never directly
exposed; a reverse proxy terminates TLS in front of it. Each dashboard job is a
`lens run` subprocess of the same binary, run as `lens` in that directory.

`lens.service` is hardened, but deliberately less than you might expect.
Each of `NoNewPrivileges`, `ProtectControlGroups`, `ProtectKernelTunables`,
`PrivateTmp` and `ProtectHome` was tried and removed because each breaks a
different layer of rootless podman — the reasons are documented inline in the
unit. Do not "re-harden" it without re-testing a deep scrape.

## Configuration reference

Three layers, later winning: **built-in defaults** → `config.json` →
environment / CLI flags.

### Environment variables

Read from `/opt/lens/.env` via `EnvironmentFile=`, and by every `lens`
process from the nearest `.env` in its working directory or a parent
(`internal/dotenv`, a port of python-dotenv, so the grammar is unchanged);
variables already set win. Jobs run as `lens` and load `.env` themselves, so the
service user must be able to read it.

| Variable | Required | Default | Purpose |
|---|---|---|---|
| `OPENROUTER_API_KEY` | **Yes** | — | OpenRouter credential. `lens run` refuses to start without it, so every dashboard job fails while it is unset (the dashboard itself still starts; `lens doctor` reports it). |
| `AUTH_SIGNING_PUBKEY` | Yes, for the dashboard | *(empty)* | Base64 of the auth service's 32-byte Ed25519 **public** key. Only verifies signatures — it cannot mint a session, so distributing it is safe. Empty means every request redirects to login. |
| `AUTH_LOGIN_URL` | No | `https://auth.elcanotek.com` | Where unauthenticated browsers are sent. Point at your own auth service. |
| `AUTH_COOKIE_NAME` | No | `elcano_auth` | Session cookie to verify. |
| `LENS_AUTH_MODE` | No | `elcano` | `elcano` preserves legacy magic-link cookies; `central` enables confidential-client handoff and Lens-only sessions. |
| `AUTH_ISSUER_URL`, `LENS_PUBLIC_URL` | Central mode | — | Exact Auth and Lens origins. |
| `AUTH_CLIENT_ID`, `AUTH_CLIENT_SECRET` | Central mode | — | Per-deployment Auth client credentials. |
| `LENS_SESSION_SECRET` | Central mode | — | At least 32 random bytes for signed login state. |
| `LENS_ACCESS_DB` | No | `/var/lib/lens/access.db` | Persistent local access/session/revocation SQLite database. |
| `LENS_MAX_PARALLEL_JOBS` | No | `1` | Dashboard jobs run at once (1–8). Website jobs each run their own crawler pool, so 2–3 suits a small host. |
| `SCRAPER_VERBOSE` | No | *(unset)* | `1`/`true`/`yes`/`on` enables extra CLI diagnostics. Same as `--verbose`. |
| `LENS_HOME` | No | working directory | Lens home for `lens serve` (`.env`, `config.json`, `managed-files/`). The unit relies on `WorkingDirectory=/opt/lens` instead. |

### config.json

Optional. Every key falls back to the default shown. The full annotated set
lives in [`config.json.example`](../config.json.example); the table below is
the same list grouped by concern.

| Key | Default | Purpose |
|---|---|---|
| `input_csv_path` | `input.csv` | CLI input list |
| `output_csv_path` | `output.csv` | CLI results file (appended) |
| `progress_file_path` | `progress.json` | Resumable state |
| `log_file_path` | `site_analysis.log` | Run log |
| `llm_model` | `~openai/gpt-luna-latest` | Classification model. Tracks the current GPT Luna release. |
| `llm_fallback_model` | `~openai/gpt-mini-latest` | Used when the primary is unavailable |
| `llm_temperature` | `0.1` | Low, for repeatable tiers |
| `llm_max_tokens` | `1500` | Truncated classifications are retried, not faked |
| `llm_request_max_retries` | `3` | Per-request retries |
| `llm_request_timeout` | `60` | Seconds per LLM call |
| `scrape_mode` | `auto` | `auto` (direct → deep → research) \| `direct` \| `deep`. A legacy `firecrawl` value runs as `auto`, with a warning. |
| `concurrent_sessions` | `5` | Website fetch concurrency |
| `request_timeout` | `30` | Seconds per page fetch |
| `max_retries` | `3` | Fetch retries |
| `retry_delay` | `2` | Seconds between fetch retries |
| `session_timeout` | `300` | HTTP session lifetime |
| `min_content_length` | `500` | Shortest body accepted as real content |
| `reject_redirects` | `true` | Direct pass fails off-host redirects (a domain ↔ its own subdomains is not off-host) |
| `user_agent` | current-Chrome string | An ancient UA is itself a bot signal |
| `skip_deep_retry_on_block` | `true` | Deep pass skips sites the direct pass proved are blocked (401/403/429 or a block page) rather than retrying from the same IP |
| `deep_retry_enabled` | `false` | Allow the deep retry pass, and run it by default. Off turns the pass off for every dashboard, `lens submit` and API job: the dashboard checkbox is disabled, jobs can only turn it off (dashboard "Retry with headless Chrome", `lens submit --deep` / `--no-deep`; `lens submit` with neither follows this setting) and deep-scrape-mode jobs are refused. `lens run --deep-retry on\|off` still overrides it for a CLI run |
| `retry_follow_redirects` | `true` | Deep retry pass follows cross-host brand→parent redirects (e.g. `foxnewsdigital.com` → `foxnews.com`) that the direct pass rejects. A legacy `firecrawl_follow_redirects` is honoured when this is unset. |
| `deep_scrape_podman_binary` | `podman` | Container runtime |
| `deep_scrape_image` | `docker.io/selenium/standalone-chrome:latest` | Fully qualified on purpose — Podman refuses short names without a TTY |
| `deep_scrape_container_name` | `elcano-lens-chromedriver` | Container name prefix; each run uses `<name>-<pid>` on free ports so parallel jobs never share a browser |
| `deep_scrape_port` | `4444` | ChromeDriver port, used only with `deep_scrape_keep_container` |
| `deep_scrape_vnc_port` | `0` | noVNC port for watching a scrape, published on `127.0.0.1` only; `0` leaves it off |
| `deep_scrape_extra_args` | `[]` | Extra `podman run` arguments (not `--network`: the container runs on `pasta:--no-map-gw` with only the egress proxy port forwarded) |
| `deep_scrape_startup_timeout` | `45` | Seconds to wait for ChromeDriver |
| `deep_scrape_wait_after_load` | `1.0` | Settle time after page load |
| `deep_scrape_keep_container` | `false` | Leave the container up after a run and reuse it by its fixed name and port (one job at a time) |
| `deep_scrape_pull_policy` | `always` | Refresh Chrome every run |
| `research_fallback_enabled` | `true` | Classify blocked sites from public research instead of failing them. Off turns the pass off for every job: the dashboard checkbox is disabled and jobs can only turn it off |
| `research_model` | `perplexity/sonar` | Needs built-in web search. `perplexity/sonar-pro` is also supported. |
| `research_temperature` | `0.2` | — |
| `research_max_tokens` | `1500` | — |
| `research_max_concurrent` | `12` | Concurrent research-fallback requests; API-bound, independent of `concurrent_sessions` |
| `ios_request_timeout` | `30` | iTunes Search API |
| `ios_request_delay` | `5.0` | Deliberately slow; the API rate-limits hard |
| `ios_max_concurrent` | `1` | Sequential |
| `ios_max_retries` | `3` | — |
| `ios_retry_delay` | `3.0` | — |
| `android_request_timeout` | `30` | Play Store scraper |
| `android_request_delay` | `10.0` | Even slower; Play blocks fast scrapers |
| `android_max_concurrent` | `1` | Sequential |
| `android_max_retries` | `3` | — |
| `android_retry_delay` | `5.0` | — |
| `ctv_research_model` | `perplexity/sonar` | CTV step 1 |
| `ctv_research_temperature` | `0.3` | — |
| `ctv_research_max_tokens` | `2000` | — |
| `ctv_classification_model` | `~openai/gpt-luna-latest` | CTV step 2. Same moving alias as `llm_model`. |
| `ctv_classification_fallback_model` | `~openai/gpt-mini-latest` | Cross-provider fallback |
| `ctv_classification_temperature` | `0.1` | — |
| `ctv_classification_max_tokens` | `1500` | — |
| `ctv_max_concurrent` | `5` | — |
| `ctv_request_delay` | `1.0` | — |
| `ctv_max_retries` | `3` | — |
| `ctv_retry_delay` | `2.0` | — |
| `job_retention_days` | `90` | Days `lens serve` keeps finished runs and orphaned output files; `0` turns the daily pruning off. See [Retention](#retention). |
| `job_retention_threshold_gb` | `10` | The daily pruning deletes runs and files only while `inputs/` and `outputs/` together hold more than this; `0` prunes by age alone |
| `prune_unreferenced_inputs` | `false` | Also delete uploads older than `job_retention_days` that no remaining run uses. Off keeps every upload |

`lens serve` reads `/opt/lens/config.json` at start, and every job reads it
again when it starts, so a change applies to the next job (restart for the
dashboard's own defaults). Note that `config.json` is **git-ignored** — it is local
state, not part of a release. Old `firecrawl_*` keys left in a `config.json`
are ignored.

## TLS and reverse proxy

### Caddy (recommended, and what bootstrap installs)

Give bootstrap a hostname and it does the rest: `dnf install caddy`, writes the
ACME contact email, `admin off` and `servers { protocols h1 h2 }` into the one global
options block (`lens_caddy_ensure_global` in `scripts/lib/caddy-site.sh`), and renders `deploy/lens.caddy` with
`{{HOSTNAME}}` substituted into a directory `/etc/caddy/Caddyfile` already
imports. On stock Fedora that is `/etc/caddy/Caddyfile.d/lens.caddyfile`; when
no usable import exists, bootstrap appends `import conf.d/*.caddy` and writes
`/etc/caddy/conf.d/lens.caddy`. Before opening the firewall it checks that the
configuration validates and that Caddy actually loads a Lens proxy for the
hostname, and it removes its own copies left in a directory that is no longer
imported (files without the first-line marker are never touched). The site block
reverse-proxies to `127.0.0.1:8808` and sets HSTS, `X-Content-Type-Options`,
`X-Frame-Options: DENY` and a strict referrer policy.

HTTP/3 is off because the firewall opens only TCP 443 (firewalld's `https`
service), never UDP 443: with Caddy's default, every response advertised
`Alt-Svc: h3` and browsers tried QUIC, timed out and fell back to TCP on each
fresh visit. The admin API is off because Caddy otherwise serves it on
`localhost:2019` with no authentication, and it returns and replaces the whole
configuration for anything on the box that can be made to send it a request.
Nothing in Lens uses it; the cost is that there is no live `caddy reload`, so
bootstrap and `lens tls reload` apply a changed Caddyfile by restarting Caddy.
`lens update` applies the same global options (step 2 of
[Updating](#updating-and-rolling-back)), so a box bootstrapped before these changes gets them
on its next update. On a box on the new layout, where `/opt/lens/current` is a
release only root can change, `lens doctor` prints a command for `caddy-http3`
or `caddy-admin` that applies them without updating (as root):

```bash
bash -c '. /opt/lens/current/scripts/lib/caddy-site.sh && { lens_caddy_ensure_global /etc/caddy/Caddyfile || [ $? = 3 ]; }' \
  && caddy validate --adapter caddyfile --config /etc/caddy/Caddyfile && lens tls restart
```

Elsewhere the remedy is `lens update`.

The edit is idempotent and extends the existing global block (an `admin`
option already there is kept); `lens tls restart` drops open connections for
the moment Caddy takes to restart. The helper exits 3 when the global block
has a hand-written `servers` option without `protocols`: it still writes
`admin off` and the command still restarts, but `protocols h1 h2` has to be
added to that block by hand. `caddy-admin` stays a warning until the running
Caddy no longer answers on `localhost:2019`, so a Caddyfile that was edited
but never restarted is not reported as fixed.

Answer "no" to Let's Encrypt and bootstrap injects `tls internal`, giving a
Caddy-signed certificate — right for a private network or a host without
public 80/443.

Certificates renew themselves roughly 30 days before expiry. There is no cron
job to install.

```bash
lens tls status     # hostname, certificate subject/issuer/dates, Caddy state
lens tls reload     # apply the Caddyfile: systemctl restart caddy (the admin API is off)
lens tls restart    # systemctl restart caddy
```

Bootstrap also cross-checks DNS: if the hostname resolves somewhere other than
this host's public IP it warns rather than failing, because ACME will fail
later in a much less obvious way.

### nginx (alternative)

`deploy/nginx-lens.conf` exists for shops standardised on nginx. It is **not**
installed by bootstrap. Edit `server_name`, then:

```bash
sudo dnf install -y nginx certbot python3-certbot-nginx
sudo cp deploy/nginx-lens.conf /etc/nginx/conf.d/lens.conf
sudo nginx -t && sudo systemctl enable --now nginx
sudo certbot --nginx -d lens.example.com --agree-tos --redirect
```

`client_max_body_size 100m` must stay at or above Lens's 100 MB upload limit
(`MaxUploadBytes` in `internal/jobs/files.go`), or large uploads fail at the proxy with a 413 before Lens
sees them.

If SELinux is enforcing, allow nginx to make outbound connections:

```bash
sudo setsebool -P httpd_can_network_connect 1
```

## Deep scraping (headless Chrome)

The second rung of the ladder (direct → deep → research) runs `docker.io/selenium/standalone-chrome` under
rootless podman on `127.0.0.1:4444`, with noVNC on `127.0.0.1:<deep_scrape_vnc_port>` if you
turn it on to watch (reach it over an SSH tunnel). Both ports are published on loopback only:
neither WebDriver nor noVNC has authentication.
Concurrency is forced to 1 — one Chrome session is all that is practical.

Neither scraper fetches anything but public addresses, because the sites they
fetch come from uploaded lists and from redirects those sites choose, and what
they fetch is sent to the model and summarised into the results. The direct
pass refuses to connect to loopback, private (RFC 1918), link-local (including
the `169.254.169.254` metadata service), CGNAT, IPv6 unique-local, multicast
and reserved addresses, checked on every connection after DNS, so redirects
and names that resolve inside the network are caught too. In the deep pass,
Chrome sends every request, with no bypass even for `localhost` and loopback
or link-local addresses, through a proxy inside the Lens process on the
host's loopback, which dials with the same check. The container's network
(`--network=pasta:--no-map-gw,-T,<proxy port>`) forwards that one port to the
host and does not map the gateway to the host's loopback, and Lens also checks
where each page landed before reading it. A kept container
(`deep_scrape_keep_container`) is labelled with its proxy port and replaced
when a run cannot take that port over. Such a site fails with `refusing to
connect to non-public address …` (in the deep pass, the browser sees a reset
connection, `net::ERR_CONNECTION_RESET`, and the run log names the refusal)
and goes on to the research fallback.

```bash
podman ps --filter name=elcano-lens-chromedriver   # is it up?
podman logs elcano-lens-chromedriver               # ChromeDriver logs
podman stop elcano-lens-chromedriver               # kill a stuck session
```

Lens starts and stops the container itself; set `deep_scrape_keep_container` to
keep it alive between runs. `deep_scrape_pull_policy` defaults to `always` so
each run gets current Chrome.

To run a host with no containers at all, install with
`LENS_BOOTSTRAP_SKIP_DEEP=1`. Auto mode probes the deep rung at runtime and
skips it when Podman isn't there, degrading cleanly to a plain
direct crawl plus the research fallback.

Sites the direct pass proved are blocked by anti-bot (401/403/429 or a block
page) skip this rung (`skip_deep_retry_on_block`): Chrome renders from the
same datacenter IP and would fail identically, and repeated hits from one IP
are what turn a soft block into a permanent ban. They go straight to the
research fallback, which classifies them from public sources without
contacting the site from this host.

## Service management and the operator CLI

Bootstrap and every update install `/usr/local/bin/lens` as a root-owned copy
of the release binary, so the operator CLI and the service are always the same
build (`lens --version` prints it). It is never a link into `/opt/lens`:
root runs the CLI, so nothing in the Lens home may change what it runs.
Commands that need root re-run themselves under `sudo`. `lens token`,
`lens access`, `lens prune` and `lens submit` re-run as root as well, and root runs their
service half as `lens` through the service runner, on the new layout only
(below); on any other home they run only as the `lens` account itself.
An operator needs sudo rights but not a root shell. `lens --help` lists every
command.

### The new layout (root-owned `/opt/lens` with release folders)

A box whose `/opt/lens` passes the root-trusted check (`lens internal
check-trusted /opt/lens`: every component from `/` root's, closed to group and
others, no ACL) and holds release folders (a `current` link whose
`bin/lens` exists) is on the new layout, the only one this release installs,
updates or acts on as root:

```
/opt/lens/                    root:root 0755   the Lens home and WorkingDirectory
  releases/<id>/              root:root 0755   sealed: bin/lens scripts/ deploy/ REVISION MANIFEST
  current, previous           root symlinks    -> releases/<id>, replaced by rename
  bin                         root symlink     -> current/bin (the unit keeps /opt/lens/bin/lens)
  .env  .env.shared config.json  root:lens 0640  written only by root, by rename
  .lens-retired/              root:root 0700   releases that no longer verified, and the retired data/
                                               (purged after 14 days, below)
  managed-files/ .local/ .config/ .cache/  lens:lens  the service's
/usr/local/lib/systemd/system/lens.service     the current release's deploy/lens-layout2.service
/usr/local/bin/lens, /etc/motd                 copies from the current release
/usr/local/lib/lens/          root:root 0755   its scripts/: update.sh, bootstrap.sh, rollback.sh, host.sh, cosign.lock, lib/
/opt/.lens-retired/           root:root 0700   what migration and bootstrap retired (purged after 14 days)
/var/lib/lens/                lens:lens        the access and API-token databases (the service's)
```

`<id>` is the release tag (or `src-<sha12>-<utc>` for a release built on the
box before Lens was binary-only; the next update leaves it). A release is
staged in a root-only `releases/.incoming-XXXXXX` from the signed binary and
the `scripts/` and `deploy/` that binary writes itself (`lens extract-deploy`,
which writes only into a new folder and refuses a path through a symlink),
sealed (`lens internal release-seal`: modes made 0644 or
0755, a setuid or setgid file, a symlink or a hard link refused, and a
`MANIFEST` with every file's sha256 and mode written last) and renamed into
place. Nothing writes into an existing release: one that already exists is
reused when it verifies (`lens internal release-verify`) and is otherwise moved
into the root-only `/opt/lens/.lens-retired/` (inside the home, so the move
is a rename on the home's own filesystem, never a copy). Every release must
say it is layout 2: a signed `release.json` with `"layout": 2`. The release workflow labels
`release.json` from the published commit's own `deploy/layout`
(`scripts/release-layout.sh` reads it from git objects), so an older commit
released by hand is never labelled layout 2, and every layout-2 release
carries `lens migrate-layout`. Fresh installs (`bootstrap.sh`) and migrated
boxes ([Migrating a box to the new layout](#migrating-a-box-to-the-new-layout))
are on this layout; `lens update` and bootstrap refuse every other box.

On such a box:

- `lens update`, `lens rebuild`, `lens host` and `lens rollback` run the
  current release's own `scripts/` from its `releases/<id>` folder, once the
  root-owned CLI has verified that whole release (every helper a script
  sources runs as root too). An operator's command re-runs under sudo before
  it touches anything. `update.sh` stages the target as a new release, then
  hands over to the staged release's own `update.sh`, which
  runs the podman steps and then switches to it (below). After a successful
  update every release but `current` and `previous` is deleted.
  `lens rebuild` downloads, verifies and deploys the *current* release's tag
  again, never a newer one, so it never redeploys a release that an update or
  `lens rollback` just switched away from. The service's folders are made
  before podman runs as the service.
- `/usr/local/lib/lens` is a copy of the current release's `scripts/`,
  replaced whole on every switch. The `lens` commands use the release
  folder's own scripts; this copy is the fixed path for re-running
  `bootstrap.sh` and for updating when the CLI cannot. A folder by that name
  holding anything else stops the switch in its preflight. A release from
  before Lens was binary-only does not replace it, so after a rollback to one
  (whose own `lens update` wants `/opt/lens-src`) go forward with
  `sudo bash /usr/local/lib/lens/update.sh`.
- Every switch between releases (an update, a bootstrap re-run, a fresh
  install, `lens rollback`) is one function, `lens_l2_activate` in
  `scripts/lib/layout2.sh`, so all of them keep the same order:
  1. Preflight, changing nothing: a binary root already trusts verifies the
     target release, and no unit file in `/etc/systemd/system` shadows the
     one installed. A failure here leaves the service running.
  2. Only then is the service stopped and the access database migrated (as
     the service). The migration waits for systemd to answer that the
     service is inactive, failed or not loaded; any other answer, or none
     (systemctl cannot reach systemd), stops the switch here. If this step
     fails, nothing has switched and the service is started again.
  3. `current` moves to the target, and the release it leaves stays
     reachable as `previous` (unless both were built from the same commit,
     so `lens rebuild` keeps the rollback target); the target's unit, CLI,
     scripts and motd are installed, the service starts, and `/health` is checked.
  4. On any failure in 2 or 3 (or an interrupt) it switches back, once
     systemd answers that the service stopped (otherwise `current` stays
     where it is and the reason is printed). The release to return to is
     verified first, and one that no longer verifies is never switched
     back to: the service is left stopped and the reason printed. Otherwise `current`, `previous`, the unit and the
     CLI are put back and it is started and health-checked. Older releases
     are pruned only after the new one is healthy.
- `lens rollback` checks `previous` with the current release's binary (never
  `previous`'s own, which runs as root only once it verifies), switches to it
  as above and, once it is healthy, clears `previous` (a second rollback
  refuses). A rollback whose target fails its health check switches back to
  the release it left, with `previous` as it was. There are no snapshots of a
  live tree.
- `lens config edit` edits a copy of `config.json` in root's
  `/run/lens-deploy` (starting from the defaults when there is none) and writes
  back only a JSON object, `root:lens 0640`, by rename. `lens env edit` does the
  same for `.env` (`lens env edit /opt/lens/.env.shared` for that file), and
  drops a leading byte-order mark from what it opens and what it saves. Either
  takes effect after `lens restart`.
- `lens env set` writes each value `KEY='value'`, or `KEY="value"` when it has
  a single quote, replacing every statement that sets the key (an `export`
  line, a bare `KEY` line, a duplicate) and dropping a leading byte-order
  mark. A value with a backslash, a `${...}`, a line break, or a single quote
  together with a double quote, `$` or backtick has no form that systemd,
  the shell and Lens's dotenv all read alike, so it is refused and nothing is
  written (bootstrap stops on it); spell it out without them.
- `lens update` says "nothing to update" only when the live release is
  already the target, whole: `current` is `releases/<tag>` with `bin` going
  through it, `.deployed-revision` names its commit, and
  `/usr/local/lib/lens` holds its scripts. Anything short of that is repaired
  by the update, and a box on an old source build switches to the signed
  release.
- `lens migrate-access-db` stops only root on a broken home; the service half
  that `lens internal migrate-access-db` runs is not root and acts on nothing
  of root's.
- `lens submit` by an operator who is not root re-runs under sudo before it
  looks at a root-owned home, as the other operator commands do.
- The target is `--tag`, else the latest published release. A fresh install builds
  the home in a root-only `/opt/.lens-new-XXXXXX` and renames it to
  `/opt/lens` once it holds a current release, so `/opt/lens` cannot be a
  mount point (bootstrap stops and says so; mount the volume at `/opt`). A
  re-run switches as `lens update` does: the service keeps running until the
  preflight checks pass, and a new release that fails its health check is
  switched away from.
- Root never works inside the service's directories itself; it runs a process
  as the service through one runner (the service's uid and groups, a clean
  environment, no terminal, piped output with control characters removed, a
  timeout): `lens token`, `lens access`, `lens prune`, `lens submit` (from a non-root
  operator they re-run under sudo first), the access-database migration
  (`lens internal migrate-access-db`, which also makes `/var/lib/lens` when
  missing), podman (`lens internal podman`) and the removal of what the
  retired Firecrawl stack left in the service's podman storage
  (`lens internal firecrawl`, on every update and during migration; `lens
  doctor` lists any leftovers). Root makes the service's
  missing top-level folders empty (`lens internal service-dirs`) and never
  goes below them.
- The unit (`deploy/lens-layout2.service`) has no `StateDirectory=`: systemd
  would re-own `/var/lib/lens` recursively as root on every start. It is
  installed in `/usr/local/lib/systemd/system`, so a unit file in
  `/etc/systemd/system` would override it and stops the update. A masked
  `lens.service` (in `/etc/systemd/system` or at runtime) stops every release
  switch (update, bootstrap, rollback) in its preflight, before the service
  stops, since the new release could not be started: `systemctl unmask
  lens.service`, then run it again.
- `lens run`, `lens manage` and `lens serve` refuse to run as root (the
  dashboard is the service's, started by systemd), and so does
  `lens migrate-access-db` (root's form is `lens internal migrate-access-db`,
  which runs the migration as the service). They ask about the home they
  really use, not only `LENS_APP_DIR`: `LENS_HOME` or the working directory,
  and the folders of the paths `--env-file`, `--legacy` and `--target` name,
  each made absolute and asked with every folder above it (so a working
  directory or path inside the home counts as the home).
- An operator who is not root decides nothing on a root-owned `/opt/lens`:
  `update`, `rebuild`, `rollback`, `host`, `env`, `config`, `token` and
  `access` re-run under sudo first, so a home closed to the operator (a 0750
  `root:lens`, say) is never read as the old layout. The installer's own
  `lens env set FILE KEY...` and `lens env dump0 FILE` are the exception:
  they ask about the folder of the file they are given (bootstrap's
  `APP_DIR`, which need not be `LENS_APP_DIR`) and never re-run under sudo
  (which would drop the `KEY` variables). Root is refused only when that
  folder is a broken release home (`LENS_APP_DIR`, or a folder with
  `releases/`); any other folder of root's is no Lens home. A caller who is
  not root acts with its own permissions.

A `/opt/lens` that is root's and has a release installed but fails the
root-trusted check (a directory on the way was opened to its group, say), or
has no release folders, or has release folders but no current release (a
missing or dangling `current`, or one not written exactly as
`releases/<id>`: a trailing slash or an absolute path reaches the same files
but the switch, the switch back and pruning cannot read it), is neither:
`lens update` and bootstrap stop before changing anything in it, since the
old layout's steps are gone and nothing may act on it as root.
Whenever such a home holds files, every `lens` command that acts on the home as root
(`update`, `rebuild`, `rollback`, `host`, `env`, `config`, `submit`, `token`,
`access`, `migrate-access-db`, and root's `run` and `manage`) refuses too,
rather than act on it.
Fix the path's permissions. So is a root-owned `/opt/lens` that holds files but no release at all
(an install that stopped part way): move it aside and re-run bootstrap. An
empty one (or one with only `lost+found`) is refused by `lens update`;
bootstrap installs only where `/opt/lens` does not exist yet, so remove it
first.
Bootstrap itself never leaves that state, since it builds a fresh home beside
`/opt/lens` and renames it into place.

`lens token`, `lens access` and `lens prune` refuse a service account that is root
(`LENS_APP_USER=root`, which the sudo re-run carries), as the runner does.

On any other home (the old layout, where the `lens` account owns
`/opt/lens`, or a home that is not installed) no root command acts:
`lens update`, `rebuild`, `rollback`, `host`, `env show` and `env edit` stop
before running anything and, on an old-layout home, print the migration
procedure ([Migrating a box to the new layout](#migrating-a-box-to-the-new-layout));
`lens env set` as root writes only into a root-trusted folder; and
`lens token`, `lens access`, `lens prune` and `lens submit` run only as the `lens` account
itself (never handed to it with `runuser` or `sudo -u` from root).

| Command | What it does |
|---|---|
| `lens start` | `systemctl start lens.service` |
| `lens stop` | `systemctl stop lens.service` |
| `lens restart` | `systemctl restart lens.service` |
| `lens status` | `systemctl status lens.service` |
| `lens logs` | `journalctl -fu lens.service` |
| `lens logs [args…]` | Passes arguments straight to journalctl, e.g. `lens logs -n 200 --since -1h` |
| `lens update [--yes] [--tag vYYYY.MM.DD.N] [--allow-downgrade]` | Download, verify and stage the latest signed release (or `--tag`), restart, health check; restore the previous release on failure |
| `lens rollback` | Switch back to the previous release folder, restart, health check |
| `lens config edit` | Edit `config.json` as a copy, written back `root:lens 0640` |
| `lens doctor [--json] [--strict] [--public-url https://HOST]` | Read-only diagnostics; exit 1 on failures (also warnings with `--strict`) |
| `lens host check` | Refresh DNF metadata and show package updates |
| `lens host update [--yes]` | Upgrade packages from enabled DNF repositories |
| `lens host upgrade [--yes]` | Download latest stable Fedora release upgrade; print offline reboot command |
| `lens rebuild` | Download, verify and deploy the *current* release again, then restart |
| `lens extract-deploy DIR` | Write the unit, proxy configs and operator scripts this binary carries into a new folder `DIR` |
| `lens env [show]` | Print `/opt/lens/.env` with anything matching `TOKEN\|KEY\|SECRET\|PASSWORD\|PUBKEY` redacted |
| `lens env edit [FILE]` | Edit a copy of `/opt/lens/.env` (or `FILE`: `/opt/lens/.env.shared`) in `$EDITOR` (default `vi`), written back by rename; follow with `lens restart` |
| `lens submit FILE [options]` | Queue a dashboard run from a file on the host (see below) |
| `lens prune [options]` | Delete old finished runs, orphaned outputs and expired cache rows; a dry run without `--yes` (see [Retention](#retention)) |
| `lens access grant\|revoke <email>`, `lens access list` | Central-auth allowlist on this instance |
| `lens token create\|list\|revoke` | API tokens (see below) |
| `lens --version` | Build version and full commit of this binary |
| `lens tls status` | Hostname, certificate subject/issuer/validity, Caddy state |
| `lens tls reload` | Apply the Caddyfile (restarts Caddy; its admin API is off) |
| `lens tls restart` | Restart Caddy |

Overrides: `LENS_APP_DIR` (default `/opt/lens`) and `LENS_APP_USER` (default `lens`); they are carried
across the sudo re-run.

`lens update` honours `LENS_UPDATE_YES=1` to skip the confirmation prompt —
useful from a deploy pipeline.

### Submitting runs from the host

`lens submit` queues a run exactly as if the file had been uploaded in the
dashboard, so it shows in the Runs table with live progress and
downloads, and the input lands in the file library:

```bash
lens submit /tmp/sites.csv --name "Q4 sites" --categories /tmp/categories.json
lens submit /tmp/apps.csv --ctv --decision-model '~typesafe/jev-latest'
```

Options: `--name`, `--categories JSON` (same format as the CLI's
`--custom-categories`), `--ctv`, `--llm-model`, `--research-model`,
`--decision-model`, `--no-research-fallback`, `--no-deep` (skip the
headless-Chrome retry; much faster on large lists), `--timeout SECONDS` (how
long to wait for the service, default 30). It prints the job id once the
service has queued it.

The hand-off goes through `/opt/lens/managed-files/spool/` (mode 0700, owned by
the service user), and root never touches the file or the spool. Off the new
layout only the `lens` account itself submits, writing its own spool entry.
On the new layout (above) the CLI reads the file as the account that ran `sudo lens submit`
(by any path to the binary, `sudo ./bin/lens submit` included; root from a root
shell such as `sudo -i`; refused when it cannot tell which), the path as typed
(`missing/../sites.csv` is refused, not read as `sites.csv`), refusing FUSE mounts, paths into
the service's directories and symlinks in directories someone else can write,
and streams it to the service, which writes the spool entry itself. The
service checks the spool every two seconds and applies the same file checks
as an upload. If the service is down,
the request waits in the spool and is queued when it starts. Jobs run one at a
time unless `LENS_MAX_PARALLEL_JOBS` allows more.

### API tokens for Fleet and other services

Programs drive Lens through `POST /mcp` (MCP, which is what Fleet uses) and
`/api/v1` (REST). Both need a scoped bearer token that you mint on the host:

```bash
lens token create --label fleet-elcano     # prints the token once, plus Fleet's .env lines
lens token list
lens token revoke ID
```

Tokens carry `jobs:read` and/or `jobs:run` and never admin rights. Only their
hashes are stored, in `/var/lib/lens/api_tokens.db` (`LENS_API_TOKEN_DB`).
Set `LENS_PUBLIC_URL` so download links name the public host. The contract
is in [API.md](API.md).

## Updating and rolling back

`lens update` runs the current release's `scripts/update.sh` (see
[The new layout](#the-new-layout-root-owned-optlens-with-release-folders) for
how it stages and switches):

1. **Find.** It asks GitHub's public Releases API for the latest published
   `vYYYY.MM.DD.N` release (or takes `--tag vYYYY.MM.DD.N`), refuses an
   automatic downgrade from the release the box runs (`--tag` or
   `--allow-downgrade` goes back on purpose), and asks for confirmation.
   "Already on" needs the current release to be the target.
2. **Caddy.** When `/etc/caddy/Caddyfile` exists and Caddy is installed, apply
   bootstrap's Caddy global options (`admin off`, HTTP/1.1 + HTTP/2 only; see
   [Caddy](#caddy-recommended-and-what-bootstrap-installs)). The options are
   added to a copy beside the Caddyfile; only when that changes anything is
   the copy validated, renamed over the Caddyfile and a running Caddy
   restarted (a stopped one stays stopped). An edit that does not validate,
   a checksum or Caddy state `systemctl` cannot give, or a Caddy that does
   not stay up on the new file stops the update with the previous Caddyfile
   in place and the live install untouched, and an update interrupted
   between the rename and a Caddy seen running puts the previous file back,
   so the retry applies it again (`LENS_UPDATE_SKIP_CADDY=1` skips this
   step).
3. **Stage.** Download the release into a root-only folder and verify it with
   the `cosign` pinned in the running release's `cosign.lock`: the signature
   on `SHA256SUMS`, the checksums of `release.json` and `lens-linux-${arch}`,
   the tag, commit and layout `release.json` names, and the binary's own
   signature, all before the binary runs. The verified binary writes its
   `scripts/` and `deploy/`, and the release is sealed into `releases/<tag>`
   and verified; a failure here leaves the live release running.
4. **Switch.** The staged release's own `update.sh` ensures
   `AUTH_SIGNING_PUBKEY` (written by `lens env set`), the rootless-podman
   prerequisites and the Chrome image (as the service), removes what the
   retired Firecrawl stack left, and switches to the release
   (`lens_l2_activate`: stop, migrate the access database as the service,
   switch, start, health check, and on any failure switch back).
5. **Prune.** After a healthy switch every release but `current` and
   `previous` is deleted, and so is every retired tree older than 14 days
   ([Retired trees](#retired-trees)).

Update environment variables: `LENS_UPDATE_YES`, `LENS_UPDATE_TAG`,
`LENS_ALLOW_DOWNGRADE`, `LENS_UPDATE_SKIP_DEEP`, `LENS_UPDATE_SKIP_CADDY`,
`GITHUB_TOKEN` or `GH_TOKEN` (optional).
`--from-source` (`LENS_FROM_SOURCE=1`) is refused: merge to `main`, let CI
publish the release, and update to it.

### A box that still has `/opt/lens-src`

Releases before Lens was binary-only kept a root-only Git clone in
`/opt/lens-src` and could build on the box. One ordinary `lens update` ends
that: the old `update.sh` stages the new release and hands over to its
`update.sh`, which finishes without the clone and installs
`/usr/local/lib/lens`. Nothing reads the clone after that. Once the update is
healthy, delete it and the old build cache:

```bash
sudo rm -rf /opt/lens-src /var/cache/lens-build
```

`lens doctor` warns (`binary-only`) while either is there, or while Go or Node
is installed (`sudo dnf remove golang nodejs npm`, if nothing else on the box
uses them).

### An unmigrated box

A box still on the old layout (`/opt/lens` owned by the `lens` account; a
Python-era box included) is migrated once, out of band
([below](#migrating-a-box-to-the-new-layout)). Until then:

- `lens update` on it runs the old CLI's old `update.sh` from its old clone.
  That fetches (the last thing the clone is used for), sees that `update.sh` changed, and re-runs this release's
  `update.sh`, which stops at its layout check before it builds, stages,
  stops or writes anything, prints the migration procedure and exits 1
  ("on the old layout; nothing changed"). The box keeps running the release
  it had.
- `bootstrap.sh` stops the same way, and so does a new release's
  `lens update`, `rebuild`, `rollback`, `host` or `env` if its CLI is run
  there by hand.
- Nothing else changes on its own: the service keeps running, jobs keep
  running, and no file in `/opt/lens` is touched.

### Retired trees

Nothing a deploy replaces is deleted on the spot. It is renamed into a
root-only (0700) folder on its own filesystem, under a UTC stamp:

- `/opt/.lens-retired/<stamp>/`: `lens migrate-layout`'s old home, old clone
  and journal, and a clone an earlier release's bootstrap replaced (one set
  with `LENS_SRC_DIR` outside `/opt` is retired beside it, in its own
  parent's `.lens-retired`, which the purge covers too);
- `/opt/lens/.lens-retired/<stamp>-XXXXXX/`: a release folder that no longer
  verified, and the old `/opt/lens/data` once the access database lives in
  `/var/lib/lens`;
- `/var/lib/.lens-retired/<stamp>/`: a `/var/lib/lens` that was not the
  service's, set aside by migration.

`/opt/lens/data` held the access database before it moved to
`/var/lib/lens`. It is retired (renamed, not copied) by the access-database
step of the next release switch, while the service is stopped, once
`/opt/lens/.env` leaves `LENS_ACCESS_DB` and `LENS_API_TOKEN_DB` unset or
names a path in `/var/lib/lens` for each; `lens migrate-layout` does the same
in its step 8, and only when the service itself, asked through the runner,
finds that neither database (nor its default) resolves into `data/` through
a link in the paths it owns (root never follows those links). Anything else
keeps the folder, and the step says why: a path
outside `/var/lib/lens` (root does not resolve where it leads, so a path
through a symlink to the home counts as possibly in it), a line in a form
systemd, the shell and Lens might read differently (a lone carriage return
or a trailing backslash among them; a line as `lens env set` writes it is
fine), or a `.env` that does not parse.

After every healthy update, `lens internal purge-retired` deletes each
stamped tree in those folders that is more than 14 days old. It works by
descriptor, never by path: every directory is opened with `O_NOFOLLOW`, so a
symlink planted inside a retired tree is removed as a link, never followed;
it never opens anything but a directory, and never reads, chowns or chmods
anything; and it stays on the tree's own filesystem (a mount inside it is
left). Who owns an entry does not matter: unlinking a name changes nothing
it pointed at. Whatever it leaves is printed with the reason (`! left PATH: ...`), the
update still succeeds, and the next update tries again. To look at a retired
tree before it goes, copy it out within the 14 days; to keep it, move it out
of the retired folder. The spool's retired cron and `at` jobs
(`/var/spool/.lens-retired`) are not purged.

### Retiring the old Firecrawl stack

Earlier releases ran a self-hosted Firecrawl stack as an extra crawl rung. It
has been removed. Migration stops and masks `firecrawl.service`, and every
update removes what the stack left in the service's podman storage (its
containers, volume, networks and images) as the service
(`lens internal firecrawl`); `lens doctor` lists any leftovers as
`firecrawl-leftovers`. The deep crawler's Chrome image is kept.

### Rolling back

`lens rollback` switches back to `previous` (see
[The new layout](#the-new-layout-root-owned-optlens-with-release-folders));
an update whose new release fails its health check switches back on its own.
To go to an older signed release, update to its tag:

```bash
sudo lens update --tag vYYYY.MM.DD.N --allow-downgrade --yes
```

Only releases that say layout 2 can be installed; a release from before the
release folders is refused at its signed `release.json`, and one from before
Lens was binary-only is refused because its binary does not carry its deploy
files (`lens rollback` still returns to one that is on the box). Rolling back
does not undo DNF packages, migrated auth state or the
removal of the old Firecrawl stack.

## Migrating a box to the new layout

A box installed before the release folders (bootstrap ran `chown -R
lens:lens /opt/lens`, including every Python-era box) moves to the new layout
once, out of band, with `lens migrate-layout`. Until then do not run `lens
update`, `lens rebuild`, `lens doctor` or `bootstrap.sh` on it: each of them
runs `/opt/lens/bin/lens`, which the service account can replace, as root.
`lens update` and bootstrap print this procedure and stop.

As root, in a new folder only root can enter:

```bash
mkdir -m 0700 /root/lens-migrate && cd /root/lens-migrate
# 1. Download lens-linux-<arch>, lens-linux-<arch>.sigstore.json, SHA256SUMS,
#    SHA256SUMS.sigstore.json and release.json from the release you migrate
#    to, and the cosign release that release's scripts/cosign.lock names.
#    (release.json has no bundle of its own: the signed SHA256SUMS covers it.)
# 2. Check cosign's sha256 against cosign.lock.
# 3. For SHA256SUMS and lens-linux-<arch>:
#      cosign verify-blob --bundle FILE.sigstore.json FILE \
#        --certificate-identity https://github.com/ElcanoTek/lens/.github/workflows/release.yml@refs/heads/main \
#        --certificate-oidc-issuer https://token.actions.githubusercontent.com
#    then sha256sum -c --ignore-missing SHA256SUMS (lens-linux-<arch> and
#    release.json must both say OK; the other architecture is not downloaded),
#    and check release.json says "layout": 2.
chmod 0755 lens-linux-<arch>
./lens-linux-<arch> migrate-layout --tag <that tag>
```

The binary must report that tag and the tag's commit, and sit on a
root-trusted path; it becomes the release's `bin/lens`, and the release's
scripts and unit are the ones it carries, so migration needs no Git and no
network. Every tool migration runs as root (`systemctl`, `bash`,
`restorecon`, ...) is taken from the fixed
system `PATH`, never the caller's, and runs with a fixed environment; it
runs a `lens` binary only as a release folder's `bin/lens` that verifies
right before it runs. Lens is down from step 2 until step 10.

What it does, in order (each step is recorded in a root-only journal,
`/opt/.lens-migrate/state.json`, before the next starts):

1. **Preflight**, changing nothing on refusal (nothing is run from the old
   `/opt/lens-src`, which is the service's to have changed), the new home
   built beside the old one (`/opt/.lens-new-*`: one sealed release,
   `current`, `bin`). It refuses a home that is a symlink or already root's, a
   missing service account, a binary that is not the tag's, a
   `/usr/local/lib/lens` that holds something else, a held deploy lock, a home or service account
   the release's unit does not run Lens with (`LENS_APP_DIR` or
   `LENS_APP_USER` other than the unit's `/opt/lens` and `lens`: the unit is
   installed unchanged, here as by bootstrap and update), and any mount on the home,
   a rollback tree or `/var/lib/lens` other than the service's own FUSE mounts
   (those are detached in step 2), and a FUSE mount of the service's on the
   home itself or on one of its top-level names outside `managed-files/`,
   `data/`, `.local/`, `.config/` and `.cache/` (through such a mount the
   service's own daemon would answer what preflight reads; unmount it first),
   named as spelled or with `/opt`'s and `/var/lib`'s root-owned symlinks
   resolved, as `/proc/self/mountinfo` names them. Before step 2 root never
   opens or stats anything in the home (a mount could appear after that
   check): its one look at the home itself is a cached `statx` that sends
   FUSE nothing, and it reads `.env` and `.env.shared` only as the service,
   with the staged release, even a file root wrote (one the service cannot
   read is left to step 6). It runs step 6's filter on them, refusing a file that does not
   parse (by line, including a statement Lens's `.env` reader would skip, such
   as an unclosed quote, which would otherwise drop settings silently), a value step 6 cannot write (below), and a database setting
   (`LENS_ACCESS_DB`, `LENS_API_TOKEN_DB`) that resolves under the home
   outside `managed-files/`, which would be left in a retired tree: move that
   database into `managed-files/` as `lens`, point the setting there, restart
   Lens and run `migrate-layout --tag` again. It also refuses a
   `/var/lib/lens` that is a directory or symbolic link the service does not
   own (step 8, below). Leftovers of an earlier attempt
   are removed when they are root's all the way down, and refused otherwise.
2. **Stop and clear the service account**: the legacy `lens.service` in
   `/etc/systemd/system` saved into the journal and removed;
   `lens.service`, `firecrawl.service`,
   `crond`, `atd` and `user@<uid>` masked and stopped (crond and atd are
   restarted at the end), then `lens.service`'s boot links
   (`/etc/systemd/system/*.wants`, `*.requires`, `*.upholds`) removed by
   name, so a power loss before step 10 finds Lens healthy and enables it
   never starts it at boot, wherever the old unit file was. Root removes
   them as links in its own folders and never runs `systemctl disable` on
   the old unit, which would parse a file a link may lead into the
   service's tree; anything by that name there that is not a link stops the
   migration to be looked at. Linger off (on every run, `--resume` included,
   even when it was off at the start), its sessions ended, every process of it
   and of its subuid range killed, its FUSE mounts under the home detached,
   and only then, with nothing of it left to run `crontab` or `at`, the
   account's crontab and `at` jobs moved to `/var/spool/.lens-retired/<stamp>/`
   (not restored). From here on nothing of `lens`
   runs until step 10.
3. **Swap**: the new home and the old one exchange names in one
   `RENAME_EXCHANGE`; the old home becomes `/opt/lens.legacy-<stamp>`.
4. **Root's files**: the CLI, `/usr/local/lib/lens` and motd installed from
   the release, and the old `/opt/lens-src` and `lens.rollback.*` trees
   retired.
5. **Carry**: `managed-files/`, `data/`, `.local/`, `.config/` and `.cache/`
   are moved from the old home by rename (never copied or re-owned), but only
   when the service account owns them; anything else (a symlink, a root-owned
   directory) stays behind and an empty one is made (under a temporary name,
   given to the service, then renamed into place, so an interruption never
   leaves a root-owned one).
6. **Configuration**: `.env` and `config.json` are read as the service (a
   root-written `.env`, root 0600 with one link, root reads itself through
   the pinned old home, now that the service is dead and its mounts
   detached), filtered to the keys and fields Lens uses
   (`LD_PRELOAD`, `LENS_HOME`, `LENS_BOOTSTRAP_*`, paths and images pointing
   elsewhere are dropped) and written `root:lens 0640`. `LENS_ACCESS_DB` and
   `LENS_API_TOKEN_DB` are carried from `.env` only: Lens reads them from
   nowhere else and step 8 moves the database `.env` names, so in
   `.env.shared` they are dropped and listed in `.env.rejected`. A `config.json` value
   is kept whenever Lens's own loader accepts it (`4.0` where a whole number
   is expected, `null` for the default), and the old
   `firecrawl_follow_redirects` is carried as `retry_follow_redirects`. Each value is
   written `KEY='value'`, or `KEY="value"` when it has a single quote, the
   forms systemd's `EnvironmentFile`, the access database step's shell-word
   reader and Lens's dotenv all read the same; a value with a backslash, or
   a single quote with a double quote, `$` or backtick, has no such form and
   is refused (preflight says which, so change it first). A value with a
   control character or a Unicode line break (U+0085, U+2028, U+2029: the
   access database step ends a line there) is dropped. What was dropped is
   listed by name, never value, in `/opt/lens/.env.rejected` (root 0600).
   With no usable `.env` it stops: write one with `sudo lens env edit`, then
   resume. A database setting that has come to point into the old home
   since preflight stops it with the way on: move the database as `lens` into
   `/opt/lens/managed-files/` (from `/opt/lens/data/`, `.local/`, `.config/`
   or `.cache/` when it was in one of the folders step 5 carried, else from
   the legacy home; the message names the path), write `.env` with the setting pointing there
   (`sudo lens env edit`), then resume. A file you
   write there is never rewritten, but resume holds it to what step 6 writes
   (a link or other non-file there is moved aside with the `sudo mv` resume
   prints, and step 6 then writes it from the old home's):
   it must be root's, in group `lens`, `0640` with one link (as `lens env
   edit`, `lens env set` and `lens config edit` write it); a `.env` or
   `.env.shared` must start without a byte-order mark, parse, set only the
   keys step 6 carries (no database setting in `.env.shared`), and write
   each value as step 6
   does (`KEY='value'`, `KEY="value"` for a value with a single quote, or
   `KEY=value` for a value of letters, digits and `_.,:/@%+=-` only: no
   spaces around `=`, no `export`, nothing after the value, which systemd,
   the shell and Lens would each read differently); a database setting must
   not point into the home outside `managed-files/` and must be spelled as
   step 6 writes it
   (the legacy default as `/opt/lens/data/access.db`, not `data/access.db`,
   which step 8 would take for a custom path). Each refusal prints the
   command that fixes it: `sudo lens env edit` for `.env`, `sudo lens env
   edit /opt/lens/.env.shared` for `.env.shared`. A setting that spells the home
   through `/opt`'s resolved symlink (`/srv/opt/lens/...`) is read as the home. A
   `.env.shared` the service broke after preflight (it no longer parses, or
   holds a value step 6 cannot write) is not carried: it is listed in
   `.env.rejected`, and the run says how to write it if Lens needs it.
7. **Legacy CLI files**: the old home's top-level `input.csv`, `output.csv`,
   `progress.json` and `*.log` (what `lens run` left in its working
   directory) are copied as the service into `managed-files/legacy-cli/`.
8. **Access database**: `lens migrate-access-db` as the service. A
   `/var/lib/lens` that is a directory or symbolic link the service does not
   own (after `podman unshare chgrp`, say) stops the migration, at preflight
   with nothing changed or here with Lens stopped: Lens's live access
   database may be in it, and replacing it would seed a fresh one from the
   old home's older copy (revoked users allowed again). Look at what it holds;
   if it is Lens's, give it to the service (`sudo chown -hR lens:
   /var/lib/lens`), otherwise move it aside, then run again. A stray file
   there is retired on its own filesystem and a fresh directory made.
9. **Retire** the old home into `/opt/.lens-retired/<stamp>/` with the
   journal (root 0700; nothing reads them; remove them when you are done
   looking).
10. **Start**: the layout-2 unit installed in `/usr/local/lib/systemd/system`
    (the old `/etc/systemd/system/lens.service` is kept in the journal and
    removed), the other units unmasked, linger back on if it was on at the
    start, and `podman system migrate` as the service when podman is set up,
    all while `lens.service` stays masked; only then is `lens.service`
    unmasked, started, health-checked and, once healthy, enabled. If it does
    not start or answer, or the run is interrupted from there on (Ctrl-C, a
    dropped SSH session, SIGTERM), `lens.service` is stopped and masked again,
    so neither a reboot nor `lens start` brings it up before `--resume`.

**If it stops** (a refusal, a crash, a power cut, a failed health check),
Lens stays stopped. Fix what it says and run the same binary again with
`--resume` (`./lens-linux-<arch> migrate-layout --resume`; until step 4 the
installed `lens` is still the old release, which has no `migrate-layout`).
Resume stops and clears the service account again, settles every rename the
journal recorded by inode (done when the moved inode is at its destination,
not started when it is still at its source), and carries on from the next
step. Once step 2 has finished the box never goes back to the old layout;
running `migrate-layout` without `--resume` while a journal exists is
refused, and so are `lens update`, `lens rebuild`, `lens rollback` and
`bootstrap.sh`, which could replace or prune the release the journal names.

Afterwards:

```bash
lens --version     # the release you migrated to
lens doctor        # layout: new layout; running-binary, env-permissions OK
cat /opt/lens/.env.rejected   # the settings that were not carried, by name
```

## Upgrading from the Python release

Python-era boxes are on the old layout: they move to the Go release with
`lens migrate-layout` ([above](#migrating-a-box-to-the-new-layout)), which
retires the old home with its venv into `/opt/.lens-retired/` (purged 14 days
later). `lens update` on such a box runs the Python release's `update.sh`,
which fetches and re-runs this release's `update.sh`; that stops with the
migration procedure and changes nothing ([An unmigrated box](#an-unmigrated-box)).

Everything instance-specific carries over: `.env` and `config.json` (filtered
to the settings this release reads; the rest are listed in
`/opt/lens/.env.rejected`), `managed-files/` (job history, inputs, outputs,
`_jobs.json`), `/var/lib/lens/access.db` and `api_tokens.db` (same schemas, so
central sessions, the allowlist and Fleet's tokens keep working), and the
podman storage with the Chrome image.

## Doctor and host maintenance

```bash
lens doctor
lens doctor --json --strict                     # monitoring/automation exit status
lens doctor --public-url https://lens.example.com
lens host update --dry-run
lens host update --yes                          # latest packages in enabled repos
lens host upgrade --dry-run                     # current → latest stable Fedora
```

Doctor is read-only and bounded (every command it runs has a timeout): required
tools, leftovers of building on the box (`binary-only`: `/opt/lens-src`,
`/var/cache/lens-build`, Go or Node, each with the command that removes it;
new layout only), configuration
presence/key shape (no secret values), the access and token databases, the
release binary (present, runs, and reports the commit in `.deployed-revision`),
the dashboard assets embedded in it, service/readiness, whether the running
process is the installed `bin/lens`, a retired Python `.venv` still on disk,
`managed-files/` ownership, the job queue file, disk space, OS support
deadline, rootless Podman and the Chrome image, unused images in root's own
Podman storage (`root-podman-images`: Lens never uses that storage), Cockpit, Caddy (and whether
its global block still leaves HTTP/3 on; see
[Caddy](#caddy-recommended-and-what-bootstrap-installs)), and a leftover
`firecrawl.service` (run `lens update` to retire it). Run as
root, it also warns when `sshd -T` reports `passwordauthentication yes` or
`permitrootlogin yes` (see the production-support README, Access: SSH keys).
`--public-url` also checks HTTPS and certificate validation. Missing optional
containers are warnings; `--strict` makes warnings fail the check.

Doctor runs in two halves, so root never acts on files the `lens` account can
change:

- **Root's half** checks the host and what only root can change. It runs no
  `git` and never runs
  anything from the service's files. `layout` says which layout the box is
  on. On the **old layout**, where `lens` owns all of `/opt/lens`, root's half
  does not open, run or name anything under `/opt/lens` or `/opt/lens-src`,
  and `layout` fails, naming `lens migrate-layout`. On the **new layout**
  (`/opt/lens` root-trusted), root's half also runs the root-owned
  `bin/lens --version`, compares the running process with it, and checks that
  `.env` (`env-permissions`) and `config.json` (`config-permissions`) are
  regular files owned `root:lens`, mode 0640.
- **The service half** (`lens internal doctor-service`) runs as `lens`
  through the service runner (clean environment, no terminal, a timeout), so
  it must start from the installed CLI: run `sudo lens doctor`, not a copy
  under `/opt/lens`. It checks `.env` and `config.json` the way a job reads
  them (`env-readable`, `configuration`, `config-readable`), the databases,
  `managed-files/`, the job queue, disk space and Podman, and on the old
  layout the release binary, `env-permissions` and `python-venv`. It reports
  symlinks and FIFOs instead of following or opening them, including a link
  in a directory on the way (`data/`, `/var/lib/lens`), and a database or
  `managed-files/` entry it cannot even look at is a failure, never "missing".
  On the new layout the service cannot create `managed-files/` in root's home
  (and `lens serve` does not start without it), so a missing one fails and
  asks root for an empty directory owned by `lens`. The service half starts
  in the Lens home, so a missing home, or one the service cannot enter, is
  reported as such. Podman is probed
  only when the service has its runtime directory (`/run/user/<uid>`).
  `service-checks` says whether this half ran.

What the service half prints is treated as data: root keeps only the check
names it expects from it, with control characters removed. No remedy is a root
`chown` or `chmod` on the service's files, and no remedy names their absolute
paths; they are named relative to the Lens home (`managed-files/spool`).
A root-owned 0600 `.env` still fails `env-readable`: the dashboard starts
(systemd reads EnvironmentFile as root) but every job crashes because it
loads `.env` as `lens`; on the new layout `sudo lens env edit` puts the file
back. On the old layout `env-permissions` fails for a `.env` another account
owns (root, after an edit as root), even one every account can read: `lens`
cannot change a file it does not own and `lens env edit` refuses the old
layout, so the remedy is the migration (`lens migrate-layout --help`), which
carries `.env` into a root-owned file, mode 0640; for one `lens` owns it names
the mode and asks for `chmod 600` as `lens`. A `.env` the service reads but
cannot parse (bytes that are not UTF-8, say) passes `env-readable` and fails
`configuration` with the parse error. On the old layout every remedy that
names `lens update`, `rebuild`, `host`, `env edit` or bootstrap says to
migrate first, since each of them refuses an old-layout home.
It does not report remote patch availability; use `lens host check` for DNF
updates. DNF's “updates available” exit 100 is normalized
to success, while repository failures remain errors.

For periodic monitoring, run `lens doctor --json --strict` from your scheduler
and alert on nonzero exit. For unattended application deploys, use
`lens update --yes` during a quiet window. All mutating commands log their steps
to the caller; forward stdout/stderr to your deployment system.

On SELinux-enforcing Fedora, a plain `systemd-run` starts in `initrc_t`, a
service context whose children can be confined in ways a root SSH shell's are
not. For a systemd-managed deployment, explicitly select the privileged
maintenance context for that invocation:

```bash
sudo systemd-run --unit="lens-update-$(date +%s)" --wait --pipe \
  -p SELinuxContext=system_u:system_r:unconfined_service_t:s0 \
  /usr/local/bin/lens update --yes
```

This context is for the trusted root deployment command, not `lens.service`.
Keep SELinux enforcing and the application's existing service configuration.
For a persistent maintenance unit on Fedora, the equivalent setting is
`SELinuxContext=system_u:system_r:unconfined_service_t:s0` in `[Service]`.

Custom categories need no extra setup: they run on `OPENROUTER_API_KEY`. To give
Jev requests a direct fallback when OpenRouter's Decisions API is unavailable,
add `TYPESAFE_API_KEY` to `/opt/lens/.env` with `lens env edit`, then
`lens restart`; the dashboard never receives the key. See
[Custom categories](CUSTOM_CATEGORIES.md) for the UI, CLI and output contract.

### Fedora release upgrades

The helper reads `https://fedoraproject.org/releases.json`, chooses the highest
numeric stable version (never Beta or Rawhide), and refuses jumps of more than
two releases. It fails closed if the feed cannot be read. RHEL release upgrades
use vendor tooling instead. This targets conventional DNF hosts, not Atomic/ostree.

1. Finish running Lens jobs; take a provider snapshot and back up instance state
   as described below. Keep provider console access for the offline upgrade.
2. `lens host update --yes`, then reboot onto the current release's updated kernel.
3. `lens host upgrade --yes` updates packages and downloads the release transaction.
4. Execute the printed offline reboot command: `sudo dnf5 offline reboot` on
   DNF5, or `sudo dnf system-upgrade reboot` on DNF4.
5. Reconnect and run `lens rebuild`, then `lens doctor --strict` and check public HTTPS.

The helper never reboots automatically or removes conflicting packages with
`--allowerasing`. Package conflicts are reported by DNF for the operator to resolve.

## Run artifacts and backup

Everything a run produces lives under `/opt/lens/managed-files/`:

| Path | Contents |
|---|---|
| `inputs/` | Uploaded CSV/XLSX lists (≤100 MB each, `.csv`/`.xlsx` only, magic-byte checked) |
| `inputs/.breakdowns/` | Cached per-file type breakdowns for the dashboard |
| `outputs/<job>_output.csv` | Classifications: quality tier, justification, IAB tiers, language, political leaning, audience size, bot protection, scrape mode, timestamp |
| `outputs/<job>_progress.json` | Resumable per-item state and counters |
| `outputs/<job>.log` | Per-job log |
| `outputs/_jobs.json` | Queue state, reloaded on restart |

Releases live in their own folders, so an update never touches
`managed-files`. The central-auth database lives at `/var/lib/lens/access.db`,
outside the release folders, so an update or rollback cannot delete it.

### Retention

One minute after it starts, and every 24 hours after that, `lens serve` drops
expired rows from the result cache (`managed-files/cache.db`, `cache_ttl_days`)
and shrinks the file. While `inputs/` and `outputs/` together hold more than
`job_retention_threshold_gb` (10 GB), it also deletes finished runs older than
`job_retention_days` (90), with their files, and output files that old which no
run owns. The deletion is permanent, so keep backups of results you need for
longer. Queued, running and paused runs are never touched. Uploaded inputs are
kept forever unless `prune_unreferenced_inputs` is `true`; they count towards
the threshold either way. Nothing is pruned while `config.json` does not load,
since it may set other values; `lens prune` then needs both `--older-than` and
`--no-cache`. Changes take effect after `lens restart`.

`lens prune` does the same by hand. It only reports what it would delete unless
you pass `--yes`:

```bash
lens prune                                   # dry run, job_retention_days (90d)
lens prune --older-than 14d --yes            # delete
lens prune --if-over-gb 5 --yes              # only while inputs + outputs hold over 5 GB
lens prune --include-inputs --yes            # also uploads that old which no run uses
lens stop && lens prune --offline --yes; lens start
```

It ignores `job_retention_threshold_gb`; pass `--if-over-gb` for a threshold.
`--keep-recent N` spares the newest N finished runs, `--no-orphans` and
`--no-cache` leave those alone, and `--json` prints the counts for a script.
The running service does the deleting, asked through `managed-files/spool/`
like `lens submit`. `--offline` works on the files itself and refuses while
`lens serve` runs (it holds a lock on `managed-files/.serve.lock`; a second
`lens serve` on the same home refuses to start for the same reason). The cache
is left alone while a run is using it.

If the disk is completely full, `lens prune` fails without deleting anything:
it first saves the job list without the pruned runs. Free a little space
elsewhere (journald, Podman images), then run it again.

### Backup

Back up `managed-files/outputs/` (the results you paid OpenRouter for) and
`/opt/lens/.env` (the credentials). In central mode, also back up
`/var/lib/lens/access.db`; it contains the local allowlist, Auth provisioning
versions, hashed sessions, and revocation records and is not reproducible from
git. If you have minted API tokens, also back up `/var/lib/lens/api_tokens.db`:
it holds the token hashes and the download-link signing key, and restoring a
host without it invalidates every Fleet or script integration until new tokens
are minted and handed out. Note that output CSVs
contain the identifiers you analysed and the access database contains client
account metadata, so treat backups accordingly.

The service's files are read and written only as the `lens` account, never by
root (a root `tar` would follow whatever the service left in them): `tar`
runs as `lens` through `systemd-run` (no terminal, a clean environment) and
streams to root's side over a pipe. Root's own files (`.env`, `.env.shared`,
`config.json`, whichever exist) are read by root. For a manual backup,
briefly stop Lens so SQLite cannot change while `tar` reads it. The whole
state directory is archived, not just the `.db` files: a stopped service can
leave recent changes (sign-ins, allowlist edits, revocations) only in
`access.db-wal`, which SQLite replays on the next open. The archives hold
secrets (`.env`'s keys, the session and token databases), so make them in a
folder only you can enter, with a umask that keeps every file private.
Every archive is streamed to a file your own shell creates, so you own all
three and can copy them off the box:

```bash
umask 077 && mkdir -p -m 0700 ~/lens-backup && cd ~/lens-backup
# On SELinux-enforcing Fedora add -p SELinuxContext=system_u:system_r:unconfined_service_t:s0
# if tar is refused (see "Doctor and host maintenance" on systemd-run).
asl() { sudo systemd-run --quiet --pipe --wait --collect -p User=lens -p Group=lens "$@"; }
sudo systemctl stop lens.service
asl -p WorkingDirectory=/opt/lens tar -czf - managed-files/outputs > lens-files-$(date +%F).tar.gz
asl -p WorkingDirectory=/var/lib/lens tar -czf - . > lens-db-$(date +%F).tar.gz
sudo tar -C /opt/lens --ignore-failed-read -czf - .env .env.shared config.json > lens-config-$(date +%F).tar.gz   # a missing one is skipped with a warning
sudo systemctl start lens.service
```

To restore, stop Lens and unpack each stream as the account that owns it.
The service's files go back as `lens` (it writes them as its own, never as
root); first remove any write-ahead log left in the state directory, which
SQLite would otherwise replay into the restored database. The configuration
is unpacked into a root-only folder and each file put in place the way
`lens env set` writes one: a copy owned `root:lens 0640` next to it, renamed
over it.

```bash
sudo systemctl stop lens.service
asl -p WorkingDirectory=/opt/lens tar -xzf - < lens-files-YYYY-MM-DD.tar.gz
asl -p WorkingDirectory=/var/lib/lens rm -f -- access.db-wal access.db-shm api_tokens.db-wal api_tokens.db-shm
asl -p WorkingDirectory=/var/lib/lens tar -xzf - < lens-db-YYYY-MM-DD.tar.gz
d=$(sudo mktemp -d /root/lens-restore.XXXXXX)
sudo tar -C "$d" --no-same-owner -xzf lens-config-YYYY-MM-DD.tar.gz
for f in .env .env.shared config.json; do
  sudo test -f "$d/$f" || continue
  sudo install -o root -g lens -m 0640 "$d/$f" "/opt/lens/$f.restore" \
    && sudo mv -f "/opt/lens/$f.restore" "/opt/lens/$f"
done
sudo rm -rf -- "$d"
sudo systemctl start lens.service
lens doctor
```

For automated backups without downtime, use SQLite's backup API (as `lens`)
to create a consistent snapshot first, then upload that snapshot to private
backup storage. Do not copy a live SQLite file directly and do not use S3 as
its active filesystem.

A dashboard job running when the service stops pauses gracefully and is
re-queued so the next start automatically resumes it from its `progress.json`
(`progress.json` is written after every single item); queued jobs stay queued.
A CLI run (`lens run`) interrupted the same way also resumes where it left off
when re-run with the same output and progress paths.

## Health checks and monitoring

`/health` is public — no cookie required — which makes it usable as a
load-balancer readiness probe. Lens constructs the selected authentication
provider during startup, and the probe reuses that validated provider. Missing
central credentials, an invalid signing key, or an inaccessible access
database therefore prevents the service from advertising readiness instead of
failing on the first user request. The JSON response includes the active
`auth_mode` for operator diagnostics.

```bash
curl -fsS http://127.0.0.1:8808/health          # behind the proxy
curl -fsS https://lens.example.com/health       # through it
```

`HEAD /health` is supported too, for probes that prefer it. Both bootstrap and
update gate on this endpoint returning 200.

In central mode, logout revokes the Lens session, clears the cookie, and
redirects to `<AUTH_ISSUER_URL>/logout?client_id=<AUTH_CLIENT_ID>`. Auth ends
every central session of the account and fans a back-channel logout out to
every application, so no still-valid Auth cookie can recreate a Lens session;
the browser lands on Auth's login page. The public `/signed-out` page remains
for direct visits. Legacy mode still delegates logout to the Elcano Auth
service.

Auth uses the same public back-channel endpoint for durable application-access
events. Lens verifies the Ed25519 signature, issuer, audience, subject, and
monotonic per-subject version before enabling or disabling the local allowlist
entry. A revoke also ends active Lens sessions. Older/replayed events are
ignored, and Auth keeps retrying its latest desired state until Lens
acknowledges it, so access converges after an outage.

Beyond that:

```bash
lens status                                  # unit state
lens logs -n 200                             # recent output
sudo journalctl -u lens.service --since -1h -p warning
```

There is no metrics endpoint. Per-job progress and counters are visible in the
dashboard and in each job's `progress.json`.

## Troubleshooting

### Every request redirects to the login page, forever

`AUTH_SIGNING_PUBKEY` is unset or malformed. The cookie verifier
(`internal/auth`) reports one "not signed in" for every failure mode — no key, wrong length, bad signature, expired token —
and callers treat them all as "logged out", so a missing key looks exactly
like a logged-out user.

```bash
lens env | grep AUTH_SIGNING_PUBKEY   # [REDACTED] means set; absent means not
lens env edit                          # paste the key
lens restart
```

The value must be base64 of exactly 32 raw bytes. A PEM-wrapped key, a
base64url variant or a private key will all decode to the wrong length and be
silently rejected.

### Every job fails: `OPENROUTER_API_KEY environment variable is required`

The dashboard starts without the key, but each job is a `lens run` that refuses
to run without it, so every run fails at once with this line in its log.
`lens doctor` reports the missing key under `configuration`. Set it with
`lens env edit`, then `lens restart`. If the key is set and jobs still fail
this way, check `env-readable`: jobs run as `lens` and read `.env` themselves.

### 203/EXEC Permission denied after an update

An SELinux label problem on the binary. `bootstrap.sh` and `update.sh` run
`restorecon -RF` on `bin/` for this reason; if you built or copied a binary by
hand, do the same:

```bash
sudo restorecon -RF /opt/lens/bin
sudo systemctl restart lens.service
```

A binary built under `/tmp` and moved into place keeps its `tmp_t` label, which
is exactly what this fixes.

### Many websites come back `Failed` with block signatures

Expected on a datacenter IP. Commercial anti-bot (Cloudflare, DataDome,
PerimeterX) rejects the whole IP range, and Lens fails those fast on purpose:
hammering escalates a soft block into a permanent ban.

Check the `Bot_Protection` column to see what actually happened —
`None Detected`, `Moderate` (plain HTTP blocked, a rendering browser got
through), `Aggressive` (everything blocked) or `Unknown` (timeouts, dead
domains — not a block at all). Rows rescued by the research pass carry
`Scrape_Mode=research`.

Do not raise retry counts: the research fallback already classifies these
domains without contacting them from this host, and routing the crawl through
a residential proxy is not currently supported. Stronger bot protection is also a *positive* buying signal, so `Aggressive`
rows are not necessarily bad inventory.

### Classifications truncated, or OpenRouter rate limits

Symptoms: many `Failed` rows on sites that scraped fine, or log lines about
truncated tool calls and 429s.

- Truncated classifications are retried rather than written out as a fake
  `Standard` row. Persistent truncation means `llm_max_tokens` is too low for
  your prompt — raise it.
- 429s: lower `concurrent_sessions`, and `research_max_concurrent` if the
  research pass is the noisy one. `llm_request_max_retries` already backs off.
- A dead model pin makes every request fail then silently fall back.
  Lens warns and substitutes the default for models known to be
  permanently gone; check the logs for that warning.
- Watch the spend. A large list against a frontier model is expensive; the
  dashboard's model picker is price-capped for exactly this reason.

### Podman permission errors

`potentially insufficient UIDs or GIDs available` — the `lens` user has no
subuid/subgid range:

```bash
sudo usermod --add-subuids 200000-265535 lens
sudo usermod --add-subgids 200000-265535 lens
sudo loginctl enable-linger lens
sudo lens internal podman --app-dir /opt/lens -- system migrate
```

`XDG_RUNTIME_DIR not set` or a missing `/run/user/<uid>` means lingering is
off — `loginctl enable-linger lens`. `lens update` re-applies all of this, so
running an update is usually the fastest fix.

If containers die on restart with mount-namespace errors, a stale pause
process is pinning an old namespace; `podman system migrate` clears it.
That command stops the user's running containers. Normal updates only run it
when they add subuid/subgid mappings, so a failed build does not stop an
otherwise healthy deep-crawl container.

### A release does not download or verify

The live install is untouched: nothing is staged or stopped until the release
has verified. The usual causes:

- **GitHub is unreachable or rate-limits the box.** Allow the hosts under
  [Prerequisites](#prerequisites); name the release with `--tag` to skip the
  API call, or set `GITHUB_TOKEN` for a higher limit.
- **`does not match the digest pinned in cosign.lock`** or **`signature
  verification FAILED`.** The download is not what Lens's release workflow
  signed. Try again once (a proxy may have mangled it); if it persists, stop
  and find out why rather than work around it.
- **`could not write its deploy files`.** That release is from before Lens was
  binary-only; update to a newer one.

Do not recursively chown `/opt/lens/.local`: rootless container layers
deliberately contain subordinate UIDs/GIDs.

### Missing chromedriver / deep scrape never runs

Two separate Chromes are in play. `chromium` + `chromedriver` come from `dnf`
(skipped by `LENS_BOOTSTRAP_SKIP_CHROME=1`), while the deep-scrape pass uses
the **containerised** Chrome (`selenium/standalone-chrome`, driven by Lens's
own WebDriver client) and needs only podman.

- `chromedriver: command not found`: `sudo dnf install -y chromium chromedriver`.
- `short-name resolution enforced but cannot prompt without a TTY`: the image
  name lost its `docker.io/` prefix. Restore the fully qualified default in
  `deep_scrape_image`.
- Nothing happens at all: `podman ps -a --filter name=elcano-lens-chromedriver`,
  then check whether the image is present for the `lens` user. First use pulls
  ~1 GB, which can exceed `deep_scrape_startup_timeout` — pre-pull it.

### Uploads fail at ~100 MB

Two independent limits: Lens's own 100 MB (`MaxUploadBytes` in
`internal/jobs/files.go`) and `client_max_body_size` (nginx) or Caddy's
default. A 413 from the proxy never
reaches Lens, so raise the proxy limit first.

### Disk filling up

Usual suspects, in order: `managed-files/outputs/`
(preview what can go with `lens prune`; see [Retention](#retention)), podman
image storage under `/opt/lens/.local/share/containers` (`deep_scrape_pull_policy:
always` accumulates image layers), retired trees under `/opt/.lens-retired`
and `/opt/lens/.lens-retired` (purged 14 days after they were retired; a
migrated Python box's also holds the venv), the Go build cache in
`/var/cache/lens-build` (disposable; see above), `/var/lib/lens/access.db`, and
journald.

```bash
sudo du -sh /opt/.lens-retired /opt/lens/.lens-retired /var/cache/lens-build
sudo systemd-run --quiet --pipe --wait --collect -p User=lens -p WorkingDirectory=/opt/lens \
  du -sh managed-files/outputs .local/share/containers /var/lib/lens
sudo lens internal podman --app-dir /opt/lens -- image prune -a
sudo journalctl --vacuum-time=14d
lens prune            # a dry run; --yes deletes
```

### Auth signing-key rotation

In central mode Lens verifies the sign-in `id_token` and every back-channel token
with `AUTH_SIGNING_PUBKEY` plus the keys Auth publishes at `/jwks.json` (cached 10
minutes, refreshed once when a token names an unknown key). An Auth key rotation
therefore needs no env edit here; keep one static key so verification works even if
Auth is unreachable at startup. `AUTH_SIGNING_PREVIOUS_PUBKEYS` remains available as a manual override.
