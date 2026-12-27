// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package migrate

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"sort"
	"strings"

	"github.com/ElcanoTek/lens/internal/config"
	"github.com/ElcanoTek/lens/internal/dotenv"
	"github.com/ElcanoTek/lens/internal/envline"
)

// CarriedEnvKeys are the .env keys migration carries from the legacy home:
// settings of the service itself, which only the service's own processes
// read. Every environment lookup in the code is either here or in
// DroppedEnvKeys (TestEveryEnvironmentLookupIsClassified).
var CarriedEnvKeys = []string{
	"AUTH_ALLOW_INSECURE_HTTP", "AUTH_CLIENT_ID", "AUTH_CLIENT_SECRET", "AUTH_COOKIE_NAME",
	"AUTH_ISSUER_URL", "AUTH_LOGIN_URL", "AUTH_SIGNING_PREVIOUS_PUBKEYS", "AUTH_SIGNING_PUBKEY",
	"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY",
	"LENS_ACCESS_DB", "LENS_API_TOKEN_DB", "LENS_AUTH_COOKIE_SECURE", "LENS_AUTH_MODE",
	"LENS_MAX_PARALLEL_JOBS", "LENS_PUBLIC_URL", "LENS_SESSION_ABSOLUTE_SECONDS",
	"LENS_SESSION_IDLE_SECONDS", "LENS_SESSION_SECRET",
	"OPENROUTER_API_KEY", "SCRAPER_VERBOSE", "TYPESAFE_API_KEY",
}

// DroppedEnvKeys are the environment names the code reads that migration
// never carries from a legacy .env: root's own settings (its paths, the
// account it acts for, the deploy scripts' switches), what decides how a
// process loads or runs (PATH, HOME, LD_*, PYTHON_DOTENV_DISABLED), the
// image the service runs, and test switches. A key ending in "*" covers
// every key with that prefix.
var DroppedEnvKeys = []string{
	"LENS_HOME", "LENS_APP_DIR", "LENS_SRC_DIR", "LENS_APP_USER", "APP_USER",
	"EDITOR", "VISUAL", "LENS_UPDATE_*", "LENS_BOOTSTRAP_*", "LENS_DEEP_SCRAPE_IMAGE",
	"LENS_ALLOW_DOWNGRADE", "LENS_FROM_SOURCE", "LENS_KEEP_ROLLBACKS", "GITHUB_TOKEN", "GH_TOKEN",
	"PYTHON_DOTENV_DISABLED", "XDG_RUNTIME_DIR", "LD_*", "PATH", "HOME", "USER",
	"SUDO_UID", "SUDO_COMMAND", "LENS_TEST_*", "LENS_LIVE_TESTS", "LENS_RUNNER_CTTY_HELPER",
	"HELPER_*",
	// root's paths for lens migrate-layout (and the deploy scripts).
	"LENS_STATE_DIR", "LENS_CLI_TARGET", "LENS_MOTD_FILE", "LENS_L2_UNIT_DIR", "LENS_ETC_UNIT_DIR",
	"LENS_LIB_DIR", "LENS_LINGER_DIR", "LENS_CRON_SPOOL", "LENS_AT_SPOOL", "LENS_DEPLOY_TMP", "LENS_GIT_TEST_FILE_PROTOCOL",
}

// CarriedConfigFields are the config.json fields migration carries: tuning
// (models, concurrency, timeouts, retries, switches). Every other field, and
// every path, command, image or port field, is left out, so the service
// uses its default.
var CarriedConfigFields = []string{
	"concurrent_sessions", "llm_model", "llm_fallback_model", "llm_temperature", "llm_max_tokens",
	"llm_request_max_retries", "llm_request_timeout", "request_timeout", "max_retries", "retry_delay",
	"session_timeout", "user_agent", "min_content_length", "scrape_mode", "retry_follow_redirects",
	"skip_deep_retry_on_block", "deep_retry_enabled", "research_fallback_enabled", "research_model",
	"decision_model", "research_temperature", "research_max_tokens", "research_max_concurrent",
	"deep_scrape_startup_timeout", "deep_scrape_wait_after_load", "deep_scrape_keep_container",
	"deep_scrape_pull_policy", "reject_redirects",
	"ios_request_timeout", "ios_request_delay", "ios_max_concurrent", "ios_max_retries", "ios_retry_delay",
	"android_request_timeout", "android_request_delay", "android_max_concurrent", "android_max_retries",
	"android_retry_delay", "ctv_research_model", "ctv_research_temperature", "ctv_research_max_tokens",
	"ctv_classification_model", "ctv_classification_fallback_model", "ctv_classification_temperature",
	"ctv_classification_max_tokens", "ctv_max_concurrent", "ctv_request_delay", "ctv_max_retries",
	"ctv_retry_delay", "cache_enabled", "cache_ttl_days",
	"job_retention_days", "job_retention_threshold_gb", "prune_unreferenced_inputs",
}

