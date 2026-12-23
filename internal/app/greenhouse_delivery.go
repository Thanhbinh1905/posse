package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

const greenhouseInstallCommand = "go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest"

func requireGreenhouseInstalled(home string) error {
	if _, err := greenhouseBinary(home); err != nil {
		return cli.Fail("gh_failed", "delivery = greenhouse needs Greenhouse: "+err.Error(), "Install it with `"+greenhouseInstallCommand+"`", "Or choose another delivery with `posse config set delivery pr`")
	}
	return nil
}

func greenhouseBinary(home string) (string, error) {
	if binary, err := lookPathOutsidePrivateHomes("greenhouse", home); err == nil {
		return binary, nil
	}
	candidates := []string{}
	if home, err := os.UserHomeDir(); err == nil {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "greenhouse"))
	}
	if executable, err := os.Executable(); err == nil {
		candidates = append(candidates, filepath.Join(filepath.Dir(executable), "greenhouse"))
	}
	for _, candidate := range candidates {
		info, err := os.Stat(candidate)
		if err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("greenhouse is not installed on PATH or in ~/.local/bin")
}

// A confined Worker cannot write the Greenhouse state home, so it can use a
// running daemon but not start one.
func ensureGreenhouseDaemon(ctx context.Context, db *store.DB, home string, task store.Task) {
	if task.Type != "change" || task.MergeMode != "greenhouse" {
		return
	}
	fix := "Fix the cause, then run `greenhouse axi inspect` outside a Task to start it"
	binary, err := greenhouseBinary(home)
	if err != nil {
		fix = "Install it with `" + greenhouseInstallCommand + "`, then run `greenhouse axi inspect` outside a Task"
	} else {
		const limit = 20 * time.Second
		startCtx, cancel := context.WithTimeout(ctx, limit)
		defer cancel()
		command := exec.CommandContext(startCtx, binary, "axi", "inspect")
		command.Dir, command.WaitDelay = "/", time.Second
		command.Env = replaceEnvironment(os.Environ(), "PATH", effectiveUserShellPath(home, os.Getenv("PATH")))
		var output []byte
		output, err = command.Output()
		var answer struct{ Error string }
		if err != nil && startCtx.Err() != nil {
			err = fmt.Errorf("no answer within %s", limit)
			fix = "Update it with `" + greenhouseInstallCommand + "`, then run `greenhouse axi inspect` outside a Task to see the cause"
		} else if err != nil && json.Unmarshal(output, &answer) == nil && answer.Error != "" {
			err = errors.New(answer.Error)
		}
	}
	if err != nil {
		_, _ = db.RaiseNotice(ctx, store.Notice{ProjectID: task.ProjectID, TaskID: task.ID, Kind: "task_stuck", Summary: fmt.Sprintf("%s cannot be reviewed, because Greenhouse did not start: %v. %s", task.Title, err, fix), DataJSON: `{"posture":"greenhouse_unavailable"}`, CreatedAt: currentTime()}, fmt.Sprintf("greenhouse_unavailable:%d", task.Launches))
	}
}

// Greenhouse opens pull requests only on github.com.
func requireGreenhouseMember(ctx context.Context, cfg config.Config, target repoTarget) error {
	fix := "Use `posse config set repositories." + target.Name + ".delivery pr --project " + cfg.ProjectName + "`"
	remote, err := gitOutput(ctx, target.Root, "config", "--get", "remote.origin.url")
	if err != nil {
		return cli.Fail("config_invalid", "member "+target.Name+" has no origin and can only Merge locally", "Add an origin or set repositories."+target.Name+".delivery to local")
	}
	host, _, err := remoteRepository(remote)
	if err != nil {
		return cli.Fail("config_invalid", "member "+target.Name+": "+err.Error()+"; Greenhouse delivers only to github.com", fix)
	}
	if host != "github.com" || repositoryForgeMode(cfg, target.Name, host) != "github" {
		return cli.Fail("config_invalid", "member "+target.Name+" is on forge "+host+"; Greenhouse delivers only to github.com", fix)
	}
	if err := requireGreenhouseRepositorySafe(target.Root); err != nil {
		return cli.Fail("gh_failed", "member "+target.Name+" is not safe for Greenhouse pipeline commits: "+err.Error(), fix)
	}
	return nil
}

func requireDeliverySetting(ctx context.Context, db *store.DB, home string, project store.Project, key, delivery string) error {
	member, isMember := deliveryMember(key)
	if key != "delivery" && !isMember {
		return nil
	}
	if project.Kind != store.ProjectKindWorkspace {
		if isMember {
			return cli.Fail("config_invalid", key+" applies only to a Workspace Project", "Use `posse config set delivery "+delivery+" --project "+project.Name+"`")
		}
		return nil
	}
	cfg, err := config.LoadReadOnly(home, project.Name)
	if err != nil {
		return configError(err)
	}
	if isMember {
		target, err := projectTarget(ctx, db, project, member)
		if err != nil {
			return err
		}
		if delivery == "greenhouse" {
			return requireGreenhouseMember(ctx, cfg, target)
		}
		if delivery == "pr" && originHost(ctx, target.Root) == "" {
			return cli.Fail("config_invalid", "member "+member+" has no origin and can only Merge locally", "Add an origin or set "+key+" to local")
		}
		return nil
	}
	if delivery != "greenhouse" {
		return nil
	}
	targets, err := projectTargets(ctx, db, project)
	if err != nil {
		return err
	}
	for _, target := range targets {
		if cfg.Repositories[target.Name].Delivery != "" || originHost(ctx, target.Root) == "" {
			continue
		}
		if err := requireGreenhouseMember(ctx, cfg, target); err != nil {
			return err
		}
	}
	return nil
}

func deliveryMember(key string) (string, bool) {
	member, found := strings.CutPrefix(key, "repositories.")
	if !found {
		return "", false
	}
	member, found = strings.CutSuffix(member, ".delivery")
	return strings.Trim(member, `"'`), found
}
