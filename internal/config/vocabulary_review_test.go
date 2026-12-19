package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestVocabularyMalformedConfigRetainsInvalidError(t *testing.T) {
	for _, reader := range []string{"load", "edit"} {
		t.Run(reader, func(t *testing.T) {
			home := t.TempDir()
			path := filepath.Join(home, "config.toml")
			original := "[defaults\n"
			if err := os.WriteFile(path, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			var err error
			if reader == "load" {
				_, err = Load(home, "")
			} else {
				_, _, err = ReadFile(path)
			}
			var invalid *InvalidError
			if !errors.As(err, &invalid) || invalid.File != path || invalid.Cause == nil {
				t.Fatalf("malformed config lost file context: %T %v", err, err)
			}
			if data, readErr := os.ReadFile(path); readErr != nil || string(data) != original {
				t.Fatalf("malformed config changed: %q %v", data, readErr)
			}
		})
	}
}
