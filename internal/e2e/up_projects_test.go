//go:build e2e

package e2e

import "testing"

// leadRunning reports whether Project name has a Lead agent in Herdr.
func (f *workerTabsFixture) leadRunning(t *testing.T, name string) bool {
	t.Helper()
	for _, pane := range f.snapshot(t).Panes {
		if pane.Label == "posse:"+name+":lead" && pane.Agent != "" {
			return true
		}
	}
	return false
}
