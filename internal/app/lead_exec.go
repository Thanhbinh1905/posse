package app

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// leadExecPlan is the agent that replaces the `posse up` process in its pane.
type leadExecPlan struct {
	Binary string
	Args   []string
	Env    map[string]string
}

func (s *Service) ExecPendingLead() error {
	if s.pendingLead == nil {
		return nil
	}
	plan := *s.pendingLead
	env := os.Environ()
	for key, value := range plan.Env {
		env = replaceEnvironment(env, key, value)
	}
	return syscall.Exec(plan.Binary, append([]string{plan.Binary}, plan.Args...), env)
}

func directAgentCommand(kind string) (string, error) {
	if strings.TrimSpace(kind) == "" {
		return "", errors.New("lead agent kind is empty")
	}
	binary, err := exec.LookPath(agentCLIName(kind))
	if err != nil {
		return "", fmt.Errorf("find Lead agent %s: %w", kind, err)
	}
	return binary, nil
}
