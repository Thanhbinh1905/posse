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

const planInputBlobThreshold = 64 << 10

func storedPlanRevision(data string) int {
	var plan struct {
		Revision int `json:"revision"`
	}
	_ = json.Unmarshal([]byte(data), &plan)
	return plan.Revision
}

func storedWorkflowRunID(data string) string {
	var plan struct {
		Workflow json.RawMessage `json:"workflow"`
	}
	if json.Unmarshal([]byte(data), &plan) != nil || len(plan.Workflow) == 0 {
		return ""
	}
	var workflow struct {
		RunID string `json:"run_id"`
	}
	if json.Unmarshal(plan.Workflow, &workflow) != nil {
		return ""
	}
	return workflow.RunID
}

func (db *DB) externalizePlanJSON(data string) (string, error) {
	var stored Plan
	if err := json.Unmarshal([]byte(data), &stored); err != nil {
		return "", err
	}
	existingBlobs := make([]bool, len(stored.Inputs))
	hasExistingBlobs := false
	needsExternalization := false
	for i := range stored.Inputs {
		if stored.Inputs[i].Path == "" {
			needsExternalization = needsExternalization || len(stored.Inputs[i].Bytes) > planInputBlobThreshold
			continue
		}
		existingBlobs[i] = true
		hasExistingBlobs = true
		inputBytes, err := db.readPlanBlob(stored.Inputs[i])
		if err != nil {
			return "", err
		}
		stored.Inputs[i].Bytes = inputBytes
		stored.Inputs[i].Path = ""
	}
	var plan Plan
	var err error
	if hasExistingBlobs {
		hydratedJSON, marshalErr := json.Marshal(stored)
		if marshalErr != nil {
			return "", marshalErr
		}
		plan, err = Decode(string(hydratedJSON))
	} else {
		plan, err = Decode(data)
	}
	if err != nil {
		return "", err
	}
	if !needsExternalization {
		return data, nil
	}
	plan.AdmittedSHA256 = ""
	digest := plan.SHA256()
	for i := range plan.Inputs {
		input := &plan.Inputs[i]
		if len(input.Bytes) <= planInputBlobThreshold && !existingBlobs[i] {
			continue
		}
		path, err := db.writePlanBlob(input.SHA256, input.Bytes)
		if err != nil {
			return "", err
		}
		input.Path = path
		input.Bytes = nil
	}
	plan.AdmittedSHA256 = digest
	planInputsJSON, err := json.Marshal(plan)
	if err != nil {
		return "", err
	}
	return string(planInputsJSON), nil
}

func (db *DB) writePlanBlob(digest string, data []byte) (string, error) {
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != digest {
		return "", fmt.Errorf("Task plan input digest mismatch")
	}
	relative := filepath.ToSlash(filepath.Join("blobs", "sha256", digest[:2], digest))
	path := filepath.Join(filepath.Dir(db.Path), filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", fmt.Errorf("create Task plan blob directory: %w", err)
	}
	if existing, err := os.ReadFile(path); err == nil {
		if string(existing) != string(data) {
			return "", fmt.Errorf("Task plan blob %s has different content", digest)
		}
		return relative, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	temporary, err := os.CreateTemp(filepath.Dir(path), ".blob-*")
	if err != nil {
		return "", err
	}
	temporaryPath := temporary.Name()
	defer os.Remove(temporaryPath)
	if err := temporary.Chmod(0o600); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if _, err := temporary.Write(data); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if err := temporary.Sync(); err != nil {
		_ = temporary.Close()
		return "", err
	}
	if err := temporary.Close(); err != nil {
		return "", err
	}
	if err := os.Link(temporaryPath, path); err != nil && !os.IsExist(err) {
		return "", err
	}
	if err := syncDirectory(filepath.Dir(path)); err != nil {
		return "", err
	}
	return relative, nil
}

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

func syncDirectory(path string) error {
	directory, err := os.Open(path)
	if err != nil {
		return err
	}
	defer directory.Close()
	return directory.Sync()
}
