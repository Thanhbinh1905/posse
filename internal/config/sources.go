package config

import "strings"

func (spec KeySpec) legacyName(key string) string {
	if spec.legacy == "" {
		return key
	}
	if strings.Contains(spec.legacy, "<") {
		return strings.Replace(spec.legacy, strings.Split(spec.legacy, ".")[1], strings.Split(key, ".")[1], 1)
	}
	return spec.legacy
}

func PublicKey(key string) string {
	switch key {
	case "autonomy.land":
		return "autonomy.merge"
	case "remuda.setup":
		return "sandbox.setup"
	}
	for _, spec := range keySpecs {
		if spec.legacy != "" && schemaKeyMatches(spec.legacy, key) {
			if strings.Contains(spec.Key, "<") {
				return strings.Replace(spec.Key, strings.Split(spec.Key, ".")[1], strings.Split(key, ".")[1], 1)
			}
			return spec.Key
		}
	}
	return key
}

func IsDeprecatedKey(key string) bool {
	root, _, _ := strings.Cut(key, ".")
	switch root {
	case "lowkey", "review", "review_provider", "merge_mode", "landing_mode", "auto_teardown", "auto_unsaddle", "pr_poll", "forge", "gate", "gate_loop", "budget", "review_loop", "review_parallel", "pipeline", "full_pipeline", "workflows", "repositories", "research", "ci_loop", "worker_go_cache", "up", "pool", "remuda", "kinds":
		return true
	}
	for _, prefix := range []string{"identity.worker.", "lead.profiles.", "defaults.review."} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	switch key {
	case "knowledge.budget_bytes", "sandbox.confine", "autonomy.yolo", "autonomy.review", "defaults.dispatch_inheritance", "defaults.auto_teardown", "defaults.auto_unsaddle", "defaults.auto_recover", "defaults.recovery_attempts", "defaults.recovery_backoff", "defaults.pr_poll", "defaults.forge", "defaults.gate", "defaults.review", "defaults.review_provider", "defaults.merge_mode", "defaults.landing_mode":
		return true
	}
	return strings.HasPrefix(key, "profiles.") && (strings.HasSuffix(key, ".attribution") || strings.Contains(key, ".prices."))
}

func unknownKeyReason(key string) string {
	if name := PublicKey(key); name != key {
		return "use " + name
	}
	return "unknown configuration key"
}

func flatten(table map[string]any, prefix string, out map[string]any) {
	for field, value := range table {
		key := prefix + field
		if nested, ok := value.(map[string]any); ok {
			flatten(nested, key+".", out)
			continue
		}
		out[key] = value
	}
}

func readSettings(path string, project bool) (map[string]any, []string, []error) {
	raw, _, err := ReadFile(path)
	if err != nil {
		return nil, nil, []error{err}
	}
	flat := map[string]any{}
	if rules, ok := tableEntries(raw["dispatch"]); ok {
		delete(raw, "dispatch")
		for _, rule := range rules {
			if fallback, ok := rule["default"].(map[string]any); ok {
				flatten(fallback, "dispatch.default.", flat)
				delete(rule, "default")
			}
		}
		flat["dispatch"] = rules
	}
	flatten(raw, "", flat)
	values := map[string]any{}
	var ignored []string
	var issues []error
	for _, old := range sortedMapKeys(flat) {
		key := PublicKey(old)
		if _, wins := flat[key]; wins && key != old {
			continue
		}
		if IsDeprecatedKey(key) {
			ignored = append(ignored, old)
			continue
		}
		if err := ValidateSetting(key, flat[old], project); err != nil {
			if key == "autonomy.merge" && !project {
				old = "autonomy"
			}
			issues = append(issues, settingIssue(path, old, err))
			continue
		}
		values[key] = flat[old]
	}
	return values, ignored, issues
}

// The runtime structs still use the previous nesting. Translate only validated keys.
func runtimeValues(values map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range values {
		if key == "dispatch_rules" {
			continue
		}
		spec, _ := Lookup(key)
		path := spec.legacyName(key)
		if key == "dispatch.default" {
			path = "dispatch_default.use"
		}
		table := out
		for {
			head, tail, more := strings.Cut(path, ".")
			if !more {
				table[head] = value
				break
			}
			if table[head] == nil {
				table[head] = map[string]any{}
			}
			table = table[head].(map[string]any)
			path = tail
		}
	}
	return out
}

func (c Config) Settings(effective bool) (map[string]any, map[string][]string, error) {
	values := map[string]any{}
	sources := map[string][]string{}
	files := c.Files
	if effective {
		for _, spec := range keySpecs {
			if !strings.Contains(spec.Key, "<") {
				values[spec.Key] = spec.Default
				sources[spec.Key] = []string{"built-in default"}
			}
		}
		for kind, k := range c.Kinds {
			key := "harness." + kind + ".args"
			values[key] = k.LeadArgs
			sources[key] = []string{"built-in default"}
		}
	} else {
		files = files[len(files)-1:]
	}
	for _, path := range files {
		settings, _, issues := readSettings(path, path != c.Files[0])
		if len(issues) > 0 {
			return nil, nil, issues[0]
		}
		for key, value := range settings {
			if key == "dispatch_rules" && effective {
				values[key] = c.Dispatch
				if sources[key][0] == "built-in default" {
					sources[key] = nil
				}
				sources[key] = append([]string{path}, sources[key]...)
				continue
			}
			values[key] = value
			sources[key] = []string{path}
		}
	}
	return values, sources, nil
}

func (c Config) EffectiveSources() (map[string][]string, error) {
	_, sources, err := c.Settings(true)
	return sources, err
}
