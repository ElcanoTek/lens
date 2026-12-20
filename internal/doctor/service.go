// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package doctor

import (
	"context"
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
	"unicode/utf8"

	"github.com/ElcanoTek/lens/internal/config"
	"github.com/ElcanoTek/lens/internal/runner"
)

// The service half: `lens internal doctor-service`, run as the service
// account through the runner. It checks the service's set S (and, on the old
// layout, the rest of the Lens home, which the service owns there) with the
// service's own rights, and prints its checks as JSON for root.
//
// Nothing here follows a symlink or opens a FIFO in S: entries are looked at
// with lstat, and files are read with readInHome, which also refuses a
// symlink in any directory on the way. Remedies name the
// service's files relative to the Lens home, never by absolute path, and
// none is a root command on them.

// serviceChecks are the only check names root accepts from the service half.
var serviceChecks = map[string]bool{
	"binary": true, "running-binary": true, "python-venv": true,
	"env-permissions": true, "env-readable": true, "configuration": true, "config-readable": true,
	"access-db": true, "token-db": true, "disk": true, "podman": true, "chrome-image": true,
	"managed-files": true, "jobs": true,
}

// maxDetail caps a detail root echoes from the service half.
const maxDetail = 1000

// maxJobsBytes caps the job state file the service half parses.
const maxJobsBytes = 64 << 20

// serviceOptions is what root tells the service half.
type serviceOptions struct {
	Home      string
	NewLayout bool
	MainPID   int
	Image     string
	// RuntimeDir is XDG_RUNTIME_DIR as the runner set it ("" when
	// /run/user/<uid> does not exist).
	RuntimeDir string
}

// ServiceMain is `lens internal doctor-service`: the service half, run as
// the service account. cmd/lens refuses to run it as root.
func ServiceMain(args []string, stdout, stderr io.Writer) int {
	return serviceMain(context.Background(), args, os.Getenv, stdout, stderr, DefaultHost())
}

func serviceMain(ctx context.Context, args []string, getenv func(string) string, stdout, stderr io.Writer, h Host) int {
	fset := flag.NewFlagSet("lens internal doctor-service", flag.ContinueOnError)
	fset.SetOutput(stderr)
	home := fset.String("home", "", "the Lens home")
	newLayout := fset.Bool("new-layout", false, "the Lens home is root's")
	mainPID := fset.Int("main-pid", 0, "lens.service's main process")
	image := fset.String("image", "", "the Chrome image to probe for")
	if err := fset.Parse(args); err != nil {
		return 2
	}
	if *home == "" || !filepath.IsAbs(*home) || fset.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: lens internal doctor-service --home DIR [--new-layout] [--main-pid N] [--image=IMAGE]")
		return 2
	}
	checks := serviceDiagnose(ctx, serviceOptions{
		Home: filepath.Clean(*home), NewLayout: *newLayout, MainPID: *mainPID, Image: *image,
		RuntimeDir: getenv("XDG_RUNTIME_DIR"),
	}, h.withDefaults())
	if err := json.NewEncoder(stdout).Encode(struct {
		Checks []Check `json:"checks"`
	}{checks}); err != nil {
		fmt.Fprintf(stderr, "lens internal doctor-service: %v\n", err)
		return 1
	}
	return 0
}

type serviceDiagnosis struct {
	ctx    context.Context
	o      serviceOptions
	h      Host
	uid    int
	checks []Check
}

func (s *serviceDiagnosis) add(name string, good bool, detail, remedy string, warning bool) {
	c := Check{Name: name, Status: StatusOK, Detail: detail}
	if !good {
		c.Detail, c.Status = remedy, StatusFail
		if warning {
			c.Status = StatusWarn
		}
	}
	s.checks = append(s.checks, c)
}

func (s *serviceDiagnosis) home(parts ...string) string {
	return filepath.Join(append([]string{s.o.Home}, parts...)...)
}

