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
	"github.com/ElcanoTek/lens/internal/firecrawl"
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
	"access-db": true, "token-db": true, "disk": true, "podman": true, "chrome-image": true, "firecrawl-leftovers": true,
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
	// User is the service account's name as the runner set it (USER),
	// when it is a plain account name.
	User string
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
		RuntimeDir: getenv("XDG_RUNTIME_DIR"), User: accountName(getenv("USER")),
	}, h.withDefaults())
	if err := json.NewEncoder(stdout).Encode(struct {
		Checks []Check `json:"checks"`
	}{checks}); err != nil {
		fmt.Fprintf(stderr, "lens internal doctor-service: %v\n", err)
		return 1
	}
	return 0
}

// accountName keeps name only when it is a plain account name.
func accountName(name string) string {
	if name == "" || len(name) > 32 {
		return ""
	}
	for _, r := range name {
		plain := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("_-.", r)
		if !plain {
			return ""
		}
	}
	return name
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
	s.checks = append(s.checks, binaryCheck(s.ctx, s.h, s.home("bin", "lens"), deployed, s.o.NewLayout))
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

// oldLayoutEnvFix is the remedy for a .env the service cannot fix itself on
// the old layout. lens env edit runs only on the new layout (it refuses an
// old-layout home and prints the migration procedure), and migration's
// step 6 carries .env, one root wrote included, into a root-owned file,
// mode 0640 in the service's group.
const oldLayoutEnvFix = "this box is on the old layout, where lens env edit no longer runs: " +
	"migrate it (lens migrate-layout --help), which carries .env into a root-owned file, mode 0640 in the service's group"

// envPermissions is the old layout's ownership and mode check: there the
// service owns .env, mode 0600 (or 0640). On the new layout root checks its
// own file (rootConfigFile). Each remedy is one that works for the file as
// it is: the service account can chmod only a file it owns, so a .env
// another account owns (root, after an edit as root) is fixed by migrating
// the box (oldLayoutEnvFix).
func (s *serviceDiagnosis) envPermissions() {
	fi, err := s.h.Lstat(s.home(".env"))
	switch {
	case err != nil:
		s.add("env-permissions", false, "", ".env is missing; restore it as the service account, or "+oldLayoutEnvFix, false)
	case fi.Mode&fs.ModeType != 0:
		s.add("env-permissions", false, "", ".env is "+describe(fi)+", not a regular file; doctor does not follow it. Replace it with the real file", false)
	case fi.UID != s.uid:
		s.add("env-permissions", false, "", fmt.Sprintf(".env belongs to uid %d, not the service account's (uid %d), "+
			"so the service cannot fix it; %s", fi.UID, s.uid, oldLayoutEnvFix), false)
	default:
		perm := fi.Mode.Perm()
		problem := "the service account cannot read and update it"
		if perm&^0o640 != 0 {
			problem = "other accounts can read or change it"
		}
		s.add("env-permissions", perm == 0o600 || perm == 0o640, "private",
			fmt.Sprintf(".env has mode %04o, so %s; as the service account, chmod 600 .env in the Lens home", perm, problem), false)
	}
}

// configuration reads .env as the service, as every job does: what it
// cannot read here, a job cannot either.
func (s *serviceDiagnosis) configuration() *envReport {
	raw, err := readInHome(s.o.Home, ".env", maxConfigBytes)
	remedy := "jobs run as the service user and load .env themselves, so every run fails; " + oldLayoutEnvFix
	restore, fix := "migrate the box: lens migrate-layout --help", "Fix it as the account that owns it; on the old layout lens env edit no longer runs"
	if s.o.NewLayout {
		remedy = "sudo lens env edit rewrites it root-owned, mode 0640 in the service's group, which the service reads."
		restore, fix = "sudo lens env edit", "Fix it with sudo lens env edit"
	}
	if err != nil {
		s.add("env-readable", false, "", "the service cannot read .env ("+reason(err)+"); "+remedy, false)
		s.add("configuration", false, "", "Cannot read configuration; restore .env ("+restore+")", false)
		return nil
	}
	s.add("env-readable", true, "the service can read .env", "", false)
	// The service read the file: what it holds is configuration's problem,
	// never the file's ownership.
	env, err := inspectEnvBytes(raw)
	if err != nil {
		s.add("configuration", false, "", "the service reads .env but cannot parse it ("+reason(err)+
			"); every job fails to load it. "+fix, false)
		return nil
	}
	good := len(env.Missing) == 0 && env.KeyOK && env.ModeOK && env.SessionOK
	r := whenMigrated(s.o.NewLayout, "sudo lens env edit") + ": check auth mode, signing key, session secret and required credentials"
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
			" in the Lens home); the next successful "+whenMigrated(s.o.NewLayout, "lens update or lens rebuild")+" removes it", true)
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
	const accessDBLabel = "the access database (LENS_ACCESS_DB)"
	fi, err := s.dbStat(accessDB)
	switch {
	case errors.Is(err, fs.ErrNotExist) && central:
		s.add("access-db", false, "",
			"Central-auth access database missing; "+whenMigrated(s.o.NewLayout, "lens update")+" (migrate-access-db) creates it", false)
	case errors.Is(err, fs.ErrNotExist):
		s.add("access-db", true, "not used (elcano mode)", "", false)
	case err != nil:
		s.dbUnreachable("access-db", accessDBLabel, err)
	default:
		s.dbPerms("access-db", accessDBLabel, fi)
	}
	const apiDBLabel = "the API token database (LENS_API_TOKEN_DB)"
	fi, err = s.dbStat(tokenDB)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.add("token-db", true, "no API tokens minted yet", "", false)
	case err != nil:
		s.dbUnreachable("token-db", apiDBLabel, err)
	default:
		s.dbPerms("token-db", apiDBLabel, fi)
	}
}

