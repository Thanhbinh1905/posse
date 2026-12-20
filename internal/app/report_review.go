package app

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"

	"github.com/thanhbinh1905/posse/internal/store"
)

type reportReviewTarget struct {
	ReportTaskID int64  `json:"report_task_id"`
	ReportDigest string `json:"report_digest"`
	ManifestJSON string `json:"manifest_json"`
}

func reportReviewPlanInputs(ctx context.Context, db *store.DB, home string, project store.Project, report store.Task) ([]store.Input, error) {
	archivedFiles, err := db.TaskFiles(ctx, report.ID)
	if err != nil {
		return nil, err
	}
	if len(archivedFiles) > 0 {
		if err := verifyArchivedReportBundle(report, archivedFiles); err != nil {
			return nil, err
		}
	} else {
		if err := verifyReportBundle(home, project, report); err != nil {
			return nil, err
		}
		root := filepath.Join(home, "projects", project.Name, "tasks", taskIDString(report.Seq))
		archivedFiles, err = archivedTaskFiles(root)
		if err != nil {
			return nil, err
		}
	}
	manifest := archivedFiles[reportBundleManifestName]
	reportBody, ok := archivedFiles["report.md"]
	if !ok {
		return nil, fmt.Errorf("report bundle is missing report.md")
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
		contents, ok := archivedFiles[attachment.Path]
		if !ok {
			return nil, fmt.Errorf("report attachment %q is missing", attachment.Path)
		}
		files["review/attachments/"+attachment.Path] = contents
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	inputs := make([]store.Input, 0, len(files)+1)
	for _, path := range paths {
		inputs = append(inputs, store.Select("review-round-file", path, files[path]))
	}
	inputs = append(inputs, store.Select("report-review-target", taskIDString(report.Seq), encoded))
	return inputs, nil
}

func reportReviewInstructions(target reportReviewTarget) string {
	return fmt.Sprintf("\n\nReview target: publication-bound Report Task t%d.\nReport bundle digest (SHA-256 of the exact manifest bytes): %s\nThe sealed Report, manifest and attachments are provided under {{review_dir}}/; attachments are under attachments/. Review these files only; do not edit them. The target binding is frozen in {{review_dir}}/report-target.json.\n", target.ReportTaskID, target.ReportDigest)
}
