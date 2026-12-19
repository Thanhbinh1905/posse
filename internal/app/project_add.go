package app

import (
	"github.com/thanhbinh1905/posse/internal/axi"
)

func applyProjectName(detected *detectedProject, requested string) error {
	if requested != "" {
		detected.Name = projectName(requested)
	}
	if detected.Name == "" {
		return axi.Failure("project_name_required", "Project name cannot be empty", false, "Pass `--name <n>`")
	}
	return nil
}
