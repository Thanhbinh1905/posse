package config

import (
	"fmt"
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

// replacedByDelivery lists the settings vocabulary 3 folded into delivery.
var replacedByDelivery = []string{"merge_mode", "review", "review_provider"}

// deliveryReplacement names the delivery key that replaced a removed key, or "".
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
	table    string
	removed  []string
	delivery string
}

// migrateDelivery replaces merge_mode, review and review_provider in every
// table of values with delivery. A table keeps its merge_mode as delivery,
// except that a review other than none asks for greenhouse unless it merges
// locally. review_provider alone selects nothing.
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
		changes = append(changes, change)
	}
	return changes, report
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
