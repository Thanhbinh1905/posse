package app

import (
	"os"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

const projectParkGrace = time.Hour

func projectParkReason() string {
	return "Lead is missing and no Worker is active; its Watch is paused. Run `posse up` in the Project folder to resume it."
}

func parkReason(project store.Project) string {
	if _, err := os.Stat(project.Root); os.IsNotExist(err) {
		return "The Project folder is gone. Put it back and run `posse up` there."
	}
	return projectParkReason()
}
