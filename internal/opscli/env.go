// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package opscli

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/ElcanoTek/lens/internal/dotenv"
	"github.com/ElcanoTek/lens/internal/envline"
)

// secretLine is the bash CLI's awk filter: any line mentioning one of these
// words (in the key or the value) is shown as KEY=[REDACTED].
var secretLine = regexp.MustCompile(`TOKEN|KEY|SECRET|PASSWORD|PUBKEY`)

func (c *CLI) env(args []string) int {
	sub := "show"
	if len(args) > 0 {
		sub, args = args[0], args[1:]
	}
	switch sub {
	case "show", "":
		if c.Geteuid() != 0 {
			return c.reexecAsRoot("env", []string{"show"})
		}
		return c.envShow()
	case "edit":
		// lens env edit [FILE]: FILE (the home's .env.shared, say) only on
		// the new layout; the Lens home's .env without one.
		if len(args) > 1 {
			fmt.Fprintln(c.Stderr, "usage: lens env edit [FILE]")
			return 2
		}
		if c.Geteuid() != 0 {
			return c.reexecAsRoot("env", append([]string{"edit"}, args...))
		}
		if len(args) == 1 {
			return c.envEditFile(args[0])
		}
		return c.envEdit()
	case "dump0":
		// Internal (bootstrap.sh): KEY\0VALUE\0 for every bound key, so the
		// installer can reuse an existing .env without sourcing it as a
		// root shell script.
		if len(args) != 1 {
			fmt.Fprintln(c.Stderr, "usage: lens env dump0 FILE")
			return 2
		}
		path := absPath(args[0])
		if c.refuseFileHome("env dump0", path) {
			return 1
		}
		return c.envDump0(path)
	case "set":
		// Internal (bootstrap.sh): merge KEY=$KEY for each named key into
		// FILE. Values come from the environment, never argv, so they do not
		// show up in ps.
		if len(args) < 2 {
			fmt.Fprintln(c.Stderr, "usage: lens env set FILE KEY...")
			return 2
		}
		path := absPath(args[0])
		if c.refuseFileHome("env set", path) {
			return 1
		}
		return c.envSet(path, args[1:])
	default:
		fmt.Fprintln(c.Stderr, "usage: lens env [show|edit [FILE]]")
		return 1
	}
}

// envNamesFile reports whether env's arguments are a verb that acts on the
// FILE it names (set, dump0) rather than on LENS_APP_DIR's .env.
func envNamesFile(args []string) bool {
	return len(args) > 0 && (args[0] == "set" || args[0] == "dump0")
}

// refuseFileHome is the layout gate for env set and env dump0, asked of the
// folder of the file they were given (absolute), the home they really act
// on, not of LENS_APP_DIR. They never re-run under sudo: sudo would drop the
// KEY variables env set reads its values from. A caller who is not root acts
// with its own permissions only (a file in /tmp, the service reading the
// root:lens .env), so nothing is asked for it. Root is refused only on a
// broken release home, by RootRefusal's rule: the folder is LENS_APP_DIR, or
// has a releases/ folder, and is a root home on neither layout. Any other
// folder of root's (/root, /etc/lens) is no Lens home and is not refused.
func (c *CLI) refuseFileHome(cmd, path string) bool {
	if c.Geteuid() != 0 {
		return false
	}
	home := filepath.Dir(path)
	if err := c.brokenReleaseHome(home, home == absPath(c.appDir())); err != nil {
		fmt.Fprintf(c.Stderr, "lens %s: %v\n", cmd, err)
		return true
	}
	return false
}

func (c *CLI) missingEnv() int {
	fmt.Fprintf(c.Stderr, "%s missing — run bootstrap.sh\n", c.envFile())
	return 1
}

func (c *CLI) envShow() int {
	if !c.newLayout() {
		return c.refuseOldLayout("env show")
	}
	// Root's file: read it without following a link or blocking on a FIFO
	// all the same.
	raw, err := readConfig(c.envFile(), false)
	if err != nil {
		return c.missingEnv()
	}
	if err := RedactEnv(c.Stdout, bytes.NewReader(raw)); err != nil {
		fmt.Fprintf(c.Stderr, "lens env: %v\n", err)
		return 1
	}
	return 0
}

