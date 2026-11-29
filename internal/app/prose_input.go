package app

import (
	"fmt"
	"io"
	"os"
)

func readProseInput(path string, stdin io.Reader) (string, error) {
	var data []byte
	var err error
	if path == "-" {
		data, err = io.ReadAll(stdin)
	} else {
		data, err = os.ReadFile(path)
	}
	if err != nil {
		return "", fmt.Errorf("read prose input %q: %w", path, err)
	}
	return string(data), nil
}

func loadPublishProse(parsed *parsedArgs) error {
	summaryFile, summaryFileGiven := parsed.Flags["summary-file"]
	if summaryFileGiven && len(parsed.Positionals) != 0 {
		return fmt.Errorf("--summary-file cannot be combined with a positional summary")
	}
	stdinFields := 0
	if summaryFile == "-" {
		stdinFields++
	}
	for _, field := range []string{"verify-file", "proof-file", "risk-file"} {
		for _, path := range parsed.Repeated[field] {
			if path == "-" {
				stdinFields++
			}
		}
	}
	if stdinFields > 1 {
		return fmt.Errorf("stdin may supply only one publish prose field")
	}
	if summaryFileGiven {
		value, err := readProseInput(summaryFile, os.Stdin)
		if err != nil {
			return err
		}
		parsed.Positionals = []string{value}
	}
	for _, field := range []string{"verify", "proof", "risk"} {
		for _, path := range parsed.Repeated[field+"-file"] {
			value, err := readProseInput(path, os.Stdin)
			if err != nil {
				return err
			}
			parsed.Repeated[field] = append(parsed.Repeated[field], value)
		}
	}
	return nil
}
