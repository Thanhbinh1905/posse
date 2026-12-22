package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/store"
)

// RunEvent must never turn an observation failure into a harness refusal.
func (s *Service) RunEvent(input io.Reader, args []string) int {
	if len(args) < 2 {
		return 0
	}
	source, name := args[0], args[1]
	var raw []byte
	if len(args) > 2 {
		raw = []byte(args[2])
	} else if source == "herdr" {
		raw = []byte(os.Getenv("HERDR_PLUGIN_EVENT_JSON"))
	} else {
		raw, _ = io.ReadAll(io.LimitReader(input, 4<<20))
	}
	kind, skill := harness.Map(source, name, raw)
	pane := os.Getenv("HERDR_PANE_ID")
	if source == "herdr" {
		var event struct {
			Data struct {
				PaneID string `json:"pane_id"`
			} `json:"data"`
		}
		if json.Unmarshal(raw, &event) == nil && event.Data.PaneID != "" {
			pane = event.Data.PaneID
		}
	}
	home, err := s.homePath()
	if err != nil {
		return 0
	}
	db, err := store.OpenEventStore(home)
	if err != nil {
		return 0
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	project, task := os.Getenv("POSSE_PROJECT"), os.Getenv("POSSE_TASK")
	if nudge := harness.Nudge(source, name, raw); kind == "turn_end" && task != "" && nudge != "" && os.Getenv(eventRetryEnv) == "" {
		if claimed, _ := db.ClaimNudge(ctx, source, project, task, pane); claimed {
			fmt.Print(nudge)
			return 0
		}
	}
	err = db.RecordHarnessEvent(ctx, source, kind, skill, project, task, pane, string(raw))
	if os.Getenv(eventRetryEnv) == "" {
		if store.IsBusy(err) && posseExecutable(executablePath) {
			_ = retryEventDetached(args, raw)
		}
		return 0
	}
	for range 60 {
		if !store.IsBusy(err) {
			break
		}
		retryCtx, cancel := context.WithTimeout(context.Background(), time.Second)
		err = db.RecordHarnessEvent(retryCtx, source, kind, skill, project, task, pane, string(raw))
		cancel()
	}
	return 0
}

const eventRetryEnv = "POSSE_EVENT_RETRY"

// retryEventDetached records the event in a new session, because a harness
// stops a hook after 2 seconds and a write lock can last longer.
func retryEventDetached(args []string, raw []byte) error {
	input, err := os.CreateTemp("", "posse-event-*")
	if err != nil {
		return err
	}
	defer input.Close()
	defer os.Remove(input.Name())
	if _, err := input.Write(raw); err != nil {
		return err
	}
	if _, err := input.Seek(0, io.SeekStart); err != nil {
		return err
	}
	retry := exec.Command(executablePath, append([]string{"_event"}, args...)...)
	retry.Env, retry.Stdin = append(os.Environ(), eventRetryEnv+"=1"), input
	retry.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	return retry.Start()
}
