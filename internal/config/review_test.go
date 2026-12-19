package config

import (
	"testing"
)

func TestDeliveryDefaultsToGreenhouseAndAcceptsEveryMode(t *testing.T) {
	cfg, err := Load(t.TempDir(), "shop")
	if err != nil || cfg.Defaults.Delivery != "greenhouse" {
		t.Fatalf("default delivery = %q, err=%v", cfg.Defaults.Delivery, err)
	}
	for _, mode := range []string{"greenhouse", "pr", "local"} {
		if err := ValidateDelivery(mode); err != nil {
			t.Errorf("ValidateDelivery(%q): %v", mode, err)
		}
	}
}
