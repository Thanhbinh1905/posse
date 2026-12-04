package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/thanhbinh1905/posse/internal/atomicfile"
)

var deliveryMigrationReports = struct {
	sync.Mutex
	byPath map[string][]string
}{byPath: map[string][]string{}}

func takeDeliveryMigrationReport(path string) []string {
	deliveryMigrationReports.Lock()
	defer deliveryMigrationReports.Unlock()
	report := deliveryMigrationReports.byPath[path]
	delete(deliveryMigrationReports.byPath, path)
	return report
}

func recordDeliveryMigrationReport(path string, report []string) {
	if len(report) == 0 {
		return
	}
	deliveryMigrationReports.Lock()
	deliveryMigrationReports.byPath[path] = append(deliveryMigrationReports.byPath[path], report...)
	deliveryMigrationReports.Unlock()
}

const (
	vocabularyMarkerV1               = "# posse vocabulary: 1\n"
	vocabularyMarkerV2               = "# posse vocabulary: 2\n"
	vocabularyMarker                 = "# posse vocabulary: 3\n"
	deprecatedWorkerDisplayPrefixKey = "identity.worker.display_prefix"
	legacyForgeKey                   = "defaults.forge"
)

func vocabularyMarkerVersion(data []byte) int {
	switch {
	case bytes.HasPrefix(data, []byte(vocabularyMarker)):
		return 3
	case bytes.HasPrefix(data, []byte(vocabularyMarkerV2)):
		return 2
	case bytes.HasPrefix(data, []byte(vocabularyMarkerV1)):
		return 1
	default:
		return 0
	}
}

func vocabularyVersion(data []byte, path string) (int, error) {
	if version := vocabularyMarkerVersion(data); version > 0 {
		return version, nil
	}
	marker, err := os.ReadFile(path + ".vocabulary")
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return vocabularyMarkerVersion(marker), nil
}

// IsDeprecatedKey identifies retired keys that can still be unset.
func IsDeprecatedKey(key string) bool {
	return key == deprecatedWorkerDisplayPrefixKey || key == legacyForgeKey
}

// ReplacementKey is shared by validation and the one-time stored-config upgrade.
func ReplacementKey(key string) string {
	switch key {
	case "remuda":
		return "pool"
	case "landing_mode":
		return "merge_mode"
	case "auto_unsaddle":
		return "auto_teardown"
	case "defaults.landing_mode":
		return "defaults.merge_mode"
	case "defaults.auto_unsaddle":
		return "defaults.auto_teardown"
	case "merge_mode", "defaults.merge_mode", "review", "defaults.review", "review_provider":
		return "delivery"
	case "autonomy.land":
		return "autonomy.merge"
	}
	if strings.HasPrefix(key, "remuda.") {
		return "pool." + strings.TrimPrefix(key, "remuda.")
	}
	if strings.HasPrefix(key, "repositories.") {
		for _, suffix := range []string{".landing_mode", ".merge_mode", ".review", ".review_provider"} {
			if strings.HasSuffix(key, suffix) && len(key) > len("repositories.")+len(suffix) {
				return strings.TrimSuffix(key, suffix) + map[string]string{".landing_mode": ".merge_mode", ".merge_mode": ".delivery", ".review": ".delivery", ".review_provider": ".delivery"}[suffix]
			}
		}
	}
	return ""
}

func unknownKeyReason(key string) string {
	if key == deprecatedWorkerDisplayPrefixKey {
		return "deprecated and has no effect; remove it from the config file"
	}
	if canonicalSchemaKey(key) == legacyForgeKey {
		return "is no longer settable; Posse detects the forge automatically. For an override, set " + repositoryForgeKey
	}
	if key == "defaults.auto_recover" {
		return autoRecoverRemoved
	}
	if replacement := ReplacementKey(key); replacement != "" {
		return "was removed; use " + replacement
	}
	return "unknown configuration key"
}

func preserveVocabularyBackup(path string, original []byte) error {
	version, err := vocabularyVersion(original, path)
	if err != nil {
		return err
	}
	if version > 0 {
		return nil
	}
	var values map[string]any
	if _, err := toml.Decode(string(original), &values); err != nil {
		return err
	}
	if !containsLegacyVocabulary(values, "") {
		return nil
	}
	return writeFileIfMissing(path+".v014", original, filePerm(path))
}