// RedactEnv copies a .env to w the way `lens env show` prints it: comments
// and lines without "=" are dropped, and any line mentioning TOKEN, KEY,
// SECRET, PASSWORD or PUBKEY becomes "KEY=[REDACTED]". The match is on the
// whole line, like the awk filter it replaces, so a key whose value merely
// contains one of the words is hidden too — erring towards hiding.
func RedactEnv(w io.Writer, r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(strings.TrimLeft(line, " \t"), "#") {
			continue
		}
		key, _, hasEq := strings.Cut(line, "=")
		switch {
		case secretLine.MatchString(line):
			if _, err := fmt.Fprintf(w, "%s=[REDACTED]\n", key); err != nil {
				return err
			}
		case hasEq:
			if _, err := fmt.Fprintln(w, line); err != nil {
				return err
			}
		}
	}
	return sc.Err()
}

func (c *CLI) envEdit() int {
	if !c.newLayout() {
		return c.refuseOldLayout("env edit")
	}
	return c.envEditRoot()
}

// envEditFile is `lens env edit FILE`: on the new layout, the Lens home's
// .env or .env.shared, both root's (lens migrate-layout names the second
// when a resume stops on it). It acts on nothing else, and on the old
// layout, where the service owns the home, on nothing at all.
func (c *CLI) envEditFile(arg string) int {
	path := absPath(arg)
	if !c.newLayout() {
		return c.refuseOldLayout("env edit")
	}
	if path != c.envFile() && path != filepath.Join(c.appDir(), ".env.shared") {
		fmt.Fprintf(c.Stderr, "lens env edit: %s is not %s or %s\n", path, c.envFile(), filepath.Join(c.appDir(), ".env.shared"))
		return 1
	}
	return c.envEditRootFile(path)
}

// utf8BOM is the byte-order mark Lens's dotenv skips and systemd and the
// shell read as part of the first key.
var utf8BOM = []byte("\xef\xbb\xbf")

// envTemplate starts a new .env on the new layout when there is none.
const envTemplate = "# Lens settings, one KEY=value per line (see .env.example). Apply with: lens restart\n"

// envEditRoot is `lens env edit` on the new layout. .env is root's there
// (root:lens 0640), so the editor never opens it: it edits a copy in root's
// private deploy directory, and the result is written back the one way root
// writes configuration (writeRootConfig). A missing .env starts from a
// template. An editor that fails leaves .env as it was. A leading
// byte-order mark is dropped from the copy and from what is written back
// (vim, for one, keeps a mark it read), since only one of the file's
// readers skips it.
func (c *CLI) envEditRoot() int { return c.envEditRootFile(c.envFile()) }

func (c *CLI) envEditRootFile(path string) int {
	current, err := readConfig(path, true)
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env edit: %v\n", err)
		return 1
	}
	if current == nil {
		current = []byte(envTemplate)
	}
	current = bytes.TrimPrefix(current, utf8BOM)
	gid, err := c.serviceGID()
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env edit: %v\n", err)
		return 1
	}
	tmp, err := c.deployTmpFile("env-edit-*")
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env edit: %v\n", err)
		return 1
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	_, err = tmp.Write(current)
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env edit: %v\n", err)
		return 1
	}
	editor := firstNonEmpty(c.Getenv("EDITOR"), "vi")
	if status := c.Run(context.Background(), append(strings.Fields(editor), tmp.Name())); status != 0 {
		fmt.Fprintf(c.Stderr, "lens env edit: the editor exited %d; %s left unchanged\n", status, path)
		return status
	}
	edited, err := readConfig(tmp.Name(), false)
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env edit: %v\n", err)
		return 1
	}
	if err := c.writeRootConfig(path, bytes.TrimPrefix(edited, utf8BOM), gid); err != nil {
		fmt.Fprintf(c.Stderr, "lens env edit: %v\n", err)
		return 1
	}
	return 0
}

