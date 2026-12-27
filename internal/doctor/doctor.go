// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

// Package doctor implements `lens doctor`: read-only, bounded deployment
// diagnostics for a Lens box.
//
// Ground rules, carried over from scripts/doctor.py:
//
//   - Read-only. Doctor never installs, restarts, pulls or fetches anything;
//     every remedy is printed for the operator to run.
//   - Bounded. Every external command runs under a timeout, and a timeout
//     counts as a failure rather than hanging a monitoring job.
//   - No pipeline imports. A broken release must still be diagnosable, so
//     doctor depends only on the dotenv parser, config defaults and the
//     embedded asset set.
//   - No secret values. .env is parsed (never sourced as shell), and only key
//     names and booleans leave this package.
//
// Doctor has two halves (F-127 redesign, R10). Root and the lens service
// account do not share a tree: root's set T is every path root alone can
// change (internal/trust), and the service's set S is managed-files/,
// podman's .local/, .config/ and .cache/, data/ and /var/lib/lens.
//
//   - The root half (Diagnose) checks the host and T only: it executes
//     nothing the service can change, never runs git, and on a box whose
//     Lens home is not root-trusted (the old layout, where the service owns
//     the whole home) it does not open, run or name anything in the home.
//   - The service half (ServiceMain, `lens internal doctor-service`) checks
//     S as the service, started through the runner (internal/runner, R6),
//     so the kernel applies the service's own rights. It never follows a
//     symlink or opens a FIFO in S; it reports them. What it prints is data
//     (R7): root accepts only the check names and statuses it expects and
//     strips every control character before echoing a detail.
//
// No remedy is a root command on a path in S, and no remedy names a path in
// S at all: they name S files relative to the Lens home. On the old layout
// no check names a path under the Lens home or the old source checkout; on
// the new one binary-only names a checkout left over, which is root's.
//
// Every host dependency (command runner, PATH lookup, euid, account lookup,
// stat, the trust check, the service half, filesystem root for fixed host
// paths) is injectable through Host so the checks are testable without
// root, systemd or podman.
package doctor

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	lens "github.com/ElcanoTek/lens"
	"github.com/ElcanoTek/lens/internal/dotenv"
)

// Check statuses as they appear in the text and JSON reports.
const (
	StatusOK   = "ok"
	StatusWarn = "warn"
	StatusFail = "fail"
)

// defaultCommandTimeout bounds every external command unless a check needs
// longer (podman info starts the service user's pause process).
const defaultCommandTimeout = 15 * time.Second

// Check is one diagnostic result. Detail is the success detail for an ok
// check and the remedy otherwise, exactly like the Python report.
type Check struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail"`
}

// Options says which install to diagnose.
type Options struct {
	App       string // the Lens home, /opt/lens
	User      string // the service account, lens
	PublicURL string // optional https:// origin to probe /health on
	// Image overrides the Chrome image the service half probes for
	// (LENS_DEEP_SCRAPE_IMAGE in the operator's environment).
	Image string
}

// Diagnose runs every check and returns them in report order. It is the
// root half; the service half's checks are merged in where they belong.
func Diagnose(ctx context.Context, opts Options, h Host) []Check {
	h = h.withDefaults()
	d := &diagnosis{ctx: ctx, opts: opts, h: h}
	d.newLayout = h.Trusted(opts.App) == nil
	mainPID := d.mainPID()
	d.svc = d.serviceHalf(mainPID)

	d.tools()
	d.layout()
	d.binaryOnly()
	if d.newLayout {
		d.binary()
	} else {
		d.fromService("binary")
	}
	d.assets()
	d.fromService("python-venv")
	if d.newLayout {
		d.rootConfigFile("env-permissions", ".env", true)
	} else {
		d.fromService("env-permissions")
	}
	d.fromService("env-readable", "configuration")
	if d.newLayout {
		d.rootConfigFile("config-permissions", "config.json", false)
	}
	d.fromService("config-readable")
	d.serviceAccount()
	d.fromService("access-db", "token-db")
	d.service(mainPID)
	d.fromService("disk")
	d.osSupport()
	d.fromService("podman")
	d.podmanPrerequisites()
	d.rootImages()
	d.fromService("chrome-image")
	d.firecrawl()
	d.fromService("firecrawl-leftovers")
	d.sshd()
	d.cockpit()
	d.caddy()
	d.publicTLS()
	d.fromService("managed-files", "jobs")
	d.serviceHalfStatus()
	return d.checks
}

