package cli

import (
	"errors"
	"slices"
)

type Error struct {
	Code      string   `json:"code"`
	Message   string   `json:"message"`
	Retryable bool     `json:"retryable"`
	Help      []string `json:"help"`
	ExitCode  int      `json:"-"`
	// Reported marks an error the command already explained in its own output.
	Reported bool `json:"-"`
}

func (e *Error) Error() string { return e.Message }
func Is(err error, codes ...string) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && slices.Contains(codes, e.Code)
}

type failure struct {
	invariant, reason, wayOut string
}

var failures = map[string]failure{
	"merge_not_current":          {"I1", "Task needs a current done before Merge", "Wait for the Worker's next `posse signal done`"},
	"merge_head_mismatch":        {"I1", "The head differs from the declared head", "Ask the Worker to run `posse publish`, then `posse signal done`"},
	"merge_checks_not_green":     {"I1", "Required checks have not passed", "Wait for `merge_ready` or send the Worker the failing checks"},
	"merge_review_blocks":        {"I1", "The latest Review requested changes; Merge needs a later pass", "Fix the Change, then start a new Review Task with `review_of`"},
	"merge_needs_approval":       {"I5", "Merge needs User approval", "Ask the User; `posse decide <id> approve --quote \"<User's words>\"` answers a pending Merge Decision"},
	"discard_needs_quote":        {"I2", "Discard needs the User's words", "Ask the User, then repeat with `--quote`"},
	"sandbox_exists":             {"I3", "The Task branch is already in use", "Use the existing Sandbox or choose a fresh branch"},
	"lead_exists":                {"I3", "A Lead already owns the Project or workspace", "Run `posse up --instructions` in the agent in this pane to set up the Lead; a takeover adds `--replace --quote \"<User's words>\"`"},
	"skills_unused":              {"I4", "Configured skills have not run", "Invoke each named skill once before done. If a skill does not apply, read it, state why you stopped in the done summary, then repeat `posse signal done`"},
	"usage":                      {"", "Invalid command arguments", "Run `posse <command> --help` and correct the arguments"},
	"brief_invalid":              {"", "Invalid Task input", "Correct the named field in the Brief or Report and retry"},
	"config_invalid":             {"", "Invalid configuration", "Correct the named key with `posse config set` and retry"},
	"task_not_found":             {"", "Cannot identify the Task", "Use a Task id from `posse status`"},
	"project_not_found":          {"", "Cannot find the Project or member", "Check the Project and member names in `posse --full`"},
	"decision_not_found":         {"", "Decision not found", "Use a Decision id from `posse status`"},
	"decision_answered":          {"", "Decision already answered", "Use a pending Decision id from `posse status`"},
	"not_in_task":                {"", "No Worker Task in this context", "Run this command from the Worker's pane or Sandbox"},
	"not_in_project":             {"", "This command needs a Project checkout", "Run this command from the Project repository"},
	"store_busy":                 {"", "Another command holds the database", "Retry after the other command finishes"},
	"database_changed":           {"", "The Posse database was replaced", "Run `posse inbox --wait` again"},
	"git_failed":                 {"", "Git operation failed", "Fix the reported Git error in the checkout, then retry"},
	"gh_failed":                  {"", "Forge operation failed", "Check the repository and forge credentials, fix the reported error and retry"},
	"herdr_not_found":            {"", "Herdr cannot find the requested resource", "Check the panes in Herdr, then `posse status`"},
	"herdr_failed":               {"", "Herdr operation failed", "Run `posse update --integrations --check` and resolve the reported Herdr error"},
	"herdr_unavailable":          {"", "Herdr adapter is not configured", "Check Herdr with `posse update --integrations --check`, then retry"},
	"harness_unavailable":        {"", "Cannot control the agent", "Inspect the agent pane and resolve the reported harness error before retrying"},
	"landlock_unavailable":       {"", "Landlock cannot confine this Worker", "Strict confinement requires Linux with Landlock ABI 3 or later; sandbox.confine = auto permits unconfined Workers"},
	"update_failed":              {"", "Update did not complete", "Resolve the reported `posse update` step before retrying"},
	"internal_error":             {"", "Unexpected command failure", "Check `posse status` before retrying and report the error if it persists"},
	"store_error":                {"", "Cannot access Posse data", "Check the database path and permissions before retrying"},
	"migration_failed":           {"", "This build cannot use the stored data", "Use a compatible Posse build to finish pending work before updating"},
	"setup_failed":               {"", "Integration setup failed", "Resolve the reported conflict and retry `posse update --integrations`"},
	"setup_pending":              {"", "Setup has changes to apply", "Run `posse update --integrations` to apply the changes"},
	"lead_only":                  {"", "This command needs a Lead", "Run the command from the Project Lead pane"},
	"user_only":                  {"", "This action requires the User", "Ask the User for the requested decision before continuing"},
	"lead_missing":               {"", "The Project session is unavailable", "Run `posse up` in the Project root and retry"},
	"intent_active":              {"", "Another Task command is unfinished", "Check `posse status <task>` and let the active command finish"},
	"merge_target_busy":          {"", "The target checkout is busy", "Check the target checkout and retry when it is clean and idle"},
	"worker_limit":               {"", "Active work prevents this operation", "Run `posse status` and wait for the active work to finish"},
	"sandbox_setup_failed":       {"", "Cannot prepare the Sandbox", "Fix the reported Sandbox inputs or setup command and retry"},
	"worker_exited":              {"", "The Worker is unavailable", "Inspect `posse status <task>` before relaunching the Worker"},
	"ownership_uncertain":        {"", "Cannot verify Worker ownership", "Inspect `posse status <task>` and preserve unrelated work"},
	"teardown_in_progress":       {"", "Task cleanup is running", "Wait for cleanup to finish and check `posse status <task>`"},
	"teardown_incomplete":        {"", "Task cleanup did not finish", "Inspect `posse status <task>` and resolve the failed cleanup step before retrying"},
	"pane_not_found":             {"", "The Herdr pane is missing", "Inspect the Task with `posse status <task>`"},
	"agent_missing":              {"", "Herdr cannot find a ready agent", "Inspect the agent pane and wait for startup to finish"},
	"agent_timeout":              {"", "The agent did not respond", "Inspect the agent pane before retrying the prompt"},
	"agent_pane_busy":            {"", "The agent pane is busy", "Wait for the shell prompt and retry"},
	"agent_blocked":              {"", "The agent is waiting at a dialog", "Resolve the dialog in the agent pane and retry"},
	"agent_ui_unknown":           {"", "Worker input is in a dialog or an unrecognized UI", "Return the pane to the agent prompt before retrying"},
	"pane_focused":               {"", "The pane has focus", "Unfocus the pane and retry"},
	"message_not_ready":          {"", "Worker is not ready for this message", "Run `posse status <task>` and check the message state before retrying"},
	"message_delivery_uncertain": {"", "Message delivery is uncertain", "Inspect the Worker pane before resending the message"},
	"knowledge_invalid":          {"", "Cannot use the requested knowledge or preferences", "Check the named source, destination and configured limits before retrying"},

	"pr_state_changed":        {"", "The pull request changed state", "Inspect the pull request and Task before continuing"},
	"publish_invalid":         {"", "Cannot publish these commits", "Remove agent attribution from unpublished commits before retrying"},
	"state_changed":           {"", "The Task cannot resume in its current state", "Run `posse status <task>` and check the available actions"},
	"lead_starting":           {"I3", "Lead startup is in progress", "Run the same `posse up --instructions` command, with the same flags, again in a moment"},
	"lead_workspace_conflict": {"I3", "Another Project owns the workspace", "Start the Project in a separate Herdr workspace"},
	"work_unmerged":           {"I2", "Closing would lose unmerged work", "Preserve the work or ask the User before discarding it"},
}

func Fail(code, detail string, help ...string) *Error {
	row := failures[code]
	if detail == "" {
		detail = row.reason
	}
	if len(help) == 0 || row.invariant != "" {
		help = append(help, row.wayOut)
	}
	return &Error{Code: code, Message: detail, Help: help, ExitCode: 1}
}

func (e *Error) WithRetry(retryable bool) *Error {
	e.Retryable = retryable
	return e
}
