package app

import (
	"strings"
	"testing"

	"github.com/thanhbinh1905/posse/internal/herdr"
)

func TestRemovedReviewLoopVocabularyFailsWithItsReplacement(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("HERDR_PANE_ID", "")
	service := testService(t.TempDir(), herdr.NewFake())
	for _, tc := range []struct {
		args       []string
		code, note string
	}{
		{[]string{"validate", "test"}, "command_removed", "the Greenhouse pipeline runs test, docs and lint"},
		{[]string{"candidate", "submit"}, "command_removed", "nothing replaces candidates"},
		{[]string{"review", "start", "t1"}, "command_removed", "review_of: <task>"},
		{[]string{"task", "amend", "t1"}, "command_removed", "Start a new Task for the added scope"},
		{[]string{"_greenhouse", "watch"}, "command_removed", "greenhouse axi pipeline"},
		{[]string{"signal", "done", "x", "--greenhouse-run", "r1"}, "flag_removed", "--pr <url>"},
		{[]string{"signal", "done", "x", "--resolutions", "r.json"}, "flag_removed", "nothing replaces resolutions"},
		{[]string{"decide", "1", "approve", "--lead-reason", "x"}, "flag_removed", "--user-approved"},
		{[]string{"config", "set", "review_loop.enabled", "true"}, "config_invalid", "nothing replaces it"},
		{[]string{"config", "set", "review_loop.profile", "reviewer"}, "config_invalid", "[[dispatch]] rule"},
		{[]string{"config", "set", "pipeline.candidate_files", "a.env"}, "config_invalid", "Greenhouse delivery runs in the Task Sandbox"},
	} {
		code, output := runCLI(t, service, tc.args...)
		if code == 0 || !strings.Contains(output, tc.code) || !strings.Contains(output, tc.note) {
			t.Errorf("posse %s: exit=%d, want %s naming %q\n%s", strings.Join(tc.args, " "), code, tc.code, tc.note, output)
		}
	}
}
