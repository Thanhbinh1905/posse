package app

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
	"golang.org/x/sys/unix"
)

// mergeMember returns the new target ref of a local merge.
func (s *Service) mergeMember(ctx context.Context, db *store.DB, cfg config.Config, task store.Task, m mergeMember) (string, error) {
	if m.task.MergeMode == "local" {
		return mergeLocalMember(ctx, m)
	}
	if m.task.PRURL == "" {
		return "", cli.Fail("merge_not_current", m.label()+"no pull request was declared at done", "Ask the Worker to publish its PR and signal done with `--pr <url>`")
	}
	forge, err := forgeForRepository(ctx, m.project.Root, cfg, m.name)
	if err != nil {
		return "", err
	}
	if forge.Kind == "gitlab" && cfg.Defaults.MergeMethod == "rebase" {
		return "", cli.Fail("gh_failed", "GitLab cannot use defaults.merge_method = rebase for pushed Task branches", "Set defaults.merge_method to squash or merge for this Project")
	}
	number, err := forgeReference(m.task.PRURL, forge)
	if err != nil {
		return "", cli.Fail("usage", m.label()+err.Error())
	}
	state, head, title, err := viewPullRequest(ctx, forge, m.project.Root, m.task.PRURL, number)
	if err != nil {
		return "", cli.Fail("gh_failed", m.label()+"could not read the pull request head: "+err.Error(), forgeLoginFix(forge)).WithRetry(true)
	}
	switch strings.ToUpper(state) {
	case "MERGED":
		return "", nil
	case "CLOSED":
		return "", cli.Fail("pr_state_changed", m.label()+"the pull request was closed without merging")
	}
	if head != m.head {
		return "", cli.Fail("merge_head_mismatch", m.label()+"pull request head "+shortSHA(head)+" is not the head "+shortSHA(m.head)+" declared at done")
	}
	observation, err := memberObservation(ctx, db, task, m)
	if err != nil {
		return "", err
	}
	if observation.HeadSHA == m.head && (observation.Mergeable == "BEHIND" || observation.Mergeable == "CONFLICTING") {
		return "", errMergeDeferred
	}
	if !observationReady(observation, m.task.PRURL, m.head) {
		return "", cli.Fail("merge_checks_not_green", m.label()+"required checks are not green at the declared head "+shortSHA(m.head))
	}
	if m.task.MergeMode == "greenhouse" {
		if err := greenhouseCIReady(ctx, s.Home, m.task.WorktreePath, m.head); err != nil {
			return "", cli.Fail("gh_failed", m.label()+err.Error(), "Wait for the Worker's Greenhouse run to reach ci-ready at the declared head")
		}
	}
	method := defaultValue(cfg.Defaults.MergeMethod, "squash")
	var command string
	var mergeArgs []string
	if forge.Kind == "gitlab" {
		command, mergeArgs = "glab", []string{"mr", "merge", strconv.Itoa(number), "--repo", "https://" + forge.Host + "/" + forge.Path, "--sha", m.head, "--yes", "--auto-merge=false"}
		if method == "squash" {
			mergeArgs = append(mergeArgs, "--squash", "--squash-message", mergeCommitSubject(title, number))
		}
	} else {
		command, mergeArgs = "gh", []string{"pr", "merge", m.task.PRURL, "--" + method, "--match-head-commit", m.head}
		if method == "squash" {
			mergeArgs = append(mergeArgs, "--subject", mergeCommitSubject(title, number))
		}
	}
	if output, err := commandOutputArgs(ctx, m.project.Root, command, mergeArgs...); err != nil && !strings.Contains(strings.ToLower(output), "already") {
		return "", cli.Fail("gh_failed", m.label()+"the forge did not merge the pull request: "+strings.TrimSpace(output+" "+err.Error()), forgeLoginFix(forge)).WithRetry(true)
	}
	return "", nil
}

