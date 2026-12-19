package app

import (
	"bytes"
	"testing"

	"github.com/thanhbinh1905/posse/internal/axi"
)

func TestUpdateHumanOutputGolden(t *testing.T) {
	var output bytes.Buffer
	ctx := &axi.Context{Out: &output}
	if err := renderUpdateCheckHuman(ctx, "v1.2.0", "v1.3.0"); err != nil {
		t.Fatal(err)
	}
	if got, want := output.String(), "Posse update\n  Current: v1.2.0\n  Latest:  v1.3.0\n"; got != want {
		t.Fatalf("update check output = %q, want %q", got, want)
	}
	output.Reset()
	if err := renderUpdateInstalledHuman(ctx, "v1.2.0", "v1.3.0", "/opt/posse", ""); err != nil {
		t.Fatal(err)
	}
	want := "Posse update\n  Current:  v1.2.0\n  Latest:   v1.3.0\n  Download: complete\n  Verify:   SHA-256 checksum passed\n  Installed: v1.3.0\n  Binary:    /opt/posse\nNext: installation and setup completed; restart agent sessions to load updated integrations.\nRun `posse update --integrations --check` to verify the installed setup.\n"
	if output.String() != want {
		t.Fatalf("update install output:\n%s\nwant:\n%s", output.String(), want)
	}
}
