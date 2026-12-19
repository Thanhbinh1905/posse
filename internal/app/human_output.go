package app

import (
	"fmt"

	"github.com/thanhbinh1905/posse/internal/axi"
)

func renderUpdateCheckHuman(ctx *axi.Context, current, latest string) error {
	fmt.Fprintf(ctx.Out, "Posse update\n  Current: %s\n  Latest:  %s\n", current, latest)
	return nil
}

func renderUpdateInstalledHuman(ctx *axi.Context, current, version, binary, backupWarning string) error {
	fmt.Fprintf(ctx.Out, "Posse update\n  Current:  %s\n  Latest:   %s\n  Download: complete\n  Verify:   SHA-256 checksum passed\n  Installed: %s\n  Binary:    %s\n", current, version, version, binary)
	if backupWarning != "" {
		fmt.Fprintf(ctx.Out, "  Warning: %s\n", backupWarning)
	}
	fmt.Fprintln(ctx.Out, "Next: installation and setup completed; restart agent sessions to load updated integrations.")
	fmt.Fprintln(ctx.Out, "Run `posse update --integrations --check` to verify the installed setup.")
	return nil
}