func viewPullRequest(ctx context.Context, forge repositoryForge, root, url string, number int) (state, head, title string, err error) {
	if forge.Kind == "gitlab" {
		mr, err := gitlabMR(ctx, forge, number)
		return mr.State, mr.SHA, mr.Title, err
	}
	output, err := commandOutputArgs(ctx, root, "gh", "pr", "view", url, "--json", "state,headRefOid,title")
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %s", err, strings.TrimSpace(output))
	}
	var view struct {
		State      string `json:"state"`
		HeadRefOID string `json:"headRefOid"`
		Title      string `json:"title"`
	}
	if err := json.Unmarshal([]byte(output), &view); err != nil || view.HeadRefOID == "" {
		return "", "", "", fmt.Errorf("gh pr view returned no head: %s", strings.TrimSpace(output))
	}
	return view.State, view.HeadRefOID, view.Title, nil
}

func memberObservation(ctx context.Context, db *store.DB, task store.Task, m mergeMember) (store.PRObservation, error) {
	var observation store.PRObservation
	var err error
	if m.repo == nil {
		observation, err = db.LatestPRObservation(ctx, task.ID)
	} else {
		observation, err = db.LatestMemberPRObservation(ctx, task.ID, m.name)
	}
	if store.IsNotFound(err) {
		return store.PRObservation{}, nil
	}
	return observation, err
}

func observationReady(observation store.PRObservation, url, head string) bool {
	return observation.PRURL == url && observation.HeadSHA == head && observation.State == "OPEN" &&
		decodeChecks(observation.Checks).State == "SUCCESS" && observation.Mergeable == "MERGEABLE" &&
		observation.Review != "CHANGES_REQUESTED" && observation.Review != "REVIEW_REQUIRED"
}

// greenhouseCIReady reads the worktree's latest Greenhouse run through its AXI
// interface and accepts it only at ci-ready with head delivered.
func greenhouseCIReady(ctx context.Context, home, worktree, head string) error {
	binary, err := greenhouseBinary(home)
	if err != nil {
		return err
	}
	command := exec.CommandContext(ctx, binary, "axi")
	command.Dir, command.Stdin = worktree, strings.NewReader(`{"version":2,"op":"inspect"}`)
	var stderr bytes.Buffer
	command.Stderr = &stderr
	output, err := command.Output()
	if err != nil {
		return fmt.Errorf("greenhouse axi inspect: %w: %s", err, strings.TrimSpace(stderr.String()))
	}
	var inspected struct {
		Run struct {
			Status    string `json:"status"`
			Candidate string `json:"candidate"`
		} `json:"run"`
		Delivery struct {
			Current    bool   `json:"current"`
			PushedHead string `json:"pushed_head"`
		} `json:"delivery"`
	}
	if err := json.Unmarshal(output, &inspected); err != nil {
		return fmt.Errorf("decode greenhouse axi inspect: %w", err)
	}
	if inspected.Run.Status != "ci-ready" || !inspected.Delivery.Current || inspected.Run.Candidate != head && inspected.Delivery.PushedHead != head {
		return fmt.Errorf("the Greenhouse run is %q with candidate %s, not ci-ready at %s", inspected.Run.Status, shortSHA(inspected.Run.Candidate), shortSHA(head))
	}
	return nil
}