// envDump0 prints FILE's bindings as KEY\0VALUE\0. As root it reads only
// a file in a root-trusted folder that is itself root-trusted (R1): root's,
// writable by no one else, without an ACL, the rule doctor holds .env to.
// A service-owned or group-writable .env in /opt/lens is the service's
// bytes, which a bootstrap re-run would otherwise import as its own
// settings. For anyone the file is opened without following a link or
// blocking on a FIFO, and must be a regular file of bounded size
// (readConfig).
func (c *CLI) envDump0(path string) int {
	if c.Geteuid() == 0 {
		if err := c.Trusted(filepath.Dir(path)); err != nil {
			fmt.Fprintf(c.Stderr, "lens env dump0: %s is not in a root-trusted folder, so root does not read it: %v\n", path, err)
			return 1
		}
		if _, err := os.Lstat(path); err == nil {
			if err := c.Trusted(path); err != nil {
				fmt.Fprintf(c.Stderr, "lens env dump0: %s is not a file only root can change, so root does not read it: %v\n", path, err)
				return 1
			}
		}
	}
	raw, err := readConfig(path, false)
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env dump0: %v\n", err)
		return 1
	}
	pairs, err := dotenv.Values(bytes.NewReader(raw), false)
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env dump0: %v\n", err)
		return 1
	}
	bw := bufio.NewWriter(c.Stdout)
	for _, p := range pairs {
		if p.Value == nil {
			continue
		}
		_, _ = bw.WriteString(p.Key + "\x00" + *p.Value + "\x00")
	}
	if err := bw.Flush(); err != nil {
		fmt.Fprintf(c.Stderr, "lens env dump0: %v\n", err)
		return 1
	}
	return 0
}

func (c *CLI) envSet(path string, keys []string) int {
	values := make([][2]string, 0, len(keys))
	for _, k := range keys {
		v, ok := c.LookupEnv(k)
		if !ok {
			fmt.Fprintf(c.Stderr, "lens env set: %s is not set in the environment\n", k)
			return 1
		}
		values = append(values, [2]string{k, v})
	}
	if c.Trusted(filepath.Dir(path)) == nil {
		return c.envSetRoot(path, values)
	}
	// Root writes configuration only into a root-trusted folder (R9): a
	// folder anyone else can write may hold their link or file at path.
	if c.Geteuid() == 0 {
		fmt.Fprintf(c.Stderr, "lens env set: %s is not in a root-trusted folder; root writes .env only on the release-folder layout\n", path)
		return 1
	}
	for _, kv := range values {
		if err := SetKey(path, kv[0], kv[1]); err != nil {
			fmt.Fprintf(c.Stderr, "lens env set: %v\n", err)
			return 1
		}
	}
	return 0
}

// envSetRoot is `lens env set` into a root-trusted directory (the new
// layout): the merged file is written once, the way root writes
// configuration (writeRootConfig), root:<service group> 0640.
func (c *CLI) envSetRoot(path string, values [][2]string) int {
	raw, err := readConfig(path, true)
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env set: %v\n", err)
		return 1
	}
	gid, err := c.serviceGID()
	if err != nil {
		fmt.Fprintf(c.Stderr, "lens env set: %v\n", err)
		return 1
	}
	text := string(raw)
	for _, kv := range values {
		if text, err = SetRootKeyContent(text, kv[0], kv[1]); err != nil {
			fmt.Fprintf(c.Stderr, "lens env set: %v\n", err)
			return 1
		}
	}
	if err := c.writeRootConfig(path, []byte(text), gid); err != nil {
		fmt.Fprintf(c.Stderr, "lens env set: %v\n", err)
		return 1
	}
	return 0
}

