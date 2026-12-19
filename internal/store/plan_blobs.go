package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func (db *DB) readPlanBlob(input Input) ([]byte, error) {
	if input.Path == "" || filepath.IsAbs(input.Path) || filepath.Clean(filepath.FromSlash(input.Path)) != filepath.FromSlash(input.Path) {
		return nil, fmt.Errorf("invalid Task plan input path")
	}
	path := filepath.Join(filepath.Dir(db.Path), filepath.FromSlash(input.Path))
	relative, err := filepath.Rel(filepath.Dir(db.Path), path)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("Task plan input path escapes POSSE_HOME")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read Task plan blob %s: %w", input.SHA256, err)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != input.SHA256 {
		return nil, fmt.Errorf("Task plan blob %s failed digest verification", input.SHA256)
	}
	return data, nil
}

func (db *DB) loadAdmittedPlan(data string) (*Plan, error) {
	var stored Plan
	if err := json.Unmarshal([]byte(data), &stored); err != nil {
		return nil, fmt.Errorf("decode execution plan: %w", err)
	}
	admittedDigest := stored.AdmittedSHA256
	stored.AdmittedSHA256 = ""
	for i := range stored.Inputs {
		if stored.Inputs[i].Path == "" {
			continue
		}
		inputBytes, err := db.readPlanBlob(stored.Inputs[i])
		if err != nil {
			return nil, err
		}
		stored.Inputs[i].Bytes = inputBytes
		stored.Inputs[i].Path = ""
	}
	hydratedJSON, err := json.Marshal(stored)
	if err != nil {
		return nil, err
	}
	plan, err := Decode(string(hydratedJSON))
	if err != nil {
		return nil, err
	}
	if admittedDigest != "" && plan.Version == Version && plan.SHA256() != admittedDigest {
		return nil, fmt.Errorf("Task plan digest does not match its admitted digest")
	}
	plan.AdmittedSHA256 = admittedDigest
	return &plan, nil
}
