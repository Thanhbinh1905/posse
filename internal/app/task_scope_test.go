package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/thanhbinh1905/posse/internal/confine"
	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestTaskHarnessUnconfinedInspectsWrapperMarkerAndNoNewPrivs(t *testing.T) {
	for _, tc := range []struct {
		name              string
		status            string
		taskMarker        bool
		wrapperMarker     bool
		omitEnvironment   bool
		omitStatus        bool
		paneError         bool
		process           string
		wantUnconfined    bool
		wantInspectionErr bool
	}{
		{name: "wrapped process", taskMarker: true, wrapperMarker: true, status: "NoNewPrivs:\t1\n", process: "claude"},
		{name: "missing task marker", wrapperMarker: true, status: "NoNewPrivs:\t1\n", process: "claude", wantUnconfined: true},
		{name: "missing wrapper marker", taskMarker: true, status: "NoNewPrivs:\t1\n", process: "claude", wantUnconfined: true},
		{name: "NoNewPrivs disabled", taskMarker: true, wrapperMarker: true, status: "NoNewPrivs:\t0\n", process: "claude", wantUnconfined: true},
		{name: "missing NoNewPrivs", taskMarker: true, wrapperMarker: true, process: "claude", wantInspectionErr: true},
		{name: "unreadable environment", status: "NoNewPrivs:\t1\n", omitEnvironment: true, process: "claude", wantInspectionErr: true},
		{name: "unreadable status", taskMarker: true, wrapperMarker: true, omitStatus: true, process: "claude", wantInspectionErr: true},
		{name: "process inspection error", paneError: true, wantInspectionErr: true},
		{name: "unrecognized foreground process", process: "python3", wantInspectionErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			proc := filepath.Join(t.TempDir(), "proc")
			processDir := filepath.Join(proc, "42")
			if err := os.MkdirAll(processDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if !tc.omitEnvironment {
				var environment string
				if tc.taskMarker {
					environment += "POSSE_TASK_ID=task-marker\x00"
				}
				if tc.wrapperMarker {
					environment += confine.MarkerEnv + "=" + home + "\x00"
				}
				if err := os.WriteFile(filepath.Join(processDir, "environ"), []byte(environment), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if !tc.omitStatus {
				if err := os.WriteFile(filepath.Join(processDir, "status"), []byte(tc.status), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			previousProcRoot := procRoot
			procRoot = proc
			t.Cleanup(func() { procRoot = previousProcRoot })

			fake := herdr.NewFake()
			if tc.paneError {
				fake.Errors["pane.process_info"] = errors.New("inspection failed")
			} else {
				fake.Results["pane.process_info"] = json.RawMessage(fmt.Sprintf(`{"process_info":{"pane_id":"w2:p1","foreground_processes":[{"pid":42,"name":%q}]}}`, tc.process))
			}
			service := testService(home, fake)
			service.ConfineWorkers = true
			got, err := service.taskHarnessUnconfined(context.Background(), store.Task{ContainmentMarker: "task-marker"}, herdr.Pane{PaneID: "w2:p1"}, "strict", "claude")
			if got != tc.wantUnconfined || (err != nil) != tc.wantInspectionErr {
				t.Fatalf("taskHarnessUnconfined() = (%v, %v), want (%v, error=%v)", got, err, tc.wantUnconfined, tc.wantInspectionErr)
			}
		})
	}
}
