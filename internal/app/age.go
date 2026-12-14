package app

import (
	"fmt"
	"time"
)

func compactAge(age time.Duration) string {
	if age < 0 {
		age = 0
	}
	switch {
	case age < time.Minute:
		return fmt.Sprintf("%ds", int(age/time.Second))
	case age < time.Hour:
		return fmt.Sprintf("%dm", int(age/time.Minute))
	default:
		return fmt.Sprintf("%dh%dm", int(age/time.Hour), int(age%time.Hour/time.Minute))
	}
}
