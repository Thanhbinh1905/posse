package app

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
	"github.com/thanhbinh1905/posse/internal/store"
)

func TestWorkspaceGitLabMemberMergesOnlyAfterEveryMember(t *testing.T) {
	t.Setenv("POSSE_TEST_GLAB_BASE_BRANCH", "staging")
	f := newWorkspaceMergeFixture(t, "delivery = \"pr\"\n[repositories.worker]\nforge = \"gitlab\"\n", []string{"worker", "e2e-tool"}, []string{"worker", "e2e-tool"})
	fake, ok := f.service.Herdr.(*herdr.Fake)
	if !ok {
		t.Fatal("fixture does not use the fake Herdr adapter")
	}
	f.service.Herdr = nil
	bin := filepath.Join(f.root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(f.root, "glab.log")
	state := filepath.Join(f.root, "glab-state.json")
	const script = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$POSSE_TEST_GLAB_LOG"
case "$*" in
  *"merge_requests?state=opened"*) if [ -n "${POSSE_TEST_GLAB_LIST:-}" ]; then cat "$POSSE_TEST_GLAB_LIST"; else printf '[]\n'; fi ;;
  *"/approvals"*) printf '{"approved":true,"approvals_left":0}\n' ;;
  *"/merge_requests/17/discussions?per_page=100"*) cat "$POSSE_TEST_GLAB_DISCUSSIONS" ;;
  *"/merge_requests/17"*) cat "$POSSE_TEST_GLAB_STATE" ;;
  "mr create "*) printf 'https://gitlab.example.com/group/worker/-/merge_requests/17\n' ;;
  "mr merge "*)
    if [ "${POSSE_TEST_GLAB_MERGE_CONFIRMS:-0}" = "1" ]; then
      python3 - "$POSSE_TEST_GLAB_STATE" "$POSSE_TEST_GLAB_MERGE_COMMIT" <<'PY'
