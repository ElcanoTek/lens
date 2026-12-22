// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/ElcanoTek/lens/internal/config"

	"github.com/ElcanoTek/lens/internal/auth"
	"github.com/ElcanoTek/lens/internal/dotenv"
)

func TestEnvFilterCarriesOnlyServiceSettings(t *testing.T) {
	raw := strings.Join([]string{
		"OPENROUTER_API_KEY=sk-test",
		"export AUTH_LOGIN_URL=https://auth.example.invalid/login",
		"LENS_HOME=/etc",
		"LENS_APP_DIR=/",
		"APP_USER=root",
		"PYTHON_DOTENV_DISABLED=1",
		"LENS_BOOTSTRAP_ANYTHING=1",
		"LENS_UPDATE_TAG=v1",
		"LD_PRELOAD=/tmp/x.so",
		"PATH=/tmp",
		"HOME=/root",
		"LENS_DEEP_SCRAPE_IMAGE=evil/image",
		`LENS_PUBLIC_URL="https://a` + "\n" + `LENS_HOME=/etc"`,
		`TYPESAFE_API_KEY='it\'s'`,
		"SCRAPER_VERBOSE",
	}, "\n") + "\n"
	f, err := envFilter{app: "/opt/lens"}.env(".env", []byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	got := string(f.data)
	want := "OPENROUTER_API_KEY='sk-test'\nAUTH_LOGIN_URL='https://auth.example.invalid/login'\n" +
		"TYPESAFE_API_KEY=\"it's\"\n"
	if got != want {
		t.Errorf("carried:\n%s\nwant:\n%s", got, want)
	}
	rej := strings.Join(f.rejected, "\n")
	for _, k := range []string{"LENS_HOME", "LENS_APP_DIR", "APP_USER", "PYTHON_DOTENV_DISABLED", "LENS_BOOTSTRAP_ANYTHING",
		"LENS_UPDATE_TAG", "LD_PRELOAD", "PATH", "HOME", "LENS_DEEP_SCRAPE_IMAGE", "LENS_PUBLIC_URL (its value has a control",
		"SCRAPER_VERBOSE (no value)"} {
		if !strings.Contains(rej, k) {
			t.Errorf("rejected does not list %s:\n%s", k, rej)
		}
	}
	if strings.Contains(rej, "/tmp") || strings.Contains(rej, "sk-test") {
		t.Errorf("rejected lists a value:\n%s", rej)
	}
}

// Root's .env is read three ways: by systemd (the unit's EnvironmentFile),
// as POSIX shell words (lens internal migrate-access-db, step 8) and by the
// service's dotenv. Every value migration writes reads back as the same
// bytes through the two in this binary, and expands nothing; a value with
// no form all three agree on is refused, never written escaped.
func TestEnvLineReadsTheSameInEveryGrammar(t *testing.T) {
	dir := t.TempDir()
	for _, v := range []string{`plain`, `with space`, `/srv/client's/access.db`, `it's "fine"?`, `$HOME $X $(id) {X}`,
		`"dq"`, `#hash`, "`id`", `a=b`} {
		line, ok := envLine("LENS_ACCESS_DB", v)
		if !ok {
			if strings.Contains(v, "'") && strings.ContainsAny(v, "\"$`") {
				continue
			}
			t.Errorf("%q: not writable", v)
			continue
		}
		// As Lens reads it: without interpolation (migration's own reads)
		// and with it (dotenv.Load, which lens access and lens token use).
		for _, interpolate := range []bool{false, true} {
			pairs, err := dotenv.Values(strings.NewReader(line), interpolate)
			if err != nil || len(pairs) != 1 || pairs[0].Value == nil || *pairs[0].Value != v {
				t.Errorf("%q: dotenv (interpolate %v) reads %q as %+v (%v)", v, interpolate, line, pairs, err)
			}
		}
		path := filepath.Join(dir, ".env")
		if err := os.WriteFile(path, []byte(line), 0o600); err != nil {
			t.Fatal(err)
		}
		got, found, err := auth.ConfiguredAccessPath(path)
		if err != nil || !found || got != v {
			t.Errorf("%q: migrate-access-db reads %q as %q %v %v", v, line, got, found, err)
		}
	}
	for _, v := range []string{`back\slash`, `trailing\`, `it's $HOME`, `it's "q"`, "it's `id`", `it's\`,
		`/var/lib/lens/${USER}.db`, `${HOME}`, `a${X:-y}b`} {
		if line, ok := envLine("K", v); ok {
			t.Errorf("%q written as %q", v, line)
		}
		_, err := envFilter{app: "/opt/lens"}.env(".env", []byte("OPENROUTER_API_KEY=\""+strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `"`, `\"`)+"\"\n"))
		var ue *unwritableError
		if !errors.As(err, &ue) || ue.Key != "OPENROUTER_API_KEY" {
			t.Errorf("%q: env filter err %v", v, err)
		}
	}
}