type diagnosis struct {
	ctx       context.Context
	opts      Options
	h         Host
	newLayout bool
	svc       serviceResult
	checks    []Check
}

// add records a check: detail when good, remedy otherwise; a bad check is a
// failure unless warning is set.
func (d *diagnosis) add(name string, good bool, detail, remedy string, warning bool) {
	c := Check{Name: name, Status: StatusOK, Detail: detail}
	if !good {
		c.Detail = remedy
		c.Status = StatusFail
		if warning {
			c.Status = StatusWarn
		}
	}
	d.checks = append(d.checks, c)
}

func (d *diagnosis) run(name string, args ...string) (int, string) {
	return d.h.Run(d.ctx, RunOptions{Timeout: defaultCommandTimeout}, name, args...)
}

func (d *diagnosis) app(parts ...string) string {
	return filepath.Join(append([]string{d.opts.App}, parts...)...)
}

// whenMigrated names cmd, a root command, as a remedy that works on this
// box. lens update, rebuild, host, env edit and bootstrap act only on the
// release-folder layout and refuse an old-layout home (printing the
// migration procedure), so there the remedy says to migrate first.
func whenMigrated(newLayout bool, cmd string) string {
	if newLayout {
		return cmd
	}
	return cmd + " (after migrating the box: lens migrate-layout --help; the old layout refuses it)"
}

func (d *diagnosis) tools() {
	// Updates download signed binaries and verify them with cosign: no git,
	// rsync, Go or make (binaryOnly reports any toolchain left on the box).
	for _, name := range []string{"curl", "dnf", "systemctl"} {
		d.add(name, d.h.LookPath(name), "installed", "Run "+whenMigrated(d.newLayout, "bootstrap")+" to install "+name, false)
	}
}

// oldCheckout and oldBuildCache are what releases before Lens was
// binary-only kept on a box: the source checkout root fetched and built in,
// and root's Go caches for those builds. Nothing reads either now.
const (
	oldCheckout   = "/opt/lens-src"
	oldBuildCache = "/var/cache/lens-build"
)

// toolchainFiles are where a Go or Node toolchain sits when it is not on
// root's PATH: sudo's secure_path often leaves out /usr/local.
var toolchainFiles = [][2]string{
	{"go", "/usr/bin/go"}, {"go", "/usr/local/go/bin/go"}, {"go", "/usr/local/bin/go"},
	{"node", "/usr/bin/node"}, {"node", "/usr/local/bin/node"},
}

// binaryOnly checks the box holds signed releases and nothing to build one
// with: no source checkout, no build cache, no Go or Node. A leftover does
// not stop Lens, so it is a warning, with the command that removes it. Only
// asked on the release-folder layout: on the old one the checkout is still
// what updates it, doctor names no path of it, and migration retires it.
func (d *diagnosis) binaryOnly() {
	if !d.newLayout {
		return
	}
	var found, remedies []string
	for _, p := range []struct{ what, path string }{{"the old source checkout", oldCheckout}, {"the old build cache", oldBuildCache}} {
		if _, err := d.h.Lstat(d.h.path(p.path)); !errors.Is(err, fs.ErrNotExist) {
			found = append(found, p.what+" "+p.path)
			remedies = append(remedies, "sudo rm -rf "+p.path)
		}
	}
	tools := map[string]bool{}
	for _, name := range []string{"go", "node", "npm"} {
		tools[name] = d.h.LookPath(name)
	}
	unpacked := false
	for _, f := range toolchainFiles {
		if _, err := d.h.Stat(d.h.path(f[1])); err == nil {
			tools[f[0]] = true
			unpacked = unpacked || f[1] == "/usr/local/go/bin/go"
		}
	}
	var names []string
	for _, name := range []string{"go", "node", "npm"} {
		if tools[name] {
			names = append(names, name)
		}
	}
	if len(names) > 0 {
		found = append(found, "a build toolchain ("+strings.Join(names, ", ")+")")
		remedies = append(remedies, "sudo dnf remove golang nodejs npm")
	}
	if unpacked {
		remedies = append(remedies, "sudo rm -rf /usr/local/go")
	}
	d.add("binary-only", len(found) == 0, "no source checkout, Go or Node on this box; it runs signed releases only",
		"Lens installs signed releases only and no longer uses "+strings.Join(found, " or ")+"; remove with: "+strings.Join(remedies, " && "), true)
}

