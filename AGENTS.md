# AGENTS.md — Elcano Lens

Orientation for anyone (human or agent) making changes here. Companion docs: [`CONTRIBUTING.md`](CONTRIBUTING.md) for workflow, [`docs/DEPLOYMENT.md`](docs/DEPLOYMENT.md) for operations, and [`docs/LICENSING.md`](docs/LICENSING.md) for what the BSL 1.1 licence allows. New source files carry an SPDX header (`#` comments in shell scripts and the Makefile):

```go
// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.
```

<!-- BEGIN:elcano-frontend-standard v2 (shared verbatim by every Elcano repo; scripts/stack-check.sh pins its hash; change it everywhere or nowhere) -->
## Elcano frontend standard (v2)

Every Elcano web product follows one of two tiers. `stack.conf` at the repo
root declares which, and `scripts/stack-check.sh` (run by CI) enforces it.

**The server is Go and serves everything.** The browser talks to one origin:
the Go binary serves the HTML, the static assets and the JSON API, and it owns
sign-in (the `elcano_auth` cookie from the auth service), sessions, CSRF and
security headers. There is no Node, Python or other JavaScript server in
production. Static files ship inside the binary with `go:embed`; Caddy only
terminates TLS and reverse-proxies to Go.

**Tier A — server-rendered (the default).** Go `html/template` pages, plain
CSS that reads Flag tokens, and small plain-JavaScript modules (no framework,
no bundler, no transpiler, no npm runtime dependencies). npm may appear only
as a dev dependency for browser tests (Playwright, axe). Pick Tier A unless the
page is a long-lived, state-heavy application. Components use Flag's CSS
component classes, which mirror the names and states of Flag's shadcn/ui
components so both tiers look and behave alike.

