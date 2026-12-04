package config

import (
	"path/filepath"
	"testing"
)

func TestDeliverySchemaDefaultsAndProjectOverride(t *testing.T) {
	spec, ok := Lookup("defaults.delivery")
	if !ok || spec.Default != "pr" || len(spec.Allowed) != 3 || spec.Allowed[0] != "greenhouse" || spec.Allowed[1] != "pr" || spec.Allowed[2] != "local" {
		t.Fatalf("delivery schema = %+v, %v", spec, ok)
	}
	home := t.TempDir()
	got, err := Load(home, "shop")
	if err != nil || got.Defaults.Delivery != "pr" {
		t.Fatalf("default delivery = %q, %v; want pr", got.Defaults.Delivery, err)
	}
	if _, err := SetFile(filepath.Join(home, "config.toml"), "defaults.delivery", "pr", false); err != nil {
		t.Fatal(err)
	}
	got, err = Load(home, "shop")
	if err != nil || got.Defaults.Delivery != "pr" {
		t.Fatalf("global delivery = %q, %v; want pr", got.Defaults.Delivery, err)
	}
	if _, err := SetFile(ConfigPath(home, "shop"), "defaults.delivery", "greenhouse", true); err != nil {
		t.Fatal(err)
	}
	got, err = Load(home, "shop")
	if err != nil || got.Defaults.Delivery != "greenhouse" {
		t.Fatalf("Project delivery = %q, %v; want greenhouse", got.Defaults.Delivery, err)
	}
	if _, err := SetFile(ConfigPath(home, "shop"), "repositories.api.delivery", "local", true); err != nil {
		t.Fatal(err)
	}
	got, err = Load(home, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if got.Repositories["api"].Delivery != "local" || got.MemberReview("api") != "none" || got.EffectiveReviewProvider("api") != "builtin" {
		t.Fatalf("member delivery gates = %q, %q, %q", got.Repositories["api"].Delivery, got.MemberReview("api"), got.EffectiveReviewProvider("api"))
	}
}