// layout says which side of the F-127 redesign the box is on. On the old
// layout the service account owns the whole Lens home, so root checks none
// of it: the service half does, as the service. Releases install only on the
// new layout, so an old box fails here until it is migrated, out of band.
func (d *diagnosis) layout() {
	d.add("layout", d.newLayout, "the Lens home is root's (new layout)",
		"old layout: the Lens home belongs to the service account, so doctor checks it only as "+d.opts.User+
			" and root runs nothing from it; updates refuse it until it is moved once, out of band, with the verified "+
			"binary of a new release: lens migrate-layout --tag <tag> (docs/DEPLOYMENT.md, \"Migrating a box to the new layout\")", false)
}

// readRootFile reads a file in T: only when the trust check passes, without
// following a symlink or blocking on a FIFO. Anything else reads as missing.
func (d *diagnosis) readRootFile(path string, limit int64) (string, bool) {
	if d.h.Trusted(path) != nil {
		return "", false
	}
	raw, err := readRegular(path, limit)
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(raw)), true
}

// rootStorage is root's own Podman storage. Lens runs Podman only as the
// service, whose storage is elsewhere, so images here are leftovers.
const rootStorage = "/var/lib/containers/storage"

// rootImages warns about images in root's Podman storage that no container
// of root's uses. It reads the storage's own lists and never runs podman,
// which writes to its storage even to list images. Without images, without
// that storage, or when it cannot be read, it says nothing.
func (d *diagnosis) rootImages() {
	const limit = 16 << 20
	raw, ok := d.readRootFile(d.h.path(rootStorage+"/overlay-images/images.json"), limit)
	if !ok {
		return
	}
	var images []struct {
		ID string `json:"id"`
	}
	if json.Unmarshal([]byte(raw), &images) != nil {
		return
	}
	used := map[string]bool{}
	for _, name := range []string{"containers.json", "volatile-containers.json"} {
		var containers []struct {
			Image string `json:"image"`
		}
		if raw, ok := d.readRootFile(d.h.path(rootStorage+"/overlay-containers/"+name), limit); ok {
			_ = json.Unmarshal([]byte(raw), &containers) // unreadable: none known
		}
		for _, c := range containers {
			used[c.Image] = true
		}
	}
	unused := 0
	for _, i := range images {
		if !used[i.ID] {
			unused++
		}
	}
	if unused > 0 {
		d.add("root-podman-images", false, "", fmt.Sprintf("root's own Podman storage (/var/lib/containers) holds %d unused image(s); Lens runs Podman as %s and never uses them. "+
			"Free the space with: sudo podman system prune -a -f (it also removes root's stopped containers)", unused, d.opts.User), true)
	}
}

// binary replaces the Python release's interpreter + `uv pip check` checks:
// the release is the binary, so it must exist, run, and identify itself as
// the revision update.sh stamped into .deployed-revision. Root runs it only
// on the new layout, where it is root's (R5); on the old layout the service
// half runs it as the service.
func (d *diagnosis) binary() {
	bin := d.app("bin", "lens")
	if err := d.h.Trusted(bin); err != nil {
		d.add("binary", false, "", "Run lens rebuild; bin/lens is not a binary only root can change ("+err.Error()+")", false)
		return
	}
	deployed, _ := d.readRootFile(d.app(".deployed-revision"), 4096)
	d.checks = append(d.checks, binaryCheck(d.ctx, d.h, bin, deployed, true))
}

