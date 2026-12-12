package config

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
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

var replacedByDelivery = []string{"merge_mode", "review", "review_provider"}

func deliveryReplacement(key string) string {
	table, field := "", key
	if dot := strings.LastIndex(key, "."); dot >= 0 {
		table, field = key[:dot], key[dot+1:]
	}
	if !oneOf(field, replacedByDelivery...) {
		return ""
	}
	if table == "" || table == "defaults" {
		return "defaults.delivery"
	}
	if strings.HasPrefix(table, "repositories.") && len(table) > len("repositories.") {
		return table + ".delivery"
	}
	return ""
}

type deliveryChange struct {
	emptied  bool
	table    string
	removed  []string
	delivery string
}

func migrateDelivery(values map[string]any) ([]deliveryChange, []string) {
	tables := []string{"", "defaults"}
	if repositories, ok := values["repositories"].(map[string]any); ok {
		for _, name := range sortedMapKeys(repositories) {
			tables = append(tables, "repositories."+name)
		}
	}
	var changes []deliveryChange
	var report []string
	for _, name := range tables {
		table := values
		if name != "" {
			table, _ = lookupTable(values, name)
		}
		if table == nil {
			continue
		}
		change := deliveryChange{table: name}
		mode, _ := table["merge_mode"].(string)
		if review, ok := table["review"].(string); ok && review != "none" && review != "never" && mode != "local" {
			mode = "greenhouse"
		}
		if _, set := table["delivery"]; !set && mode != "" {
			change.delivery = mode
		}
		prefix := name
		if prefix != "" {
			prefix += "."
		}
		outcome := "removed"
		if change.delivery != "" {
			outcome = prefix + "delivery = " + strconv.Quote(change.delivery)
		}
		for _, key := range replacedByDelivery {
			if old, found := table[key]; found {
				change.removed = append(change.removed, key)
				report = append(report, fmt.Sprintf("%s%s = %q -> %s", prefix, key, fmt.Sprint(old), outcome))
				delete(table, key)
			}
		}
		if len(change.removed) == 0 {
			continue
		}
		if change.delivery != "" {
			table["delivery"] = change.delivery
		}
		if change.emptied = name != "" && len(table) == 0; change.emptied {
			deleteTable(values, name)
		}
		changes = append(changes, change)
	}
	return changes, report
}

func deleteTable(values map[string]any, name string) {
	rest, found := strings.CutPrefix(name, "repositories.")
	if !found {
		delete(values, name)
		return
	}
	repositories, _ := values["repositories"].(map[string]any)
	delete(repositories, rest)
	if len(repositories) == 0 {
		delete(values, "repositories")
	}
}

func lookupTable(values map[string]any, name string) (map[string]any, bool) {
	if rest, found := strings.CutPrefix(name, "repositories."); found {
		repositories, _ := values["repositories"].(map[string]any)
		table, ok := repositories[rest].(map[string]any)
		return table, ok
	}
	table, ok := values[name].(map[string]any)
	return table, ok
}

const deliveryReportSuffix = ".delivery-migration"

// DeliveryMigrationReports lists the delivery migration reports in home that
// the User has not deleted yet.
func DeliveryMigrationReports(home string) []string {
	reports, _ := filepath.Glob(filepath.Join(home, "config.toml"+deliveryReportSuffix))
	projects, _ := filepath.Glob(filepath.Join(home, "projects", "*", "config.toml"+deliveryReportSuffix))
	return append(reports, projects...)
}

func deliveryReportWarnings(path string) []string {
	if _, err := os.Stat(path + deliveryReportSuffix); err != nil {
		return nil
	}
	return []string{path + ": merge_mode, review and review_provider were replaced by delivery; read " + path + deliveryReportSuffix + ", then delete it"}
}