// SetKey writes key=value into the .env at path the way python-dotenv's
// set_key(quote_mode="always") did for the Python bootstrap: every existing
// binding of key is replaced in place by KEY='value' (backslashes and single
// quotes escaped as \\ and \'), every other line is kept byte for byte, and a
// missing key is appended, after a newline when the file did not end with one. A missing file is
// created. The rewrite goes through a temporary file in the same directory
// and a rename, with mode 0600.
func SetKey(path, key, value string) error {
	raw, err := os.ReadFile(path) //nolint:gosec // operator-chosen .env path
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	content := setKeyContent(string(raw), key, value)
	tmp, err := os.CreateTemp(filepath.Dir(path), ".env.tmp.*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.WriteString(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

// setKeyContent is SetKey's rewrite of a .env's text.
func setKeyContent(raw, key, value string) string {
	return setLineContent(raw, key, escapedLine(key, value))
}

// UnportableError is a value lens env set refuses on the new layout.
type UnportableError struct{ Key string }

func (e *UnportableError) Error() string {
	return e.Key + "'s value has " + envline.Unportable + ": systemd (lens serve), the shell (the access database " +
		"step) and Lens's .env reader (lens access, lens token) would each read it differently; nothing was written. " +
		"Spell the value out without them"
}

// SetRootKeyContent is `lens env set`'s rewrite of a .env's text on the new
// layout, where systemd (the unit's EnvironmentFile=), the shell (the
// access database step) and Lens's dotenv all read the file. The value is
// written as envline.Format writes it (KEY='value', or KEY="value" for one
// with a single quote), the form lens migrate-layout writes and holds a
// file to; a value with no such form is refused (UnportableError) rather
// than written in a form the readers disagree on. The statements are found
// as dotenv finds them (an export prefix, a quoted key, a bare key, a value
// over several lines), so every binding of key is replaced by the one line
// and none survives beside it; the rest is kept byte for byte, apart from a
// leading byte-order mark, which dotenv skips and the other readers do not.
func SetRootKeyContent(raw, key, value string) (string, error) {
	line, ok := envline.Format(key, value)
	if !ok {
		return "", &UnportableError{Key: key}
	}
	var out strings.Builder
	replaced := false
	for _, b := range dotenv.ParseBindings(raw) {
		text := b.Original.String
		if b.Key == nil || *b.Key != key {
			out.WriteString(text)
			continue
		}
		if !replaced {
			// The blank lines and indentation dotenv counts as part of
			// the statement stay.
			out.WriteString(text[:len(text)-len(strings.TrimLeft(text, " \t\r\n\v\f"))])
			out.WriteString(line)
			replaced = true
		}
	}
	if !replaced {
		if s := out.String(); s != "" && !strings.HasSuffix(s, "\n") {
			out.WriteString("\n")
		}
		out.WriteString(line)
	}
	return out.String(), nil
}

// escapedLine is KEY='value' with python-dotenv's escapes.
func escapedLine(key, value string) string {
	// The single-quoted dotenv value decodes \\ and \', so escape the
	// backslashes first, then the quotes; otherwise "a\\b" or a trailing "\"
	// (which would escape the closing quote) would not survive a re-read.
	escaped := strings.ReplaceAll(strings.ReplaceAll(value, `\`, `\\`), "'", `\'`)
	return key + "='" + escaped + "'\n"
}

// setLineContent replaces every binding of key in raw with lineOut, or
// appends it.
func setLineContent(raw, key, lineOut string) string {
	var out strings.Builder
	replaced := false
	lines := splitKeepNewline(raw)
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		k, rest, ok := bindingKey(line)
		if !ok || k != key {
			out.WriteString(line)
			continue
		}
		// A quoted value may continue over following lines; swallow them so
		// the old value does not survive as stray lines.
		if q := openQuote(rest); q != 0 {
			for !closesQuote(rest, q) && i+1 < len(lines) {
				i++
				rest += lines[i]
			}
		}
		out.WriteString(lineOut)
		replaced = true
	}
	if !replaced {
		if s := out.String(); s != "" && !strings.HasSuffix(s, "\n") {
			out.WriteString("\n")
		}
		out.WriteString(lineOut)
	}
	return out.String()
}

func splitKeepNewline(s string) []string {
	var out []string
	for s != "" {
		i := strings.IndexByte(s, '\n')
		if i < 0 {
			out = append(out, s)
			break
		}
		out = append(out, s[:i+1])
		s = s[i+1:]
	}
	return out
}

// bindingKey returns the key a .env line binds ("[export ]KEY = …") and the
// text after "=".
func bindingKey(line string) (key, rest string, ok bool) {
	t := strings.TrimLeft(line, " \t")
	if strings.HasPrefix(t, "export ") {
		t = strings.TrimLeft(t[len("export "):], " \t")
	}
	k, rest, ok := strings.Cut(t, "=")
	if !ok {
		return "", "", false
	}
	k = strings.TrimRight(k, " \t")
	if k == "" || strings.HasPrefix(k, "#") || strings.ContainsAny(k, " \t") {
		return "", "", false
	}
	return k, rest, true
}

func openQuote(rest string) byte {
	v := strings.TrimLeft(rest, " \t")
	if v != "" && (v[0] == '\'' || v[0] == '"') {
		return v[0]
	}
	return 0
}

// closesQuote reports whether the quoted value starting in rest is closed
// (an unescaped matching quote after the opening one).
func closesQuote(rest string, q byte) bool {
	v := strings.TrimLeft(rest, " \t")[1:]
	for i := 0; i < len(v); i++ {
		switch v[i] {
		case '\\':
			i++
		case q:
			return true
		}
	}
	return false
}