// binaryCheck runs bin --version and compares it with the deployed
// revision. Both halves use it, each on a binary it may run.
func binaryCheck(ctx context.Context, h Host, bin, deployed string, newLayout bool) Check {
	rebuild := "Run " + whenMigrated(newLayout, "lens rebuild")
	fi, err := h.Stat(bin)
	if err != nil || fi.IsDir || fi.Mode&0o111 == 0 {
		return Check{"binary", StatusFail, rebuild + "; bin/lens is missing or not executable"}
	}
	code, out := h.Run(ctx, RunOptions{Timeout: defaultCommandTimeout, Dir: filepath.Dir(filepath.Dir(bin))}, bin, "--version")
	if code == 0 && deployed != "" && strings.Contains(out, deployed) {
		return Check{"binary", StatusOK, firstLine(out)}
	}
	remedy := rebuild + "; bin/lens does not run"
	if code == 0 {
		remedy = fmt.Sprintf("%s; bin/lens reports %q but .deployed-revision is %q", rebuild,
			firstLine(out), short(deployed))
	}
	return Check{"binary", StatusFail, remedy}
}

// assets proves this binary carries the dashboard it serves. A build from a
// tree with a missing static/ or templates/ compiles fine and only fails when
// a page renders, so look before an operator does.
func (d *diagnosis) assets() {
	var missing []string
	for _, p := range []string{"templates/index.html", "templates/signed_out.html"} {
		if _, err := fs.Stat(lens.Templates, p); err != nil {
			missing = append(missing, p)
		}
	}
	for _, p := range []string{"static/main.js", "static/styles.css"} {
		if _, err := fs.Stat(lens.Static, p); err != nil {
			missing = append(missing, p)
		}
	}
	if len(lens.ContentTaxonomy) == 0 {
		missing = append(missing, "content_taxonomy.tsv")
	}
	if len(lens.IANATLDs) == 0 {
		missing = append(missing, "iana_tlds.txt")
	}
	d.add("assets", len(missing) == 0, "embedded dashboard assets present",
		"This lens binary lacks embedded assets ("+strings.Join(missing, ", ")+"); run "+whenMigrated(d.newLayout, "lens rebuild"), false)
}

// envReport is what doctor learns from .env: key names and booleans only.
type envReport struct {
	Missing   []string
	KeyOK     bool
	ModeOK    bool
	SessionOK bool
	Central   bool
	AccessDB  string
	TokenDB   string
}

// inspectEnv parses path without executing it and reports only key names and
// booleans; values never leave this function except the two database paths,
// which are locations, not secrets.
func inspectEnv(path string) (*envReport, error) {
	raw, err := readRegular(path, maxConfigBytes)
	if err != nil {
		return nil, err
	}
	return inspectEnvBytes(raw)
}

func inspectEnvBytes(raw []byte) (*envReport, error) {
	pairs, err := dotenv.Values(strings.NewReader(string(raw)), false)
	if err != nil {
		return nil, err
	}
	v := map[string]string{}
	for _, p := range pairs {
		if p.Value != nil {
			v[p.Key] = *p.Value
		}
	}
	mode, set := v["LENS_AUTH_MODE"]
	if !set {
		mode = "elcano"
	}
	// The service normalises the mode the same way (auth_provider.py), so a
	// "Central" that works must not be reported as invalid.
	mode = strings.ToLower(strings.TrimSpace(mode))
	required := []string{"OPENROUTER_API_KEY", "AUTH_SIGNING_PUBKEY"}
	if mode == "central" {
		required = append(required, "AUTH_ISSUER_URL", "LENS_PUBLIC_URL", "AUTH_CLIENT_ID",
			"AUTH_CLIENT_SECRET", "LENS_SESSION_SECRET")
	}
	r := &envReport{Missing: []string{}}
	for _, k := range required {
		if v[k] == "" {
			r.Missing = append(r.Missing, k)
		}
	}
	key, err := base64.StdEncoding.Strict().DecodeString(v["AUTH_SIGNING_PUBKEY"])
	r.KeyOK = err == nil && len(key) == 32
	r.ModeOK = mode == "elcano" || mode == "central"
	r.Central = mode == "central"
	r.SessionOK = mode != "central" || len(v["LENS_SESSION_SECRET"]) >= 32
	r.AccessDB = v["LENS_ACCESS_DB"]
	r.TokenDB = v["LENS_API_TOKEN_DB"]
	return r, nil
}

