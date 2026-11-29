package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/thanhbinh1905/posse/internal/store"
)

func isPermissionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, os.ErrPermission) {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "permission denied") || strings.Contains(message, "operation not permitted")
}

func recordTeardownRetainedPath(ctx context.Context, db *store.DB, project store.Project, task store.Task, path string, cause error) error {
	if !isPermissionError(cause) {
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