// TestEnvLineRefusesWhatAReaderEndsALineAt: migrate-access-db ends a line
// wherever Python's splitlines does, U+0085, U+2028 and U+2029 included, so
// a value holding one would be written in step 6 and then refused by step 8
// on every --resume. No .env reader may see such a value: envLine refuses
// it, and the filter leaves the setting behind (in .env.rejected).
func TestEnvLineRefusesWhatAReaderEndsALineAt(t *testing.T) {
	dir := t.TempDir()
	for _, sep := range []string{"\v", "\f", "\x1c", "\x1d", "\x1e", "\u0085", "\u2028", "\u2029"} {
		v := "/var/lib/lens/a" + sep + "b.db"
		path := filepath.Join(dir, ".env")
		if err := os.WriteFile(path, []byte("LENS_ACCESS_DB='"+v+"'\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := auth.ConfiguredAccessPath(path); err == nil {
			t.Errorf("%q: migrate-access-db reads it; this case tests nothing", sep)
		}
		if line, ok := envLine("LENS_ACCESS_DB", v); ok {
			t.Errorf("%q: written as %q", sep, line)
		}
		f, err := envFilter{app: "/opt/lens"}.env(".env", []byte("LENS_ACCESS_DB=\""+v+"\"\n"))
		if err != nil || len(f.data) != 0 || len(f.rejected) != 1 || !strings.Contains(f.rejected[0], "control character") {
			t.Errorf("%q: filter wrote %q, rejected %q (%v)", sep, f.data, f.rejected, err)
		}
	}
}

// TestEnvFilterRefusesAStatementTheParserSkips: dotenv drops a statement
// it cannot parse with no error; the filter fails on it by line number (the
// text itself may hold a secret), whatever the key.
func TestEnvFilterRefusesAStatementTheParserSkips(t *testing.T) {
	for _, body := range []string{
		"OPENROUTER_API_KEY=k\nLD_PRELOAD='/x\n",
		"OPENROUTER_API_KEY=k\nNOT A=STATEMENT\n",
	} {
		_, err := envFilter{app: "/opt/lens"}.env(".env", []byte(body))
		if err == nil || !strings.Contains(err.Error(), ".env does not parse: line 2 does not parse") || strings.Contains(err.Error(), "/x") {
			t.Errorf("%q: err %v", body, err)
		}
	}
}

// TestEnvFilterReadsTheHomeThroughItsResolvedParent: with /opt a symlink
// root owns (/opt -> /srv/opt), a database setting may spell the home as
// /srv/opt/lens. It is the same home: a path left under it is refused, the
// legacy default is recognised (step 8 migrates it), and one in
// managed-files/ is written as the home is spelled.
func TestEnvFilterReadsTheHomeThroughItsResolvedParent(t *testing.T) {
	f := envFilter{app: "/opt/lens", real: "/srv/opt/lens"}
	cases := []struct{ key, value, want, err string }{
		{"LENS_ACCESS_DB", "/srv/opt/lens/other.db", "", "under the Lens home"},
		{"LENS_API_TOKEN_DB", "/srv/opt/lens/data/api_tokens.db", "", "under the Lens home"},
		{"LENS_ACCESS_DB", "/srv/opt/lens/data/access.db", "/opt/lens/data/access.db", ""},
		{"LENS_ACCESS_DB", "/srv/opt/lens/managed-files/a.db", "/opt/lens/managed-files/a.db", ""},
		{"LENS_ACCESS_DB", "/srv/opt/lens-data/a.db", "/srv/opt/lens-data/a.db", ""},
	}
	for _, c := range cases {
		got, err := f.dbPath(c.key, c.value)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s=%s: %q, err %v, want %q", c.key, c.value, got, err, c.err)
			}
			continue
		}
		if err != nil || got != c.want {
			t.Errorf("%s=%s: %q %v, want %q", c.key, c.value, got, err, c.want)
		}
	}
}