func mergeLocalMember(ctx context.Context, m mergeMember) (string, error) {
	root := m.project.Root
	if tip, err := gitOutput(ctx, m.mirror, "rev-parse", "refs/heads/"+m.task.Branch); err == nil && tip != m.head {
		return "", cli.Fail("merge_head_mismatch", m.label()+"Task branch "+shortSHA(tip)+" is not the head "+shortSHA(m.head)+" declared at done")
	}
	lock, err := acquireRepositorySyncLock(ctx, root)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = unix.Flock(int(lock.Fd()), unix.LOCK_UN)
		_ = lock.Close()
	}()
	if m.mirror != root {
		if _, err := gitFetch(ctx, root, m.mirror, m.head); err != nil {
			return "", err
		}
	}
	target := taskTargetBranch(m.project, m.task)
	targetRef := "refs/heads/" + target
	if err := ensureLocalTaskTarget(ctx, m.project, m.task); err != nil {
		return "", cli.Fail("git_failed", m.label()+"could not update target branch "+target+": "+err.Error()).WithRetry(true)
	}
	old, _ := gitOutput(ctx, root, "rev-parse", "--verify", "--quiet", targetRef)
	if old != "" && gitAncestor(ctx, root, m.head, old) {
		return old, nil
	}
	worktrees, err := gitOutput(ctx, root, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	if worktreeHasBranch(worktrees, target) {
		branch, err := gitOutput(ctx, root, "branch", "--show-current")
		if err != nil {
			return "", err
		}
		if branch != target {
			return "", cli.Fail("merge_target_busy", m.label()+"target branch "+target+" is checked out in another worktree", "Switch the Project checkout to "+target+" and retry")
		}
		reason, err := rootGitIntegrationBlockReason(ctx, root, targetRef, m.head)
		if err != nil {
			return "", err
		}
		if reason != "" {
			return "", cli.Fail("merge_target_busy", m.label()+reason, "Commit or move the local changes in the Project checkout, then retry")
		}
		if _, err := gitOutput(ctx, root, "merge", "--no-edit", m.head); err != nil {
			_, _ = gitOutput(ctx, root, "merge", "--abort")
			return "", errMergeDeferred
		}
		return gitOutput(ctx, root, "rev-parse", targetRef)
	}
	next := m.head
	if old != "" && !gitAncestor(ctx, root, old, m.head) {
		next, err = mergeInTemporaryWorktree(ctx, root, old, m.head)
		if err != nil {
			return "", err
		}
	}
	if _, err := gitOutput(ctx, root, "update-ref", targetRef, next, old); err != nil {
		return "", cli.Fail("merge_target_busy", m.label()+"target branch "+target+" moved during the merge: "+err.Error()).WithRetry(true)
	}
	return next, nil
}

func mergeInTemporaryWorktree(ctx context.Context, root, base, head string) (string, error) {
	dir, err := os.MkdirTemp("", "posse-merge-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if _, err := gitOutput(ctx, root, "worktree", "add", "--detach", dir, base); err != nil {
		return "", err
	}
	defer func() { _, _ = gitOutput(context.WithoutCancel(ctx), root, "worktree", "remove", "--force", dir) }()
	if _, err := gitOutput(ctx, dir, "merge", "--no-edit", head); err != nil {
		_, _ = gitOutput(ctx, dir, "merge", "--abort")
		return "", errMergeDeferred
	}
	return gitOutput(ctx, dir, "rev-parse", "HEAD")
}

// queueRefresh asks the Worker once per target head to update a member that
// is behind its target or conflicts.
func (s *Service) queueRefresh(ctx context.Context, db *store.DB, task store.Task, m mergeMember) error {
	target := taskTargetBranch(m.project, m.task)
	targetHead, _ := gitOutput(ctx, m.project.Root, "rev-parse", "refs/heads/"+target)
	if m.task.MergeMode != "local" {
		if output, err := gitOutput(ctx, m.project.Root, "ls-remote", "origin", "refs/heads/"+target); err == nil {
			targetHead, _, _ = strings.Cut(output, "\t")
		}
	}
	next := "then `posse signal done`"
	switch m.task.MergeMode {
	case "pr":
		next = "run `posse publish`, then `posse signal done`"
	case "greenhouse":
		next = "run the Greenhouse pipeline, then `posse signal done`"
	}
	body := fmt.Sprintf("%sYour branch is behind `%s` (`%s`) or conflicts. Update it, %s.", m.label(), target, shortSHA(targetHead), next)
	return db.QueueMessageOnce(ctx, task.ID, body)
}

