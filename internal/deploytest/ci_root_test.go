// SPDX-License-Identifier: BUSL-1.1
// Copyright (c) 2026 ElcanoTek, Inc.

package deploytest

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// TestEveryRootOnlyTestRunsInCI: a test here that needs root (it calls
// runnertest.RequireRoot, skips unless os.Geteuid() is 0, or calls a helper
// that does, such as newL2Box) is skipped by CI's go test -race and runs only
// when a -test.run list in .github/workflows/tests.yml names it. Those lists
// are kept by hand, so a new root-only test left off one would never run.
func TestEveryRootOnlyTestRunsInCI(t *testing.T) {
	fset := token.NewFileSet()
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	funcs := map[string]*ast.FuncDecl{}
	for _, name := range files {
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Body != nil {
				funcs[fd.Name.Name] = fd
			}
		}
	}
	// rootOnly grows to a fixpoint: a function is root-only when its body
	// asks for root itself or calls a root-only function of this package.
	rootOnly := map[string]bool{}
	for changed := true; changed; {
		changed = false
		for name, fd := range funcs {
			if !rootOnly[name] && needsRoot(fd.Body, rootOnly) {
				rootOnly[name], changed = true, true
			}
		}
	}

	yml := read(t, ".github/workflows/tests.yml")
	lists := regexp.MustCompile(`-test\.run '([^']*)'`).FindAllStringSubmatch(yml, -1)
	runs := make([]*regexp.Regexp, 0, len(lists))
	for _, m := range lists {
		runs = append(runs, regexp.MustCompile(m[1]))
	}
	if len(runs) == 0 {
		t.Fatal("no -test.run list in tests.yml")
	}
	var missing []string
	for name := range rootOnly {
		if !strings.HasPrefix(name, "Test") {
			continue
		}
		listed := false
		for _, re := range runs {
			listed = listed || re.MatchString(name)
		}
		if !listed {
			missing = append(missing, name)
		}
	}
	sort.Strings(missing)
	if len(missing) > 0 {
		t.Errorf("root-only tests CI never runs (add them to a -test.run list in .github/workflows/tests.yml): %s", strings.Join(missing, ", "))
	}
	if !rootOnly["TestBootstrapInstallsReleaseFolders"] || !rootOnly["TestPythonEraUpdateReexecsIntoTheGoUpdate"] {
		t.Error("the root-only detection misses a known root-only test")
	}
}

// needsRoot: body calls RequireRoot or a root-only function, or has an
// if os.Geteuid() != 0 { ... t.Skip... } block.
func needsRoot(body *ast.BlockStmt, rootOnly map[string]bool) bool {
	found := false
	ast.Inspect(body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			switch fn := n.Fun.(type) {
			case *ast.Ident:
				found = found || rootOnly[fn.Name]
			case *ast.SelectorExpr:
				found = found || fn.Sel.Name == "RequireRoot"
			}
		case *ast.IfStmt:
			if c, ok := n.Cond.(*ast.BinaryExpr); ok && c.Op == token.NEQ && isGeteuid(c.X) && skips(n.Body) {
				found = true
			}
		}
		return !found
	})
	return found
}

func isGeteuid(e ast.Expr) bool {
	call, ok := e.(*ast.CallExpr)
	if !ok {
		return false
	}
	sel, ok := call.Fun.(*ast.SelectorExpr)
	return ok && sel.Sel.Name == "Geteuid"
}

func skips(b *ast.BlockStmt) bool {
	found := false
	ast.Inspect(b, func(n ast.Node) bool {
		if sel, ok := n.(*ast.SelectorExpr); ok && strings.HasPrefix(sel.Sel.Name, "Skip") {
			found = true
		}
		return !found
	})
	return found
}