func containsLegacyVocabulary(values map[string]any, prefix string) bool {
	for key, value := range values {
		full := key
		if prefix != "" {
			full = prefix + "." + key
		}
		if ReplacementKey(full) != "" {
			return true
		}
		if key == "auto_teardown" && value == "landed" {
			return true
		}
		if text, ok := value.(string); ok && migrateVocabularyString(full, text) != text {
			return true
		}
		if table, ok := value.(map[string]any); ok && containsLegacyVocabulary(table, full) {
			return true
		}
		if full == "dispatch" {
			if rules, ok := tableEntries(value); ok {
				for _, rule := range rules {
					if legacyTaskType(rule["type"]) != "" {
						return true
					}
				}
			}
		}
	}
	return false
}

func writeFileIfMissing(path string, data []byte, mode os.FileMode) error {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode.Perm())
	if errors.Is(err, os.ErrExist) {
		return nil
	}
	if err != nil {
		return err
	}
	complete := false
	defer func() {
		if !complete {
			_ = file.Close()
			_ = os.Remove(path)
		}
	}()
	if err := file.Chmod(mode.Perm()); err != nil {
		return err
	}
	if _, err := file.Write(data); err != nil {
		return err
	}
	if err := file.Sync(); err != nil {
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	complete = true
	return nil
}

// migrateVocabularyFile upgrades stored config once per vocabulary version,
// before it is validated. The v2 migration renames review local to quick; later
// explicit local values are rejected rather than treated as an alias.
func migrateVocabularyFile(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	version, err := vocabularyVersion(data, path)
	if err != nil {
		return err
	}
	if version >= 3 {
		var values map[string]any
		if _, err := toml.Decode(string(data), &values); err != nil {
			return &InvalidError{File: path, Key: tomlErrorKey(err), Cause: err}
		}
		if !containsLegacyDelivery(values, "") {
			return nil
		}
	}
	lock, err := os.OpenFile(path+".vocabulary-lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)
	data, err = os.ReadFile(path)
	if err != nil {
		return err
	}
	version, err = vocabularyVersion(data, path)
	if err != nil {
		return err
	}
	values := map[string]any{}
	if _, err := toml.Decode(string(data), &values); err != nil {
		return &InvalidError{File: path, Key: tomlErrorKey(err), Cause: err}
	}
	originalValues := clone(values).(map[string]any)
	if version >= 3 && !containsLegacyDelivery(originalValues, "") {
		return nil
	}
	var changed bool
	if version == 1 {
		changed = migrateReviewPolicies(values, "")
	} else {
		changed, err = migrateVocabularyMap(values, "")
	}
	vocabularyValues := clone(values).(map[string]any)
	legacyDelivery, deliveryChanges, migrationErr := migrateDeliverySettings(values, "")
	if migrationErr != nil {
		var invalid *InvalidError
		if errors.As(migrationErr, &invalid) {
			invalid.File = path
		}
		return migrationErr
	}
	changed = changed || legacyDelivery
	if err != nil {
		return &InvalidError{File: path, Key: "config", Cause: err}
	}
	// Check the rewritten schema before recording completion. Allow Project
	// shorthand here; Load enforces the actual file's global/Project scope.
	validationValues := clone(values).(map[string]any)
	removeLegacyGateSettings(path, validationValues)
	removeDeprecatedSettings(path, validationValues)
	// A removed value survives the rename unchanged; Load then reports it under
	// its canonical key, where `posse config set` can replace it.
	for _, issue := range SchemaValidationErrors(path, validationValues, true) {
		var migration *MigrationError
		if !errors.As(issue, &migration) {
			return issue
		}
	}
	inlineVersion := vocabularyMarkerVersion(data)
	if !changed {
		if inlineVersion > 0 {
			marker := []byte(vocabularyMarkerV1)
			if inlineVersion == 2 {
				marker = []byte(vocabularyMarkerV2)
			}
			updated := append([]byte(vocabularyMarker), data[len(marker):]...)
			return atomicfile.Write(path, updated, filePerm(path))
		}
		return atomicfile.Write(path+".vocabulary", []byte(vocabularyMarker), 0o600)
	}
	vocabularyText, err := rewriteVocabularyText(string(data), vocabularyValues)
	if err != nil {
		return &InvalidError{File: path, Key: "config", Cause: err}
	}
	updatedText, err := rewriteVocabularyText(removeLegacyDeliveryLines(vocabularyText, values), values)
	if err != nil {
		return &InvalidError{File: path, Key: "config", Cause: err}
	}
	switch inlineVersion {
	case 1:
		updatedText = strings.TrimPrefix(updatedText, vocabularyMarkerV1)
	case 2:
		updatedText = strings.TrimPrefix(updatedText, vocabularyMarkerV2)
	case 3:
		updatedText = strings.TrimPrefix(updatedText, vocabularyMarker)
	}
	updated := append([]byte(vocabularyMarker), []byte(updatedText)...)
	if containsReviewLocal(originalValues, "") {
		if err := writeFileIfMissing(path+".v015", data, filePerm(path)); err != nil {
			return err
		}
	}
	if version == 0 && containsLegacyVocabulary(originalValues, "") {
		if err := writeFileIfMissing(path+".v014", data, filePerm(path)); err != nil {
			return err
		}
	}
	if err := atomicfile.Write(path, updated, filePerm(path)); err != nil {
		return err
	}
	for i := range deliveryChanges {
		deliveryChanges[i] = path + ": " + deliveryChanges[i]
	}
	recordDeliveryMigrationReport(path, deliveryChanges)
	return nil
}

func containsReviewLocal(values map[string]any, prefix string) bool {
	for key, value := range values {
		full := key
		if prefix != "" {
			full = prefix + "." + key
		}
		if text, ok := value.(string); ok && isReviewPolicyPath(full) && text == "local" {
			return true
		}
		if table, ok := value.(map[string]any); ok && containsReviewLocal(table, full) {
			return true
		}
	}
	return false
}

func isReviewPolicyPath(path string) bool {
	if path == "review" || path == "defaults.review" {
		return true
	}
	return strings.HasPrefix(path, "repositories.") && strings.HasSuffix(path, ".review") && strings.Count(path, ".") == 2
}

func greenhouseAvailable() bool {
	if _, err := exec.LookPath("greenhouse"); err == nil {
		return true
	}
	if home, err := os.UserHomeDir(); err == nil {
		candidate := filepath.Join(home, ".local", "bin", "greenhouse")
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return true
		}
	}
	if executable, err := os.Executable(); err == nil {
		candidate := filepath.Join(filepath.Dir(executable), "greenhouse")
		if info, err := os.Stat(candidate); err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0 {
			return true
		}
	}
	return false
}