**Tier B — interactive app.** React + TypeScript built by Vite into a static
bundle that the Go server embeds and serves (same origin, so no CORS). No
server-side rendering, no Next.js, no runtime server code in TypeScript; data
comes from the Go JSON API. Base UI components come from Flag's shadcn/ui
registry (React + Radix + Tailwind, themed by Flag tokens; registry URL in
Flag's README): `npx shadcn add` copies them into the app, where they live and
are reviewed like our own code. Build a component by hand only when the
registry lacks it, then upstream it to Flag. Keep other runtime npm
dependencies few and justified in AGENTS.md. Use Tier B only when Tier A would
mean re-implementing a client-side state framework by hand (streaming chat,
multi-step builders).

**Both tiers:**

- Design comes from Flag (`ElcanoTek/flag`). Vendored Flag files are listed in
  `flag.lock` with their hashes; `scripts/flag-sync.sh check` fails CI on any
  hand edit. Update with `scripts/flag-sync.sh sync`, never by editing in place.
  Product styling lives outside the vendored directories and reads tokens.
- No third-party CDNs: every script, stylesheet and font is served by our own
  binary. Fonts are Flag's Nebula Sans and Hack only.
- A strict Content-Security-Policy (no `unsafe-inline` scripts, no remote
  script hosts), `X-Content-Type-Options: nosniff`, and `frame-ancestors`.
- Hashed or versioned asset URLs with long-lived caching; HTML is `no-cache`.
- Accessibility is tested (Playwright + axe where a browser suite exists).
- Exceptions (a non-Go backend, an extra runtime dependency) are written down
  in this repo's AGENTS.md with the reason, not left implicit.
<!-- END:elcano-frontend-standard -->

## Project Overview

Elcano Lens is a concurrent content analysis pipeline that classifies **websites**, **iOS apps**, **Android apps**, and **CTV (Connected TV) apps** into advertising quality tiers using LLM classification via OpenRouter. It outputs CSV with IAB content taxonomy categories, quality ratings, and metadata.

It is one Go binary, `lens` (`./cmd/lens`, built with `make build` → `bin/lens`), with two runtime modes sharing the same pipeline: the **CLI** (`lens run`) and the **web dashboard** (`lens serve`), plus the operator commands (`lens update`, `lens doctor`, `lens token`, …). The release before this one was Python; on-disk formats are unchanged across the rewrite (see [Gotchas](#on-disk-formats-are-the-python-releases)).

## Essential Commands

```bash
make build                    # bin/lens, version-stamped from git
make test                     # go test ./...  (make test-race is what CI runs)
make lint                     # golangci-lint v2.14.0
make stack-check              # frontend standard: AGENTS.md block, flag.lock, no CDNs (offline)
make ci                       # stack-check fmt-check build vet lint test-race govulncheck shellcheck
make rehearse                 # real install, update, rollback, a job and attack replays on a RHEL 9 systemd container (Linux + rootless podman; see Testing)

# Vendored Flag design system (needs a flag checkout; ../flag by default)
scripts/flag-sync.sh status   # is static/design-system behind flag?
scripts/flag-sync.sh sync     # re-copy every locked file from flag, rewrite flag.lock

# Run website analysis (auto mode, input.csv → output.csv)
./bin/lens run

# Direct HTTP scraping only (no browser), quiet
./bin/lens run --scrape-mode direct --quiet

# CTV workflow
./bin/lens run --ctv

# Deep scrape only (headless Chrome in a Podman container)
./bin/lens run --deep-scrape

# JSONL logging and custom I/O
./bin/lens run --jsonl run.jsonl --input-csv my_input.csv --output-csv my_output.csv

# One package's tests
go test ./internal/detect/

# Web service
./bin/lens serve --addr 127.0.0.1:8808

# Management utility
./bin/lens manage setup          # Scaffold .env and config.json
./bin/lens manage validate       # Validate config
./bin/lens manage progress       # Show progress summary
./bin/lens manage reset          # Reset all progress
./bin/lens manage reset-failed   # Reset only failed items
./bin/lens manage stats          # Show statistics

./bin/lens --help                # every command
```

## Architecture and Data Flow

```
Input CSV/xlsx
    │  internal/tabular (CSV + in-house XLSX reader → string table)
    ▼
internal/pipeline (Orchestrator)
    │
    ├─ internal/detect → ContentType (WEBSITE, IOS_APP, ANDROID_APP, CTV_APP) per row
    │
    ├─ WEBSITE path:
    │   internal/scrape (direct, then deep) → pipeline/domain.go → internal/openrouter (ClassifyWebsite)
    │   └─ still failed → openrouter.ResearchWebsite → classify the research
    │
    ├─ IOS_APP path:
    │   internal/stores (iTunes Search API) → pipeline/app.go → internal/openrouter (classify app)
    │
    ├─ ANDROID_APP path:
    │   internal/stores (Play Store page, internal/htmldom) → pipeline/app.go → internal/openrouter
    │
    └─ CTV_APP path (two-step pipeline):
        openrouter.ResearchCTVApp (web-search model)
        → classify the research (fast model) → news routing
        → pipeline/ctv.go (post-processing)
    │
    ▼
Output CSV (appended) + progress.json (saved per item, resumable)
```

The web service (`lens serve`) runs each job as a `lens run` subprocess of its own executable (`internal/jobs`) — it does **not** call the pipeline in-process.

## Code Organization

| Path | Responsibility |
|---|---|
| `cmd/lens` | The single binary: dispatches `run`, `serve`, `manage`, `token`, `access`, `prune`, `submit`, `migrate-access-db`, `migrate-layout` and the operator commands, plus the `lens internal` verbs (root's `purge-retired` among them, R2 (b)) and the ones the runner's children enter by (`token`, `access`, `prune`, `submit-open`, `submit-service`, `doctor-service`, `firecrawl-service`, `data-in-use`, and migration's `export-config`, `copy-legacy-cli`, `service-modes`, which refuse root) and root's `internal migrate-access-db` (new layout: makes `/var/lib/lens`, runs the migration as the service, rewrites `.env` itself) |
| `assets.go` (package `lens`) | `go:embed` of `static/`, `templates/`, `content_taxonomy.tsv` and `iana_tlds.txt`, and `DeployFiles`: `deploy/` and the operator scripts (`scripts/{update,bootstrap,rollback,host}.sh`, `cosign.lock`, `lib/`) — the binary carries all of them |
| `internal/deployfiles` | `lens extract-deploy DIR`: writes `DeployFiles` into a new folder by descriptor, 0755 folders and scripts and 0644 files, refusing an existing `DIR`, a symlink on the way and any name that is not a plain relative path. Every release folder's `scripts/` and `deploy/` come from it, so a new deploy file must be embedded in `assets.go` to reach a box |
| `static/`, `templates/` | The dashboard frontend (Tier A): product CSS/JS at the top of `static/`, vendored Flag files in `static/design-system/` (see `flag.lock`) |
| `scripts/flag-sync.sh`, `scripts/stack-check.sh`, `stack.conf`, `flag.lock` | The Elcano frontend standard's shared tooling and this repo's declaration; see [Frontend](#frontend-tier-a-and-the-vendored-flag-design-system) |
| `internal/pipeline` | `lens run` flags (`cli.go`) and `lens manage` (`manage.go`); the orchestrator (input loading, type detection, concurrent processing, auto-mode passes, signal handling, de-duplication); the website, app and CTV processors behind small interfaces so tests drive them with fakes |
| `internal/config` | Defaults → `config.json` → environment; legacy-key and dead-model upgrades; `LoadDotenv` |
| `internal/dotenv` | `.env` reading/writing, a port of python-dotenv 1.2.3 (BSD-3, `internal/dotenv/LICENSE`) |
| `internal/item` | `ContentType`, `WorkItem`, `CTVWorkItem` |
| `internal/detect` | Identifier-column detection, TLD/Android/iOS rules, CTV list detection, headerless lists, the dashboard's per-type breakdown |
| `internal/tabular` | CSV and XLSX loading into a string table (every cell kept as text), pandas' header/NaN/duplicate-name rules where detection depends on them |
| `internal/scrape` | Direct HTTP fetch (browser-like headers, retries, capped full-body read, redirect policy, charset decoding) and the deep backend (rootless Podman `selenium/standalone-chrome`); result validation and block-page detection |
| `internal/scrape/webdriver` | Minimal W3C WebDriver client (`net/http`) for the deep pass |
| `internal/htmldom` | Small HTML tree (find / find-all / text / title) the extractors parse with: a port of CPython 3.12's `html.parser` tokenizer building bs4 4.15.0's `html.parser` tree |
| `internal/openrouter` | OpenRouter chat-completions client over `net/http`: function-calling schemas, taxonomy prompt, retries with backoff, fallback model, truncated-response retries, website/CTV research, CTV news routing |
| `internal/stores` | iTunes Search API and Google Play clients; shared rate limits, bounded concurrency, retries |
| `internal/categories` | Custom-category definitions (`Spec`), validation, and the OpenRouter Decisions API client with the TypeSafe fallback; `pyjson` writes JSON byte-for-byte as Python's `json` did |
| `internal/cost` | Per-run and per-item OpenRouter spend meters on the context |
| `internal/resultcsv` | Results-CSV downloads without the `Cost_USD` column and with formula cells neutralised (byte-exact otherwise; the file on disk keeps both) |
| `internal/forwarded` | The one rule for `X-Forwarded-*` headers: only from a loopback peer (the local Caddy/nginx), only the proxy's own last value, and a host only when it is a plain host |
| `internal/progress` | Progress-file persistence: atomic write + rename after every item; resume skips successes |
| `internal/report` | Plain progress/metrics lines and the optional JSONL attempt log |
| `internal/logx` | `log/slog` with the Python release's line format (the dashboard's log view and operators' greps expect it) |
| `internal/web` | `lens serve`: dashboard pages and assets, eagerly validated legacy/central auth provider, public `/health` and `/signed-out`, uploads/downloads, the `managed-files/spool/` watcher for `lens submit`; mounts `/api/v1` and `/mcp` |
| `internal/jobs` | Job queue (`_jobs.json`), `LENS_MAX_PARALLEL_JOBS` workers running `lens run` subprocesses, cancellation, the input library; `Manager.Prune` (`prune.go`), the one place retention deletes anything |
| `internal/catalog` | Model dropdowns from OpenRouter's `/models`, cached 1 h, price-capped |
| `internal/api` | `/api/v1` REST routes and the job/result/download operations MCP shares; bearer-token auth only, never the browser session (see `docs/API.md`) |
| `internal/mcp` | `POST /mcp`: stateless Streamable-HTTP MCP server (JSON responses, no sessions) whose tools adapt `internal/api`; tools filtered and re-checked by token scope |
| `internal/apitoken` | Scoped API tokens (`jobs:read`, `jobs:run`) stored as SHA-256 in `/var/lib/lens/api_tokens.db`, signed 15-minute download links, and `lens token` |
| `internal/auth` | Legacy `elcano_auth` cookie verification and central Auth (code + PKCE, `id_token`, local SQLite sessions/allowlist, back-channel logout); `lens access`, `lens migrate-access-db` |
| `internal/submit` | `lens submit`: operator half and service-user half (which validates, writes the spool entry and waits for the job id). Off the new layout only the service account itself submits (root and other callers are refused). On the new layout root never touches the file or the spool: the opener (`opener.go`) reads FILE as the caller (the sudo user when sudo ran the lens binary itself, by any path to it, a relative one resolved against the working directory; root when sudo ran a root-trusted program that is not lens, such as a `sudo -i` shell; refused when it cannot tell), FILE and `--categories` crossing the sudo re-run absolute but uncleaned, by an `O_PATH` walk that refuses FUSE/procfs, paths into the service's directories and symlinks in directories others can write, and streams it (`stream.go`) to the service half, run through `internal/runner`, which writes the spool entry |
| `internal/prune` | `lens prune`: old finished runs, orphaned outputs and expired cache rows; a dry run without `--yes`, uploads only with `--include-inputs`. Runs only as the service (dispatched like `lens token`). Asks the running `lens serve` through the spool (`"action": "prune"`); `--offline` works on the files itself under the `managed-files/.serve.lock` flock that `lens serve` holds from before it loads the job table until it exits |
| `internal/runner` | The one way root runs a step as the service on the new layout: the service's uid, gid and groups, a new session with no controlling terminal (blocks TIOCSTI), a fixed environment, cwd the Lens home, piped stdio with control characters stripped, an output cap and a timeout that kills the process group; only allowlisted root-trusted binaries (`/usr/local/bin/lens`, `/usr/bin/podman`, `<home>/bin/lens` and `releases/<id>/bin/lens`, matched as spelled and, once the CLI's or the home's path passes the trust check, by its resolved one, since `os.Executable` reports resolved paths; a copy staged in `/run/lens-runner`) |
| `internal/opscli` | Operator commands (`start`, `stop`, `restart`, `status`, `logs`, `update`, `rebuild`, `rollback`, `host`, `env`, `config`, `tls`), sudo re-exec, `lens --help` text; `update`, `rebuild`, `host` and `rollback` re-run as root first, verify the whole current release (`release.Verify`) and run its scripts from `releases/<id>`; on a home not on the new layout they, `env show` and `env edit` refuse (printing `MigrateProcedure`, the text `migrate.Procedure` names, for an old-layout home), `env set` as root writes only into a root-trusted folder, and `token`/`access` run only as the service itself |
| `internal/doctor` | `lens doctor`: read-only, bounded deployment diagnostics in two halves (F-127 redesign, R10). Root's half checks the host and root-trusted files only, never runs git, and on the old layout opens, runs and names nothing in the Lens home; the service half (`lens internal doctor-service`, refused as root) checks the service's files as `lens` through `internal/runner`, reporting symlinks and FIFOs without following them, and root accepts only its expected check names with control characters stripped. No remedy is a root command on, or names, a path in the service's set |
| `internal/migrate` | `lens migrate-layout --tag TAG \| --resume`: the one-time, out-of-band move of an old-layout box (`chown -R lens:lens /opt/lens`) to release folders, as root (F-127 redesign, PR 5). Ten steps (preflight; stop and clear the service account: units masked, linger off, processes killed, its FUSE mounts detached, and only then crontab and `at` jobs retired; swap by `RENAME_EXCHANGE`; root's files; carry the service's directories by rename; configuration filtered to allowlists (`CarriedEnvKeys`, `CarriedConfigFields`; `TestEveryConfigFieldIsClassified` and `TestEveryEnvironmentLookupIsClassified` fail on an unclassified key); legacy CLI files; access database; retire; start), every rename journaled in root's `/opt/.lens-migrate/state.json` (intent with inodes, fsync, rename, fsync, done) so `--resume` settles each by inode and carries on. While that journal exists `update.sh`, `rollback.sh`, `bootstrap.sh` and `lens_l2_activate` refuse (`lens_migration_pending` in `scripts/lib/deploy.sh`); step 10 unmasks `lens.service` only after podman's migration, enables it only once healthy, and a failed start or an interruption (SIGINT, SIGTERM, SIGHUP) masks it again. Preflight refuses a home or account the release's unit does not name (`checkUnit`), and resume holds a `.env`, `.env.shared` or `config.json` the operator wrote after step 6 stopped to what step 6 writes: owner, mode, carried keys and quoting every reader agrees on (`checkWrittenEnv`); preflight and step 8 stop at a `/var/lib/lens` that is a directory or link not the service's, which may hold the live access database (`stateDir`); `config.json` values are carried as `config.Load` accepts them (`config.CheckValue`, `config.RenamedKeys`). Service folders root makes are made under a temporary name, chowned and renamed into place. Preflight refuses a FUSE mount of the service's on the home or on one of its top-level names outside the carried folders (the service's daemon would answer what preflight reads), never opens or stats anything in the home as root before step 2 (its one look at the home is a `statx` with `AT_STATX_DONT_SYNC`, which sends FUSE nothing), reads `.env` and `.env.shared` only as the service with the staged release (even one root wrote: root reads that only in step 6, after the service's mounts are detached) and runs step 6's filter on them (a file that does not parse, a statement the dotenv port would skip included, a value no quoting writes the same for systemd, shell words and dotenv, or a database path left in a retired tree is refused), and checks mounts at the paths as spelled and with their root-owned parent symlinks resolved. Root reads nothing below an S name except R2's exceptions; the service's reads go through `internal/runner`. Every tool it runs as root comes from the fixed system `PATH` with a fixed environment (`systemCommand`), and it runs `lens` only as a release folder's `bin/lens` that verifies right before it runs (`realHost.RunRoot`). `Host` puts systemd, logind, processes, mounts and health behind an interface: `fake_test.go` drives every crash point with real file operations After migration, `retire.go`: `RetireData` (run by `lens internal migrate-access-db` after the service step succeeds, so inside migration's stop and clear and every later release switch's stopped window) renames `<home>/data` into the root-only `<home>/.lens-retired/<stamp>-XXXXXX/` only when `.env` provably leaves both `LENS_ACCESS_DB` and `LENS_API_TOKEN_DB` unset or in the state directory (it parses with nothing skipped, every line naming them is the one form every reader agrees on, and each is an absolute path there; and the service itself, asked through the runner with `lens internal data-in-use`, finds neither database nor its default resolving into `data/` through links it owns, which root never follows; anything else, such as a path through a symlink to the home, keeps `data/`); `Purge` (`lens internal purge-retired --app-dir --state-dir [--src-dir]`, after every healthy update and bootstrap) deletes stamped trees older than `RetiredKeep` (14 days) in `/opt/.lens-retired`, `<home>/.lens-retired`, `/var/lib/.lens-retired` and the parent of the old source checkout's `.lens-retired` by descriptor (R2 (b): `openat(O_DIRECTORY\|O_NOFOLLOW)` with an inode and device check, `unlinkat`, never opening a non-directory, never crossing a device or mount, whoever owns the entries, with the folder above each `.lens-retired` trust-checked before it is looked at; `retire_test.go` plants symlinks, a FIFO and a foreign owner) |
| `internal/envline` | One `KEY='value'` (or `KEY="value"`) `.env` statement that systemd's `EnvironmentFile=`, POSIX shell words and Lens's dotenv all read as the same bytes; refuses a value with no such form (a backslash, `${`, a line break, a single quote with a double quote, `$` or backtick). `lens migrate-layout` writes and holds `.env` files to it, and `lens env set` on the new layout writes it and refuses a value without one (nothing is written; bootstrap stops) |
| `internal/firecrawl` | Finds and removes what the retired Firecrawl stack left in the service's rootless podman storage (its compose project's containers, its volume and networks, its images), run only as the service: `lens internal firecrawl-service` and doctor's service half |
| `internal/release` | Release folders on the new layout: `Seal` (modes normalised to 0644/0755; setuid or setgid files, symlinks, specials and hard links refused; a release not marked layout 2 by `deploy/layout` refused; `MANIFEST` of sha256, mode and path written last) and `Verify` (root-trusted tree, manifest matches exactly). Scripts call them as `lens internal release-seal DIR` and `release-verify DIR` |
| `internal/trust` | The root-trusted path check ("T"): every component from `/` owned by root, not group- or other-writable, without an ACL, and not on FUSE or procfs (whose magic links, such as /dev/stdin, open a file their link text does not name); root symlinks followed and their targets checked; any error means untrusted. Each component is opened once (`O_PATH|O_NOFOLLOW` from its verified parent) and every question is asked of that descriptor, so nothing is resolved twice. `CheckTree` also checks everything below (root's, closed, no ACL, no device or FIFO, no symlink in `.git`, every `.git` a real directory, no `commondir`, object `alternates` or config `[include]`/`[includeIf]` pointing git at another repository (git itself, found only in the fixed system folders and never through the caller's PATH, parses the config, from the bytes the walk read, with `--no-includes`; a config it cannot parse is refused), and the same rules for a file inside `.git` named directly, and every other symlink resolving inside the tree): the check a release folder passes before pruning deletes it; boxes have no checkout any more, and the `.git` rules stay for any tree that holds one. Scripts call it as `lens internal check-trusted PATH...` or `lens internal check-trusted-tree PATH...` (no options: every argument after an optional leading `--` is a path) |
| `internal/version` | Build identity stamped by the Makefile; `lens --version` |
| `internal/deploytest` | Hermetic tests for the bash deploy scripts (stub tools on `PATH`); no non-test code |
| `rehearse/` | `make rehearse`: `rehearse.sh` (host side: builds the releases, the cached RHEL 9 image and the container, cleans up, prints PASS/FAIL), `box.sh` (the scenario, root inside the container) and `fakes` (stand-ins for GitHub Releases, cosign and OpenRouter, built per run, never embedded in `lens`). Not embedded, not run on a box, outside `make root-gate` (it plants what root must refuse) |
| `content_taxonomy.tsv` | IAB content taxonomy, the classifier's permitted vocabulary; embedded in the binary |

## Configuration

Three-layer config: **defaults** → `config.json` → **environment variables / CLI flags** (highest priority).

- `config.json` — all scrape mode defaults, model names, concurrency limits, iOS/Android/CTV-specific settings (see `config.json.example`). `lens run` reads it from its working directory; `lens serve` from the Lens home (`LENS_HOME`, else the working directory — `/opt/lens` under systemd), which is also where jobs run.
- `.env` — secrets and per-host settings: `OPENROUTER_API_KEY` (required to run the pipeline), `AUTH_SIGNING_PUBKEY` (required for web sign-in — the auth service's Ed25519 public key; the dashboard verifies the `elcano_auth` cookie with it), `AUTH_LOGIN_URL` / `AUTH_COOKIE_NAME` (optional overrides), `SCRAPER_VERBOSE` (optional). See `.env.example`. Every command loads the nearest `.env` (working directory or a parent) without overriding variables already set; the service-user commands (`lens token`, `lens access`) read the instance's `.env` (`LENS_HOME`, else `LENS_APP_DIR`).
- `config.Config` is a plain struct whose JSON names are the `config.json` keys; it is passed explicitly, there is no global.

### Optional custom categories

`internal/categories` validates per-run definitions and batches independent
questions against original source evidence using OpenRouter's Decisions API
(`/api/alpha/decisions`, `OPENROUTER_API_KEY`). `decision_model`
(default `~typesafe/jev-latest`), `--decision-model` or the dashboard dropdown
picks the model. When the model is Jev and `TYPESAFE_API_KEY` is set, a failed
OpenRouter request is retried once against TypeSafe's own endpoint. Enable with
`--custom-categories JSON_FILE` or the dashboard editor. Processors append
custom columns after standard success; decision errors never fail the primary
result or become negative labels. Resumed CSVs rename the old `TypeSafe_*`
columns to `Decision_*`. Definitions are snapshotted in jobs, progress and a CSV sidecar;
changed definitions require new output/progress paths. See
[`docs/CUSTOM_CATEGORIES.md`](docs/CUSTOM_CATEGORIES.md).

## Gotchas and Non-Obvious Patterns

### A missing API key fails the run, not the load

`config.Load` never fails for a missing `OPENROUTER_API_KEY` (the Python release's config singleton crashed on import). The commands that need the key call `RequireAPIKey`: `lens run` fails after logging is up, so the reason lands in the run's log. `lens serve` starts without it — but every job it runs fails, and `lens doctor` reports the missing key.

### CTV news routing

The IAB taxonomy lacks a Tier-1 "News" category. CTV news apps are deterministically routed post-classification to `Politics > Civic Affairs` (or `Elections`/`Weather`/`Crime`/`Disasters` based on content signals). This logic lives in `internal/openrouter` (`ApplyCTVRouting`) and is tested in `internal/openrouter/ctv_test.go`.

### Content type detection edge cases

`internal/detect` handles ambiguous cases where domains start with TLD-like prefixes (e.g., `io.example.com` should be a website, not an Android app). The rules, in order:
- Clear URL/website indicators win (scheme, URL punctuation, `www.`, ports, IPs, hyphens, well-known TLD endings)
- Numeric-only → iOS app ID
- A structurally valid package name → Android when it starts with a known reverse-DNS prefix, its leaf label is not a real IANA TLD, or it nests five or more labels deep
- Otherwise → website (domain)

CTV items are detected by column headers or the `--ctv` flag, not by the identifier format.

### Deep scrape forces single concurrency

The deep backend drives the Podman Chrome container (`selenium/standalone-chrome`) over WebDriver, and the session pool is forced to one because the image serves one browser session (`internal/scrape`, with a warning when more were asked for). Each run uses its own `<deep_scrape_container_name>-<pid>` on free ports, so parallel dashboard jobs never share a browser.

### Scrapers fetch public addresses only

Input lists, and the redirects the fetched sites choose, decide what the scrapers fetch, and what they fetch goes to the model and into the downloadable CSV. So neither may reach this host, its network or the cloud metadata service (`internal/scrape/netguard.go`). The direct pass refuses non-public addresses in its dialer's `Control` hook, after DNS, on every connection including redirect hops; tests reach their loopback `httptest` servers only through the unexported `Options.allowDial`, never by loosening `PublicAddr`. The deep pass sends every Chrome request through `egressProxy`, a proxy in the Lens process on the host's loopback that dials with the same `Control` hook, so the address checked is the address connected to (a filter inside Chrome, such as a PAC script, decides on its own DNS lookup and misses trailing-dot names and rebinding). `--proxy-bypass-list=<-loopback>` removes Chrome's implicit bypass for localhost, loopback and link-local destinations, and the container runs on `pasta:--no-map-gw,-T,<proxy port>`, so the proxy's port is the only host port it can reach. Lens publishes WebDriver and noVNC on `127.0.0.1` only (noVNC is off by default), and checks the landing URL's addresses before reading the page. Don't route around this in `detect`: input classification is pinned by golden fixtures and is not a security boundary. Bootstrap also sets Caddy's `admin off` (and `lens update` adds it to a box bootstrapped before it existed), so Caddy changes are applied by restart, not `caddy reload`.

### Auto-mode ladder, anti-bot, and ban avoidance

Auto mode runs `direct → deep → research`. `direct` is a plain HTTP fetch (no JS); the deep pass (headless Chrome in a rootless Podman container, single session) rescues JS-rendered sites and is skipped when Podman is unavailable; and the **research fallback** classifies whatever still failed from a web-search research summary (`ResearchWebsite` in `internal/openrouter`, default model `perplexity/sonar`; Sonar Pro is still selectable) instead of failing it. Research rows carry `Scrape_Mode="research"`; domains the research model finds nothing about stay Failed rather than being guessed at. (Firecrawl used to sit between direct and deep; it was removed. A legacy `scrape_mode: "firecrawl"` in `config.json` maps to `auto` with a warning, dashboard jobs persisted with mode `firecrawl` run as `auto`, and other `firecrawl_*` keys are ignored.)

What no scrape backend can do is beat commercial anti-bot (Cloudflare/DataDome/PerimeterX) from this host's datacenter IP. Those sites (reuters, bloomberg, wsj, economist, politico, barrons, marketwatch, mansionglobal, …) block the IP outright. The setup is deliberately tuned to fail those **fast and quietly** rather than fight them, because repeated hammering from one IP is what escalates a soft block into a permanent ban — the research fallback then classifies them without ever touching the site from this host:

- `skip_deep_retry_on_block` (default on): the deep pass **skips** domains the direct pass proved are anti-bot blocked (401/403/429 or a block page). The deep crawler renders from the same IP, so it would fail identically while adding load. It still runs for non-block failures (timeouts, too-short/JS-only pages). Blocked domains go straight to the research fallback.
- `retry_follow_redirects` (default on; the legacy `firecrawl_follow_redirects` key is honoured when it is unset): the deep retry pass follows cross-host redirects (the `direct` pass still rejects them, except same-site moves between a domain and its subdomains such as `example.com → home.example.com`). Publishers that redirect a brand domain to a parent (`foxnewsdigital.com → foxnews.com`, `abcnews.go.com → abcnews.com`) classify on the destination's content instead of failing.
- `deep_retry_enabled` (default off): master switch for the deep retry pass; also togglable per job from the web UI ("Retry with headless Chrome"), `lens submit --deep` / `--no-deep` and per run with `--deep-retry on|off`. The deep crawler runs one browser per job, so it dominates run time on large lists and is off by default so failed sites go straight to research. As with research, a dashboard, `lens submit` or API job can only turn it off: when config.json turns it off, the checkbox is disabled, jobs are recorded with it off, and dashboard or `lens submit` jobs in `deep` scrape mode (headless Chrome for every site) are refused, including any already queued when they would start (`jobs.Manager.Admit`; `lens serve` reads config.json once, so a change reaches queued jobs after `lens restart`). A job passes only `--deep-retry off` to `lens run`, never `on`, so the run follows the config.json it starts with; when it is on, the checkbox starts ticked and `lens submit` without `--deep`/`--no-deep` leaves the choice to it.
- `research_fallback_enabled` (default on): master switch for the research pass; also togglable per job from the web UI ("Research unscrapeable sites"), `lens submit --no-research-fallback` and per run with `--research-fallback on|off`. A job can only turn it off: when config.json turns it off, the dashboard checkbox is disabled and dashboard, `lens submit` and API jobs are recorded with it off (the API refuses an explicit `true`).

Scraping the hardened sites through a residential proxy is not currently supported. Do not raise retry counts to "try harder" — that increases ban risk without helping.

### Direct-pass body reads must drain the stream

The direct pass reads the body to EOF under a size cap (`readBody` in `internal/scrape`: `io.ReadAll(io.LimitReader(...))`). Never replace that with a single `Read` call: a single read returns whatever is buffered (the Python release's `aiohttp` `read(n)` returned the first 128 KiB chunk), which silently truncated modern pages to their `<head>` and made real sites fail validation as "content too short".

### Frontend: Tier A, and the vendored Flag design system

Lens is **Tier A** of the Elcano frontend standard above (`stack.conf`: `tier=A`, `web=static templates internal/web` — `internal/web` builds and serves the HTML, so stack-check scans its Go too — `backend=go`): two `html/template` pages (`templates/index.html`, `templates/signed_out.html`, plus the shared `templates/locale.html` partial), Flag's vendored component stylesheets (`static/design-system/components/components.css`, `static/design-system/components/shadcn-parity.css`), Lens-specific layout CSS (`static/styles.css`) and plain-JS files (`static/main.js`, `static/custom-categories.js`, `static/language.js`). There is no npm tree, bundler or framework. `internal/web` serves it all from the embedded tree: every asset URL goes through the `static_url` template helper, which puts the content hash of `static/` (`StaticVersion`) in the path, `/static/<hash>/<file>`, so files a stylesheet loads by relative `url()` (the fonts) are versioned too; the older `?v=<hash>` form is still honoured, and `headerPolicy` (`internal/web/middleware.go`) sets the security headers and cache policy on every response — pages get a per-response nonce CSP (`script-src 'self' 'nonce-…'`, `style-src 'self'`, `frame-ancestors 'none'`; the one inline script is the nonce'd theme bootstrap, and there are no inline handlers or `style` attributes), everything else the closed `default-src 'none'` policy; `nosniff` and `X-Frame-Options: DENY` everywhere; current-version assets that resolve (200/206/304) `immutable` for a year; unversioned or older-version asset URLs, and every error on an asset URL (404, 405), `no-cache`; HTML and JSON `no-store`. There are no stable-URL exceptions (no service worker, nothing third parties hard-code). `TestEveryResponseCarriesTheFrontendStandardHeaders` and `TestStaticAssetsAreVersionedCachedAndResolve` pin that.

`static/design-system/` is a **vendored copy** of files from `ElcanoTek/flag`'s `design-system/` directory, not a package. `flag.lock` lists every vendored file with its sha256 and the flag commit it came from: whole `fonts/`, `tokens/`, `theme/` and `icons/` directories, the shared component stylesheets (`components/components.css`, `components/shadcn-parity.css`), the two logos Lens uses (`logos/lens-favicon.svg`, `logos/elcano-mark-primary.svg`), and Flag's MIT licence (`design-system/LICENSE`, vendored as `static/design-system/FLAG-LICENSE` and listed in `NOTICE`, so the licence travels with the copies). `scripts/flag-sync.sh check` (part of `make stack-check`, run in CI) fails on any hand edit or on an unlocked file inside a locked directory. **Never edit a file under `static/design-system/`**: to update, check out flag next to this repo (`../flag`, or pass its path / set `FLAG_DIR`), run `scripts/flag-sync.sh status` to see what changed, `scripts/flag-sync.sh sync` to re-copy every locked file (locked directories are mirrored: files flag added appear, files it removed go) and rewrite the lock, then run `make test` — `TestTemplatesReferenceOnlyShippedAssetsAndIcons` fails if a template names an asset or a `core-icons.svg#id` symbol that no longer ships — and render the dashboard to check nothing moved. CI checks this two ways: the PR gate is `make stack-check` (offline: hash and hand-edit detection, no flag checkout), and the weekly `Flag drift` workflow (`.github/workflows/flag-drift.yml`, shared verbatim across repos apart from the pinned checkout action) checks out flag `main` into `.flag/` and runs `scripts/flag-sync.sh status` against it, so a red run there means upstream moved, not that this repo is broken — fix it with a `sync` PR. To vendor another flag file, `scripts/flag-sync.sh add <flag-path> static/design-system/<flag-path>`. If Lens needs something flag lacks or gets wrong, the fix goes into flag first; do not patch the copy. `scripts/flag-sync.sh` and `scripts/stack-check.sh` (and `.github/workflows/flag-drift.yml`) are shared verbatim by every Elcano repo — don't fork them here. The two scripts are vendored MIT copies of flag's `tools/product/` (they carry its `MIT` SPDX header, not this repo's BUSL one), kept byte-identical; the generated `flag.lock` has no header. Keep both as they are. A bug in them is fixed in every repo at once.

Every state-changing dashboard POST (`/jobs…`, `/files/…`) goes through `Server.action` (`internal/web/routes.go`): sign-in (401), the stdlib `http.CrossOriginProtection` check (403 for `Sec-Fetch-Site` other than `same-origin`/`none`, or an `Origin` that is not this host; a sibling subdomain is `same-site` and shares the `SameSite=Lax` cookies, so it is refused), then the session's CSRF token in the `csrf_token` form field (403). The token is an HMAC keyed by the session cookie in both modes (`auth.CSRFProvider`: central's `__Host-lens_session`, elcano's `elcano_auth` under a Lens-only label). Every POST form starts with `{{ template "csrf-field" $.CSRFToken }}`, and `main.js` adds the same field (from `<meta name="csrf-token">`) to the row forms it builds. The upload form streams its files, so its token must be the first field: a file part before a valid token is refused unread. `/logout` gets the origin check (central mode also checks its token); `/auth/backchannel-logout`, `/api/v1` and `/mcp` are server-to-server and authenticate otherwise. `TestEveryDashboardFormCarriesTheCSRFToken` fails if a form lacks the field.

Shared UI primitives (headers, buttons, inputs, selects, radios, dropzones, badges, tables, dialogs, alerts, toasts) come from Flag's vendored `components/components.css` and `components/shadcn-parity.css`; `static/styles.css` holds only Lens-specific layout rules, reading design tokens and never naming a family, colour or radius itself. The tree is embedded in the binary (`assets.go`), so a change needs a rebuild. Flag is MIT-licensed (`static/design-system/FLAG-LICENSE`, listed in `NOTICE`); some glyphs in `icons/core-icons.svg` are drawn after Lucide (ISC, notice kept at the top of the sprite and credited in `NOTICE`); the logos remain ElcanoTek trademarks.

Elcano ships exactly **two typefaces**, everywhere: **Nebula Sans** (SIL OFL 1.1) for UI, body and headings, and **Hack** (MIT) for code, logs and tabular output. `static/design-system/fonts/fonts.css` is the one font sheet — it declares every `@font-face` and sets `--font-brand` / `--font-code-brand` / `--font-code-ui-brand`, which `tokens/design-tokens.css` reads. Both licences require the licence text to travel with the binaries, so `fonts/nebula-sans/OFL.txt` and `fonts/hack/LICENSE.md` must be copied with the font files and stay listed in `NOTICE`. Nothing is CDN-loaded; there is no Google Fonts request in the dashboard. `TestBundledFontsAreTheTwoBrandFaces` (`internal/web/server_test.go`) fails if a third face, a dead `url()`, a missing licence or a CDN host appears.

### Web UI model picker

The dashboard's Advanced settings populate two model dropdowns from OpenRouter's `/models` endpoint (`internal/catalog`, cached 1h): the **classification model** (must support tool calling; price-capped by `ModelPromptPriceCap`/`ModelCompletionPriceCap` — classification is high-volume and doesn't benefit from frontier-priced models) and the **research model** (must advertise `web_search_options`, i.e. built-in web search; capped by `ResearchPromptPriceCap`/`ResearchCompletionPriceCap`). `~vendor/…-latest` aliases (OpenRouter's self-updating pins) sort first; `~openai/gpt-luna-latest` and `perplexity/sonar` are the recommended defaults (browsers that saved the old `perplexity/sonar-pro` default follow the new one once). A `config.json` still pinning the previous shipped classifier `~google/gemini-flash-latest` is upgraded on load. Selections reach the job subprocess via `--llm-model` / `--research-model`, choices persist per browser in localStorage, and non-default settings show on the run's row in the Runs table.

Research model choices are additionally restricted to the verified automatic-search
models in `catalog.ResearchModels` (Sonar and Sonar Pro). Advertising `web_search_options`
alone does not ensure a plain chat request searches. Search fees appear separately
in picker labels. `--research-model` applies to both website and CTV research;
custom-category questions are included as evidence needs in both research prompts.
See [`docs/RESEARCH_MODELS.md`](docs/RESEARCH_MODELS.md) for the live cost comparison.

Gemini classification requests use low reasoning effort to leave room for the
structured answer; merely excluding reasoning text does not reduce billed tokens.
This applies to website, mobile-app and CTV classification, not research calls.
CTV rejects empty/insufficient research before classification, and passes the
input publisher into both research and classification prompts.

### Cost tracking

`internal/cost` records OpenRouter's reported `usage.cost` for every billed
response: every chat call in `internal/openrouter` (including ones that are
then retried or rejected) and the Decisions request in `internal/categories`,
each via `cost.Record(ctx, …)`. Two meters ride on the `context.Context` so
concurrent items never mix: the orchestrator installs a run meter
(`cost.WithRun`, restored from and saved to the progress file's `cost` key),
and each processor entry point opens an item meter (`cost.WithItem`) that is
read into `Cost_USD` when the row is written (`cost.ItemUSD`). A new processor
entry point needs `WithItem`, and a new model call path must call
`cost.Record` with the request's context. `make test-race` is the gate here.

Spend is tracked, not shown to customers. The dashboard never displays it:
`dashboardProgress` (`internal/web`) drops the `cost_*` fields from every page
and dashboard JSON response. Every results-CSV download (the dashboard's single
and zip downloads, the API's `files/output` and its signed links) drops the
`Cost_USD` column on the way out (`internal/resultcsv`: a byte-level cut,
streamed one record at a time, that keeps the rest of the file exactly as
written apart from formula neutralisation, below), and so do the API's
results preview (`get_job_results`) and the column lists `get_options` offers. Every log download (the dashboard's,
the API's `files/log` and its signed links) and the dashboard's live log view
drop the run's spend line and the raw OpenRouter responses logged for
unparseable replies, whose `usage` carries each call's cost
(`cost.CopyWithoutSpend` / `cost.WithoutSpendLines`, keyed on
`cost.RunSpendMessage`, which the orchestrator writes, and
`cost.RawResponseMessage`, which `internal/openrouter` writes), and progress files (`*_progress.json`, and the `.tmp` each job-state and progress save writes before renaming, which hold the
run's spend) are never downloadable from the dashboard (`jobs.IsPrivateOutput`;
they are still deleted with their run). Those responses carry no
`Last-Modified` and are `no-store`, so a client's pre-change copy can't
revalidate to a 304, and a signed link's `size_bytes` is the downloaded size.
The CSV on disk, the progress file, the run log and the API's job view
(`cost_usd`, `log_tail`) keep the cost.

Results downloads also neutralise spreadsheet formulas: a cell starting with
`=`, `+`, `-`, `@`, a tab or a carriage return (other than a plain number such
as `-1.5`) gets a leading `'`, because result cells carry scraped page text and
model output. The CSV on disk is untouched, so the Python-compatible output
format and its golden tests are unaffected.

### Web service spawns subprocesses

`lens serve` runs `lens run` (its own executable, `os.Executable`) as a subprocess for each job, in the Lens home, passing CLI args. It does **not** call the pipeline directly. This means environment variables and CLI flags are the only way to configure job execution.

### Taxonomy and assets are embedded

`content_taxonomy.tsv`, `iana_tlds.txt`, `static/` and `templates/` are compiled into the binary (`assets.go`), so a deployed binary can never classify against a missing taxonomy or serve a `main.js` from another release, and `bin/lens` runs from any directory. Editing any of them needs a rebuild; `lens doctor` checks that the running binary carries them.

### iTunes API returns text/javascript

The iOS client (`internal/stores/ios.go`) parses the body as JSON whatever the `Content-Type`, because the iTunes Search API returns `text/javascript` instead of `application/json`. Don't add a content-type check.

### Progress is saved per-item

`progress.Tracker.Mark` writes the progress file (atomic write + rename) after every single item, making the pipeline crash-resilient. Already-processed items are skipped on re-run.

### Retention goes through Manager.Prune

`lens serve` prunes a minute after start and then daily (`internal/web/retention.go`): the cache always; finished runs older than `job_retention_days` (90) and orphaned outputs only while inputs plus outputs exceed `job_retention_threshold_gb` (10); uploads never, unless `prune_unreferenced_inputs`. The job table lives in the server's memory, so nothing else may edit `_jobs.json` or delete a job's files behind it: `lens prune` asks the server through the spool, or takes the serve lock with `--offline`. `Manager.Prune` saves `_jobs.json` before deleting a file, holds the table's lock while it decides and deletes, treats every `<id>_*` and `<id>.*` output of a remaining job as owned, and refuses when `_jobs.json`, or any one record in it, could not be loaded (the missing jobs' files would look orphaned). When `config.json` does not load (`config.LoadFailed`), nothing is pruned on default values, the cache included. Code that stores or picks an input and then queues a job holds `Manager.HoldInputs` across both, so pruning cannot delete the file in between. No job starts while `cache.db` is being rewritten, and the cache is skipped while one runs.

### On-disk formats are the Python release's

Deployed hosts upgraded in place from Python, so every persisted format is byte-compatible with what that release wrote and read: the output CSV (Python `csv` quoting, `\r\n`, `str()` rendering), `progress.json`, `_jobs.json`, the `<output>.categories.json` sidecar and `Decision_Answers` (`pyjson`), log lines (`internal/logx`), `.env` grammar (`internal/dotenv`), and the SQLite schemas of `access.db` and `api_tokens.db`. Golden and byte-level tests recorded against the Python release pin these. Don't "tidy" a format; Fleet, operators' scripts and resumed runs read them.

## Dependencies and in-housed code

Prefer the standard library or a small package we own; add a module only
when it clearly earns its maintenance and supply-chain cost. Dependabot
proposes updates for `gomod` and GitHub Actions (daily, cooldown 7 days (3 for
patch releases), grouped for minor/patch and separate for majors); Dependabot
PRs (both routine grouped refreshes and separate major version bumps) are
merged routinely once CI is green and Codex review is clean — either by a human
or by the pre-authorized on-duty production-support sweep — so drift stays
small. Out-of-cycle
manual bumps are merged only when the bump earns it — a security fix whose code
path we use, a security scanner update (such as CodeQL), or a specific commit
we need. In-housed
code is ours and is not tracked by Dependabot. On a CVE, check reachability
first: `make govulncheck` (CI's go job) is call-graph aware and reports only
vulnerabilities reachable from Lens, stdlib included. If the affected code is
unused, say so in the PR (or delete the code that pulls it in); if it is used,
take the targeted fix. `go.mod` / `go.sum` are changed with `go get` and
`go mod tidy`, never by hand. A Go security release means moving `go.mod`'s
`go` line (govulncheck reports stdlib CVEs against the toolchain that built
the binary) — and possibly the golangci-lint pin with it (see `.golangci.yml`).

Worked example: GO-2026-6809 (`crypto/x509`) was reported as reachable from
`lens tls status`; the fix was moving `go.mod` to go 1.27.3, with no module
pin moved.

Deliberately still dependencies (`go.mod`):

| Module | Why it earns its place |
|---|---|
| `golang.org/x/net` | `publicsuffix` for the direct scraper's cookie jar — the stdlib jar without a public-suffix list would scope cookies wrongly across registrable domains. Maintained by the Go team. |
| `golang.org/x/text` | `encoding/htmlindex` decodes non-UTF-8 pages (Shift_JIS, GBK, KOI8-R, …) by their WHATWG label before classification. Maintained by the Go team. |
| `golang.org/x/sys` | `unix` for `internal/trust`'s descriptor walk (`O_PATH`, `Openat`, `Readlinkat`, `Fstatfs`), which the stdlib `syscall` package lacks in part. Already in the build through `modernc.org/sqlite`; maintained by the Go team. |
| `modernc.org/sqlite` | SQLite for `access.db` and `api_tokens.db`, in pure Go: the binary stays `CGO_ENABLED=0` and static, so a distro libc upgrade can't break it, and the schemas stay identical to the Python release's. Its indirect modules (`modernc.org/libc`, `mathutil`, `memory`, …) come with it. |

What a PyPI dependency did in the Python release and now lives in the tree:

| Replaced | Now | Upstream / version / licence |
|---|---|---|
| `beautifulsoup4` + stdlib `html.parser` | `internal/htmldom` — a port of CPython 3.12's `html.parser` tokenizer and a tree builder reproducing bs4's `html.parser` tree (no implicit closes, bs4's entity rules, whitespace collapse, script/style text excluded). `golang.org/x/net/html` is an HTML5 tokenizer and differs in many corner cases, so it is not used. | tokenizer: CPython 3.12 (PSF); tree: own code; behaviour pinned by golden and differential fixtures recorded from bs4 4.15.0 / the Python `html_dom` module |
| `selenium` (+ its transitive tree) | `internal/scrape/webdriver` — own W3C WebDriver client (new session, navigate, current URL, page source, quit, page-load timeout) on `net/http` | own code; the Chrome container image is still `selenium/standalone-chrome` |
| `python-dotenv` | `internal/dotenv` — port of `parser.py`, `variables.py` and the parts of `main.py` Lens used (no `get_key`/`unset_key`), plus `SetKey` for bootstrap | python-dotenv 1.2.3, BSD-3-Clause; licence in `internal/dotenv/LICENSE`, upstream test cases ported into `dotenv_test.go` / `parser_test.go` |
| `pandas` / `numpy` / `openpyxl` | `internal/tabular` — CSV via `encoding/csv`, and an XLSX reader on `archive/zip` + `encoding/xml` with zip-bomb and cell-count limits | own code |
| stdlib `json` output bytes | `internal/categories/pyjson` — ordered objects, Python's int/float split and float repr, `ensure_ascii`, `", "`/`": "` separators, for the few outputs that must stay byte-identical | own code |
| `openai` SDK, `aiohttp`, `fastapi`/`starlette`/`uvicorn`/`python-multipart`, `jinja2`, `itsdangerous`, `cryptography`, `rich` | the standard library: `net/http`, `html/template`, `crypto/ed25519`, `crypto/hmac`, `log/slog` | — |

Ported files carry a header naming the upstream release and path, keep their
licence beside them (`internal/dotenv/LICENSE`) and stay listed in `NOTICE`.
Change them only to apply an upstream fix or to match the behaviour the
Python release had; their tests are the contract. Nothing ported here has a
data file to refresh except `internal/htmldom/entities.go`, which is generated
from Python's `html.entities.html5`.

## Testing

- **Framework**: the standard `testing` package; `httptest` servers stand in for OpenRouter, the stores, WebDriver and Auth. No third-party test libraries.
- **CI** (`.github/workflows/tests.yml`): `stack` job — `make stack-check` (frontend standard, offline); `go` job — `make fmt-check`, `go build ./...`, `make build` + `./bin/lens --version` (must name `HEAD`), `go vet`, `go test -race -count=1 ./...`, the Python → Go update-path test, the service runner and its users (`internal/runner`, `internal/submit`, `internal/auth`, `cmd/lens` and deploytest's new-layout cases, switching to `nobody`) and `internal/trust`'s root-only tests (files another uid owns) as root, `make govulncheck`; `lint` job — golangci-lint v2.14.0 (full gate); `shell` job — `make shellcheck-install` (the ShellCheck release pinned by version and sha256 in the Makefile, the same one the cloud hook installs) then `make shellcheck` and `make root-gate`; `deploy-build` job — a release folder made from the binary alone, as update.sh stages it (`make build` with Go 1.24 and stable, where `GOTOOLCHAIN=auto` must fetch the pin; `lens extract-deploy`; `lens internal release-seal`), whose binary must then run from `/`.
- **Classification smoke** (`.github/workflows/test-classification.yml`): three parallel jobs (test-urls, test-apps, test-ctv) run `./bin/lens run --scrape-mode direct --quiet` (plus `--ctv`) on 10 sample items each, on push/PR to main/master. They need the `OPENROUTER_API_KEY` secret and self-skip without it (Dependabot PRs); the build still runs.
- **CodeQL** (`codeql.yml`): Go and Actions, on PRs and weekly.
- **Flag drift** (`flag-drift.yml`): weekly (and on demand) `scripts/flag-sync.sh status` against flag `main`; reports upstream changes, never gates a PR.
- **No key needed**: nothing reads `OPENROUTER_API_KEY` at package load; tests that need it call `t.Setenv`.
- **CTV tests**: the two-step pipeline with fakes; platform detection, news routing, markdown stripping, research truncation (`internal/openrouter/ctv_test.go`, `internal/pipeline`).
- **Golden fixtures** (`testdata/` in `htmldom`, `detect`, `openrouter`, `tabular`, and inline expectations elsewhere) were recorded from the Python release — HTML trees, detection results, prompts and request bodies, spreadsheet parsing — and pin cross-release compatibility.
- **Filesystem isolation is by construction**: no package keeps a path global. The Lens home is an argument (`web.Options{Home}`, `jobs.NewManager(home)`) or `LENS_HOME`, and `lens run` resolves its relative defaults against the working directory, so tests build everything under `t.TempDir()` and pass it in, or use `t.Setenv("LENS_HOME", …)` / `t.Chdir(t.TempDir())`. A test therefore cannot write into a developer's gitignored `managed-files/`, `.env` or `config.json` — the failure mode that once let a Python test silently replace a real operator's job history. Keep new tests that way; never default to the repository's working directory. This is prevention, not detection: do not replace it with a check that inspects `managed-files/` afterwards (that reports damage instead of stopping it, and false-positives whenever a local dev server is running).
- **Claude Code cloud sessions**: `.claude/hooks/session-start.sh` (registered in `.claude/settings.json`, runs only when `CLAUDE_CODE_REMOTE=true`) downloads the modules, pre-builds, installs golangci-lint v2.14.0 into `$(go env GOPATH)/bin` and the pinned ShellCheck (`make shellcheck-install`) into `~/.local/bin` (both put first on `PATH`; a failed install fails the hook), so `make test`, `make lint`, `make shellcheck` and `make stack-check` work out of the box.
- **Rehearsal (`make rehearse`)**: the real install and update path end to end, on Linux with rootless Podman (`rehearse/rehearse.sh`, under a minute once the base image is cached). It builds two releases, the base (where the branch left `origin/main`, the commit before on `main`, or `REHEARSE_BASE`) and this tree as it stands (uncommitted edits included, as a commit object of its own that nothing references), signs them with a key made for the run, and serves them from a local fake release server; then runs two UBI 9 containers in turn, each with systemd, `--network=none` and rootless Podman inside. The **update** box installs the base with its `install.sh`, runs `lens doctor` (any warning but `os-support` and `chrome-image`, which this offline UBI box always gets, fails it) and a job, plants canaries, updates to this tree with `lens update` under `umask 0002` and `LENS_APP_DIR=/opt/lens/`, and on this tree's release checks the service's rootless podman through the runner, submits a job as an operator (`lens submit` through sudo) and reads the result back through the API (the fake OpenRouter answers it: the box resolves `openrouter.ai` to a local TLS server whose CA it trusts, so the shipped binary runs unchanged), replays the `lens submit` attacks (links to `/etc/shadow`, a spool redirected to `/etc`), refuses a pre-layout-2 release, a foreign signing key, a fork's workflow identity, a tampered binary, an automatic downgrade and an unpinned cosign, switches back from a release that fails `/health` (it must get as far as the health check), updates from this tree's release to a later one (so this tree's own `update.sh` stages and hands over), rolls back and updates forward, then checks that no canary ran, as root or as the service (canaries in `managed-files/`, `.local/` and `/var/lib/lens`, each leaving its own marker; only a control canary is run, by the rehearsal, so the check proves it sees the markers on `/tmp`'s tmpfs) and that `/etc/shadow` and the setuid-root set are unchanged. The **fresh** box installs this tree with its own `install.sh`, runs doctor and a job, plants the canaries, and re-runs its `bootstrap.sh` on the installed box. The one change from a published release: the rehearsal's copies of `scripts/cosign.lock` and `install.sh` pin the run's stand-in cosign (`rehearse/fakes`, which checks a real ed25519 signature, the identity and the issuer). It prints PASS or FAIL, exits non-zero on failure and removes its container and scratch folder either way (`REHEARSE_KEEP=1` keeps them; the log is `bin/rehearse.log`); the base image `localhost/lens-rehearse-base:<hash>` is cached, and building it (pulling UBI 9 when missing, then UBI's own dnf repositories) is the only step with network. **Run it before calling a change done** when it touches the install or update path: `install.sh`, `scripts/` (`lib/` included), `deploy/`, `cosign.lock`, `assets.go`'s deploy files, or the Go they run as root or as the service (`internal/opscli`, `release`, `trust`, `runner`, `submit`, `doctor`, `deployfiles`, `envline`, `apitoken`, `auth`'s access database, `cmd/lens`'s `internal` verbs), and for anything that changes how `lens serve` starts or runs a job; it is the factory's live check for this repo. What it cannot cover is printed as `SKIP` or left out: SELinux enforcing (policy and audit log are the host's, so `rehearse/selinux.sh` checks them on the host after the boxes: on an enforcing host whose audit log the user can read, or `REHEARSE_AUDIT_LOG` names, it fails on any AVC or USER_AVC denial for lens or podman since the run started, or any ausearch error; otherwise it says SKIP), `lens migrate-layout` from an old-layout box (needs a published pre-layout-2 release), Caddy and TLS, the deep-scrape Chrome image, real Sigstore verification and arm64. It is not part of `make ci`.
- **Deploy scripts**: `internal/deploytest` sources and runs `install.sh`, `scripts/*.sh` and `scripts/lib/*.sh` in a scratch tree with stub `dnf`/`systemctl`/`podman`/… on `PATH`, including a full `update.sh` run and an unmigrated (Python-era or Go-era) box's first update, which must stop at the layout check. `testdata/clone-release` is the last update script that used `/opt/lens-src` (on release folders), run up to this release by `TestOneUpdateFromACloneMakesTheBoxBinaryOnly`. `testdata/python-release` and `testdata/go-release` are verbatim copies of the update scripts an old-layout box runs (the Python release's, and v2026.12.22.2's, the last before `lens migrate-layout`), pinning that each re-execs into this release's refusal of the old layout. On the new layout `lens doctor`'s root half is checked after a fresh install, and one root-only test (`TestDeepScrapePodmanRunsAsTheServiceThroughTheRunner`) drives the real rootless podman through the runner, removing a planted Firecrawl leftover as the service; CI sets `LENS_TEST_REQUIRE_PODMAN=1`, so a missing or broken podman fails it there, and elsewhere only a host where podman, run directly as the service, does not work skips it.

## Deployment

Production target: **Fedora/RHEL 9+**

### Boxes are binary-only

A production box holds the signed binary (`releases/<tag>/bin/lens`, copied to `/usr/local/bin/lens`), the operator scripts it carries (the release folder's `scripts/`, copied to `/usr/local/lib/lens` by every switch, `lens_l2_install_lib`) and configuration and state. No `/opt/lens-src`, git, Go or Node; `--from-source` is refused. Don't add a step that fetches source, runs git or builds on a box: `TestDeployScriptsUseNoBuildTools` and the failing stubs in `assertNoBuildTools` fail on it. `lens doctor`'s `binary-only` check warns about leftovers. A box from before this needs one update (its old `update.sh` execs the staged one with `--repo`, which is accepted and never read); `TestOneUpdateFromACloneMakesTheBoxBinaryOnly` runs the real old scripts (`internal/deploytest/testdata/clone-release`, verbatim, never edited). After `lens rollback` to a release from before this, `sudo bash /usr/local/lib/lens/update.sh` goes forward again.

### Root and the service: rules R1 to R11 (F-127 redesign)

Every root code path on a box follows these. **T** is what passes the
root-trusted check (`internal/trust`: every component from `/` root's, closed
to group and others, no ACL, not FUSE or procfs). **S** is the service's: the
home's `managed-files/`, `data/`, `.local/`, `.config/`, `.cache/`, and
`/var/lib/lens`. `make root-gate` (`scripts/root-gate.sh`, part of `make ci`)
fails on the shell shapes that break them; review the rest by these rules.

- **R1 Root acts only on T.** Root executes, sources, reads as configuration, copies, chowns, chmods, writes or deletes only paths that pass `trust.Check` (scripts ask the verified binary: `lens internal check-trusted`), failing closed on any error. The one reader outside it is submit's opener, which reads the caller's own input as the caller (R11).
- **R2 Root never goes below an S name.** Root may `fstatat(AT_SYMLINK_NOFOLLOW)` a top-level S name, make a missing one empty (`mkdirat` + `fchown`, `lens internal service-dirs`), rename one whole into a root-only retired folder on the same filesystem, and start a process as the service (R6). The exceptions, each in one function: (a) migration's carry and (c) its FUSE detach, inside its stop and clear; (b) the purge of retired trees by descriptor after 14 days (`migrate.Purge`); (d) migration reading a legacy config file root itself wrote. No root command the docs print touches anything under an S name (backups run `tar` as `lens`).
- **R3 Nothing is converted in place.** No step makes a service-writable object root's: an old home is renamed aside whole and a new root tree built beside it. The unit has no `StateDirectory=` (or any `*Directory=`), which systemd would chown recursively as root.
- **R4 Releases come only from signed CI releases, into new folders.** A box has no source checkout, no git and no toolchain, and builds nothing. A release is a cosign-verified binary plus the `scripts/` and `deploy/` it writes itself (`lens extract-deploy`), sealed in `releases/.incoming-XXXXXX` and renamed to `releases/<id>`; nothing writes into an existing release. Every release must say it is layout 2.
- **R5 Root executes only trusted code:** `/usr/local/bin/lens`, a verified release's `bin/lens` and `scripts/*.sh`, the root-owned copy in `/usr/local/lib/lens`, `install.sh`, binaries root just verified and the scripts they carry, and system tools on a fixed `PATH`. Root runs no git.
- **R6 Root reaches S only as the service, through one runner** (`internal/runner`: the service's ids, a new session with no terminal, a fixed environment, piped and capped output, a timeout, allowlisted binaries). Never `runuser` or `sudo -u` with the operator's terminal.
- **R7 Bytes from the service, or carried from the old tree, are data.** Root parses them as dotenv or JSON, strips control characters before echoing, and never uses them as a path, command, owner or mode; path-valued settings are used only by service-side processes.
- **R8 Rollback switches releases.** `current` goes back to `previous` (a layout-2 release); there are no snapshots of a live tree, and nothing rsyncs into or out of `/opt/lens`.
- **R9 Root writes configuration atomically in T.** `.env`, `.env.shared` and `config.json` are written to an `O_EXCL` temp file, `fchown` root:lens, `fchmod` 0640, fsync, rename (`lens env set`, `lens env edit`, `lens config edit`); never a shell redirection or a chown.
- **R10 Doctor reports, in two halves.** Root's half checks only T and executes nothing from S; the service half runs through R6.
- **R11 Submit reads input as the caller, and never touches the spool as root.** The opener walks FILE as the caller by descriptor; the service half writes the spool entry.

- `scripts/bootstrap.sh` — Full installer, release folders only: step 0 downloads and verifies the keyless-signed release (`scripts/lib/release.sh`; `--tag` picks it, else the latest, never an automatic downgrade) into a root-only work folder and re-runs the copy of itself that the verified binary writes there (`LENS_BOOTSTRAP_WORK`; `install.sh` hands over the same way), which verifies the release again, installs system deps via dnf, creates the `lens` system user, seals the release into `releases/<tag>` (a fresh home is built in a root-only `/opt/.lens-new-XXXXXX` and renamed to `/opt/lens`), writes `/opt/lens/.env` with `lens env set` (root:lens 0640, by rename; a re-run reads back only the keys it writes, `LENS_ENV_KEYS` in `scripts/lib/deploy.sh`, never root's own `LENS_*` settings), sets up rootless podman as the service, switches to the release with `lens_l2_activate` (unit, `/usr/local/bin/lens` as a root-owned copy, scripts in `/usr/local/lib/lens`, motd, health check), prunes older releases and retired trees, and optionally sets up Caddy TLS. It also removes Cockpit when `cockpit-ws` is installed (`lens_cockpit_uninstall`; `LENS_KEEP_COCKPIT=1` keeps it). It makes SSH key-only with `/etc/ssh/sshd_config.d/01-no-password-login.conf` when at least one authorized key is installed (`lens_ssh_key_only`; `LENS_KEEP_SSH_PASSWORDS=1` skips it; never fatal). Given a public hostname, it names the box after it when the hostname is an unset cloud default (`scripts/lib/hostname.sh`; `LENS_SET_HOSTNAME=1` forces, `=0` skips; update never renames). Lens owns no password of its own — sign-in is either the legacy shared `elcano_auth` cookie or central Auth's one-use application handoff.
- `install.sh` — Public HTTPS entry point for a fresh box: downloads the latest signed release (or `--tag`), makes `scripts/lib/release.sh`'s checks itself (its cosign pins and signer are kept equal to `cosign.lock` and release.sh by `TestInstallScriptPinsWhatTheRepositoryPins`: bump them together) and runs the `bootstrap.sh` the verified binary carries; refuses a box that already has Lens.
- `scripts/update.sh` — Locked update, release folders only: refuses a box `lens migrate-layout` is part way through, then any home not on the new layout (an old-layout one, a Python-era one included, whose old `update.sh` fetches and re-execs this one, gets the migration procedure and exit 1 before anything is built, staged, stopped or written); by default resolves the latest published `vYYYY.MM.DD.N` release from GitHub's public Releases API (or `--tag vYYYY.MM.DD.N`; `GITHUB_TOKEN`/`GH_TOKEN` optional), refuses an automatic downgrade from the current release, downloads `lens-linux-${arch}` and verifies it, its signed `SHA256SUMS` and `release.json` in a root-only directory (`scripts/lib/release.sh`, with the `cosign.lock` beside the running script), refuses `--from-source`, applies bootstrap's Caddy global options (`admin off`, HTTP/1.1 + HTTP/2) to an existing `/etc/caddy/Caddyfile` (an edited copy, validated before it is renamed in, and a running Caddy restarted only when the file changed; an invalid edit, an unanswered `systemctl`, a Caddy that will not stay up or an interrupted update leaves or puts back the previous file and stops before anything else changes; `LENS_UPDATE_SKIP_CADDY=1` skips it), stages and seals `releases/<id>`, re-runs the staged release's `update.sh`, which switches to it (`lens_l2_activate`), then prunes older releases and purges retired trees older than 14 days (`lens internal purge-retired`).
- `scripts/lib/deploy.sh` — Shared helpers of the root scripts: deploy lock, `lens_install_cli`, the migration procedure and journal checks (`lens_migrate_procedure`, `lens_migration_pending`) and bootstrap's `lens_cockpit_uninstall` and `lens_ssh_key_only`. Its `LENS_BINARY_ONLY=1` line marks a release whose scripts need no source checkout; only such a release replaces `/usr/local/lib/lens`. Root's temp files come from `lens_mktemp`, in the root-only `/run/lens-deploy` (never the shared `/tmp`), and the deploy lock is `/run/lens-deploy/deploy.lock` there too; root's paths are spelled as Go's `filepath.Clean` spells them, as opscli and doctor do (`lens_clean_dir`: no trailing slash or `.`, so staging always lands beside the home); every root script and every root `lens` command starts from `umask 022`; and the scripts take the service account from `APP_USER`, else `LENS_APP_USER` (the name the operator CLI carries across sudo), else `lens`.
- `scripts/lib/dnscheck.sh` — Bootstrap's check, before Caddy asks Let's Encrypt for a certificate, that the hostname points at this box (`lens_dns_precheck`; warns only). It asks 1.1.1.1 over TCP with `dig -r` (bootstrap installs `bind-utils`), never the box's resolver, which answers from `/etc/hosts` where `lens_set_hostname` maps the name to 127.0.0.1; every A and AAAA record must be the box's public address (`api.ipify.org`, `api6.ipify.org`), and a failed or truncated lookup is reported as unchecked, not as "no record". Same contract as Explorer's `dnsPrecheck`.
- `internal/doctor` (`lens doctor`) — Read-only deployment checks with JSON/strict modes; depends only on the dotenv parser, config defaults and the embedded assets, never prints secret values.
- `scripts/host.sh` — DNF check/update and latest stable Fedora upgrade download (max two releases; no automatic reboot).
- `deploy/lens-layout2.service`: the one Lens unit, with no `StateDirectory=` (nor any other `*Directory=` systemd would chown as root), installed as `/usr/local/lib/systemd/system/lens.service` on the new layout: `/opt/lens` root-trusted with release folders (`scripts/lib/layout2.sh`: sealed `releases/<id>/`, `current` and `previous` links swapped by rename, `bin -> current/bin`); `TestLayout2UnitHasNoStateDirectory` pins that (the old `deploy/lens.service` is gone). A release must say it is layout 2 (`"layout": 2` in its signed `release.json`, which `release.yml` writes only when the published commit's own `deploy/layout` says 2, read from git objects by `scripts/release-layout.sh`). Fresh installs and boxes moved by `lens migrate-layout` (`internal/migrate`) are on this layout; on any other box `update.sh` and `bootstrap.sh` stop before any step and print the migration procedure (`lens_migrate_procedure` in `scripts/lib/deploy.sh`, kept equal to `migrate.Procedure` by `TestMigrateProcedureMatchesTheGoText`), and doctor's `layout` check fails. There is no old-layout path after that refusal (F-127 redesign PR 6 removed it). `update.sh` (run from the current release, or as `/usr/local/lib/lens/update.sh`) stages a new release folder and re-runs the staged copy, which switches to it; `scripts/rollback.sh` (`lens rollback`) switches to `previous`; every switch (update, bootstrap, rollback) is `lens_l2_activate` in `scripts/lib/layout2.sh`, the one place the order lives: preflight (the target verifies, lens.service is not masked, no shadowing unit) before the service stops, the access database step only once systemd answers that the service is inactive, failed or not loaded (an error, such as systemctl unable to reach systemd, stops the switch), then switch, start and health check, and on failure a switch back to the release that was current, verified first, with `previous` kept and older releases pruned only after a healthy start; a bootstrap re-run switches back to the old release when the new one fails its health check; podman steps run after staging, as the service (`lens internal podman`), and so does removing what the retired Firecrawl stack left in the service's podman storage (`lens internal firecrawl`, which runs `firecrawl-service` through the runner; migration's step 10 runs it too, and doctor's service half reports leftovers as `firecrawl-leftovers`); `.env` is written only through `lens env set` (root:lens 0640, by rename) and the access-database step runs as the service (`lens internal migrate-access-db`). bash decides the layout before a binary exists (`lens_layout2_home`, following root-owned symlinks as `internal/trust` does); a root-owned home with a release installed on a path that is not root-trusted, without release folders, or with release folders but no current release (`current` missing, dangling, or not spelled `releases/<id>`), or a root-owned home (followed through symlinks) that holds files but no release at all (an empty one or one with only `lost+found` is refused by update and replaced by a fresh bootstrap), stops the deploy before anything is changed, and the CLI's root commands refuse there too (`opscli.BrokenLayout`, which follows the same rules: `current` must read exactly `releases/<id>`). Every other installed box is refused, as above, until it is migrated.
- The unit runs `/opt/lens/bin/lens serve --addr 127.0.0.1:8808` with `WorkingDirectory=/opt/lens`; hardened with `ProtectSystem=full`, `ProtectKernelModules`, `LockPersonality` and a restricted address-family set. `NoNewPrivileges`, `ProtectControlGroups`, `ProtectKernelTunables`, `PrivateTmp` and `ProtectHome` are deliberately **absent** — each one breaks rootless podman (see the comments in the unit).
- `deploy/lens.caddy` — Caddy reverse proxy config with security headers; `{{HOSTNAME}}` placeholder substituted by bootstrap
- `deploy/nginx-lens.conf` — Nginx alternative reverse proxy config
- `/usr/local/bin/lens` — the operator CLI is the binary itself (a root-owned copy, never a link into the service-owned `/opt/lens`; `internal/opscli`): `start|stop|restart|status|logs|update|rebuild|doctor|host|env|tls`, plus `access`, `token` and `submit`. Root-only verbs re-run themselves under sudo; service-user verbs (`token`, `access`, `submit`) re-run as root and go through the runner on the new layout, and anywhere else run only as the service account itself (never `runuser` or `sudo -u` from root).

## CLI Flags Reference (`lens run`)

| Flag | Description |
|---|---|
| `--quiet` | Suppress per-item output |
| `--verbose` | Show size, retries, cache status |
| `--jsonl PATH` | Write per-item JSONL log |
| `--scrape-mode auto\|direct\|deep` | Auto ladder (direct → deep → research), HTTP-only, or headless-Chrome deep scrape |
| `--llm-model MODEL` | Override the classification model (OpenRouter ID) for this run |
| `--deep-retry on\|off` | Enable/disable the deep (headless Chrome) retry pass for this run |
| `--research-fallback on\|off` | Enable/disable the research fallback pass for this run |
| `--research-model MODEL` | Override the research-fallback model (needs built-in web search) |
| `--custom-categories JSON_FILE` | Add custom categories |
| `--decision-model MODEL` | Override the custom-category decision model |
| `--deep-scrape` | Shortcut for `--scrape-mode deep` |
| `--ctv` | Run CTV workflow |
| `--allow-redirects` | Follow HTTP redirects |
| `--input-csv PATH` | Custom input file (CSV or xlsx) |
| `--output-csv PATH` | Custom output CSV |
| `--progress-file PATH` | Custom progress JSON path |
| `--log-file PATH` | Custom log file path |
