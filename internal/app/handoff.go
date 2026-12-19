package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/store"
)

const handoffMaxBytes = 16 * 1024

func handoffPath(home, project string) string {
	return filepath.Join(home, "projects", project, "handoff.md")
}

func handoffArchiveDir(home, project string) string {
	return filepath.Join(home, "projects", project, "handoff-archive")
}

func loadHandoff(home string, project store.Project) (string, string) {
	path := handoffPath(home, project.Name)
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return "", ""
	}
	if err != nil {
		return "", handoffLoadWarning(path, err.Error())
	}
	if !info.Mode().IsRegular() || info.Size() > handoffMaxBytes {
		return "", handoffLoadWarning(path, "the note is not a regular file or exceeds the size limit")
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", handoffLoadWarning(path, err.Error())
	}
	body, _, valid := parseHandoff(contents)
	if !valid {
		return "", handoffLoadWarning(path, "the note header is malformed or the body is empty")
	}
	return string(body), ""
}

func (s *Service) archiveStartedLeadHandoff(ctx context.Context, home string, project store.Project) error {
	if err := archiveHandoff(home, project); err != nil {
		message := handoffLoadWarning(handoffPath(home, project.Name), "the Lead started but archiving failed: "+err.Error())
		if _, notifyErr := s.herdrCall(ctx, "notification.show", map[string]any{"title": "Posse handoff needs attention", "body": message}); notifyErr != nil {
			return fmt.Errorf("archive Lead handoff: %w; show notification: %v", err, notifyErr)
		}
	}
	return nil
}

func archiveHandoff(home string, project store.Project) error {
	path := handoffPath(home, project.Name)
	contents, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read pending handoff for archive: %w", err)
	}
	_, generation, valid := parseHandoff(contents)
	if !valid {
		return fmt.Errorf("pending handoff changed before archive")
	}
	archiveDir := handoffArchiveDir(home, project.Name)
	if err := os.MkdirAll(archiveDir, 0o700); err != nil {
		return fmt.Errorf("create handoff archive: %w", err)
	}
	archivePath := filepath.Join(archiveDir, fmt.Sprintf("handoff-%04d.md", generation))
	if err := os.Link(path, archivePath); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return fmt.Errorf("archive handoff: %w", err)
		}
		archived, readErr := os.ReadFile(archivePath)
		if readErr != nil || string(archived) != string(contents) {
			return fmt.Errorf("handoff archive generation %d already contains a different note", generation)
		}
	}
	if err := os.Remove(path); err != nil {
		return fmt.Errorf("remove pending handoff after archiving: %w", err)
	}
	return nil
}

func parseHandoff(contents []byte) (body []byte, generation int, valid bool) {
	if len(contents) > handoffMaxBytes {
		return nil, 0, false
	}
	const opening = "<!-- posse-handoff\n"
	if !strings.HasPrefix(string(contents), opening) {
		return nil, 0, false
	}
	header, rest, found := strings.Cut(string(contents[len(opening):]), "\n-->\n\n")
	if !found {
		return nil, 0, false
	}
	fields := map[string]string{}
	for _, line := range strings.Split(header, "\n") {
		key, value, found := strings.Cut(line, ": ")
		if !found || key == "" || value == "" || fields[key] != "" {
			return nil, 0, false
		}
		fields[key] = value
	}
	for _, key := range []string{"written_at", "harness", "session", "generation"} {
		if fields[key] == "" {
			return nil, 0, false
		}
	}
	if len(fields) != 4 {
		return nil, 0, false
	}
	if _, err := time.Parse(time.RFC3339Nano, fields["written_at"]); err != nil {
		return nil, 0, false
	}
	for _, key := range []string{"harness", "session"} {
		value, err := strconv.Unquote(fields[key])
		if err != nil || strings.TrimSpace(value) == "" {
			return nil, 0, false
		}
	}
	generation, err := strconv.Atoi(fields["generation"])
	if err != nil || generation < 1 || strings.TrimSpace(rest) == "" {
		return nil, 0, false
	}
	return []byte(rest), generation, true
}

func handoffLoadWarning(path, reason string) string {
	return fmt.Sprintf("The pending handoff at %s was not consumed: %s. Inspect or repair the file, then restart the Lead.", path, reason)
}