func migrateDeliverySettings(values map[string]any, prefix string) (bool, []string, error) {
	changed := false
	var report []string
	migrateTable := func(table map[string]any, path string) error {
		delivery, hasDelivery := table["delivery"]
		mode, hasMode := table["merge_mode"]
		review, hasReview := table["review"]
		provider, hasProvider := table["review_provider"]
		if !hasMode && !hasReview && !hasProvider {
			return nil
		}
		invalid := func(key, reason string) error {
			return &InvalidError{Key: strings.TrimPrefix(path+"."+key, "."), Reason: reason}
		}
		if hasMode {
			text, ok := mode.(string)
			if !ok {
				return invalid("merge_mode", "must be greenhouse, pr or local")
			}
			if err := ValidateMergeMode(text); err != nil {
				var migration *MigrationError
				if !errors.As(err, &migration) {
					return &InvalidError{Key: strings.TrimPrefix(path+".merge_mode", "."), Cause: err}
				}
			}
		}
		if hasReview {
			text, ok := review.(string)
			if !ok || !oneOf(text, "none", "quick", "local", "full-pipeline", "always", "on_risk", "never", NoMistakes) {
				return invalid("review", "must be none, quick or full-pipeline")
			}
		}
		if hasProvider {
			text, ok := provider.(string)
			if !ok || !oneOf(text, "builtin", "greenhouse") {
				return invalid("review_provider", "must be builtin or greenhouse")
			}
		}
		fallbackReason := ""
		if hasDelivery {
			if mode == NoMistakes || review == NoMistakes {
				key := "merge_mode"
				if review == NoMistakes {
					key = "review"
				}
				return &InvalidError{Key: strings.TrimPrefix(path+"."+key, "."), Cause: &MigrationError{Value: NoMistakes, Replacement: "pr"}}
			} else if (review == "quick" || review == "local" || review == "full-pipeline") && delivery != "greenhouse" {
				fallbackReason = "the existing delivery value takes precedence; the review gate was dropped"
			}
		} else {
			selected := "pr"
			if mode == NoMistakes || review == NoMistakes {
				return &InvalidError{Key: strings.TrimPrefix(path+".delivery", "."), Cause: &MigrationError{Value: NoMistakes, Replacement: "pr"}}
			}
			if mode == "local" {
				selected = "local"
			}
			if review == "none" && !hasMode {
				selected = "pr"
			}
			explicitGreenhouse := mode == "greenhouse"
			needsGreenhouse := explicitGreenhouse || mode != "local" && review != "none" && (review == "quick" || review == "local" || review == "full-pipeline" || review == "always" || review == "on_risk" || provider == "greenhouse" && review != nil)
			if needsGreenhouse && greenhouseAvailable() {
				selected = "greenhouse"
			} else if explicitGreenhouse {
				selected = "greenhouse"
				fallbackReason = "Greenhouse is unavailable; explicit selection remains greenhouse. Install it with `go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest`"
			} else if needsGreenhouse {
				selected = "pr"
				fallbackReason = "Greenhouse is unavailable; the review gate was dropped. Install it with `go install github.com/Thanhbinh1905/greenhouse/cmd/greenhouse@latest`"
			}
			table["delivery"] = selected
		}
		for _, key := range []string{"merge_mode", "review", "review_provider"} {
			if _, exists := table[key]; exists {
				delete(table, key)
				source := strings.TrimPrefix(path+"."+key, ".")
				target := strings.TrimPrefix(path+".delivery", ".")
				entry := source + " -> " + target + " = " + fmt.Sprint(table["delivery"])
				if fallbackReason != "" {
					entry += " (" + fallbackReason + ")"
				}
				report = append(report, entry)
			}
		}
		changed = true
		return nil
	}
	if prefix == "" {
		defaults, _ := values["defaults"].(map[string]any)
		rootKeys := []string{}
		for _, key := range []string{"merge_mode", "review", "review_provider"} {
			if _, exists := values[key]; exists {
				rootKeys = append(rootKeys, key)
			}
		}
		if len(rootKeys) > 0 {
			if defaults == nil {
				defaults = map[string]any{}
				values["defaults"] = defaults
			}
			for _, key := range rootKeys {
				defaults[key] = values[key]
				delete(values, key)
			}
			if err := migrateTable(defaults, "defaults"); err != nil {
				return false, nil, err
			}
		}
		if table, ok := values["defaults"].(map[string]any); ok {
			if err := migrateTable(table, "defaults"); err != nil {
				return false, nil, err
			}
		}
		if repos, ok := values["repositories"].(map[string]any); ok {
			for name, raw := range repos {
				if table, ok := raw.(map[string]any); ok {
					if err := migrateTable(table, "repositories."+name); err != nil {
						return false, nil, err
					}
				}
			}
		}
	}
	return changed, report, nil
}

