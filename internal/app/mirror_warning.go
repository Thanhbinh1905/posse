package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	"github.com/thanhbinh1905/posse/internal/axi"
	"github.com/thanhbinh1905/posse/internal/config"
	"github.com/thanhbinh1905/posse/internal/store"
)

func warnUnprotectedBranch(ctx *axi.Context, home string, project store.Project, cfg config.Config, target repoTarget, memberCount int) {
	markerName := "unprotected-branch.warned"
	if memberCount > 1 {
		markerName = "unprotected-branch-" + target.Name + ".warned"
	}
	marker := filepath.Join(home, "projects", project.Name, markerName)
	if _, err := os.Stat(marker); err == nil {
		return
	}
	probe, cancel := context.WithTimeout(ctx.Context, 5*time.Second)
	defer cancel()
	forge, err := forgeForRepository(probe, target.Root, cfg, target.Name)
	if err != nil {
		return
	}
	var output string
	switch forge.Kind {
	case "github":
		output, err = commandOutputArgs(probe, target.Root, "gh", "api", "--hostname", forge.Host, "repos/"+forge.Path+"/branches/"+url.PathEscape(target.DefaultBranch))
	case "gitlab":
		output, err = gitlabAPI(probe, forge, "repository/branches/"+url.PathEscape(target.DefaultBranch))
	default:
		return
	}
	var branch struct {
		Protected *bool `json:"protected"`
	}
	if err != nil || json.Unmarshal([]byte(output), &branch) != nil || branch.Protected == nil || *branch.Protected {
		return
	}
	file, err := os.OpenFile(marker, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	_ = file.Close()
	if memberCount > 1 {
		_, _ = fmt.Fprintf(ctx.ErrOut, "Warning: Member %s default branch %s is unprotected; enable forge branch protection. The Worker push hook only prevents accidents.\n", target.Name, target.DefaultBranch)
		return
	}
	_, _ = fmt.Fprintf(ctx.ErrOut, "Warning: default branch %s is unprotected; enable forge branch protection. The Worker push hook only prevents accidents.\n", target.DefaultBranch)
}
