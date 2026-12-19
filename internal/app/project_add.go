package app

import (
	"github.com/thanhbinh1905/posse/internal/cli"
)

func applyProjectName(detected *detectedProject, requested string) error {
	if requested != "" {
		detected.Name = projectName(requested)
	}
	if detected.Name == "" {
		return cli.Fail("usage", "Project name cannot be empty", "Pass `--name <n>`")
	}
	return nil
}
