package axi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	toon "github.com/toon-format/toon-go"
)

// DecodeCLIOutput reads TOON output and machine-JSON endpoints.
func DecodeCLIOutput(input string) (any, error) {
	trimmed := bytes.TrimSpace([]byte(input))
	const errorPrefix = "error{code,message,retryable,help}: "
	if bytes.HasPrefix(trimmed, []byte(errorPrefix)) {
		return decodeCLIError(strings.TrimPrefix(string(trimmed), errorPrefix))
	}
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

func decodeCLIError(input string) (any, error) {
	code, rest, err := readCLIQuoted(input)
	if err != nil || !strings.HasPrefix(rest, ",") {
		return nil, fmt.Errorf("invalid CLI error envelope")
	}
	message, rest, err := readCLIQuoted(rest[1:])
	if err != nil || !strings.HasPrefix(rest, ",") {
		return nil, fmt.Errorf("invalid CLI error envelope")
	}
	rest = rest[1:]
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return nil, fmt.Errorf("invalid CLI error envelope")
	}
	retryable, err := strconv.ParseBool(rest[:comma])
	if err != nil {
		return nil, fmt.Errorf("invalid CLI error envelope: %w", err)
	}
	var help []string
	if err := json.Unmarshal([]byte(rest[comma+1:]), &help); err != nil {
		return nil, fmt.Errorf("invalid CLI error help: %w", err)
	}
	return map[string]any{"code": code, "message": message, "retryable": retryable, "help": help}, nil
}

func readCLIQuoted(input string) (string, string, error) {
	if len(input) == 0 || input[0] != '"' {
		return "", "", fmt.Errorf("expected quoted CLI error field")
	}
	for i := 1; i < len(input); i++ {
		if input[i] == '\\' {
			i++
			continue
		}
		if input[i] == '"' {
			var value string
			if err := json.Unmarshal([]byte(input[:i+1]), &value); err != nil {
				return "", "", err
			}
			return value, input[i+1:], nil
		}
	}
	return "", "", fmt.Errorf("unterminated quoted CLI error field")
}
