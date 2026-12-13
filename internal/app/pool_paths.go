package app

import (
	"strconv"
	"strings"
)

func sandboxDirectoryNumber(name string) (int, bool) {
	for _, prefix := range []string{"sandbox-", "mount-"} {
		if !strings.HasPrefix(name, prefix) {
			continue
		}
		number, err := strconv.Atoi(strings.TrimPrefix(name, prefix))
		return number, err == nil && number > 0
	}
	return 0, false
}
