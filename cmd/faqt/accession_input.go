package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"
)

// accessionInput reads accessions given either as one comma-separated
// argument or as a file with one accession per line ("-" for stdin).
type accessionInput struct {
	command string // command name used in error messages
	noun    string // singular description of an accession, e.g. "run accession"
}

func (in accessionInput) read(arg, accessionsFile string, stdin io.Reader) ([]string, error) {
	arg = strings.TrimSpace(arg)
	accessionsFile = strings.TrimSpace(accessionsFile)
	if arg == "" && accessionsFile == "" {
		return nil, fmt.Errorf("%s requires a %s or --accessions-file", in.command, in.noun)
	}
	if arg != "" && accessionsFile != "" {
		return nil, fmt.Errorf("%s accepts either %ss or --accessions-file, not both", in.command, in.noun)
	}
	if accessionsFile != "" {
		return in.readFile(accessionsFile, stdin)
	}
	return in.split(arg)
}

func (in accessionInput) split(value string) ([]string, error) {
	parts := strings.Split(value, ",")
	accessions := make([]string, 0, len(parts))
	for _, part := range parts {
		accession := strings.TrimSpace(part)
		if accession == "" {
			return nil, fmt.Errorf("%s accession list contains an empty %s", in.command, in.noun)
		}
		accessions = append(accessions, accession)
	}
	return accessions, nil
}

func (in accessionInput) readFile(path string, stdin io.Reader) (accessions []string, err error) {
	r := stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("open accessions file %q: %w", path, err)
		}
		defer f.Close()
		r = f
	}

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		accessions = append(accessions, line)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("read accessions file %q: %w", path, err)
	}
	if len(accessions) == 0 {
		return nil, fmt.Errorf("%s accession file contains no %ss", in.command, in.noun)
	}
	return accessions, nil
}
