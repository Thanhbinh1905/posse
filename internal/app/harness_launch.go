package app

import (
	"github.com/thanhbinh1905/posse/internal/harness"
	"github.com/thanhbinh1905/posse/internal/store"
	"os"
	"path/filepath"
)

func appendEventLaunchArgs(home string, project store.Project, seq int, kind string, args []string, leadWakes ...bool) ([]string, error) {
	root := filepath.Join(home, "projects", project.Name, "events")
	if seq > 0 {
		root = filepath.Join(home, "projects", project.Name, "tasks", taskIDString(seq), "events")
	}
	binary, err := os.Executable()
	if err != nil {
		return nil, err
	}
	args, err = harness.Install(root, binary, kind, args, leadWakes...)
	if err != nil {
		return nil, err
	}
	if seq > 0 {
		err = writeFile(filepath.Join(filepath.Dir(root), skillUseMarker), nil)
	}
	return args, err
}

func eventEnvironment(home, project, task, root, kind string, env map[string]string) (map[string]string, error) {
	if env == nil {
		env = map[string]string{}
	}
	env["POSSE_HOME"], env["POSSE_PROJECT"], env["POSSE_TASK"] = home, project, task
	if kind == "opencode" {
		content := env["OPENCODE_CONFIG_CONTENT"]
		if content == "" {
			content = os.Getenv("OPENCODE_CONFIG_CONTENT")
		}
		var err error
		env["OPENCODE_CONFIG_CONTENT"], err = openCodePluginConfig(content, filepath.Join(root, "events.js"))
		if err != nil {
			return nil, err
		}
	}
	return env, nil
}
