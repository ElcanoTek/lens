// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/ElcanoTek/lens/internal/migrate"
)

// lens migrate-layout refuses misuse before anything else, and anyone but
// root.
func TestMigrateLayoutRefusesMisuseAndNonRoot(t *testing.T) {
	for _, args := range [][]string{
		{"migrate-layout", "--resume", "--tag", "v2026.12.21.1"},
		{"migrate-layout", "--resume", "--from-source"},
		{"migrate-layout", "--tag", "v2026.12.21.1", "extra"},
		{"migrate-layout", "--bogus"},
	} {
		if got := run(args); got != 2 {
			t.Errorf("%v = %d, want 2", args, got)
		}
	}
	if os.Geteuid() != 0 {
		if got := run([]string{"migrate-layout", "--tag", "v2026.12.21.1"}); got != 2 {
			t.Errorf("as a user: %d, want 2", got)
		}
	}
}

// The service-side verbs run as the service account only: root gets 2
// before any path is read. As the service, export-config prints the file as
// data and the others take only absolute paths.
func TestServiceSideMigrationVerbs(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, ".env")
	if err := os.WriteFile(file, []byte("OPENROUTER_API_KEY=k\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	verbs := map[string][]string{
		"export-config":   {file},
		"copy-legacy-cli": {"--from", dir, "--to", filepath.Join(dir, "out")},
		"service-modes":   {"--home", dir},
	}
	if os.Geteuid() == 0 {
		var out, errb bytes.Buffer
		for verb, args := range verbs {
			var code int
			switch verb {
			case "export-config":
				code = exportConfigMain(args, &out, &errb)
			case "copy-legacy-cli":
				code = copyLegacyCLIMain(args, &out, &errb)
			case "service-modes":
				code = serviceModesMain(args, &out, &errb)
			}
			if code != 2 || out.Len() != 0 {
				t.Errorf("%s as root: %d %q", verb, code, out.String())
			}
		}
		return
	}
	var out, errb bytes.Buffer
	if code := exportConfigMain([]string{"--", file}, &out, &errb); code != 0 {
		t.Fatalf("export-config: %d %s", code, errb.String())
	}
	var ex migrate.Exported
	if err := json.Unmarshal(out.Bytes(), &ex); err != nil || ex.State != "ok" || ex.Data == "" {
		t.Fatalf("export-config printed %q (%v)", out.String(), err)
	}
	for _, bad := range [][]string{{"relative"}, {}, {file, file}} {
		if code := exportConfigMain(bad, &out, &errb); code != 2 {
			t.Errorf("export-config %v = %d", bad, code)
		}
	}
	if code := copyLegacyCLIMain([]string{"--from", "rel", "--to", dir}, &out, &errb); code != 2 {
		t.Errorf("copy-legacy-cli with a relative path = %d", code)
	}
	if code := serviceModesMain([]string{"--home", "rel"}, &out, &errb); code != 2 {
		t.Errorf("service-modes with a relative path = %d", code)
	}
	if code := serviceModesMain([]string{"--home", dir}, &out, &errb); code != 0 {
		t.Errorf("service-modes = %d: %s", code, errb.String())
	}
}
