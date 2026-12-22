package app

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/mattn/go-isatty"
	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
)

func (s *Service) writeTaskFile(ctx *axi.Context, taskName, path string) error {
	db, home, _, err := s.openInspectionDB(ctx.Context)
	if err != nil {
		return err
	}
	defer db.Close()
	project, err := s.projectForCWD(ctx.Context, db)
	if err != nil {
		return err
	}
	if !s.workerCaller(ctx.Context, home) {
		if err := s.requireLead(ctx.Context, db, project); err != nil {
			return err
		}
	}
	task, err := s.currentTask(ctx.Context, db, project, taskName)
	if err != nil {
		return err
	}
	files, err := db.TaskFiles(ctx.Context, task.ID)
	if err != nil {
		return err
	}
	contents, ok := files[path]
	if !ok {
		paths := make([]string, 0, len(files))
		for name := range files {
			paths = append(paths, name)
		}
		sort.Strings(paths)
		return cli.Fail("task_file_not_found", fmt.Sprintf("saved file %q is not listed for %s", path, taskIDString(task.Seq)), "Listed files: "+strings.Join(paths, ", "))
	}
	if file, ok := ctx.Out.(*os.File); ok && isatty.IsTerminal(file.Fd()) && (!utf8.Valid(contents) || bytes.IndexByte(contents, 0) >= 0) {
		return cli.Fail("binary_file_terminal", fmt.Sprintf("saved file %q is binary", path), "Redirect the output to a file instead of writing it to a terminal")
	}
	_, err = io.Copy(ctx.Out, bytes.NewReader(contents))
	return err
}

func briefSection(body, heading string) string {
	var section []string
	inside := false
	for _, line := range strings.Split(body, "\n") {
		if title, found := strings.CutPrefix(line, "## "); found {
			inside = strings.TrimSpace(title) == heading
			continue
		}
		if inside {
			section = append(section, line)
		}
	}
	return strings.TrimSpace(strings.Join(section, "\n"))
}