// ResetConfigFields are config.Config's fields migration resets to their
// defaults: paths, commands, images, container names, ports and arguments.
var ResetConfigFields = []string{
	"input_csv_path", "output_csv_path", "progress_file_path", "log_file_path", "cache_db_path",
	"deep_scrape_podman_binary", "deep_scrape_image", "deep_scrape_container_name",
	"deep_scrape_port", "deep_scrape_vnc_port", "deep_scrape_extra_args",
}

// envFilter is how a legacy .env becomes the new one.
type envFilter struct {
	// app is the Lens home: relative database paths resolve against it.
	app string
	// real is app with its parent's root-owned symlinks resolved
	// (/opt -> /srv/opt): a path spelled through it is in the same home.
	real string
}

// filtered is a carried file: its new bytes and what was left out.
type filtered struct {
	data     []byte
	rejected []string
}

func inList(key string, list []string) bool {
	for _, k := range list {
		if pre, ok := strings.CutSuffix(k, "*"); ok {
			if strings.HasPrefix(key, pre) {
				return true
			}
		} else if k == key {
			return true
		}
	}
	return false
}

// hasControl is envline.HasControl: a character a .env reader ends a line at.
func hasControl(s string) bool { return envline.HasControl(s) }

// parseEnv reads a .env as Lens does (dotenv, no interpolation) and fails
// on a statement dotenv skipped: like python-dotenv it drops a line it
// cannot parse with no error (an unclosed quote swallows the lines after
// it), so a broken file would be carried, or accepted, with settings
// silently missing. The error names the line, never its text, which may
// hold a secret.
func parseEnv(raw []byte) ([]dotenv.Pair, error) {
	pairs, err := dotenv.Values(bytes.NewReader(raw), false)
	if err != nil {
		return nil, err
	}
	for _, b := range dotenv.ParseBindings(string(raw)) {
		if b.Error {
			return nil, fmt.Errorf("line %d does not parse", b.Original.Line)
		}
	}
	return pairs, nil
}

// env filters a legacy .env (data, read as text, never run): only
// CarriedEnvKeys, only values without control characters, and the database
// paths resolved against the Lens home (dbPath). It fails when a database
// path names a place under the home that migration retires.
func (f envFilter) env(name string, raw []byte) (filtered, error) {
	pairs, err := parseEnv(raw)
	if err != nil {
		return filtered{}, fmt.Errorf("%s does not parse: %w", name, err)
	}
	var out filtered
	var b strings.Builder
	for _, p := range pairs {
		key := p.Key
		switch {
		case !inList(key, CarriedEnvKeys):
			out.rejected = append(out.rejected, name+": "+safeName(key)+" (not a service setting migration carries)")
			continue
		case p.Value == nil:
			out.rejected = append(out.rejected, name+": "+key+" (no value)")
			continue
		case hasControl(*p.Value):
			out.rejected = append(out.rejected, name+": "+key+" (its value has a control character)")
			continue
		}
		value := *p.Value
		if dbKey(key) && name == ".env.shared" {
			out.rejected = append(out.rejected, name+": "+key+" ("+sharedDBReason+")")
			continue
		}
		if dbKey(key) {
			v, err := f.dbPath(key, value)
			if err != nil {
				return filtered{}, err
			}
			if v != value {
				out.rejected = append(out.rejected, name+": "+key+" (rewritten as "+v+")")
			}
			value = v
		}
		line, ok := envLine(key, value)
		if !ok {
			return filtered{}, &unwritableError{Key: key}
		}
		b.WriteString(line)
	}
	out.data = []byte(b.String())
	return out, nil
}

// dbKey is a database path setting: the access database step (step 8) moves
// the database it names, and only .env's.
func dbKey(key string) bool { return key == "LENS_ACCESS_DB" || key == "LENS_API_TOKEN_DB" }

// sharedDBReason is why a database path is not carried in .env.shared:
// lens serve's unit loads only .env, Lens's own commands load only .env,
// and step 8 reads and rewrites only .env, so a path there would be read by
// nothing and left pointing at a database step 8 moved.
const sharedDBReason = "Lens reads it only from .env; the access database step moves the database .env names"

// envLine is envline.Format: KEY='value' or KEY="value", the forms
// systemd's EnvironmentFile, POSIX shell words (lens internal
// migrate-access-db) and the service's dotenv all read as the same bytes;
// ok is false for a value with no such form (a backslash, ${, a single
// quote with a double quote, $ or backtick, a line break).
func envLine(key, value string) (line string, ok bool) { return envline.Format(key, value) }

