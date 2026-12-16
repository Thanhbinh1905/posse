package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"

	"github.com/thanhbinh1905/posse/internal/store"
	"github.com/thanhbinh1905/posse/internal/taskplan"
)

type reportReviewTarget struct {
	ReportTaskID int64  `json:"report_task_id"`
	ReportDigest string `json:"report_digest"`
	ManifestJSON string `json:"manifest_json"`
}

func reportReviewPlanInputs(home string, project store.Project, report store.Task) ([]taskplan.Input, error) {
	if err := verifyReportBundle(home, project, report); err != nil {
		return nil, err
	}
	root := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(report.Seq))
	manifest, err := os.ReadFile(filepath.Join(root, reportBundleManifestName))
	if err != nil {
		return nil, err
	}
	reportBody, err := os.ReadFile(filepath.Join(root, "report.md"))
	if err != nil {
		return nil, err
	}
	var bundle reportBundleManifest
	if err := json.Unmarshal(manifest, &bundle); err != nil {
		return nil, err
	}
	target := reportReviewTarget{ReportTaskID: report.ID, ReportDigest: report.ReportDigest, ManifestJSON: string(manifest)}
	encoded, err := json.Marshal(target)
	if err != nil {
		return nil, err
	}
	files := map[string][]byte{
		"review/report.md":            reportBody,
		"review/report-manifest.json": manifest,
		"review/report-target.json":   encoded,
	}
	for _, attachment := range bundle.Files {
		if attachment.Path == "report.md" {
			continue
		}
		contents, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(attachment.Path)))
		if err != nil {
			return nil, err
		}
		files["review/attachments/"+attachment.Path] = contents
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	inputs := make([]taskplan.Input, 0, len(files)+1)
	for _, path := range paths {
		inputs = append(inputs, taskplan.Select("review-round-file", path, files[path]))
	}
	inputs = append(inputs, taskplan.Select("report-review-target", taskIDString(report.Seq), encoded))
	return inputs, nil
}

func reportReviewInstructions(target reportReviewTarget) string {
	return fmt.Sprintf("\n\nReview target: publication-bound Report Task t%d.\nReport bundle digest (SHA-256 of the exact manifest bytes): %s\nThe sealed Report, manifest and attachments are provided under {{review_dir}}/; attachments are under attachments/. Review these files only; do not edit them. The target binding is frozen in {{review_dir}}/report-target.json.\n", target.ReportTaskID, target.ReportDigest)
}

func isReportReviewTask(ctx context.Context, db *store.DB, task store.Task) (bool, error) {
	if task.Type != "review" || task.ReviewsTaskID == 0 {
		return false, nil
	}
	report, err := db.TaskByID(ctx, task.ProjectID, task.ReviewsTaskID)
	if err != nil {
		return false, err
	}
	return report.Type == "research" && (report.ReportKind == "spec" || report.ReportKind == "tickets"), nil
}
