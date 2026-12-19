package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFailureRegistry(t *testing.T) {
	if len(failures) > 60 {
		t.Errorf("%d failure codes, limit 60", len(failures))
	}
	refusals := map[string]string{
		"merge_not_current": "I1", "merge_head_mismatch": "I1", "merge_checks_not_green": "I1", "merge_review_blocks": "I1",
		"discard_needs_quote": "I2", "work_unmerged": "I2",
		"sandbox_exists": "I3", "lead_exists": "I3", "lead_starting": "I3", "lead_workspace_conflict": "I3",
		"skills_unused": "I4", "merge_needs_approval": "I5",
	}
	for code, want := range refusals {
		if failures[code].invariant != want {
			t.Errorf("%s must name %s", code, want)
		}
	}
	used := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".git" || d.Name() == "vendor" || d.Name() == "testdata" || d.Name() == "node_modules" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		names := map[string]string{}
		for _, imp := range file.Imports {
			pkg := strings.Trim(imp.Path.Value, `"`)
			if pkg != "github.com/thanhbinh1905/posse/internal/cli" && pkg != "github.com/thanhbinh1905/posse/internal/axi" {
				continue
			}
			name := filepath.Base(pkg)
			if imp.Name != nil {
				name = imp.Name.Name
			}
			names[name] = filepath.Base(pkg)
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			switch fn := call.Fun.(type) {
			case *ast.SelectorExpr:
				id, ok := fn.X.(*ast.Ident)
				if !ok {
					return true
				}
				if names[id.Name] == "axi" && fn.Sel.Name == "Failure" {
					t.Errorf("%s: use cli.Fail", fset.Position(fn.Pos()))
				}
				if names[id.Name] != "cli" || fn.Sel.Name != "Fail" {
					return true
				}
			case *ast.Ident:
				if file.Name.Name != "cli" || fn.Name != "Fail" {
					return true
				}
			default:
				return true
			}
			var code string
			if lit, ok := call.Args[0].(*ast.BasicLit); ok {
				code, _ = strconv.Unquote(lit.Value)
			}
			if _, ok := failures[code]; !ok {
				t.Errorf("%s: expected a registered literal failure code, got %q", fset.Position(call.Pos()), code)
			}
			if !strings.HasSuffix(path, "_test.go") {
				used[code] = true
			}
			return true
		})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for code, row := range failures {
		if !used[code] {
			t.Errorf("unused failure code %q", code)
		}
		if row.reason == "" || row.wayOut == "" {
			t.Errorf("%s needs a reason and way out", code)
		}
		switch row.invariant {
		case "", "I1", "I2", "I3", "I4", "I5":
		default:
			t.Errorf("%s: invalid invariant %q", code, row.invariant)
		}
	}
}
