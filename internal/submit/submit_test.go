// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package submit

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const spec = `{"categories": [{"name": "Sports", "type": "boolean", "question": "Is it about sports?"}]}`

func testRunner(t *testing.T) (*Runner, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	var out, errOut bytes.Buffer
	r := &Runner{
		Geteuid:    func() int { return 1000 },
		LookupUser: func(string) (int, int, error) { return 990, 990, nil },
		Executable: func() (string, error) { return "/opt/lens/bin/lens", nil },
		Exec:       func([]string, []string) error { t.Fatal("unexpected exec"); return nil },
		AppDir:     t.TempDir(), ServiceUser: "lens",
		Sleep:  func(time.Duration) { t.Fatal("unexpected wait") },
		Stdout: &out, Stderr: &errOut,
	}
	return r, &out, &errOut
}

func cliEntry(t *testing.T, filename string) string {
	t.Helper()
	entry := filepath.Join(t.TempDir(), "submit-cli")
	if err := os.Mkdir(entry, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, filename), []byte("Domain\nexample.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestClientWritesRequestAndReportsTheJob(t *testing.T) {
	r, out, _ := testRunner(t)
	entry := cliEntry(t, "my sites!.csv")
	cats := filepath.Join(entry, "categories.json")
	if err := os.WriteFile(cats, []byte(spec), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LENS_PUBLIC_URL", "https://lens.example.com/")
	r.Sleep = func(time.Duration) {
		raw, err := os.ReadFile(filepath.Join(entry, "request.json"))
		if err != nil {
			t.Fatal(err)
		}
		var req map[string]any
		_ = json.Unmarshal(raw, &req)
		var want map[string]any
		_ = json.Unmarshal([]byte(spec), &want)
		if req["input_file"] != "my sites_.csv" || req["mode"] != "ctv" || req["name"] != "CTV run" ||
			!reflect.DeepEqual(req["custom_categories"], want) || req["research_fallback"] != true ||
			req["deep_retry"] != false || req["llm_model"] != nil {
			t.Fatalf("request = %v", req)
		}
		if _, err := os.Stat(filepath.Join(entry, "my sites_.csv")); err != nil {
			t.Fatal("input not renamed")
		}
		if _, err := os.Stat(cats); err == nil {
			t.Fatal("categories file left behind")
		}
		_ = os.WriteFile(filepath.Join(entry, "result.json"), []byte(`{"job_id": "J1", "input_file": "my sites_.csv"}`), 0o600)
	}
	code := r.Main([]string{"--entry", entry, "--input", "my sites!.csv", "--ctv", "--no-deep", "--name", "CTV run", "--categories", cats})
	if code != 0 {
		t.Fatalf("code %d", code)
	}
	if got := out.String(); got != "Queued my sites_.csv as job J1 — https://lens.example.com/\n" {
		t.Fatalf("out %q", got)
	}
	if _, err := os.Stat(entry); err == nil {
		t.Fatal("entry not cleaned up")
	}
}

// The spool client's command-line form writes request.json into, and
// removes, an entry in the service's spool: root is refused before it
// touches the entry (R2, R11), on any layout.
func TestClientRefusesRoot(t *testing.T) {
	r, _, errOut := testRunner(t)
	r.Geteuid = func() int { return 0 }
	entry := cliEntry(t, "sites.csv")
	before, _ := os.ReadDir(entry)
	if code := r.Main([]string{"--entry", entry, "--input", "sites.csv"}); code != 1 || !strings.Contains(errOut.String(), "never as root") {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	after, err := os.ReadDir(entry)
	if err != nil || len(after) != len(before) {
		t.Fatalf("the entry changed: %v -> %v (%v)", before, after, err)
	}
}

func TestClientReportsRejection(t *testing.T) {
	r, out, errOut := testRunner(t)
	entry := cliEntry(t, "sites.csv")
	r.Sleep = func(time.Duration) {
		_ = os.WriteFile(filepath.Join(entry, "result.json"), []byte(`{"error": "bad file"}`), 0o600)
	}
	if code := r.Main([]string{"--entry", entry, "--input", "sites.csv"}); code != 1 {
		t.Fatalf("code %d", code)
	}
	if !strings.Contains(errOut.String(), "lens submit: rejected: bad file") || out.Len() != 0 {
		t.Fatalf("stderr %q", errOut)
	}
}

func TestClientRejectsInvalidCategoriesBeforeQueueing(t *testing.T) {
	r, _, errOut := testRunner(t)
	entry := cliEntry(t, "sites.csv")
	cats := filepath.Join(entry, "categories.json")
	_ = os.WriteFile(cats, []byte("{not json"), 0o600)
	if code := r.Main([]string{"--entry", entry, "--input", "sites.csv", "--categories", cats}); code != 1 {
		t.Fatalf("code %d", code)
	}
	if _, err := os.Stat(entry); err == nil {
		t.Fatal("entry kept")
	}
	if !strings.Contains(errOut.String(), cats+": Custom categories must be valid JSON.") {
		t.Fatalf("stderr %q", errOut)
	}
}

func TestClientTimesOutWhenTheServiceIsDown(t *testing.T) {
	r, _, errOut := testRunner(t)
	r.Sleep = func(time.Duration) { time.Sleep(20 * time.Millisecond) }
	entry := cliEntry(t, "sites.csv")
	if code := r.Main([]string{"--entry", entry, "--input", "sites.csv", "--timeout", "0.1"}); code != 2 {
		t.Fatalf("code %d", code)
	}
	if _, err := os.Stat(filepath.Join(entry, "request.json")); err != nil {
		t.Fatal("request not left for the service")
	}
	if !strings.Contains(errOut.String(), "is lens.service running?") {
		t.Fatalf("stderr %q", errOut)
	}
}

func TestOperatorArgumentErrors(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "sites.csv")
	_ = os.WriteFile(file, []byte("Domain\na.com\n"), 0o600)
	for _, tc := range []struct {
		args []string
		code int
		msg  string
	}{
		{nil, 2, "usage: lens submit FILE"},
		{[]string{"--name", "x"}, 2, "usage: lens submit FILE"},
		{[]string{filepath.Join(dir, "missing.csv")}, 1, "no such file"},
		{[]string{file, "--llm-model", "bad model; rm -rf"}, 2, "invalid model id"},
		{[]string{file, "--bogus"}, 2, "bogus"},
		{[]string{file, "extra"}, 2, "unexpected argument"},
		{[]string{file, "--categories", filepath.Join(dir, "nope.json")}, 1, "no such categories file"},
	} {
		r, _, errOut := testRunner(t)
		r.Geteuid = func() int { return 990 } // the service account, which may submit anywhere
		if code := r.Main(tc.args); code != tc.code || !strings.Contains(errOut.String(), tc.msg) {
			t.Errorf("%v: code %d, stderr %q", tc.args, code, errOut)
		}
	}
}

// Off the release-folder layout (an old-layout home, or none) root never
// submits: it does not write the service's spool entry or chown it, and
// never hands off with runuser or sudo -u (F-127 redesign, R6 and R11).
// Nothing is queued and nothing re-runs. An operator who is not root still
// re-runs under sudo, where root decides (a home closed to the operator
// looks like no layout at all); TestOperatorReRunsUnderSudo covers that.
func TestOperatorAsRootOffTheNewLayoutIsRefused(t *testing.T) {
	r, _, errOut := testRunner(t)
	r.Geteuid = func() int { return 0 }
	r.NewLayout = func() bool { return false }
	spool := filepath.Join(r.AppDir, "managed-files", "spool")
	if err := os.MkdirAll(spool, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "sites.csv")
	_ = os.WriteFile(file, []byte("Domain\na.com\n"), 0o600)
	if code := r.Main([]string{file}); code != 1 || !strings.Contains(errOut.String(), "runs only as the service account lens itself") {
		t.Fatalf("code %d stderr %q", code, errOut)
	}
	if entries, _ := os.ReadDir(spool); len(entries) != 0 {
		t.Fatalf("spool = %v", entries)
	}
}

func TestOperatorWithoutSpoolFails(t *testing.T) {
	r, _, errOut := testRunner(t)
	r.Geteuid = func() int { return 990 }
	file := filepath.Join(t.TempDir(), "sites.csv")
	_ = os.WriteFile(file, []byte("Domain\na.com\n"), 0o600)
	if code := r.Main([]string{file}); code != 1 || !strings.Contains(errOut.String(), "run lens update") {
		t.Fatalf("code %d %q", code, errOut)
	}
}

// An operator who is neither root nor the service re-runs the whole
// command under sudo, whatever the home looks like to it (a 0750 root:lens
// home is closed to an operator outside the group, so it reads as no layout
// at all): root decides there. The argument list is pinned whole: the
// preserved variables, the absolute file, the forwarded flags and the
// timeout.
func TestOperatorReRunsUnderSudo(t *testing.T) {
	r, _, _ := testRunner(t)
	r.NewLayout = func() bool { return false }
	dir := t.TempDir()
	file := filepath.Join(dir, "sites.csv")
	_ = os.WriteFile(file, []byte("Domain\na.com\n"), 0o600)
	t.Chdir(dir)
	var argv []string
	r.Exec = func(a, _ []string) error {
		argv = a
		return nil
	}
	if code := r.Main([]string{"sites.csv", "--no-research-fallback"}); code != 0 {
		t.Fatalf("code %d", code)
	}
	want := []string{"sudo", "--preserve-env=LENS_APP_DIR,LENS_APP_USER,LENS_HOME", "/opt/lens/bin/lens", "submit", file, "--no-research-fallback", "--timeout=30"}
	if !reflect.DeepEqual(argv, want) {
		t.Fatalf("argv %v", argv)
	}
}

// The service account submits in process on either layout: it writes its own
// spool entry, so it needs neither root nor sudo (it has no sudo rights).
// The entry is 0700 and the files in it 0640 (the service reads them, no one
// else), copies of the caller's input and categories.
func TestOperatorAsTheServiceUserRunsInProcess(t *testing.T) {
	for _, newLayout := range []bool{false, true} {
		r, out, _ := testRunner(t)
		spool := filepath.Join(r.AppDir, "managed-files", "spool")
		_ = os.MkdirAll(spool, 0o700)
		r.Geteuid = func() int { return 990 }
		r.NewLayout = func() bool { return newLayout }
		r.Exec = func(argv, _ []string) error {
			t.Fatalf("new layout %v: re-ran %v", newLayout, argv)
			return nil
		}
		t.Setenv("LENS_PUBLIC_URL", "")
		checked := false
		r.Sleep = func(time.Duration) {
			entries, _ := os.ReadDir(spool)
			entry := filepath.Join(spool, entries[0].Name())
			if !checked {
				checked = true
				if st, err := os.Lstat(entry); err != nil || !st.IsDir() || st.Mode().Perm() != 0o700 || !strings.HasPrefix(entries[0].Name(), "submit-") {
					t.Errorf("new layout %v: entry %s: %v %v", newLayout, entries[0].Name(), st, err)
				}
				input := filepath.Join(entry, "sites.csv")
				if st, err := os.Lstat(input); err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o640 {
					t.Errorf("new layout %v: sites.csv: %v %v", newLayout, st, err)
				} else if got, _ := os.ReadFile(input); string(got) != "Domain\na.com\n" {
					t.Errorf("new layout %v: sites.csv = %q", newLayout, got)
				}
				// The categories copy is folded into request.json (0600, the
				// service's) and removed before the wait.
				if _, err := os.Lstat(filepath.Join(entry, "categories.json")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("new layout %v: categories.json left in the entry", newLayout)
				}
				req := filepath.Join(entry, "request.json")
				st, err := os.Lstat(req)
				if err != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0o600 {
					t.Errorf("new layout %v: request.json: %v %v", newLayout, st, err)
				} else {
					var got struct {
						InputFile        string          `json:"input_file"`
						CustomCategories json.RawMessage `json:"custom_categories"`
					}
					raw, _ := os.ReadFile(req)
					if err := json.Unmarshal(raw, &got); err != nil || got.InputFile != "sites.csv" || len(got.CustomCategories) == 0 {
						t.Errorf("new layout %v: request.json %s (%v)", newLayout, raw, err)
					}
				}
			}
			_ = os.WriteFile(filepath.Join(entry, "result.json"), []byte(`{"job_id": "J2", "input_file": "sites.csv"}`), 0o600)
		}
		src := t.TempDir()
		file := filepath.Join(src, "sites.csv")
		_ = os.WriteFile(file, []byte("Domain\na.com\n"), 0o600)
		cats := filepath.Join(src, "cats.json")
		_ = os.WriteFile(cats, []byte(spec), 0o600)
		if code := r.Main([]string{file, "--categories", cats}); code != 0 || out.String() != "Queued sites.csv as job J2\n" || !checked {
			t.Fatalf("new layout %v: code %d %q", newLayout, code, out)
		}
	}
}

// A submit run from a shell that never loaded the instance's settings still
// points at the dashboard: the real submit path reads LENS_PUBLIC_URL from
// the home's .env (the configuration, not the caller's environment) and the
// queued line carries it.
func TestSubmitLoadsThePublicURLFromTheConfiguration(t *testing.T) {
	for _, newLayout := range []bool{false, true} {
		r, out, _ := testRunner(t)
		spool := filepath.Join(r.AppDir, "managed-files", "spool")
		_ = os.MkdirAll(spool, 0o700)
		_ = os.WriteFile(filepath.Join(r.AppDir, ".env"), []byte("OPENROUTER_API_KEY=x\nLENS_PUBLIC_URL=\"https://lens.example.com\"\n"), 0o600)
		t.Setenv("LENS_PUBLIC_URL", "")
		r.Geteuid = func() int { return 990 }
		r.NewLayout = func() bool { return newLayout }
		r.Sleep = func(time.Duration) {
			entries, _ := os.ReadDir(spool)
			_ = os.WriteFile(filepath.Join(spool, entries[0].Name(), "result.json"), []byte(`{"job_id": "J3", "input_file": "sites.csv"}`), 0o600)
		}
		file := filepath.Join(t.TempDir(), "sites.csv")
		_ = os.WriteFile(file, []byte("Domain\na.com\n"), 0o600)
		if code := r.Main([]string{file}); code != 0 || out.String() != "Queued sites.csv as job J3 \u2014 https://lens.example.com/\n" {
			t.Fatalf("new layout %v: code %d %q", newLayout, code, out)
		}
	}
}

// The decision model the caller picks reaches the job: the real submit
// path hands --decision-model through to the spool client (forward), which
// writes it into request.json for the service.
func TestSubmitForwardsTheDecisionModel(t *testing.T) {
	for _, newLayout := range []bool{false, true} {
		r, _, errOut := testRunner(t)
		spool := filepath.Join(r.AppDir, "managed-files", "spool")
		_ = os.MkdirAll(spool, 0o700)
		t.Setenv("LENS_PUBLIC_URL", "")
		r.Geteuid = func() int { return 990 }
		r.NewLayout = func() bool { return newLayout }
		var model *string
		r.Sleep = func(time.Duration) {
			entries, _ := os.ReadDir(spool)
			entry := filepath.Join(spool, entries[0].Name())
			if model == nil {
				var req struct {
					DecisionModel *string `json:"decision_model"`
				}
				raw, err := os.ReadFile(filepath.Join(entry, "request.json"))
				if err != nil || json.Unmarshal(raw, &req) != nil {
					t.Fatalf("new layout %v: request.json %s (%v)", newLayout, raw, err)
				}
				none := ""
				model = &none
				if req.DecisionModel != nil {
					model = req.DecisionModel
				}
			}
			_ = os.WriteFile(filepath.Join(entry, "result.json"), []byte(`{"job_id": "J4", "input_file": "sites.csv"}`), 0o600)
		}
		src := t.TempDir()
		file := filepath.Join(src, "sites.csv")
		_ = os.WriteFile(file, []byte("Domain\na.com\n"), 0o600)
		cats := filepath.Join(src, "cats.json")
		_ = os.WriteFile(cats, []byte(spec), 0o600)
		if code := r.Main([]string{file, "--categories", cats, "--decision-model", "~typesafe/jev-latest"}); code != 0 {
			t.Fatalf("new layout %v: code %d stderr %q", newLayout, code, errOut)
		}
		if model == nil {
			t.Fatalf("new layout %v: the client never wrote request.json", newLayout)
		}
		if *model != "~typesafe/jev-latest" {
			t.Fatalf("new layout %v: request.json decision_model = %q, want ~typesafe/jev-latest", newLayout, *model)
		}
	}
}

func TestEnvFileValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	_ = os.WriteFile(path, []byte("# LENS_PUBLIC_URL=no\nLENS_PUBLIC_URL='https://a.example'\r\nOTHER=x\n"), 0o600)
	if v, ok := envFileValue(path, "LENS_PUBLIC_URL"); !ok || v != "https://a.example" {
		t.Fatalf("%q %v", v, ok)
	}
	if _, ok := envFileValue(path, "MISSING"); ok {
		t.Fatal("missing key found")
	}
}

// Without --deep or --no-deep the request leaves deep_retry out, so the
// job gets this Lens's config.json default; either flag is sent as is.
func TestClientSendsDeepRetryOnlyWhenAsked(t *testing.T) {
	for _, tc := range []struct {
		flags []string
		want  any
		sent  bool
	}{
		{nil, nil, false},
		{[]string{"--deep"}, true, true},
		{[]string{"--no-deep"}, false, true},
		{[]string{"--deep", "--no-deep"}, false, true},
	} {
		r, _, _ := testRunner(t)
		entry := cliEntry(t, "sites.csv")
		var req map[string]any
		r.Sleep = func(time.Duration) {
			raw, err := os.ReadFile(filepath.Join(entry, "request.json"))
			if err != nil {
				t.Fatal(err)
			}
			_ = json.Unmarshal(raw, &req)
			_ = os.WriteFile(filepath.Join(entry, "result.json"), []byte(`{"job_id": "J1", "input_file": "sites.csv"}`), 0o600)
		}
		if code := r.Main(append([]string{"--entry", entry, "--input", "sites.csv"}, tc.flags...)); code != 0 {
			t.Fatalf("%v: code %d", tc.flags, code)
		}
		got, sent := req["deep_retry"]
		if sent != tc.sent || got != tc.want {
			t.Errorf("%v: deep_retry %v (sent %v), want %v (sent %v)", tc.flags, got, sent, tc.want, tc.sent)
		}
	}
}
