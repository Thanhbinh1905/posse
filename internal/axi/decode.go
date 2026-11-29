package axi

import (
	"bytes"
	"encoding/json"
	"fmt"

	toon "github.com/toon-format/toon-go"
)

// DecodeCLIOutput reads TOON output and legacy JSON output during migration.
func DecodeCLIOutput(input string) (any, error) {
	trimmed := bytes.TrimSpace([]byte(input))
	if len(trimmed) == 0 {
		return nil, fmt.Errorf("empty CLI output")
	}
	var value any
	var err error
	if json.Valid(trimmed) {
		value, err = ParseOrderedJSON(bytes.NewReader(trimmed))
	} else {
		value, err = toon.Decode(trimmed)
	}
	if err != nil {
		return nil, err
	}
	return jsonValue(value), nil
}
