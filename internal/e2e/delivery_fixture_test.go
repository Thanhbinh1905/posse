//go:build e2e

package e2e

import "testing"

func setFixtureDelivery(t *testing.T, binary, cwd string, env []string, delivery, project string) {
	t.Helper()
	args := []string{"config", "set", "defaults.delivery", delivery}
	if project != "" {
		args = append(args, "--project", project)
	}
	runPosse(t, binary, cwd, env, args...)
}

func setFixtureMemberDelivery(t *testing.T, binary, cwd string, env []string, member, delivery, project string) {
	t.Helper()
	args := []string{"config", "set", "repositories." + member + ".delivery", delivery}
	if project != "" {
		args = append(args, "--project", project)
	}
	runPosse(t, binary, cwd, env, args...)
}
