package config

import (
	"fmt"
	"path/filepath"
)

// NoMistakes is the removed Merge Mode and review policy. Stored plans and
// review receipts written before its removal still name it.
const NoMistakes = "no-mistakes"

// MigrationError reports a removed setting value together with the replacement
// the User must choose; Posse never rewrites it automatically.
type MigrationError struct {
	Value       string
	Replacement string
}

func (e *MigrationError) Error() string {
	return fmt.Sprintf("%s was removed; use %s", e.Value, e.Replacement)
}

// ValidateDelivery accepts the delivery values new config and Briefs may select.
func ValidateDelivery(value string) error {
	if value == NoMistakes {
		return &MigrationError{Value: value, Replacement: "pr"}
	}
	if value != "local" && value != "pr" && value != "greenhouse" {
		return fmt.Errorf("must be greenhouse, pr or local")
	}
	return nil
}

const deliveryReportSuffix = ".delivery-migration"

// DeliveryMigrationReports lists the delivery migration reports in home that
// the User has not deleted yet.
func DeliveryMigrationReports(home string) []string {
	reports, _ := filepath.Glob(filepath.Join(home, "config.toml"+deliveryReportSuffix))
	projects, _ := filepath.Glob(filepath.Join(home, "projects", "*", "config.toml"+deliveryReportSuffix))
	return append(reports, projects...)
}