// dbStat looks at a database path without following a symlink anywhere in
// the service's part of it: below the Lens home for a path there, below
// /var/lib for one in /var/lib/lens (so /var/lib/lens itself is not
// followed either), and from / for any other path.
func (s *serviceDiagnosis) dbStat(path string) (FileInfo, error) {
	varLib := s.h.path("/var/lib/lens")
	base := "/"
	switch {
	case strings.HasPrefix(path, s.o.Home+"/"):
		base = s.o.Home
	case strings.HasPrefix(path, varLib+"/"):
		base = filepath.Dir(varLib)
	}
	rel, err := filepath.Rel(base, path)
	if err != nil || rel == "." || strings.HasPrefix(rel, "../") {
		return FileInfo{}, fmt.Errorf("cannot place %s", path)
	}
	return lstatBeneath(base, rel)
}

// dbUnreachable reports a database the service cannot even look at: a
// directory on its path it cannot search, or one that is a symlink. That is
// never "not used": the service cannot use it either.
func (s *serviceDiagnosis) dbUnreachable(name, what string, err error) {
	s.add(name, false, "", what+" cannot be checked as the service ("+reason(err)+
		"); the service cannot use it either. Its directory must be one the service owns and can search", false)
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
		s.add("podman", false, "", "Optional container scraping unavailable; install Podman with "+whenMigrated(s.o.NewLayout, "bootstrap"), true)
		return
	}
	if s.o.RuntimeDir == "" {
		s.add("podman", false, "", "The service has no runtime directory (/run/user/"+strconv.Itoa(s.uid)+
			"), so Podman cannot run for it; "+whenMigrated(s.o.NewLayout, "lens update")+" enables lingering for the service account", true)
		return
	}
	podman := func(timeout time.Duration, args ...string) int {
		code, _ := s.h.Run(s.ctx, RunOptions{Timeout: timeout, Dir: s.o.Home}, "podman", args...)
		return code
	}
	works := podman(20*time.Second, "info") == 0
	s.add("podman", works, "service-user rootless Podman works",
		"Check subuid/subgid, lingering and the service user's Podman; rerun "+whenMigrated(s.o.NewLayout, "bootstrap"), true)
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
		image+" is not pre-pulled; the first deep scrape downloads it (~1 GB). "+whenMigrated(s.o.NewLayout, "lens update")+" pre-pulls it", true)
	s.firecrawlLeftovers()
}

// firecrawlLeftovers reports what the retired Firecrawl stack left in the
// service's podman storage: once its unit is gone or masked (as migration
// leaves it) nothing else shows that its containers, volumes and images
// are still there. A listing that fails is reported as unchecked.
func (s *serviceDiagnosis) firecrawlLeftovers() {
	pod := func(ctx context.Context, args ...string) (string, error) {
		code, out := s.h.Run(ctx, RunOptions{Timeout: defaultCommandTimeout, Dir: s.o.Home}, "podman", args...)
		if code != 0 {
			return "", fmt.Errorf("podman %s exited %d", args[0], code)
		}
		return out, nil
	}
	l, err := firecrawl.Find(s.ctx, pod)
	switch {
	case err != nil:
		s.add("firecrawl-leftovers", false, "", "Could not check for the retired Firecrawl stack's containers and images ("+
			err.Error()+")", true)
	default:
		// An old-layout box's update stops before any step; migration
		// removes them there.
		by := "lens update"
		if !s.o.NewLayout {
			by = "lens migrate-layout"
		}
		s.add("firecrawl-leftovers", l.Empty(), "no Firecrawl containers, volumes, networks or images left",
			"The retired Firecrawl stack left "+l.String()+" in the service's Podman storage; "+by+" removes them", true)
	}
}