func TestEnvFilterDatabasePaths(t *testing.T) {
	cases := []struct{ key, value, want, err string }{
		{"LENS_ACCESS_DB", "data/access.db", "/opt/lens/data/access.db", ""},
		{"LENS_ACCESS_DB", "./data//access.db", "/opt/lens/data/access.db", ""},
		{"LENS_ACCESS_DB", "/opt/lens/data/access.db", "/opt/lens/data/access.db", ""},
		{"LENS_ACCESS_DB", "/var/lib/lens/access.db", "/var/lib/lens/access.db", ""},
		{"LENS_ACCESS_DB", "managed-files/db/access.db", "/opt/lens/managed-files/db/access.db", ""},
		{"LENS_API_TOKEN_DB", "/var/lib/lens/api_tokens.db", "/var/lib/lens/api_tokens.db", ""},
		{"LENS_ACCESS_DB", "sub/../shadow", "", "under the Lens home"},
		{"LENS_ACCESS_DB", "/opt/lens/.venv/access.db", "", "under the Lens home"},
		{"LENS_API_TOKEN_DB", "data/api_tokens.db", "", "under the Lens home"},
		{"LENS_ACCESS_DB", "../lens-data/access.db", "/opt/lens-data/access.db", ""},
	}
	for _, c := range cases {
		f, err := envFilter{app: "/opt/lens"}.env(".env", []byte(c.key+"="+c.value+"\n"))
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%s=%s: err %v, want %q", c.key, c.value, err, c.err)
			}
			continue
		}
		if want, _ := envLine(c.key, c.want); err != nil || string(f.data) != want {
			t.Errorf("%s=%s: %q %v, want %s", c.key, c.value, f.data, err, c.want)
		}
	}
}

func TestConfigJSONKeepsOnlyTuningFields(t *testing.T) {
	raw := `{"llm_model": "m", "concurrent_sessions": 4, "deep_retry_enabled": false,
	"deep_scrape_image": "evil", "deep_scrape_podman_binary": "/tmp/podman", "input_csv_path": "/etc/shadow",
	"cache_db_path": "/etc/x", "deep_scrape_extra_args": ["--privileged"], "deep_scrape_port": 1,
	"llm_max_tokens": "lots", "user_agent": "a\nb", "firecrawl_api_key": "k", "unknown": 1}`
	f, err := configJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"concurrent_sessions\": 4,\n  \"deep_retry_enabled\": false,\n  \"llm_model\": \"m\"\n}\n"
	if string(f.data) != want {
		t.Errorf("carried %s", f.data)
	}
	rej := strings.Join(f.rejected, "\n")
	for _, k := range []string{"deep_scrape_image (reset", "deep_scrape_podman_binary (reset", "input_csv_path (reset",
		"cache_db_path (reset", "deep_scrape_extra_args (reset", "deep_scrape_port (reset", "llm_max_tokens (not a int",
		"user_agent (its value has a control", "firecrawl_api_key", "unknown"} {
		if !strings.Contains(rej, k) {
			t.Errorf("rejected does not list %q:\n%s", k, rej)
		}
	}
	for _, bad := range []string{`[1,2]`, `"text"`, `not json`, ``} {
		f, err := configJSON([]byte(bad))
		if err != nil || f.data != nil || len(f.rejected) != 1 || !strings.Contains(f.rejected[0], "the whole file") {
			t.Errorf("%q: %+v %v", bad, f, err)
		}
	}
}