// serviceDiagnose runs the service half's checks.
func serviceDiagnose(ctx context.Context, o serviceOptions, h Host) []Check {
	s := &serviceDiagnosis{ctx: ctx, o: o, h: h, uid: h.Geteuid()}
	if !o.NewLayout {
		s.binary()
		if o.MainPID > 0 {
			s.checks = append(s.checks, runningBinaryCheck(h, o.MainPID, s.home("bin", "lens")))
		}
		s.envPermissions()
	}
	s.pythonLeftovers()
	env := s.configuration()
	s.configReadable()
	s.authDatabases(env)
	s.disk()
	s.podman()
	s.managedFiles()
	s.jobs()
	return s.checks
}

// binary runs the old layout's bin/lens as the service: on that layout the
// service owns it, so root never runs it.
func (s *serviceDiagnosis) binary() {
	deployed := ""
	if raw, err := readInHome(s.o.Home, ".deployed-revision", 4096); err == nil {
		deployed = strings.TrimSpace(string(raw))
	}
	s.checks = append(s.checks, binaryCheck(s.ctx, s.h, s.home("bin", "lens"), deployed))
}

// describe names what is at a path that is not the regular file or
// directory expected, for a remedy.
func describe(fi FileInfo) string {
	switch {
	case fi.Mode&fs.ModeSymlink != 0:
		return "a symlink"
	case fi.Mode&fs.ModeNamedPipe != 0:
		return "a FIFO"
	case fi.IsDir:
		return "a directory"
	case fi.Mode&fs.ModeType != 0:
		return "not a regular file"
	}
	return "a file"
}

// envPermissions is the old layout's mode check: there the service owns
// .env. On the new layout root checks its own file (rootConfigFile).
func (s *serviceDiagnosis) envPermissions() {
	fi, err := s.h.Lstat(s.home(".env"))
	switch {
	case err != nil:
		s.add("env-permissions", false, "", ".env is missing; run bootstrap or restore .env", false)
	case fi.Mode&fs.ModeType != 0:
		s.add("env-permissions", false, "", ".env is "+describe(fi)+", not a regular file; doctor does not follow it. Replace it with the real file", false)
	default:
		perm := fi.Mode.Perm()
		s.add("env-permissions", perm == 0o600 || perm == 0o640, "private",
			".env is readable by other accounts; as the service account, chmod 600 .env in the Lens home", false)
	}
}

// configuration reads .env as the service, as every job does: what it
// cannot read here, a job cannot either.
func (s *serviceDiagnosis) configuration() *envReport {
	raw, err := readInHome(s.o.Home, ".env", maxConfigBytes)
	var env *envReport
	if err == nil {
		env, err = inspectEnvBytes(raw)
	}
	remedy := "sudo lens env edit puts ownership back. " +
		"Jobs run as the service user and load .env themselves; a root-owned 0600 file crashes every run."
	if s.o.NewLayout {
		remedy = "sudo lens env edit rewrites it root-owned, mode 0640 in the service's group, which the service reads."
	}
	if err != nil {
		s.add("env-readable", false, "", "the service cannot read .env ("+reason(err)+"); "+remedy, false)
		s.add("configuration", false, "", "Cannot read configuration; restore .env (sudo lens env edit)", false)
		return nil
	}
	s.add("env-readable", true, "the service can read .env", "", false)
	good := len(env.Missing) == 0 && env.KeyOK && env.ModeOK && env.SessionOK
	r := "lens env edit: check auth mode, signing key, session secret and required credentials"
	if len(env.Missing) > 0 {
		r += "; missing: " + strings.Join(env.Missing, ", ")
	}
	s.add("configuration", good, "auth and API credentials configured", r, false)
	return env
}

// reason is an error as a short phrase without the path it names.
func reason(err error) string {
	var perr *fs.PathError
	switch {
	case errors.Is(err, errSymlink):
		return "it or a directory on its path is a symlink, which doctor does not follow"
	case errors.Is(err, errNotRegular):
		return "it is not a regular file"
	case errors.Is(err, errNotDir):
		return "a directory on its path is not a directory"
	case errors.Is(err, fs.ErrNotExist):
		return "missing"
	case errors.Is(err, fs.ErrPermission):
		return "permission denied"
	case errors.As(err, &perr):
		return perr.Err.Error()
	}
	return err.Error()
}

