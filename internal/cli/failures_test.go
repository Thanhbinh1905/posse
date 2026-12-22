package cli

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestFailureRegistry(t *testing.T) {
	if len(failures) > 61 {
		t.Errorf("%d failure codes, limit 60", len(failures))
	}
	refusals := map[string]string{
		"merge_not_current": "I1", "merge_head_mismatch": "I1", "merge_checks_not_green": "I1", "merge_review_blocks": "I1",
		"discard_needs_quote": "I2", "work_unmerged": "I2",
		"sandbox_exists": "I3", "lead_exists": "I3", "lead_starting": "I3", "lead_workspace_conflict": "I3",
		"skills_unused": "I4", "merge_needs_approval": "I5",
	}
	used := map[string]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir("../..", func(path string, d fs.DirEntry, err error) error {
		if err != nil || !strings.HasSuffix(path, ".go") || d.IsDir() {
			return err
		}
		file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		constructor := "cli.Fail"
		if file.Name.Name == "cli" {
			constructor = "Fail"
		}
		for _, imp := range file.Imports {
			if imp.Name != nil && strings.HasSuffix(imp.Path.Value, `/internal/cli"`) {
				constructor = imp.Name.Name + ".Fail"
			}
		}
		for node := range ast.Preorder(file) {
			call, ok := node.(*ast.CallExpr)
			if !ok || types.ExprString(call.Fun) != constructor {
				continue
			}
			code, err := strconv.Unquote(types.ExprString(call.Args[0]))
			if _, ok := failures[code]; err != nil || !ok {
				t.Errorf("%s: expected a registered literal failure code, got %q", fset.Position(call.Pos()), code)
			}
			if !strings.HasSuffix(path, "_test.go") {
				used[code] = true
			}
		}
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
		if want := refusals[code]; row.invariant != want {
			t.Errorf("%s: invariant %q, want %q", code, row.invariant, want)
		}
	}
}
