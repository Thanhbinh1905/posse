package app

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/config"
)

func withoutGreenhouse(t *testing.T) {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", filepath.Dir(git))
}

func TestStartRefusesGreenhouseDeliveryWithoutGreenhouse(t *testing.T) {
	f := newStartFixture(t)
	withoutGreenhouse(t)
	if _, err := config.SetFile(config.ConfigPath(f.home, f.project.Name), "defaults.delivery", "greenhouse", true); err != nil {
		t.Fatal(err)
	}
	gitTest(t, f.repo, "remote", "add", "origin", "https://github.com/acme/shop.git")
	code, output := f.start(t)
	if code != 1 || !strings.Contains(output, "greenhouse_missing") || !strings.Contains(output, "go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest") {
		t.Fatalf("greenhouse delivery without Greenhouse was not refused with the install command: code=%d %s", code, output)
	}
	if len(f.fake.Calls) != 0 {
		t.Fatalf("admission called Herdr before refusal: %#v", f.fake.Calls)
	}
}