// configReadable checks the service can read config.json; without it every
// run silently falls back to the defaults.
func (s *serviceDiagnosis) configReadable() {
	_, err := readInHome(s.o.Home, "config.json", maxConfigBytes)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.add("config-readable", true, "config.json not present (defaults)", "", false)
	case err != nil:
		s.add("config-readable", false, "",
			"the service cannot read config.json ("+reason(err)+"); every run falls back to the defaults", true)
	default:
		s.add("config-readable", true, "the service can read config.json", "", false)
	}
}

// pythonLeftovers flags the venv a Python release left behind. update.sh
// retires it after the first healthy Go start, so one that survives means the
// migration never completed (or a bootstrap re-run predates the Go release).
func (s *serviceDiagnosis) pythonLeftovers() {
	var found []string
	for _, name := range []string{".venv", ".venv.old"} {
		if fi, err := s.h.Lstat(s.home(name)); err == nil && fi.IsDir {
			found = append(found, name)
		}
	}
	s.add("python-venv", len(found) == 0, "no retired Python virtualenv",
		"Retired Python virtualenv still present ("+strings.Join(found, ", ")+
			" in the Lens home); the next successful lens update or lens rebuild removes it", true)
}

// authDatabases checks the SQLite files under /var/lib/lens that outlive
// every release: central auth's allowlist + sessions, and the API tokens.
// Both hold credentials, so they must belong to the service user and stay
// private to it. A relative LENS_ACCESS_DB is the service's, so it is
// resolved against the Lens home, where the service runs.
func (s *serviceDiagnosis) authDatabases(env *envReport) {
	accessDB, tokenDB := s.h.path("/var/lib/lens/access.db"), s.h.path("/var/lib/lens/api_tokens.db")
	central := false
	if env != nil {
		central = env.Central
		if env.AccessDB != "" {
			accessDB = s.resolve(env.AccessDB)
		}
		if env.TokenDB != "" {
			tokenDB = s.resolve(env.TokenDB)
		}
	}
	fi, err := s.h.Lstat(accessDB)
	switch {
	case err != nil && central:
		s.add("access-db", false, "",
			"Central-auth access database missing; lens update (migrate-access-db) creates it", false)
	case err != nil:
		s.add("access-db", true, "not used (elcano mode)", "", false)
	default:
		s.dbPerms("access-db", "the access database (LENS_ACCESS_DB)", fi)
	}
	fi, err = s.h.Lstat(tokenDB)
	if err != nil {
		s.add("token-db", true, "no API tokens minted yet", "", false)
		return
	}
	s.dbPerms("token-db", "the API token database (LENS_API_TOKEN_DB)", fi)
}

func (s *serviceDiagnosis) resolve(p string) string {
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return s.home(p)
}

func (s *serviceDiagnosis) dbPerms(name, what string, fi FileInfo) {
	if fi.Mode&fs.ModeType != 0 {
		s.add(name, false, "", what+" is "+describe(fi)+", not the database file; doctor does not follow it. "+
			"Replace it with the real database file, owned by the service", false)
		return
	}
	if fi.UID != s.uid || fi.Mode&0o600 != 0o600 {
		s.add(name, false, "", what+" is not a file the service owns and can read and write; the service cannot use it. "+
			"Restore the service's own copy; doctor prints no root command for the service's files", false)
		return
	}
	s.add(name, fi.Mode&0o077 == 0, "owned by the service, private",
		what+" holds credentials and is readable by other accounts; as the service account, chmod 600 it", true)
}

func (s *serviceDiagnosis) disk() {
	free, err := s.h.DiskFree(s.o.Home)
	if err != nil {
		s.add("disk", false, "", "The Lens home is missing or inaccessible to the service", false)
		return
	}
	s.add("disk", free >= 2<<30, fmt.Sprintf("%.1f GiB available", float64(free)/(1<<30)),
		"Less than 2 GiB free; inspect run outputs and Podman storage", false)
}

