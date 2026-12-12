package app

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/thanhbinh1905/posse/internal/axi"
)

const greenhouseInstallCommand = "go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest"

func requireGreenhouseInstalled(home string) error {
	if _, err := greenhouseBinary(home); err != nil {
		return axi.Failure("greenhouse_missing", "delivery = greenhouse needs Greenhouse: "+err.Error(), false, "Install it with `"+greenhouseInstallCommand+"`", "Or choose another delivery with `posse config set defaults.delivery pr`")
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
