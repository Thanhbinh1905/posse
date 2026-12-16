package app

import (
	"testing"

	"github.com/thanhbinh1905/posse/internal/store"
)

func TestPRReadinessRequiresCompletedTask(t *testing.T) {
	for _, task := range []store.Task{{State: store.StateActive}, {State: store.StateActive, Declared: "ask"}, {State: store.StateActive, Declared: "fail"}, {State: store.StateActive, Declared: "done"}, {State: store.StateActive, Declared: "done", Merging: true}} {
		observed := store.PRObservation{State: "OPEN", Checks: `{"state":"SUCCESS"}`, Review: "APPROVED", Mergeable: "MERGEABLE"}
		effect := prObservationEffect(store.Project{}, task, observed)
		ready := false
		for _, notice := range effect.Notices {
			if notice.Kind == "merge_ready" {
				ready = true
			}
		}
		if ready != task.Done() {
			t.Errorf("declared %q: merge_ready=%v", task.Declared, ready)
		}
	}
}