// podman probes rootless Podman exactly as a deep scrape uses it: as the
// service, with its HOME and runtime directory, from the Lens home (the
// runner sets all three). Without /run/user/<uid> podman would record a run
// root under /tmp that breaks every later call, so it is not started.
func (s *serviceDiagnosis) podman() {
	if !s.h.LookPath("podman") {
		s.add("podman", false, "", "Optional container scraping unavailable; install Podman with bootstrap", true)
		return
	}
	if s.o.RuntimeDir == "" {
		s.add("podman", false, "", "The service has no runtime directory (/run/user/"+strconv.Itoa(s.uid)+
			"), so Podman cannot run for it; lens update enables lingering for the service account", true)
		return
	}
	podman := func(timeout time.Duration, args ...string) int {
		code, _ := s.h.Run(s.ctx, RunOptions{Timeout: timeout, Dir: s.o.Home}, "podman", args...)
		return code
	}
	works := podman(20*time.Second, "info") == 0
	s.add("podman", works, "service-user rootless Podman works",
		"Check subuid/subgid, lingering and the service user's Podman; rerun bootstrap", true)
	if !works {
		return
	}
	image := s.o.Image
	if image == "" {
		cfg := config.Default()
		if raw, err := readInHome(s.o.Home, "config.json", maxConfigBytes); err == nil {
			cfg = config.Parse(raw, "config.json")
		}
		image = cfg.DeepScrapeImage
	}
	s.add("chrome-image", podman(defaultCommandTimeout, "image", "exists", image) == 0,
		image+" present",
		image+" is not pre-pulled; the first deep scrape downloads it (~1 GB). lens update pre-pulls it", true)
}

// managedFiles checks the upload/output/spool tree the service writes. A
// directory the service does not own (an operator's manual copy) makes every
// upload or job fail while the dashboard itself looks healthy.
func (s *serviceDiagnosis) managedFiles() {
	var missing, foreign []string
	for _, sub := range []string{"", "inputs", "outputs", "spool"} {
		rel := filepath.Join("managed-files", sub)
		fi, err := s.h.Lstat(s.home(rel))
		switch {
		case err != nil:
			missing = append(missing, rel)
		case !fi.IsDir:
			foreign = append(foreign, rel+" ("+describe(fi)+")")
		case fi.UID != s.uid:
			foreign = append(foreign, rel+" (owner uid "+strconv.Itoa(fi.UID)+")")
		}
		if sub == "" && (err != nil || !fi.IsDir) {
			break // nothing below a managed-files that is not a real directory is looked at
		}
	}
	if len(foreign) > 0 {
		s.add("managed-files", false, "",
			"not directories the service owns: "+strings.Join(foreign, ", ")+"; uploads and jobs that use them fail. "+
				"Move each aside as the service account and lens restart recreates it; doctor prints no root command for the service's files", false)
		return
	}
	s.add("managed-files", len(missing) == 0, "inputs, outputs and spool owned by the service",
		"Missing "+strings.Join(missing, ", ")+"; the service creates them on start (lens restart)", true)
}

// jobs reports the dashboard queue, the idle check before an update or
// restart (production-support: no running/queued jobs in _jobs.json). Active
// jobs are not a fault, so this stays ok and says what is in flight.
func (s *serviceDiagnosis) jobs() {
	raw, err := readInHome(s.o.Home, "managed-files/outputs/_jobs.json", maxJobsBytes)
	if errors.Is(err, fs.ErrNotExist) {
		s.add("jobs", true, "idle (no job state yet)", "", false)
		return
	}
	var state struct {
		Jobs []struct {
			Status string `json:"status"`
		} `json:"jobs"`
	}
	if err != nil || json.Unmarshal(raw, &state) != nil {
		why := "corrupt"
		if err != nil {
			why = reason(err)
		}
		s.add("jobs", false, "", "managed-files/outputs/_jobs.json is unreadable or corrupt ("+why+
			"); the dashboard will start with an empty queue", true)
		return
	}
	counts := map[string]int{}
	for _, j := range state.Jobs {
		st := strings.ToLower(strings.TrimSpace(j.Status))
		if st == "" {
			st = "queued"
		}
		counts[st]++
	}
	active := counts["running"] + counts["cancelling"] + counts["queued"]
	detail := "idle (no running or queued jobs)"
	if active > 0 {
		detail = fmt.Sprintf("active: %d running, %d queued (pauses and resumes across lens update/restart)",
			counts["running"]+counts["cancelling"], counts["queued"])
	}
	s.add("jobs", true, detail, "", false)
}

