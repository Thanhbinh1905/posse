//go:build e2e

package e2e

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestWorkspaceMirrorsPublishTwoMembers(t *testing.T) {
	f := newWorkerTabsFixtureWithOptions(t, workerTabsOptions{emptyFolder: true, prepareFolder: func(folder string, env []string) {
		for _, name := range []string{"api", "web"} {
			initRepository(t, filepath.Join(folder, name), filepath.Join(filepath.Dir(folder), name+".git"), env)
		}
	}})
	runPosse(t, f.binary, f.repo, f.env, "config", "set", "defaults.delivery", "pr", "--project", "shop")
	forge := readTestFile(t, "testdata/t205_fake_forge.py")
	forge = strings.Replace(forge, "state_path = root / 't199-forge.json'", "url = subprocess.check_output(['git', 'config', '--get', 'remote.origin.url'], text=True).strip()\nmember = Path(url).stem\nremote = str(root / (member + '.git'))\nstate_path = root / (member + '-forge.json')", 1)
	forge = strings.ReplaceAll(forge, "os.environ['POSSE_TEST_REMOTE']", "remote")
	forge = strings.ReplaceAll(forge, "'https://github.com/acme/shop/pull/17'", "'https://github.com/acme/' + member + '/pull/17'")
	forge = strings.ReplaceAll(forge, "'acme/shop'", "'acme/' + member")
	contractWrite(t, filepath.Join(f.root, "bin", "gh"), forge, 0700)
	brief := filepath.Join(f.root, "workspace-mirror.md")
	contractWrite(t, brief, "---\ntype: change\ntitle: Change two members\nrepos: [api, web]\ndone_when: both member PRs are open\n---\nChange both members.\n", 0600)
	runPosse(t, f.binary, f.repo, f.leadEnv, "start", "--brief", brief, "--name", "two-members")
	f.waitState(t, "t1", store.StateWorking)
	task := f.task(t, "t1")
	worker := setEnv(f.env, "HERDR_ENV", "1")
	worker = setEnv(worker, "HERDR_PANE_ID", task.PaneID)
	worker = setEnv(worker, "HERDR_WORKSPACE_ID", task.HerdrWorkspaceID)
	for _, name := range []string{"api", "web"} {
		path := filepath.Join(task.WorktreePath, name)
		common := strings.TrimSpace(gitTest(t, f.env, path, "rev-parse", "--git-common-dir"))
		want := filepath.Join(f.home, "mirrors", "shop", name+".git")
		if common != want {
			t.Fatalf("%s Git metadata = %s, want private mirror %s", name, common, want)
		}
		for _, root := range []string{path, filepath.Join(f.repo, name)} {
			gitTest(t, f.env, root, "remote", "set-url", "origin", "https://github.com/acme/"+name)
			gitTest(t, f.env, root, "config", "url.file://"+filepath.Join(f.root, name+".git")+".insteadOf", "https://github.com/acme/"+name)
		}
		contractWrite(t, filepath.Join(path, "change.txt"), name+"\n", 0600)
		gitTest(t, f.env, path, "add", "change.txt")
		gitTest(t, f.env, path, "commit", "-qm", "Change "+name)
		out := runPosse(t, f.binary, task.WorktreePath, worker, "publish", "Change "+name, "--repo", name, "--verify", "workspace mirror E2E")
		if !strings.Contains(out, "https://github.com/acme/"+name+"/pull/17") {
			t.Fatalf("%s publish: %s", name, out)
		}
		if branches := gitTest(t, f.env, filepath.Join(f.repo, name), "branch", "--list", task.Branch); strings.TrimSpace(branches) != "" {
			t.Fatalf("Task branch leaked into User member %s: %s", name, branches)
		}
	}
	db, err := store.OpenReadOnly(f.home)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	repos, err := db.TaskRepos(context.Background(), task.ID)
	if err != nil || len(repos) != 2 || repos[0].PRURL == "" || repos[1].PRURL == "" || repos[0].PRURL == repos[1].PRURL {
		t.Fatalf("two published PRs = %+v, %v", repos, err)
	}
}
