package taskplan

// ScopeAmendment is a scope addition recorded by the removed `posse task amend`.
// Admitted plans keep it so their digests stay unchanged.
type ScopeAmendment struct {
	Revision   int    `json:"revision"`
	Repository string `json:"repository"`
	Scope      string `json:"scope"`
	Quote      string `json:"quote"`
	Actor      string `json:"actor"`
	Source     string `json:"source"`
	PRURL      string `json:"pr_url"`
	OldHead    string `json:"old_head"`
	NewHead    string `json:"new_head"`
}