// Every config.Config field is classified: carried as tuning or reset as a
// path, command, image or port. A new field fails here until someone
// decides which it is.
func TestEveryConfigFieldIsClassified(t *testing.T) {
	for name := range configFieldTypes() {
		if inList(name, CarriedConfigFields) == inList(name, ResetConfigFields) {
			t.Errorf("config.json field %s is in neither or both of CarriedConfigFields and ResetConfigFields", name)
		}
	}
	for _, list := range [][]string{CarriedConfigFields, ResetConfigFields} {
		for _, name := range list {
			if _, ok := configFieldTypes()[name]; !ok {
				t.Errorf("%s is not a config.Config field", name)
			}
		}
	}
	for _, name := range CarriedConfigFields {
		if regexp.MustCompile(`(_path|_binary|_image|_port|_args|_command|_dir)$`).MatchString(name) {
			t.Errorf("%s looks like a path, command, image or port but is carried", name)
		}
	}
}

// envLookup is a read of the environment, or of a .env key, in the code:
// a call naming an all-caps key, or an all-caps string constant with an
// underscore.
var (
	envCall  = regexp.MustCompile(`(?:Getenv|LookupEnv|Setenv|getenv|env|get|Get|Value|lookup)\(\s*"([A-Z][A-Z0-9_]*)"`)
	envConst = regexp.MustCompile(`"([A-Z][A-Z0-9]*_[A-Z0-9_]+)"`)
)

// notEnv are all-caps strings in the code that are not environment names.
var notEnv = []string{
	"SUPPORT_END", "LOGNAME", "SHELL", "TERM", "LANG", "TZ",
	// Values, not names: WebDriver and HTTP vocabulary, SQLite pragmas.
	"WAL_AUTOCHECKPOINT", "BUSY_TIMEOUT", "SET_COOKIE",
}