func (s *Service) raiseMergeReady(ctx context.Context, db *store.DB, project store.Project) error {
	cfg, err := config.LoadReadOnly(s.Home, project.Name)
	if err != nil {
		return configError(err)
	}
	tasks, err := db.Tasks(ctx, project.ID, false)
	if err != nil {
		return err
	}
	for _, task := range tasks {
		if task.Type != "change" || task.State != store.StateActive || !task.Done() || task.Merged() {
			continue
		}
		members, err := s.mergeMembers(ctx, db, project, task)
		if err != nil {
			continue
		}
		var heads []string
		ready := false
		noCI := false
		for _, m := range members {
			if !m.changed {
				continue
			}
			heads = append(heads, m.name+"="+m.head)
			if m.merged() || m.task.MergeMode == "local" {
				ready = true
				continue
			}
			observation, err := memberObservation(ctx, db, task, m)
			if err != nil || !observationReady(observation, m.task.PRURL, m.head) {
				ready = false
				break
			}
			noCI = noCI || decodeChecks(observation.Checks).NoCI
			ready = true
		}
		if !ready || requireNoChangesRequested(ctx, db, task) != nil {
			continue
		}
		key := strings.Join(heads, ",")
		exists, err := db.NoticeOnceExists(ctx, task.ID, "merge_ready", key)
		if err != nil {
			return err
		}
		if !exists && slices.ContainsFunc(members, func(m mergeMember) bool {
			return m.changed && !m.merged() && m.task.MergeMode == "greenhouse" && greenhouseCIReady(ctx, s.Home, m.task.WorktreePath, m.head) != nil
		}) {
			continue
		}
		readySummary := task.Title + " is ready to merge " + shortHeads(heads)
		if noCI {
			readySummary += "; no CI configured; needs the User's approval"
		}
		summary := s.unusedRoleSkillsSummary(ctx, db, project, task, readySummary)
		data := map[string]any{"once_key": key, "heads": heads}
		if len(members) == 1 && members[0].repo == nil {
			data["head_sha"] = members[0].head
		}
		if err := db.RecordMergeReady(ctx, store.Notice{ProjectID: project.ID, TaskID: task.ID, Summary: summary, DataJSON: marshalJSON(data), CreatedAt: time.Now().UnixMilli()}, key, task.Title, cfg.Autonomy.Merge == "auto" && !noCI); err != nil {
			return err
		}
	}
	return nil
}

func shortHeads(heads []string) string {
	short := make([]string, 0, len(heads))
	for _, head := range heads {
		name, sha, _ := strings.Cut(head, "=")
		if name == "" {
			short = append(short, "head "+shortSHA(sha))
		} else {
			short = append(short, name+" at "+shortSHA(sha))
		}
	}
	return strings.Join(short, ", ")
}

func (s *Service) mergeResult(task store.Task, members []mergeMember, outcome, blockedMember string, cause error, help string) axi.Object {
	state := outcome
	if outcome == "partial" || outcome == "deferred" {
		state = "merging"
	}
	result := axi.Object{{Key: "task", Value: taskIDString(task.Seq)}, {Key: "state", Value: state}}
	if outcome != state {
		result = append(result, axi.Field{Key: "outcome", Value: outcome})
	}
	if len(members) == 1 && members[0].repo == nil {
		result = append(result, axi.Field{Key: "head", Value: members[0].head})
		if task.PRURL != "" {
			result = append(result, axi.Field{Key: "pr_url", Value: task.PRURL})
		}
		if task.MergedRef != "" {
			result = append(result, axi.Field{Key: "merged_ref", Value: task.MergedRef})
		}
	} else {
		rows := make([]any, 0, len(members))
		for _, m := range members {
			rows = append(rows, axi.Object{{Key: "repo", Value: m.name}, {Key: "mode", Value: m.repo.MergeMode}, {Key: "state", Value: m.repo.State}, {Key: "pr_url", Value: m.repo.PRURL}, {Key: "gated_sha", Value: m.repo.GatedSHA}})
		}
		result = append(result, axi.Field{Key: "repos", Value: rows})
	}
	if cause != nil {
		if blockedMember != "" {
			result = append(result, axi.Field{Key: "blocked_member", Value: blockedMember})
		}
		result = append(result, axi.Field{Key: "blocked", Value: cause.Error()})
	}
	if help != "" {
		result = append(result, axi.Field{Key: "help", Value: []any{help}})
	}
	return result
}