func removeLegacyDeliveryLines(contents string, expected map[string]any) string {
	var out strings.Builder
	section := []string{}
	written := map[string]bool{}
	existing := existingDeliverySections(contents)
	rootDelivery, defaultsWritten, defaultsPresent := false, false, false
	for offset := 0; offset < len(contents); {
		end := strings.IndexByte(contents[offset:], '\n')
		if end < 0 {
			end = len(contents)
		} else {
			end += offset
		}
		line := contents[offset:end]
		if _, start, stop, ok := tableHeaderSpans(contents, offset, end); ok {
			section = tomlKeyPath(contents[start:stop])
			if strings.Join(section, ".") == "defaults" {
				defaultsPresent = true
				if rootDelivery && !existing["defaults"] {
					out.WriteString(line)
					out.WriteByte('\n')
					out.WriteString("delivery = \"" + deliveryAt(expected, []string{"defaults"}) + "\"")
					out.WriteByte('\n')
					defaultsWritten = true
					written["defaults"] = true
					offset = end + 1
					continue
				}
			}
		}
		remove := false
		if equal := findTOMLCharacter(contents, offset, end, '='); equal >= 0 {
			left, right := trimTOMLRange(contents, offset, equal)
			key := strings.Join(append(append([]string(nil), section...), tomlKeyPath(contents[left:right])...), ".")
			if isLegacyDeliveryKey(key) {
				remove = true
				if len(section) == 0 {
					rootDelivery = true
				}
				path := strings.Join(section, ".")
				if len(section) > 0 && !written[path] && !existing[path] {
					if value := deliveryAt(expected, section); value != "" {
						out.WriteString("delivery = \"" + value + "\"")
						if comment := strings.Index(line, "#"); comment >= 0 {
							out.WriteString(" " + line[comment:])
						}
					}
					written[path] = true
				}
			}
		}
		if !remove {
			out.WriteString(line)
		}
		if end < len(contents) {
			out.WriteByte('\n')
			offset = end + 1
		} else {
			offset = end
		}
	}
	if rootDelivery && !defaultsWritten && !existing["defaults"] && !defaultsPresent {
		if out.Len() > 0 && !strings.HasSuffix(out.String(), "\n") {
			out.WriteByte('\n')
		}
		out.WriteString("[defaults]\ndelivery = \"" + deliveryAt(expected, []string{"defaults"}) + "\"\n")
	}
	return out.String()
}