// serviceResult is the service half's report as root accepted it.
type serviceResult struct {
	checks  map[string]Check
	err     error
	ignored int
}

// serviceHalf runs the service half and keeps what root accepts of its
// report (R7): only the check names serviceChecks lists, once each, only the
// three statuses, and every detail with its control characters (newlines
// and tabs included) removed and its length capped.
func (d *diagnosis) serviceHalf(mainPID int) serviceResult {
	args := []string{"--home", d.opts.App}
	if d.newLayout {
		args = append(args, "--new-layout")
	} else if mainPID > 0 {
		args = append(args, "--main-pid", strconv.Itoa(mainPID))
	}
	if d.opts.Image != "" {
		args = append(args, "--image="+d.opts.Image)
	}
	out, err := d.h.Service(d.ctx, d.opts, args)
	if err != nil {
		return serviceResult{err: err}
	}
	var report struct {
		Checks []Check `json:"checks"`
	}
	if err := json.Unmarshal(out, &report); err != nil {
		return serviceResult{err: errors.New("its output is not a doctor report")}
	}
	res := serviceResult{checks: map[string]Check{}}
	for _, c := range report.Checks {
		_, seen := res.checks[c.Name]
		switch c.Status {
		case StatusOK, StatusWarn, StatusFail:
		default:
			res.ignored++
			continue
		}
		if !serviceChecks[c.Name] || seen {
			res.ignored++
			continue
		}
		res.checks[c.Name] = Check{Name: c.Name, Status: c.Status, Detail: cleanDetail(c.Detail)}
	}
	return res
}

// cleanDetail makes a detail from the service fit to echo on one line.
func cleanDetail(s string) string {
	s = runner.Sanitize(s)
	s = strings.NewReplacer("\n", " ", "\t", " ").Replace(s)
	if len(s) > maxDetail {
		s = s[:maxDetail]
		for !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		s += "…"
	}
	return s
}

// fromService appends the service half's checks with these names, in this
// order, where root's report places them.
func (d *diagnosis) fromService(names ...string) {
	for _, name := range names {
		if c, ok := d.svc.checks[name]; ok {
			d.checks = append(d.checks, c)
		}
	}
}

// serviceHalfStatus reports whether the service half ran.
func (d *diagnosis) serviceHalfStatus() {
	if d.svc.err != nil {
		d.add("service-checks", false, "",
			"doctor's checks of the service's files did not run as "+d.opts.User+" ("+serviceError(d.svc.err)+
				"); run doctor as root through the installed CLI: sudo lens doctor", false)
		return
	}
	detail := "ran as " + d.opts.User
	if d.svc.ignored > 0 {
		detail += fmt.Sprintf("; ignored %d entries doctor does not expect from it", d.svc.ignored)
	}
	d.add("service-checks", true, detail, "", false)
}

// serviceError says why the service half did not run, without echoing a
// path: the runner's refusal names the binary, which on the old layout may
// be inside the Lens home.
func serviceError(err error) string {
	var rerr *runner.Error
	if errors.As(err, &rerr) {
		if strings.HasPrefix(rerr.Reason, "refusing to run") {
			return "this lens binary is not one only root can change"
		}
		return cleanDetail(rerr.Reason)
	}
	msg := cleanDetail(err.Error())
	if len(msg) > 200 {
		msg = msg[:200]
		for !utf8.ValidString(msg) {
			msg = msg[:len(msg)-1]
		}
	}
	return msg
}