// rootConfigFile checks one of root's configuration files on the new
// layout (R9): a regular file in T, owned by root, group the service's
// primary group, mode 0640, so the service reads it and nobody else does.
// The service half checks that the service can in fact read it.
func (d *diagnosis) rootConfigFile(check, name string, required bool) {
	path := d.app(name)
	remake := "sudo lens env edit rewrites it root:" + d.opts.User + " 0640"
	if name != ".env" {
		remake = "write a fresh one as root, owned root:" + d.opts.User + ", mode 0640"
	}
	fi, err := d.h.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) && !required {
		d.add(check, true, name+" not present (defaults)", "", false)
		return
	}
	if err != nil {
		d.add(check, false, "", name+" is missing or unreadable; "+remake, false)
		return
	}
	if err := d.h.Trusted(path); err != nil || fi.IsDir || fi.Mode&fs.ModeType != 0 || fi.UID != 0 {
		d.add(check, false, "", name+" is not a regular file only root can change; root never takes over a file "+
			"another account made: move it aside (sudo mv "+path+" "+path+".untrusted), then "+remake, false)
		return
	}
	acct, aerr := d.h.LookupUser(d.opts.User)
	d.add(check, aerr == nil && fi.GID == acct.GID && fi.Mode.Perm() == 0o640,
		"root:"+d.opts.User+" 0640",
		fmt.Sprintf("%s must be root:%s 0640 (it is gid %d, mode %04o); %s", name, d.opts.User, fi.GID, fi.Mode.Perm(), remake), false)
}

func (d *diagnosis) serviceAccount() {
	if _, err := d.h.LookupUser(d.opts.User); err != nil {
		d.add("service-account", false, "", "Lens service account "+d.opts.User+" missing; rerun "+whenMigrated(d.newLayout, "bootstrap"), false)
	}
}

// mainPID is lens.service's main process, or 0.
func (d *diagnosis) mainPID() int {
	code, pid := d.run("systemctl", "show", "--property=MainPID", "--value", "lens.service")
	if n, err := strconv.Atoi(pid); code == 0 && err == nil && n > 0 {
		return n
	}
	return 0
}

func (d *diagnosis) service(mainPID int) {
	code, _ := d.run("systemctl", "is-active", "--quiet", "lens.service")
	d.add("service", code == 0, "lens.service active", "Inspect lens logs; then lens restart", false)
	code, status := d.run("curl", "-sS", "--connect-timeout", "2", "--max-time", "5",
		"-o", "/dev/null", "-w", "%{http_code}", "http://127.0.0.1:8808/health")
	// Only 200: a 302 to a login page is a live proxy, not a ready Lens.
	d.add("readiness", code == 0 && status == "200", "/health returns 200", "Readiness failed; inspect lens logs", false)
	if mainPID == 0 {
		return
	}
	if !d.newLayout {
		d.fromService("running-binary")
		return
	}
	bin := d.app("bin", "lens")
	if err := d.h.Trusted(bin); err != nil {
		// Never stat a bin/lens another account can change: a link to the
		// running process would pass, and one into a hung mount would
		// block root.
		d.add("running-binary", false, "", "Cannot compare the running process with bin/lens: it is not a binary only root can change ("+
			err.Error()+"); run lens rebuild", false)
		return
	}
	d.checks = append(d.checks, runningBinaryCheck(d.h, mainPID, bin))
}

// runningBinaryCheck compares the service's running process with bin.
func runningBinaryCheck(h Host, pid int, bin string) Check {
	if h.SameFile(h.path("/proc/"+strconv.Itoa(pid)+"/exe"), bin) {
		return Check{"running-binary", StatusOK, "running process is the installed bin/lens"}
	}
	return Check{"running-binary", StatusFail,
		"Run lens restart; the running process is not the installed bin/lens (stale after an update, or still the Python release)"}
}

