// Package task holds the Task rules that read facts and store nothing.
package task

import "time"

// Facts are what Postures reads about one Task.
type Facts struct {
	Active bool
	// Reported is true while a done, ask or fail declaration is current.
	Reported bool
	Done     bool
	Decision bool
	Pending  bool
	// Turn is the latest turn boundary: turn_start or turn_end.
	Turn       string
	TurnAt     time.Time
	Background bool
	// Last is the latest harness event of the launch.
	Last              string
	LastAt            time.Time
	UsageLimit        bool
	Exited            bool
	WorktreeChangedAt time.Time
	StallAfter        time.Duration
	IdleAfter         time.Duration
}

const (
	WaitingForUser    = "waiting_for_user"
	UsageLimited      = "usage_limited"
	Stalled           = "stalled"
	IdleWithoutReport = "idle_without_report"
	Exited            = "exited"
	Done              = "done"
)

func Postures(f Facts, now time.Time) []string {
	var postures []string
	if f.Decision || f.Last == "approval_wait" {
		postures = append(postures, WaitingForUser)
	}
	if f.UsageLimit {
		postures = append(postures, UsageLimited)
	}
	waiting := f.Turn == "turn_start" || f.Turn == "turn_end" && f.Background
	if f.Active && !f.Reported && waiting && !f.Background && !f.Pending && f.StallAfter > 0 &&
		now.Sub(latest(f.LastAt, f.WorktreeChangedAt)) > f.StallAfter {
		postures = append(postures, Stalled)
	}
	if f.Active && !f.Reported && f.Turn == "turn_end" && !f.Background && f.IdleAfter > 0 && now.Sub(f.TurnAt) > f.IdleAfter {
		postures = append(postures, IdleWithoutReport)
	}
	if f.Exited {
		postures = append(postures, Exited)
	}
	if f.Done {
		postures = append(postures, Done)
	}
	return postures
}

func latest(times ...time.Time) time.Time {
	var at time.Time
	for _, t := range times {
		if t.After(at) {
			at = t
		}
	}
	return at
}
