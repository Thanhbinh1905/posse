//go:build !linux

package confine

import "errors"

func Exec(Policy, string, []string, []string) error {
	return errors.New("Worker confinement is available only on Linux")
}