func existingDeliverySections(contents string) map[string]bool {
	sections := map[string]bool{}
	section := []string{}
	for offset := 0; offset < len(contents); {
		end := strings.IndexByte(contents[offset:], '\n')
		if end < 0 {
			end = len(contents)
		} else {
			end += offset
		}
		if _, start, stop, ok := tableHeaderSpans(contents, offset, end); ok {
			section = tomlKeyPath(contents[start:stop])
		} else if equal := findTOMLCharacter(contents, offset, end, '='); equal >= 0 {
			left, right := trimTOMLRange(contents, offset, equal)
			if strings.Join(append(append([]string(nil), section...), tomlKeyPath(contents[left:right])...), ".") == strings.Join(append(append([]string(nil), section...), "delivery"), ".") {
				sections[strings.Join(section, ".")] = true
			}
		}
		if end == len(contents) {
			break
		}
		offset = end + 1
	}
	return sections
}

func deliveryAt(values map[string]any, section []string) string {
	if len(section) == 0 {
		if defaults, ok := values["defaults"].(map[string]any); ok {
			if value, _ := defaults["delivery"].(string); value != "" {
				return value
			}
		}
	}
	current := values
	for _, key := range section {
		next, ok := current[key].(map[string]any)
		if !ok {
			return ""
		}
		current = next
	}
	value, _ := current["delivery"].(string)
	return value
}

func migrateReviewPolicies(values map[string]any, prefix string) bool {
	changed := false
	for key, value := range values {
		full := key
		if prefix != "" {
			full = prefix + "." + key
		}
		if text, ok := value.(string); ok && isReviewPolicyPath(full) && text == "local" {
			values[key], value, changed = "quick", "quick", true
		}
		if table, ok := value.(map[string]any); ok && migrateReviewPolicies(table, full) {
			changed = true
		}
	}
	return changed
}

func containsLegacyDelivery(values map[string]any, prefix string) bool {
	for key, value := range values {
		full := key
		if prefix != "" {
			full = prefix + "." + key
		}
		if isLegacyDeliveryKey(full) {
			return true
		}
		if table, ok := value.(map[string]any); ok && containsLegacyDelivery(table, full) {
			return true
		}
	}
	return false
}

func isLegacyDeliveryKey(key string) bool {
	if oneOf(key, "merge_mode", "defaults.merge_mode", "review", "defaults.review", "review_provider") {
		return true
	}
	if !strings.HasPrefix(key, "repositories.") {
		return false
	}
	return strings.HasSuffix(key, ".merge_mode") || strings.HasSuffix(key, ".review") || strings.HasSuffix(key, ".review_provider")
}

func migrateVocabularyMap(values map[string]any, prefix string) (bool, error) {
	changed := false
	for key, value := range values {
		full := key
		if prefix != "" {
			full = prefix + "." + key
		}
		target := ""
		if !isLegacyDeliveryKey(full) {
			target = ReplacementKey(full)
		}
		if target != "" {
			newKey := target[strings.LastIndex(target, ".")+1:]
			if newKey != key {
				if _, exists := values[newKey]; exists {
					return false, fmt.Errorf("both %s and its replacement %s are present; keep %s", full, target, target)
				}
				delete(values, key)
				values[newKey], key, full, changed = value, newKey, target, true
			}
		}
		if text, ok := value.(string); ok && isReviewPolicyPath(full) && text == "local" {
			values[key], value, changed = "quick", "quick", true
		}
		if table, ok := value.(map[string]any); ok {
			childChanged, err := migrateVocabularyMap(table, full)
			if err != nil {
				return false, err
			}
			changed = changed || childChanged
		}
		if full == "dispatch" {
			if rules, ok := tableEntries(value); ok {
				for _, rule := range rules {
					if replacement := legacyTaskType(rule["type"]); replacement != "" {
						rule["type"], changed = replacement, true
					}
				}
			}
		}
		if strings.HasPrefix(full, "kinds.") && key == "notice_delivery" && value == "lookout" {
			values[key], changed = "watch", true
		}
		if key == "auto_teardown" && value == "landed" {
			values[key], changed = "merged", true
		}
	}
	return changed, nil
}

func legacyTaskType(value any) string {
	switch value {
	case "ship":
		return "change"
	case "scout":
		return "research"
	}
	return ""
}
