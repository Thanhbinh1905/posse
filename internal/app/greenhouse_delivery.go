package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/thanhbinh1905/posse/internal/cli"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/execgroup"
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
		var output string
		output, err = runExternalCommand(ctx, externalCommandTimeoutValue(), "/", []string{"PATH=" + effectiveUserShellPath(home, os.Getenv("PATH"))}, true, binary, "axi", "inspect")
		var answer struct{ Error string }
		if errors.Is(err, context.DeadlineExceeded) {
			err = fmt.Errorf("no answer within %s", externalCommandTimeoutValue())
			fix = "Update it with `" + greenhouseInstallCommand + "`, then run `greenhouse axi inspect` outside a Task to see the cause"
		} else if err != nil && json.Unmarshal([]byte(output), &answer) == nil && answer.Error != "" {
			err = errors.New(answer.Error)
		}
	}
	if err != nil {
		_, _ = db.RaiseNotice(ctx, store.Notice{ProjectID: task.ProjectID, TaskID: task.ID, Kind: "task_stuck", Summary: fmt.Sprintf("%s cannot be reviewed, because Greenhouse did not start: %v. %s", task.Title, err, fix), DataJSON: `{"posture":"greenhouse_unavailable"}`, CreatedAt: currentTime()}, fmt.Sprintf("greenhouse_unavailable:%d", task.Launches))
	}
}

// Greenhouse picks a command plan only after the Worker has finished. An answer
// that lists no configuration proves nothing, so it admits the Task.
func requireGreenhousePipeline(ctx context.Context, home, projectName string, target repoTarget) error {
	origin, _ := gitOutput(ctx, target.Root, "config", "--get", "remote.origin.url")
	host, path, originErr := remoteRepository(origin)
	binary, binaryErr := greenhouseBinary(home)
	_, repoPlanErr := os.Stat(filepath.Join(target.Root, ".greenhouse-pipeline.json"))
	if originErr != nil || binaryErr != nil || repoPlanErr == nil {
		return nil
	}
	probe, cancel := context.WithTimeout(ctx, externalCommandTimeoutValue())
	defer cancel()
	command := execgroup.CommandContext(probe, binary, "axi")
	command.Dir, command.Stdin = target.Root, strings.NewReader(`{"version":2,"op":"inspect"}`)
	command.Env = replaceEnvironment(os.Environ(), "PATH", effectiveUserShellPath(home, os.Getenv("PATH")))
	output, _ := command.Output()
	var answer struct {
		Config []struct{ File, Remote, Status string }
	}
	if json.Unmarshal(output, &answer) != nil || len(answer.Config) == 0 {
		return nil
	}
	remote, remotes := host+"/"+path, []string{}
	for _, plan := range answer.Config {
		if (plan.File == "pipeline.json" || strings.HasPrefix(plan.File, "pipelines/")) && plan.Status != "absent" {
			remotes = append(remotes, plan.Remote)
		}
	}
	// Greenhouse uses a lone plan that names no remote for every repository.
	if slices.ContainsFunc(remotes, func(r string) bool { return strings.EqualFold(r, remote) }) || len(remotes) == 1 && remotes[0] == "" {
		return nil
	}
	key := "delivery"
	if target.Name != projectName {
		key = "repositories." + target.Name + ".delivery"
	}
	return cli.Fail("config_invalid", "Greenhouse has no pipeline for remote "+remote+", so the Task could not be delivered",
		"Add a plan for this remote as `pipelines/<name>.json` (mode 0600) in GREENHOUSE_HOME, by default ~/.local/state/greenhouse",
		"Or run `posse config set "+key+" pr --project "+projectName+"`")
}

// Greenhouse opens pull requests only on github.com.
func requireGreenhouseMember(ctx context.Context, cfg config.Config, kind string, target repoTarget) error {
	key := "delivery"
	if kind == store.ProjectKindWorkspace {
		key = "repositories." + target.Name + ".delivery"
	}
	fix := "Use `posse config set " + key + " pr --project " + cfg.ProjectName + "`"
	// originHost applies url.*.insteadOf, so an alias of github.com passes.
	if host := originHost(ctx, target.Root); kind == store.ProjectKindRepo && (host == "local" || host == "github.com") {
		return nil
	}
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

func requireRepositorySetting(ctx context.Context, db *store.DB, home string, project store.Project, key string, value any) error {
	member, field, isMember := repositorySetting(key)
	delivery, _ := value.(string)
	if key != "delivery" && !isMember {
		return nil
	}
	if project.Kind != store.ProjectKindWorkspace {
		if isMember && field == "delivery" {
			return cli.Fail("config_invalid", key+" applies only to a Workspace Project", "Use `posse config set delivery "+delivery+" --project "+project.Name+"`")
		}
		return nil
	}
	cfg, err := config.LoadReadOnly(home, project.Name)
	if err != nil {
		return configError(err)
	}
	if isMember {
		if err := discoverWorkspaceMembers(ctx, db, project, member); err != nil {
			return err
		}
		target, err := projectTarget(ctx, db, project, member)
		if err != nil || field != "delivery" {
			return err
		}
		if delivery == "greenhouse" {
			return requireGreenhouseMember(ctx, cfg, project.Kind, target)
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
		if err := requireGreenhouseMember(ctx, cfg, project.Kind, target); err != nil {
			return err
		}
	}
	return nil
}

func repositorySetting(key string) (member, field string, ok bool) {
	rest, prefixed := strings.CutPrefix(key, "repositories.")
	member, field, hasField := strings.Cut(rest, ".")
	return strings.Trim(member, `"'`), field, prefixed && hasField
}
