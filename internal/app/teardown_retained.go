package app

import (
	"context"
	"errors"
	"fmt"
	"os"

	"github.com/thanhbinh1905/posse/internal/store"
)

func recordTeardownRetainedPath(ctx context.Context, db *store.DB, project store.Project, task store.Task, path string, cause error) error {
	if !errors.Is(cause, os.ErrPermission) {
		return cause
	}
	data := marshalJSON(map[string]string{"path": path, "error": cause.Error()})
	_, err := db.CreateNotice(ctx, store.Notice{
		ProjectID: project.ID, TaskID: task.ID, Kind: "teardown_path_retained",
		Summary:  fmt.Sprintf("Teardown could not remove %s: %v", path, cause),
		DataJSON: data,
	})
	return err
}
