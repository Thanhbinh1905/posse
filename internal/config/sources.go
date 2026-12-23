package config

import "strings"

func IsDeprecatedKey(key string) bool {
	root, _, _ := strings.Cut(key, ".")
	switch root {
	case "repositories":
		_, current := Lookup(key)
		return !current
	case "lowkey", "review", "review_provider", "merge_mode", "landing_mode", "auto_teardown", "auto_unsaddle", "pr_poll", "forge", "gate", "gate_loop", "budget", "review_loop", "review_parallel", "pipeline", "full_pipeline", "workflows", "research", "ci_loop", "worker_go_cache", "up", "pool", "remuda", "kinds":
		return true
	}
	for _, prefix := range []string{"identity.worker.", "lead.profiles.", "defaults.review."} {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	switch key {
	case "identity.lead.name", "identity.lead.language", "identity.lead.persona", "identity.lead.address_user", "identity.persona", "identity.address_user", "notify.command", "lead.kind", "autonomy.land", "retention.task_artifacts", "dispatch", "dispatch.default.use":
		return true
	case "defaults.max_workers", "defaults.stall_after", "defaults.idle_after", "defaults.delivery", "defaults.target_branch", "defaults.merge_method", "defaults.delete_branch_on_merge":
		return true
	case "knowledge.budget_bytes", "sandbox.confine", "autonomy.yolo", "autonomy.review", "defaults.dispatch_inheritance", "defaults.auto_teardown", "defaults.auto_unsaddle", "defaults.auto_recover", "defaults.recovery_attempts", "defaults.recovery_backoff", "defaults.pr_poll", "defaults.forge", "defaults.gate", "defaults.review", "defaults.review_provider", "defaults.merge_mode", "defaults.landing_mode":
		return true
	}
	parts := strings.SplitN(key, ".", 4)
	return len(parts) >= 3 && parts[0] == "profiles" && (parts[2] == "kind" || parts[2] == "attribution" || parts[2] == "prices")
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
	flatten(raw, "", flat)
	values := map[string]any{}
	var ignored []string
	var issues []error
	for _, key := range sortedMapKeys(flat) {
		if IsDeprecatedKey(key) {
			ignored = append(ignored, strings.NewReplacer("\n", `\n`, "\r", `\r`).Replace(key))
			continue
		}
		if err := ValidateSetting(key, flat[key], project); err != nil {
			if key == "autonomy.merge" && !project {
				key = "autonomy"
			}
			issues = append(issues, settingIssue(path, key, err))
			continue
		}
		values[key] = flat[key]
	}
	return values, ignored, issues
}

func runtimePath(key string) string {
	switch key {
	case "lead.harness":
		return "lead.kind"
	case "max_workers", "stall_after", "idle_after", "delivery", "target_branch", "merge_method", "delete_branch_on_merge":
		return "defaults." + key
	case "sandbox.setup":
		return "pool.setup"
	case "retention":
		return "retention.task_artifacts"
	case "dispatch.default":
		return "dispatch_default.use"
	}
	root, rest, _ := strings.Cut(key, ".")
	switch root {
	case "identity":
		return "identity.lead." + rest
	case "harness":
		return "kinds." + strings.TrimSuffix(rest, ".args") + ".lead_args"
	case "profiles":
		if profile, ok := strings.CutSuffix(key, ".harness"); ok {
			return profile + ".kind"
		}
	}
	return key
}

func runtimeValues(values map[string]any) map[string]any {
	out := map[string]any{}
	for key, value := range values {
		if key == "dispatch_rules" {
			continue
		}
		path := runtimePath(key)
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
	} else if len(files) > 0 {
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