// TestEveryEnvironmentLookupIsClassified: every environment name the Go
// code reads is either carried from a legacy .env or explicitly not, so a
// new setting cannot ride in from a legacy .env, or be silently dropped,
// without someone deciding which.
func TestEveryEnvironmentLookupIsClassified(t *testing.T) {
	_, here, _, _ := runtime.Caller(0)
	root := filepath.Join(filepath.Dir(here), "..", "..")
	seen := map[string][]string{}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(p string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return err
			}
			raw, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, p)
			for _, re := range []*regexp.Regexp{envCall, envConst} {
				for _, m := range re.FindAllStringSubmatch(string(raw), -1) {
					seen[m[1]] = append(seen[m[1]], rel)
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	names := make([]string, 0, len(seen))
	for k := range seen {
		names = append(names, k)
	}
	sort.Strings(names)
	if len(names) < 20 {
		t.Fatalf("found only %v: the scan is broken", names)
	}
	for _, want := range []string{"OPENROUTER_API_KEY", "LENS_HOME", "AUTH_SIGNING_PUBKEY"} {
		if _, ok := seen[want]; !ok {
			t.Fatalf("the scan missed %s", want)
		}
	}
	for _, k := range names {
		if inList(k, notEnv) || strings.HasPrefix(k, "GIT_") || strings.HasPrefix(k, "GO") {
			continue // git's and Go's own settings the deploy code sets for its children
		}
		carried, dropped := inList(k, CarriedEnvKeys), inList(k, DroppedEnvKeys)
		if carried == dropped {
			t.Errorf("%s (in %s) is in neither or both of CarriedEnvKeys and DroppedEnvKeys", k, strings.Join(uniq(seen[k]), ", "))
		}
	}
	for _, k := range []string{"LENS_HOME", "LENS_APP_DIR", "LENS_SRC_DIR", "LENS_APP_USER", "APP_USER", "EDITOR",
		"LENS_UPDATE_TAG", "LENS_BOOTSTRAP_X", "LENS_DEEP_SCRAPE_IMAGE", "PYTHON_DOTENV_DISABLED", "XDG_RUNTIME_DIR",
		"LD_PRELOAD", "PATH", "HOME"} {
		if !inList(k, DroppedEnvKeys) || inList(k, CarriedEnvKeys) {
			t.Errorf("%s must never be carried", k)
		}
	}
}

func uniq(s []string) []string {
	sort.Strings(s)
	out := s[:0]
	for i, v := range s {
		if i == 0 || v != s[i-1] {
			out = append(out, v)
		}
	}
	return out
}

func TestExportConfigReadsOnlyARegularFile(t *testing.T) {
	dir := t.TempDir()
	reg := filepath.Join(dir, "env")
	if err := os.WriteFile(reg, []byte("A=1\n\x00\x1b"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ex := ExportConfig(reg); ex.State != "ok" || ex.Data != base64.StdEncoding.EncodeToString([]byte("A=1\n\x00\x1b")) {
		t.Errorf("regular: %+v", ex)
	}
	if ex := ExportConfig(filepath.Join(dir, "missing")); ex.State != "missing" {
		t.Errorf("missing: %+v", ex)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(reg, link); err != nil {
		t.Fatal(err)
	}
	if ex := ExportConfig(link); ex.State != "refused" || ex.Reason != "a symlink" {
		t.Errorf("symlink: %+v", ex)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan Exported, 1)
	go func() { done <- ExportConfig(fifo) }()
	select {
	case ex := <-done:
		if ex.State != "refused" {
			t.Errorf("fifo: %+v", ex)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("ExportConfig blocked on a FIFO")
	}
	if ex := ExportConfig(dir); ex.State != "refused" {
		t.Errorf("directory: %+v", ex)
	}
	big := filepath.Join(dir, "big")
	if err := os.WriteFile(big, make([]byte, maxConfig+1), 0o600); err != nil {
		t.Fatal(err)
	}
	if ex := ExportConfig(big); ex.State != "refused" {
		t.Errorf("big: %+v", ex.State)
	}
}

// rootWritten is exception (d): only a regular file of root's with one link
// and no group or other write is read by root itself.
func TestRootWrittenIsNarrow(t *testing.T) {
	base := unix.Stat_t{Mode: unix.S_IFREG | 0o600, Uid: 0, Nlink: 1}
	if !rootWritten(base, 0) {
		t.Fatal("root 0600 single-link file refused")
	}
	for name, mut := range map[string]func(*unix.Stat_t){
		"service's":     func(s *unix.Stat_t) { s.Uid = 1001 },
		"hard link":     func(s *unix.Stat_t) { s.Nlink = 2 },
		"group write":   func(s *unix.Stat_t) { s.Mode |= 0o020 },
		"other write":   func(s *unix.Stat_t) { s.Mode |= 0o002 },
		"symlink":       func(s *unix.Stat_t) { s.Mode = unix.S_IFLNK | 0o777 },
		"fifo":          func(s *unix.Stat_t) { s.Mode = unix.S_IFIFO | 0o600 },
		"directory":     func(s *unix.Stat_t) { s.Mode = unix.S_IFDIR | 0o700 },
		"another owner": func(s *unix.Stat_t) { s.Uid = 5 },
	} {
		st := base
		mut(&st)
		if rootWritten(st, 0) {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestCopyLegacyCLICopiesOnlyPlainFiles(t *testing.T) {
	from, to := t.TempDir(), filepath.Join(t.TempDir(), "legacy-cli")
	write := func(name, data string) {
		if err := os.WriteFile(filepath.Join(from, name), []byte(data), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("input.csv", "in")
	write("progress.json", "{}")
	write("run.log", "log")
	write("secret.txt", "not a CLI file")
	write("shared", "linked")
	if err := os.Link(filepath.Join(from, "shared"), filepath.Join(from, "output.csv")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(from, "lens.log")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(from, "fifo.log"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out strings.Builder
	done := make(chan error, 1)
	go func() { done <- CopyLegacyCLI(from, to, &out) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("CopyLegacyCLI blocked")
	}
	for name, want := range map[string]string{"input.csv": "in", "progress.json": "{}", "run.log": "log"} {
		if got, err := os.ReadFile(filepath.Join(to, name)); err != nil || string(got) != want {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
	for _, name := range []string{"output.csv", "lens.log", "fifo.log", "secret.txt"} {
		if _, err := os.Lstat(filepath.Join(to, name)); err == nil {
			t.Errorf("%s copied", name)
		}
	}
	for _, want := range []string{"skipped output.csv: 2 links", "skipped lens.log: a symlink", "skipped fifo.log: not a regular file"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
	// A second run replaces the copies whole.
	if err := CopyLegacyCLI(from, to, &out); err != nil {
		t.Fatal(err)
	}
}

func TestServiceModesDropsGroupAndOtherWrite(t *testing.T) {
	home := t.TempDir()
	for name, mode := range map[string]os.FileMode{"managed-files": 0o777, ".local": 0o775, ".config": 0o700} {
		if err := os.Mkdir(filepath.Join(home, name), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(home, name), mode); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/tmp", filepath.Join(home, ".cache")); err != nil {
		t.Fatal(err)
	}
	var out, errb strings.Builder
	if code := ServiceModes(home, uint32(os.Getuid()), &out, &errb); code != 0 {
		t.Fatalf("code %d: %s", code, errb.String())
	}
	for name, want := range map[string]os.FileMode{"managed-files": 0o755, ".local": 0o755, ".config": 0o700} {
		fi, _ := os.Stat(filepath.Join(home, name))
		if fi.Mode().Perm() != want {
			t.Errorf("%s mode %v, want %v", name, fi.Mode().Perm(), want)
		}
	}
	var st syscall.Stat_t
	if err := syscall.Stat("/tmp", &st); err == nil && st.Mode&0o002 == 0 {
		t.Error("the link target's mode changed")
	}
}

// TestConfigJSONCarriesWhatConfigLoadAccepts: a value config.Load reads
// (a whole-number float for an int, null for the default) is carried, and
// a renamed key under its new name, so a migrated box keeps the tuning it
// ran with; what Load refuses is still left behind.
func TestConfigJSONCarriesWhatConfigLoadAccepts(t *testing.T) {
	raw := `{"concurrent_sessions": 4.0, "llm_max_tokens": 2.5, "firecrawl_follow_redirects": false, "llm_fallback_model": null}`
	f, err := configJSON([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	cfg := config.Parse(f.data, "config.json")
	if len(cfg.Warnings) != 0 || cfg.ConcurrentSessions != 4 || cfg.RetryFollowRedirect || cfg.LLMFallbackModel != "" {
		t.Errorf("carried %s, which loads as sessions %d, follow %v, fallback %q (%v)",
			f.data, cfg.ConcurrentSessions, cfg.RetryFollowRedirect, cfg.LLMFallbackModel, cfg.Warnings)
	}
	rej := strings.Join(f.rejected, "\n")
	if !strings.Contains(rej, "llm_max_tokens (not a int") || !strings.Contains(rej, "firecrawl_follow_redirects (carried as retry_follow_redirects)") {
		t.Errorf("rejected:\n%s", rej)
	}
	// The explicit new key wins, as in config.Load.
	f, err = configJSON([]byte(`{"retry_follow_redirects": true, "firecrawl_follow_redirects": false}`))
	if err != nil || !config.Parse(f.data, "config.json").RetryFollowRedirect {
		t.Errorf("both keys: carried %s (%v)", f.data, err)
	}
}

// TestMainAnswersHelpAndNamesAStrayArgument: --help prints the usage and
// the procedure on stdout and exits 0; a stray argument is named.
func TestMainAnswersHelpAndNamesAStrayArgument(t *testing.T) {
	var out, errb strings.Builder
	if code := Main([]string{"--help"}, &out, &errb, nil); code != 0 || !strings.Contains(out.String(), "usage: lens migrate-layout") ||
		!strings.Contains(out.String(), "--resume") || errb.Len() != 0 {
		t.Errorf("--help = %d\nstdout:\n%s\nstderr:\n%s", code, out.String(), errb.String())
	}
	out.Reset()
	errb.Reset()
	if code := Main([]string{"--tag", "v2026.12.21.1", "extra"}, &out, &errb, nil); code != 2 || !strings.Contains(errb.String(), `unexpected argument "extra"`) {
		t.Errorf("stray argument = %d, stderr %q", code, errb.String())
	}
	errb.Reset()
	if code := Main([]string{"--bogus"}, &out, &errb, nil); code != 2 || !strings.Contains(errb.String(), "usage: lens migrate-layout") {
		t.Errorf("bad flag = %d, stderr %q", code, errb.String())
	}
}