func (d *diagnosis) osSupport() {
	release, err := readOSRelease(d.h.path("/etc/os-release"), d.h.path("/usr/lib/os-release"))
	if err != nil {
		d.add("os-support", false, "", "Cannot read OS lifecycle metadata", true)
		return
	}
	end := release["SUPPORT_END"]
	if end == "" {
		d.add("os-support", false, "", "OS does not publish SUPPORT_END; verify vendor lifecycle", true)
		return
	}
	date, err := time.Parse("2006-01-02", end)
	if err != nil {
		d.add("os-support", false, "", "Cannot read OS lifecycle metadata", true)
		return
	}
	now := d.h.Now()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	days := int(date.Sub(today).Hours() / 24)
	d.add("os-support", days >= 30, "support ends "+end, "OS support ends "+end+"; plan "+whenMigrated(d.newLayout, "lens host upgrade"), true)
}

// podmanPrerequisites checks what update.sh heals for rootless Podman, in
// root's own system files: subordinate id ranges (image unpack fails with
// "insufficient UIDs or GIDs" without them) and lingering (keeps
// /run/user/<uid>, podman's runtime root, alive for the service). The
// service half probes Podman itself.
func (d *diagnosis) podmanPrerequisites() {
	if !d.h.LookPath("podman") {
		return
	}
	var missing []string
	for _, f := range []string{"/etc/subuid", "/etc/subgid"} {
		if !hasUserEntry(d.h.path(f), d.opts.User) {
			missing = append(missing, f)
		}
	}
	if _, err := d.h.Stat(d.h.path("/var/lib/systemd/linger/" + d.opts.User)); err != nil {
		missing = append(missing, "lingering")
	}
	d.add("podman-rootless", len(missing) == 0, "subuid/subgid ranges and lingering configured",
		"Rootless Podman prerequisites missing ("+strings.Join(missing, ", ")+"); "+whenMigrated(d.newLayout, "lens update")+" adds them", true)
}

func (d *diagnosis) firecrawl() {
	code, load := d.run("systemctl", "show", "--property=LoadState", "--value", "firecrawl.service")
	if code == 0 && load == "loaded" {
		// An old-layout box's update stops before any step; migration
		// retires the stack there.
		by := "lens update"
		if !d.newLayout {
			by = "lens migrate-layout (see lens update)"
		}
		d.add("firecrawl", false, "", "Firecrawl was removed from Lens; "+by+" retires the old stack", true)
	}
}

func (d *diagnosis) sshd() {
	if !d.h.LookPath("sshd") || d.h.Geteuid() != 0 {
		return
	}
	code, effective := d.run("sshd", "-T")
	if code != 0 {
		return
	}
	accepts := false
	for _, line := range strings.Split(effective, "\n") {
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "passwordauthentication yes", "permitrootlogin yes":
			accepts = true
		}
	}
	d.add("sshd-passwords", !accepts, "key-only",
		"sshd accepts passwords — see production-support README, Access: SSH keys", true)
}

// cockpit flags the root-capable web console the Vultr image ships on :9090;
// bootstrap removes it, so one that is back was reinstalled by hand.
func (d *diagnosis) cockpit() {
	if !d.h.LookPath("rpm") {
		return
	}
	code, _ := d.run("rpm", "-q", "cockpit-ws")
	d.add("cockpit", code != 0, "not installed",
		"Cockpit's web console (:9090) is installed; remove it: dnf -y remove 'cockpit*'", true)
}

func (d *diagnosis) caddy() {
	if !d.h.LookPath("caddy") {
		return
	}
	code, _ := d.run("systemctl", "is-active", "--quiet", "caddy.service")
	d.add("caddy", code == 0, "caddy.service active", "Caddy is installed but not running; lens tls restart, then journalctl -u caddy", true)
	d.caddyGlobalOptions()
}