// managedFiles checks the upload/output/spool tree the service writes. A
// directory the service does not own (an operator's manual copy) makes every
// upload or job fail while the dashboard itself looks healthy, and lens
// serve does not start at all when it cannot create the tree.
//
// Who can fix what depends on the layout. On the old layout the service owns
// the Lens home, so it can create managed-files or move a bad one aside
// itself. On the new layout the home is root's: the service creates and
// replaces only what is below its own managed-files, and a missing or bad
// managed-files needs root to make an empty one (the one thing root does to
// a name in the service's set).
func (s *serviceDiagnosis) managedFiles() {
	fi, err := s.h.Lstat(s.home("managed-files"))
	switch {
	case errors.Is(err, fs.ErrNotExist) && s.o.NewLayout:
		s.add("managed-files", false, "",
			"managed-files is missing, and the service cannot create it in the root-owned Lens home, so lens serve cannot start. "+
				"As root, make an empty managed-files directory in the Lens home, owned by "+s.account()+", mode 0750; root never changes an existing one", false)
		return
	case errors.Is(err, fs.ErrNotExist):
		s.add("managed-files", false, "", "Missing managed-files; the service creates it on start (lens restart)", true)
		return
	case err != nil:
		s.add("managed-files", false, "", "managed-files cannot be checked as the service ("+reason(err)+
			"); the service cannot use it either", false)
		return
	case !fi.IsDir || fi.UID != s.uid:
		what := describe(fi)
		if fi.IsDir {
			what = "a directory owned by uid " + strconv.Itoa(fi.UID)
		}
		remedy := "Move it aside as the service account (it owns the Lens home) and lens restart recreates it"
		if s.o.NewLayout {
			remedy = "The service cannot replace it in the root-owned Lens home: stop lens, then as root move it aside " +
				"and make an empty managed-files directory owned by " + s.account() + ", mode 0750"
		}
		s.add("managed-files", false, "", "managed-files is "+what+", not a directory the service owns, so uploads and jobs fail. "+
			remedy+"; doctor prints no command for the service's files", false)
		return
	}
	var missing, foreign []string
	for _, sub := range []string{"inputs", "outputs", "spool"} {
		rel := filepath.Join("managed-files", sub)
		fi, err := s.h.Lstat(s.home(rel))
		switch {
		case errors.Is(err, fs.ErrNotExist):
			missing = append(missing, rel)
		case err != nil:
			foreign = append(foreign, rel+" (cannot be checked: "+reason(err)+")")
		case !fi.IsDir:
			foreign = append(foreign, rel+" ("+describe(fi)+")")
		case fi.UID != s.uid:
			foreign = append(foreign, rel+" (owner uid "+strconv.Itoa(fi.UID)+")")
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

// account is the service account's name as the runner set it (USER), for a
// remedy; never a path or a command.
func (s *serviceDiagnosis) account() string {
	if s.o.User != "" {
		return s.o.User + ":" + s.o.User
	}
	return "the service account"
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
	// The service half starts in the Lens home (the runner's working
	// directory), so a missing home is reported as that, not as a failed
	// start. Root asks only about the home itself.
	if _, err := d.h.Lstat(d.opts.App); errors.Is(err, fs.ErrNotExist) {
		return serviceResult{err: errHomeMissing}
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

// errHomeMissing is a Lens home that does not exist.
var errHomeMissing = errors.New("the Lens home is missing")

// serviceHalfStatus reports whether the service half ran, and if not, what
// to do about it.
func (d *diagnosis) serviceHalfStatus() {
	if d.svc.err != nil {
		missed := "configuration, databases, managed-files, jobs, Podman"
		if !d.newLayout {
			missed += ", the release binary"
		}
		d.add("service-checks", false, "", "doctor's checks of the service's files ("+missed+") did not run as "+
			d.opts.User+": "+serviceError(d.svc.err), false)
		return
	}
	detail := "ran as " + d.opts.User
	if d.svc.ignored > 0 {
		detail += fmt.Sprintf("; ignored %d entries doctor does not expect from it", d.svc.ignored)
	}
	d.add("service-checks", true, detail, "", false)
}

// serviceError says why the service half did not run and what to do,
// without echoing a path: the runner's refusal names the binary, which on
// the old layout may be inside the Lens home.
func serviceError(err error) string {
	var rerr *runner.Error
	switch {
	case errors.Is(err, errHomeMissing):
		return "the Lens home is missing; rerun bootstrap"
	case errors.As(err, &rerr):
		switch {
		case strings.HasPrefix(rerr.Reason, "refusing to run"):
			return "this lens binary is not one only root can change; run doctor through the installed CLI: sudo lens doctor"
		case rerr.Reason == "needs root":
			return "only root can start it; run sudo lens doctor"
		case rerr.Reason == "could not start":
			return "it could not start in the Lens home, which the service account must be able to enter " +
				"(a home that is not mode 0755 shuts the service out)"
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
