//go:build !linux

package confine

import "errors"

func ABI() (int, error) { return 0, errors.New("Landlock is available only on Linux") }

func apply(Policy) error {
	_, err := ABI()
	return err
}