// unwritableError is a carried setting whose value envLine cannot write so
// that every reader agrees on it.
type unwritableError struct {
	Key string
}

func (e *unwritableError) Error() string {
	return fmt.Sprintf("%s's value has %s: systemd, the shell and Lens's .env reader would each read it differently, "+
		"so migration cannot write it; spell the value out without them", e.Key, envline.Unportable)
}

// safeName is a key as it may be printed: control characters dropped.
func safeName(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, s)
}

// dbPathError is a database setting that resolves under the Lens home
// outside what migration carries: the database would be left in a retired
// tree. Preflight refuses it while the old box can still be fixed the usual
// way; at step 6 it is a stop with the way on.
type dbPathError struct {
	Key, Value, Resolved string
}

func (e *dbPathError) Error() string {
	return fmt.Sprintf("%s=%q resolves to %s, under the Lens home but not in managed-files/: migration would leave that database in a retired tree",
		e.Key, safeName(e.Value), e.Resolved)
}

// dbPath resolves a database path against the Lens home. The legacy default
// (<home>/data/access.db) becomes that absolute path, so the access
// database step finds it in the carried data/. A path elsewhere under the
// home is a *dbPathError unless it is under managed-files/, which is carried
// whole: anything else there would be left in a retired tree. A path
// outside the home is kept as written; only the service's processes use it.
func (f envFilter) dbPath(key, value string) (string, error) {
	resolved := value
	if !filepath.IsAbs(resolved) {
		resolved = filepath.Join(f.app, resolved)
	}
	resolved = filepath.Clean(resolved)
	if f.real != "" && f.real != f.app && atOrBelow(resolved, f.real) {
		rel, _ := filepath.Rel(f.real, resolved)
		resolved = filepath.Join(f.app, rel)
	}
	legacy := filepath.Join(f.app, "data", "access.db")
	switch {
	case key == "LENS_ACCESS_DB" && resolved == legacy:
		return legacy, nil
	case atOrBelow(resolved, filepath.Join(f.app, "managed-files")):
		return resolved, nil
	case atOrBelow(resolved, f.app):
		return "", &dbPathError{Key: key, Value: value, Resolved: resolved}
	}
	if !filepath.IsAbs(value) {
		return resolved, nil
	}
	return value, nil
}

// configJSON filters a legacy config.json: only CarriedConfigFields (a
// renamed key under its new name), each only when config.Load would accept
// its value (config.CheckValue). Anything else (an
// unknown or legacy key, a path, command, image or port field, a value of
// the wrong type) is left out and listed.
func configJSON(raw []byte) (filtered, error) {
	var in map[string]json.RawMessage
	if err := json.Unmarshal(raw, &in); err != nil {
		return filtered{rejected: []string{"config.json: the whole file (not a JSON object: " + safeName(err.Error()) + ")"}}, nil
	}
	var rejected []string
	// A renamed key is carried under its new name, as config.Load reads it.
	for old, key := range config.RenamedKeys {
		if v, ok := in[old]; ok {
			if _, explicit := in[key]; !explicit {
				in[key] = v
				delete(in, old)
				rejected = append(rejected, "config.json: "+old+" (carried as "+key+")")
			}
		}
	}
	fields := configFieldTypes()
	keys := make([]string, 0, len(in))
	for k := range in {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := map[string]json.RawMessage{}
	for _, k := range keys {
		typ, known := fields[k]
		switch {
		case inList(k, ResetConfigFields):
			rejected = append(rejected, "config.json: "+k+" (reset to its default: a path, command, image or port)")
			continue
		case !inList(k, CarriedConfigFields) || !known:
			rejected = append(rejected, "config.json: "+safeName(k)+" (not a tuning field migration carries)")
			continue
		}
		// Decoded as config.Load decodes it (a whole-number float for an
		// int, null for the default), so what Lens accepted is carried.
		if err := config.CheckValue(k, in[k]); err != nil {
			rejected = append(rejected, "config.json: "+k+" (not a "+typ.String()+": "+safeName(err.Error())+")")
			continue
		}
		var s string
		if json.Unmarshal(in[k], &s) == nil && hasControl(s) {
			rejected = append(rejected, "config.json: "+k+" (its value has a control character)")
			continue
		}
		out[k] = in[k]
	}
	data, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return filtered{}, err
	}
	return filtered{data: append(data, '\n'), rejected: rejected}, nil
}

// configFieldTypes maps config.json's keys to config.Config's field types.
func configFieldTypes() map[string]reflect.Type {
	out := map[string]reflect.Type{}
	t := reflect.TypeFor[config.Config]()
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "" || name == "-" {
			continue
		}
		out[name] = f.Type
	}
	return out
}