// caddyRemedy is how to apply bootstrap's Caddy global options now: run
// bootstrap's helper from the current release and restart Caddy (with the
// admin API off there is no `caddy reload`). Root sources the helper only
// from a release only root can change (R5), so on a box without one (the
// old layout, where the checkout and the home are the service's) the remedy
// is the update that applies the same options, and no command at all.
//
// The helper exits 3 when the global block has a hand-written `servers`
// option without `protocols` (it leaves that alone but still writes
// `admin off`), so the command carries on to the restart on 3 as well.
func (d *diagnosis) caddyRemedy() string {
	helper := d.app("current", "scripts", "lib", "caddy-site.sh")
	if !d.newLayout || d.h.Trusted(helper) != nil {
		return "run " + whenMigrated(d.newLayout, "lens update") + ", which applies bootstrap's global options and restarts Caddy"
	}
	return "run: bash -c '. " + helper +
		" && { lens_caddy_ensure_global /etc/caddy/Caddyfile || [ $? = 3 ]; }' && caddy validate --adapter caddyfile --config /etc/caddy/Caddyfile && lens tls restart"
}

// caddyGlobalOptions checks the two options bootstrap writes into the
// global block of /etc/caddy/Caddyfile, and `lens update` adds on its next
// run, so a box bootstrapped before either existed lacks it until it is
// updated or an operator runs the remedy (caddyRemedy):
//
//   - caddy-http3: HTTP/3 on means Caddy advertises it (Alt-Svc h3) on UDP
//     443, which bootstrap's firewall (the https service: TCP 443) never
//     opens, so browsers try QUIC, time out and fall back on each fresh visit.
//   - caddy-admin: Caddy's admin API listens on localhost:2019 unless turned
//     off, with no authentication; it returns and replaces the whole config
//     for anything on the box that can be made to send it a request. The
//     Caddyfile saying `admin off` is not enough: the Caddy that is running
//     read its config before the edit until it is restarted, so the check
//     also asks whether anything still answers on localhost:2019.
func (d *diagnosis) caddyGlobalOptions() {
	raw, err := os.ReadFile(d.h.path("/etc/caddy/Caddyfile"))
	if err != nil {
		return
	}
	remedy := d.caddyRemedy()
	protocols, ok := caddyGlobalOption(string(raw), "protocols")
	good := ok && !strings.Contains(" "+protocols+" ", " h3 ")
	d.add("caddy-http3", good, "HTTP/3 off (protocols "+protocols+")",
		"Caddy advertises HTTP/3 but the firewall opens only TCP 443; "+remedy+
			" (a hand-written `servers` block in the global options needs `protocols h1 h2` added by hand)", true)
	admin, ok := caddyGlobalOption(string(raw), "admin")
	if !ok || admin != "off" {
		d.add("caddy-admin", false, "",
			"Caddy's admin API is on; it needs `admin off` in the global block (bootstrap's helper adds it unless an admin option is already there): "+remedy, true)
		return
	}
	live := false
	if d.h.LookPath("curl") {
		// Exit 0 is any HTTP answer at all; 7 is nothing listening.
		code, _ := d.run("curl", "-s", "-o", "/dev/null", "--connect-timeout", "2", "--max-time", "3", "http://localhost:2019/")
		live = code == 0
	}
	d.add("caddy-admin", !live, "admin API off",
		"/etc/caddy/Caddyfile has `admin off` but Caddy still answers on localhost:2019: the running Caddy predates the edit; run: lens tls restart", true)
}

// caddyGlobalOption returns the arguments of the first option called name
// inside the Caddyfile's global options block (the bare `{` that must open
// the file), and whether there was one.
func caddyGlobalOption(caddyfile, name string) (string, bool) {
	depth, started := 0, false
	for _, line := range strings.Split(caddyfile, "\n") {
		s := strings.TrimSpace(line)
		if i := strings.Index(s, "#"); i == 0 || (i > 0 && (s[i-1] == ' ' || s[i-1] == '\t')) {
			s = strings.TrimSpace(s[:i])
		}
		if s == "" {
			continue
		}
		if !started {
			if s != "{" {
				return "", false
			}
			started = true
		} else if f := strings.Fields(s); f[0] == name {
			return strings.Join(f[1:], " "), true
		}
		depth += strings.Count(s, "{") - strings.Count(s, "}")
		if depth == 0 {
			return "", false
		}
	}
	return "", false
}

