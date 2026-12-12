package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/thanhbinh1905/posse/internal/atomicfile"
)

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
	case "autonomy.land":
		return "autonomy.merge"
	}
	if strings.HasPrefix(key, "remuda.") {
		return "pool." + strings.TrimPrefix(key, "remuda.")
	}
	if strings.HasPrefix(key, "repositories.") && strings.HasSuffix(key, ".landing_mode") && len(key) > len("repositories.")+len(".landing_mode") {
		return strings.TrimSuffix(key, ".landing_mode") + ".merge_mode"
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
	if reason := reviewLoopKeyRemoved(key); reason != "" {
		return reason
	}
	replacement := ReplacementKey(key)
	if replacement == "" {
		replacement = key
	}
	if delivery := deliveryReplacement(replacement); delivery != "" {
		replacement = delivery
	}
	if replacement != key {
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
// before it is validated. The v3 migration replaces merge_mode, review and
// review_provider with delivery and writes its report next to the file.
func migrateVocabularyFile(path string) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	version, err := vocabularyVersion(data, path)
	if err != nil || version >= 3 {
		return err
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
	if err != nil || version >= 3 {
		return err
	}
	values := map[string]any{}
	if _, err := toml.Decode(string(data), &values); err != nil {
		return &InvalidError{File: path, Key: tomlErrorKey(err), Cause: err}
	}
	originalValues := clone(values).(map[string]any)
	var changed bool
	if version == 0 {
		changed, err = migrateVocabularyMap(values, "")
	}
	if err != nil {
		return &InvalidError{File: path, Key: "config", Cause: err}
	}
	renamed := clone(values).(map[string]any)
	deliveryChanges, report := migrateDelivery(values)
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
	text := string(data)
	if changed {
		if text, err = rewriteVocabularyText(text, renamed); err != nil {
			return &InvalidError{File: path, Key: "config", Cause: err}
		}
	}
	unmarked := strings.TrimPrefix(strings.TrimPrefix(text, vocabularyMarkerV1), vocabularyMarkerV2)
	if !changed && len(deliveryChanges) == 0 {
		if unmarked != text {
			return atomicfile.Write(path, []byte(vocabularyMarker+unmarked), filePerm(path))
		}
		return atomicfile.Write(path+".vocabulary", []byte(vocabularyMarker), 0o600)
	}
	if text, err = rewriteDeliveryText(unmarked, deliveryChanges, values); err != nil {
		return &InvalidError{File: path, Key: "config", Cause: err}
	}
	if version == 0 && containsLegacyVocabulary(originalValues, "") {
		if err := writeFileIfMissing(path+".v014", data, filePerm(path)); err != nil {
			return err
		}
	}
	if len(report) > 0 {
		if err := writeFileIfMissing(path+".v034", data, filePerm(path)); err != nil {
			return err
		}
		header := fmt.Sprintf("merge_mode, review and review_provider were replaced by delivery in %s; the original is %s.v034\n", path, path)
		if err := atomicfile.Write(path+deliveryReportSuffix, []byte(header+strings.Join(report, "\n")+"\n"), 0o600); err != nil {
			return err
		}
	}
	return atomicfile.Write(path, []byte(vocabularyMarker+text), filePerm(path))
}

func rewriteDeliveryText(text string, changes []deliveryChange, expected map[string]any) (string, error) {
	for _, change := range changes {
		prefix := change.table
		if prefix != "" {
			prefix += "."
		}
		renamed := false
		if change.delivery != "" {
			first := assignmentSpan{lineStart: -1}
			for _, key := range change.removed {
				if match, found := findAssignment(text, change.table, key); found && (first.lineStart < 0 || match.lineStart < first.lineStart) {
					first = match
				}
			}
			literal := strconv.Quote(change.delivery)
			if match, found := findAssignment(text, change.table, "merge_mode"); found && strings.Trim(text[match.valueStart:match.valueEnd], `"'`) == change.delivery {
				head := strings.Replace(text[match.lineStart:match.valueStart], "merge_mode", "delivery", 1)
				text, renamed = text[:match.lineStart]+head+literal+text[match.valueEnd:], true
			} else if first.lineStart >= 0 {
				line := text[first.lineStart:first.valueStart]
				indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
				text = text[:first.lineStart] + indent + "delivery = " + literal + "\n" + text[first.lineStart:]
			}
		}
		for _, key := range change.removed {
			if key == "merge_mode" && renamed {
				continue
			}
			var err error
			if text, _, err = removeTOMLValue(text, prefix+key); err != nil {
				return "", err
			}
		}
		if start, end, found := tableRange(text, change.table); found && change.emptied && strings.TrimSpace(text[start:end]) == "" {
			text = text[:strings.LastIndexByte(text[:start-1], '\n')+1] + text[end:]
		}
	}
	text = strings.TrimRight(text, "\n") + "\n"
	decoded := map[string]any{}
	if _, err := toml.Decode(text, &decoded); err == nil && reflect.DeepEqual(decoded, expected) {
		return text, nil
	}
	var encoded bytes.Buffer
	if err := toml.NewEncoder(&encoded).Encode(expected); err != nil {
		return "", err
	}
	return encoded.String(), nil
}

func migrateVocabularyMap(values map[string]any, prefix string) (bool, error) {
	changed := false
	for key, value := range values {
		full := key
		if prefix != "" {
			full = prefix + "." + key
		}
		target := ReplacementKey(full)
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