import json,sys
path,commit=sys.argv[1:]
with open(path) as f: value=json.load(f)
value['state']='merged'
value['merge_commit_sha']=commit
with open(path,'w') as f: json.dump(value,f)
PY
    fi
    if [ "${POSSE_TEST_GLAB_MERGE_ALREADY:-0}" = "1" ]; then printf 'This merge request has already been merged.\n' >&2; exit 1; fi
    printf 'Merged\n' ;;
  *) printf 'unexpected glab call: %s\n' "$*" >&2; exit 90 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("POSSE_TEST_GLAB_LOG", log)
	t.Setenv("POSSE_TEST_GLAB_STATE", state)
	worker := filepath.Join(f.workspace, "worker")
	gitTest(t, worker, "branch", "staging", "main")
	gitTest(t, worker, "push", "origin", "staging")
	gitTest(t, worker, "remote", "set-url", "origin", "https://gitlab.example.com/group/worker.git")
	gitTest(t, worker, "config", "remote.origin.pushurl", filepath.Join(f.root, "remotes", "worker.git"))
	gitTest(t, worker, "config", "url.file://"+filepath.Join(f.root, "remotes", "worker.git")+".insteadOf", "https://gitlab.example.com/group/worker.git")
	if _, err := f.db.ExecContext(context.Background(), `UPDATE task_members SET target_branch='staging' WHERE task_id=? AND repo='worker'`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	memberWorktree := filepath.Join(f.task.WorktreePath, "worker")
	head := strings.TrimSpace(gitTest(t, memberWorktree, "rev-parse", "HEAD"))
	branch := strings.TrimSpace(gitTest(t, memberWorktree, "branch", "--show-current"))
	targetBranch := "staging"
	writeMR := func(mrState, pipeline string) {
		mr := map[string]any{"web_url": "https://gitlab.example.com/group/worker/-/merge_requests/17", "state": mrState, "sha": head, "source_branch": branch, "target_branch": targetBranch, "source_project_id": 7, "target_project_id": 7, "detailed_merge_status": "mergeable", "head_pipeline": map[string]any{"status": pipeline}}
		if mrState == "merged" {
			mr["merge_commit_sha"] = head
		}
		encoded, err := json.Marshal(mr)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(state, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeMR("opened", "running")
	if err := declareForTest(context.Background(), f.db, f.task.ID, "working"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_WORKER_HOME", f.home)
	if err := os.Chdir(f.task.WorktreePath); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWD", f.task.WorktreePath)
	if code := f.run("publish", "--repo", "worker", "Worker summary"); code != 0 || !strings.Contains(f.out.String(), "https://gitlab.example.com/group/worker/-/merge_requests/17") {
		t.Fatalf("publish MR: %d %s repos=%#v", code, f.out.String(), f.repos())
	}
	listPath := filepath.Join(f.root, "open-mrs.json")
	if err := os.WriteFile(listPath, []byte(`[{"web_url":"https://gitlab.example.com/group/worker/-/merge_requests/17","sha":"`+head+`","source_branch":"`+branch+`","target_branch":"staging","source_project_id":7,"target_project_id":7,"title":"old title","description":"Human note\n<!-- posse:publish:start -->\nold Posse text\n<!-- posse:publish:end -->\nHuman note after"}]`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GLAB_LIST", listPath)
	if code := f.run("publish", "--repo", "worker", "Worker summary"); code != 0 || !strings.Contains(f.out.String(), "https://gitlab.example.com/group/worker/-/merge_requests/17") {
		t.Fatalf("republish MR: %d %s", code, f.out.String())
	}
	calls, err := os.ReadFile(log)
	if err != nil || strings.Count(string(calls), "mr create") != 1 || !strings.Contains(string(calls), "--target-branch staging") || !strings.Contains(string(calls), "-X PUT") {
		t.Fatalf("workspace MR target or refresh failed: %s (%v)", calls, err)
	}
	if code := f.run("signal", "done", "Worker summary"); code != 0 {
		t.Fatalf("done: %d %s", code, f.out.String())
	}
	t.Setenv("POSSE_WORKER_HOME", "")
	if err := os.Chdir(f.workspace); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWD", f.workspace)
	f.service.Herdr = fake
	if code := f.run("merge", "t1"); code != 0 {
		t.Fatalf("merge: %d %s", code, f.out.String())
	}
	if f.repos()["worker"].State != store.TaskRepoGated {
		t.Fatalf("worker MR not gated: %#v", f.repos())
	}
	writeMR("opened", "success")
	discussions := filepath.Join(f.root, "discussions.ndjson")
	if err := os.WriteFile(discussions, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GLAB_DISCUSSIONS", discussions)
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, f.config(), true); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(discussions, []byte(`{"id":"discussion-1","notes":[{"id":41,"type":"DiscussionNote","body":"Please check this line.","created_at":"2030-01-01T00:00:01Z","updated_at":"2030-01-01T00:00:01Z","system":false,"resolvable":false,"noteable_iid":17,"author":{"username":"reviewer"}},{"id":42,"type":"DiscussionNote","body":"Bot output","created_at":"2030-01-01T00:00:02Z","updated_at":"2030-01-01T00:00:02Z","system":false,"resolvable":false,"noteable_iid":17,"author":{"username":"project_7_bot_abc"}},{"id":43,"type":"DiscussionNote","body":"Legacy bot output","created_at":"2030-01-01T00:00:02Z","updated_at":"2030-01-01T00:00:02Z","system":false,"resolvable":false,"noteable_iid":17,"author":{"username":"group_8_bot"}},{"id":44,"type":"DiscussionNote","body":"System event","created_at":"2030-01-01T00:00:03Z","updated_at":"2030-01-01T00:00:03Z","system":true,"resolvable":false,"noteable_iid":17,"author":{"username":"reviewer"}}]}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, f.config(), true); err != nil {
		t.Fatal(err)
	}
	notices, err := f.db.Notices(context.Background(), f.project.ID, true)
	if err != nil || countNoticeKind(notices, "pr_review_comments") != 1 {
		t.Fatalf("GitLab discussions raised wrong Notices: %#v err=%v", notices, err)
	}
	notice := notices[len(notices)-1]
	if !strings.Contains(notice.Summary, "reviewer commented: Please check this line.") || strings.Contains(notice.Summary, "Bot output") || strings.Contains(notice.Summary, "Legacy bot output") || strings.Contains(notice.Summary, "System event") || !strings.Contains(notice.DataJSON, "#note_41") {
		t.Fatalf("GitLab Notice did not use real note fields: %#v", notice)
	}
	observation, err := f.db.LatestMemberPRObservation(context.Background(), f.task.ID, "worker")
	if err != nil || observation.MergedInto != "staging" {
		t.Fatalf("GitLab Workspace observation omitted its target: %#v %v", observation, err)
	}
	if _, err := f.db.ExecContext(context.Background(), `DELETE FROM inbox WHERE task_id=? AND kind='merge_ready'`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.ExecContext(context.Background(), `UPDATE deliveries SET merged_into='' WHERE task_id=?`, f.task.ID); err != nil {
		t.Fatal(err)
	}
	if err := f.service.raiseMergeReady(context.Background(), f.db, f.project); err != nil {
		t.Fatal(err)
	}
	var ready int
	if err := f.db.QueryRowContext(context.Background(), `SELECT COUNT(*) FROM inbox WHERE task_id=? AND kind='merge_ready'`, f.task.ID).Scan(&ready); err != nil || ready != 0 {
		t.Fatalf("target-less observation raised merge_ready: %d, %v", ready, err)
	}
	targetBranch = "release"
	writeMR("opened", "success")
	if code := f.run("merge", "t1", "--execute", "--user-approved", "merge both"); code != 0 || !strings.Contains(f.out.String(), "pull request targets release, not staging") {
		t.Fatalf("wrong-target GitLab MR was not refused clearly: %d %s", code, f.out.String())
	}
	if calls, err := os.ReadFile(log); err != nil || strings.Contains(string(calls), "mr merge") {
		t.Fatalf("wrong-target GitLab MR reached forge merge: %q %v", calls, err)
	}
	targetBranch = "staging"
	writeMR("opened", "success")
	t.Setenv("POSSE_TEST_GLAB_MERGE_CONFIRMS", "1")
	t.Setenv("POSSE_TEST_GLAB_MERGE_COMMIT", head)
	if code := f.run("merge", "t1", "--execute", "--user-approved", "merge both"); code != 0 {
		t.Fatalf("merge members: %d %s", code, f.out.String())
	}
	if f.repos()["worker"].State != store.TaskRepoMerge || f.repos()["e2e-tool"].State != store.TaskRepoMerged {
		t.Fatalf("member merges were not recorded: %s %#v", f.state(), f.repos())
	}
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, f.config(), true); err != nil {
		t.Fatal(err)
	}
	notices, err = f.db.Notices(context.Background(), f.project.ID, true)
	if err != nil || countNoticeKind(notices, "pr_merged") != 1 {
		t.Fatalf("post-merge Notices = %#v err=%v, want one pr_merged Notice", notices, err)
	}
	gitTest(t, memberWorktree, "push", "origin", "HEAD:refs/heads/staging")
	writeMR("merged", "success")
	if err := f.service.pollProjectPullRequests(context.Background(), f.db, f.project, f.config(), true); err != nil {
		t.Fatal(err)
	}
	if f.state() != stateMerged || f.repos()["worker"].MergedRef != head || f.repos()["worker"].TargetBranch != "staging" {
		t.Fatalf("merged MR not Merged against staging: %s %#v", f.state(), f.repos())
	}
	fake.SnapshotValue.Agents = []herdr.Agent{{Name: "posse-stack-t1-1", PaneID: "w2:p1"}}
	f.service.Herdr = &changingSnapshotAdapter{Fake: fake, snapshot: fake.SnapshotValue}
	if err := os.Chdir(f.project.Root); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PWD", f.project.Root)
	if err := f.service.autoTeardownMergedTasks(context.Background(), f.db, f.project, f.config(), 0); err != nil {
		t.Fatalf("teardown merged workspace Task: %v", err)
	}
	if branches := gitTest(t, worker, "ls-remote", "--heads", "origin", "refs/heads/posse/t1"); f.state() != stateTornDown || strings.TrimSpace(branches) != "" {
		notices, _ := f.db.Notices(context.Background(), f.project.ID, false)
		t.Fatalf("merged GitLab Task cleanup failed: state=%s branches=%s notices=%+v", f.state(), branches, notices)
	}
	invocations, err := os.ReadFile(log)
	if err != nil || !strings.Contains(string(invocations), "--sha "+head) || !strings.Contains(string(invocations), "--auto-merge=false") {
		t.Fatalf("MR merge not pinned: %q %v", invocations, err)
	}
}

// shop-platform t24 (#720): the Member's MR head was rewritten outside `posse
// publish` before the forge squash-merged it. The Task merges, and its one
// pr_merged Notice names the declared head.
func TestWorkspaceGitLabSquashMergeOfUngatedHeadRaisesOneNotice(t *testing.T) {
	f := newWorkspaceMergeFixture(t, "delivery = \"pr\"\n", []string{"worker"}, []string{"worker"})
	ctx := context.Background()
	bin := filepath.Join(f.root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	const script = `#!/bin/sh
set -eu
case "$*" in
  *"/merge_requests/17") cat "$POSSE_TEST_GLAB_STATE" ;;
  *) printf 'unexpected glab call: %s\n' "$*" >&2; exit 90 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	worker := filepath.Join(f.workspace, "worker")
	remote := filepath.Join(f.root, "remotes", "worker.git")
	gitTest(t, worker, "remote", "set-url", "origin", "https://gitlab.com/group/worker.git")
	gitTest(t, worker, "config", "remote.origin.pushurl", remote)
	gitTest(t, worker, "config", "url.file://"+remote+".insteadOf", "https://gitlab.com/group/worker.git")

	memberWorktree := filepath.Join(f.task.WorktreePath, "worker")
	gated := strings.TrimSpace(gitTest(t, memberWorktree, "rev-parse", "HEAD"))
	rewritten := strings.TrimSpace(gitTest(t, memberWorktree, "commit-tree", gated+"^{tree}", "-p", gated+"^", "-m", "change worker, rewritten outside posse publish"))
	squash := strings.TrimSpace(gitTest(t, memberWorktree, "commit-tree", gated+"^{tree}", "-p", "refs/remotes/origin/main", "-m", "squash merge worker MR"))
	gitTest(t, memberWorktree, "push", "origin", squash+":refs/heads/main")
	repo := f.repos()["worker"]
	repo.PRURL = "https://gitlab.com/group/worker/-/merge_requests/17"
	repo.GatedSHA = gated
	repo.State = store.TaskRepoMerge
	if err := f.db.UpdateTaskRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, f.db, f.task.ID, "merging"); err != nil {
		t.Fatal(err)
	}
	mr, err := json.Marshal(map[string]any{"web_url": repo.PRURL, "state": "merged", "sha": rewritten, "source_branch": f.task.Branch, "target_branch": "main", "source_project_id": 7, "target_project_id": 7, "squash_commit_sha": squash})
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(f.root, "glab-state.json")
	if err := os.WriteFile(state, mr, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GLAB_STATE", state)

	for range 4 {
		if err := f.service.pollProjectPullRequests(ctx, f.db, f.project, f.config(), true); err != nil {
			t.Fatal(err)
		}
	}
	notices, err := f.db.Notices(ctx, f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if f.state() != stateMerged || f.repos()["worker"].State != store.TaskRepoMerged || countNoticeKind(notices, "pr_watch_failing") != 0 || countNoticeKind(notices, "pr_merged") != 1 {
		t.Fatalf("ungated squash merge: state=%s repos=%#v notices=%+v", f.state(), f.repos(), notices)
	}
	for _, notice := range notices {
		if notice.Kind != "pr_merged" {
			continue
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(notice.DataJSON), &data); err != nil {
			t.Fatal(err)
		}
		if data["repo"] != "worker" || data["merged_head_differs"] != true || data["declared_head"] != gated || data["head_sha"] != rewritten {
			t.Fatalf("pr_merged Notice = %+v", notice)
		}
	}
}

// shop-platform t24 (#721): the Member's open MR head was rewritten outside `posse
// publish` after the gate. Green checks on that head never make it merge-ready.
func TestWorkspaceGitLabOpenMRAtUngatedHeadIsNotMergeReady(t *testing.T) {
	f := newWorkspaceMergeFixture(t, "delivery = \"pr\"\n", []string{"worker"}, []string{"worker"})
	ctx := context.Background()
	bin := filepath.Join(f.root, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(f.root, "glab.log")
	const script = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$POSSE_TEST_GLAB_LOG"
case "$*" in
  *"/approvals"*) printf '{"approved":true,"approvals_left":0}\n' ;;
  *"/merge_requests/17"*) cat "$POSSE_TEST_GLAB_STATE" ;;
  "mr merge "*) printf 'Merged\n' ;;
  *) printf 'unexpected glab call: %s\n' "$*" >&2; exit 90 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "glab"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("POSSE_TEST_GLAB_LOG", log)
	worker := filepath.Join(f.workspace, "worker")
	remote := filepath.Join(f.root, "remotes", "worker.git")
	gitTest(t, worker, "remote", "set-url", "origin", "https://gitlab.com/group/worker.git")
	gitTest(t, worker, "config", "remote.origin.pushurl", remote)
	gitTest(t, worker, "config", "url.file://"+remote+".insteadOf", "https://gitlab.com/group/worker.git")

	memberWorktree := filepath.Join(f.task.WorktreePath, "worker")
	gated := strings.TrimSpace(gitTest(t, memberWorktree, "rev-parse", "HEAD"))
	rewritten := strings.TrimSpace(gitTest(t, memberWorktree, "commit-tree", gated+"^{tree}", "-p", gated+"^", "-m", "change worker, rewritten outside posse publish"))
	repo := f.repos()["worker"]
	repo.PRURL = "https://gitlab.com/group/worker/-/merge_requests/17"
	repo.GatedSHA = gated
	repo.State = store.TaskRepoMerge
	if err := f.db.UpdateTaskRepo(ctx, repo); err != nil {
		t.Fatal(err)
	}
	if err := declareForTest(ctx, f.db, f.task.ID, "merging"); err != nil {
		t.Fatal(err)
	}
	mr, err := json.Marshal(map[string]any{"web_url": repo.PRURL, "state": "opened", "sha": rewritten, "source_branch": f.task.Branch, "target_branch": "main", "source_project_id": 7, "target_project_id": 7, "detailed_merge_status": "mergeable", "head_pipeline": map[string]any{"status": "success"}})
	if err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(f.root, "glab-state.json")
	if err := os.WriteFile(state, mr, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("POSSE_TEST_GLAB_STATE", state)

	for range 2 {
		if err := f.service.pollProjectPullRequests(ctx, f.db, f.project, f.config(), true); err != nil {
			t.Fatal(err)
		}
	}
	notices, err := f.db.Notices(ctx, f.project.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	if countNoticeKind(notices, "merge_ready") != 0 {
		t.Fatalf("ungated green MR head: notices=%+v", notices)
	}
	if code := f.run("merge", "t1", "--execute", "--user-approved", "merge it"); code != 1 {
		t.Fatalf("merge of an ungated Member head exit=%d output=%s", code, f.out.String())
	}
	if calls, err := os.ReadFile(log); err != nil || strings.Contains(string(calls), "mr merge") {
		t.Fatalf("ungated Member head was merged: %q %v", calls, err)
	}
}