func (d *diagnosis) publicTLS() {
	if d.opts.PublicURL == "" {
		return
	}
	code, status := d.run("curl", "-fsS", "--connect-timeout", "3", "--max-time", "10",
		"-o", "/dev/null", "-w", "%{http_code}", strings.TrimRight(d.opts.PublicURL, "/")+"/health")
	d.add("public-tls", code == 0 && status == "200", "HTTPS readiness and certificate valid", "Check DNS, Caddy and public TLS", false)
}

// Main is `lens doctor`. It returns 1 when any check fails (or warns, with
// --strict), 2 on a usage error.
func Main(args []string) int {
	return run(context.Background(), args, os.Stdout, os.Stderr, os.Getenv, DefaultHost(), Diagnose)
}

// run is Main with every dependency injected; diagnose is Diagnose outside
// tests.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string, h Host,
	diagnose func(context.Context, Options, Host) []Check) int {
	fset := flag.NewFlagSet("lens doctor", flag.ContinueOnError)
	fset.SetOutput(stderr)
	asJSON := fset.Bool("json", false, "machine-readable checks")
	fset.Bool("check", false, "read-only (the default)")
	strict := fset.Bool("strict", false, "warnings also exit 1")
	publicURL := fset.String("public-url", "", "also check HTTPS /health")
	fset.Usage = func() {
		fmt.Fprintln(stderr, "usage: lens doctor [--json] [--check] [--strict] [--public-url https://HOST]")
		fmt.Fprintln(stderr, "Read-only, bounded deployment diagnostics; never prints secret values.")
		fset.PrintDefaults()
	}
	if err := fset.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fset.NArg() > 0 {
		fmt.Fprintf(stderr, "lens doctor: unexpected argument %q\n", fset.Arg(0))
		return 2
	}
	if *publicURL != "" && !strings.HasPrefix(*publicURL, "https://") {
		fmt.Fprintln(stderr, "lens doctor: --public-url must use https://")
		return 2
	}
	opts := Options{
		// Cleaned as opscli and the deploy scripts do.
		App:       filepath.Clean(firstNonEmpty(getenv("LENS_APP_DIR"), "/opt/lens")),
		User:      firstNonEmpty(getenv("APP_USER"), getenv("LENS_APP_USER"), "lens"),
		PublicURL: *publicURL,
		Image:     strings.TrimSpace(getenv("LENS_DEEP_SCRAPE_IMAGE")),
	}
	checks := diagnose(ctx, opts, h)
	failed := false
	for _, c := range checks {
		if c.Status == StatusFail || (*strict && c.Status == StatusWarn) {
			failed = true
		}
	}
	if *asJSON {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(struct {
			OK     bool    `json:"ok"`
			Checks []Check `json:"checks"`
		}{!failed, checks})
	} else {
		for _, c := range checks {
			fmt.Fprintf(stdout, "%-4s %s: %s\n", strings.ToUpper(c.Status), c.Name, c.Detail)
		}
		newLayout := true
		for _, c := range checks {
			if c.Name == "layout" {
				newLayout = c.Status == StatusOK
			}
		}
		fmt.Fprintln(stdout, "\nHost packages: "+whenMigrated(newLayout, "lens host check | lens host update")+". Doctor changes nothing.")
	}
	if failed {
		return 1
	}
	return 0
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	return line
}

func short(rev string) string {
	if len(rev) > 12 {
		return rev[:12]
	}
	return rev
}

// hasUserEntry reports whether an /etc/subuid-style file has a line for user.
func hasUserEntry(path, user string) bool {
	raw, err := os.ReadFile(path) //nolint:gosec // fixed host path under the injectable root
	if err != nil {
		return false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(line, user+":") {
			return true
		}
	}
	return false
}

// readOSRelease parses the first readable os-release file (freedesktop
// format: KEY=value, optionally quoted, # comments).
func readOSRelease(paths ...string) (map[string]string, error) {
	var lastErr error
	for _, p := range paths {
		raw, err := os.ReadFile(p) //nolint:gosec // fixed host path under the injectable root
		if err != nil {
			lastErr = err
			continue
		}
		out := map[string]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			k, v, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			if uq, err := strconv.Unquote(v); err == nil {
				v = uq
			} else {
				v = strings.Trim(v, `"'`)
			}
			out[k] = v
		}
		return out, nil
	}
	return nil, lastErr
}
