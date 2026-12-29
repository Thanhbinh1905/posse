package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/store"
)

// changeCandidateTargets resolves the commits a Change Task declared at done, or
// its branch tip where done recorded no head, for each changed repository.
func changeCandidateTargets(ctx context.Context, db *store.DB, project store.Project, change store.Task) ([]store.ReviewTarget, error) {
	if change.Branch == "" {
		return nil, fmt.Errorf("task %s has no branch", taskIDString(change.Seq))
	}
	heads, err := declaredHeads(ctx, db, change)
	if err != nil {
		return nil, err
	}
	members := []memberMerge{{target: repoTarget{Root: taskRepositoryRoot(project, change)}}}
	if project.Kind == store.ProjectKindWorkspace {
		if members, err = workspaceMembers(ctx, db, project, change); err != nil {
			return nil, err
		}
	}
	var targets []store.ReviewTarget
	for _, member := range members {
		if member.repo.State == store.TaskRepoUnchanged {
			continue
		}
		sha := heads[member.repo.Repo]
		if sha == "" {
			if sha, err = gitOutput(ctx, member.target.Root, "rev-parse", "--verify", "refs/heads/"+change.Branch+"^{commit}"); err != nil {
				return nil, err
			}
		}
		targets = append(targets, store.ReviewTarget{Repository: defaultValue(member.repo.Repo, project.Name), Commit: sha})
	}
	if len(targets) == 0 {
		return nil, fmt.Errorf("task %s has no changed repository", taskIDString(change.Seq))
	}
	return targets, nil
}

func fileSHA256(path string) (string, error) {
	contents, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(contents)
	return hex.EncodeToString(sum[:]), nil
}

func shortSHA(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// requireNoChangesRequested blocks Merge while the newest decisive Review
// verdict of the Change requests changes, until a later Review passes.
func requireNoChangesRequested(ctx context.Context, db *store.DB, task store.Task) error {
	verdicts, err := db.ReviewVerdictsFor(ctx, task.ID)
	if err != nil {
		return err
	}
	for _, verdict := range verdicts {
		if verdict.Verdict == store.ReviewChangesRequested {
			return cli.Fail("merge_review_blocks", fmt.Sprintf("Review %s requested changes and Merge needs a later pass; fix any open finding, then start a new Review Task with `review_of: %s`", noticeTaskID(ctx, db, task.ProjectID, verdict.TaskID), taskIDString(task.Seq)))
		}
		if verdict.Verdict == store.ReviewPass {
			break
		}
	}
	return nil
}

func reviewVerdictView(verdict store.ReviewVerdict, current bool) map[string]any {
	targets := make([]string, 0, len(verdict.Targets))
	for _, target := range verdict.Targets {
		targets = append(targets, target.Repository+"@"+target.Commit)
	}
	return map[string]any{
		"verdict": verdict.Verdict, "current": current, "targets": strings.Join(targets, ","), "report_sha256": verdict.ReportSHA256,
		"reviewer_launch": verdict.Reviewer.LaunchNumber, "reviewer_profile": verdict.Reviewer.Profile, "reviewer_model": verdict.Reviewer.ConfiguredModel,
	}
}
