package app

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
)

// seedHarnessFile copies the User's file to target on the first launch. Later
// launches copy again only the given top-level keys of a JSON file. A missing
// or invalid file on either side keeps target as it is.
func seedHarnessFile(target, source string, keys []string) error {
	if _, err := os.Lstat(target); errors.Is(err, fs.ErrNotExist) {
		data, err := readRegularFile(source, true)
		if err == nil {
			err = replaceFile(target, data, 0o600)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	}
	if len(keys) == 0 {
		return nil
	}
	var user, task map[string]json.RawMessage
	userData, err := readRegularFile(source, true)
	if err != nil || json.Unmarshal(userData, &user) != nil {
		return nil
	}
	taskData, err := readRegularFile(target, false)
	if err != nil || json.Unmarshal(taskData, &task) != nil || task == nil {
		return nil
	}
	for _, key := range keys {
		if value, ok := user[key]; ok {
			task[key] = value
		}
	}
	data, err := json.Marshal(task)
	if err != nil {
		return err
	}
	return replaceFile(target, data, 0o600)
}
