package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/martinghunt/faqt/genomedl"
)

func stubDownloadGenomes(t *testing.T, result genomedl.BatchResult, err error) (*[]string, *genomedl.BatchOptions) {
	t.Helper()
	old := downloadGenomes
	t.Cleanup(func() { downloadGenomes = old })
	var (
		gotAccs []string
		gotOpts genomedl.BatchOptions
	)
	downloadGenomes = func(ctx context.Context, accessions []string, opts genomedl.BatchOptions) (genomedl.BatchResult, error) {
		gotAccs = append([]string(nil), accessions...)
		gotOpts = opts
		return result, err
	}
	return &gotAccs, &gotOpts
}

func TestDownloadGenomesCommandExists(t *testing.T) {
	found, _, err := newRootCmd().Find([]string{"download-genomes"})
	if err != nil || found == nil || found.Name() != "download-genomes" {
		t.Fatalf("Find() = %v, %v", found, err)
	}
	for _, name := range []string{"output-dir", "accessions-file", "flat", "wrap", "threads", "attempts", "retry-delay-min", "retry-delay-max", "download-stall-timeout", "lookup-batch-size", "api-key", "verbose"} {
		if found.Flags().Lookup(name) == nil {
			t.Fatalf("download-genomes command missing --%s flag", name)
		}
	}
}

func TestDownloadGenomesCommandRoutesToDownloader(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		stdin    string
		file     string
		wantAccs []string
	}{
		{
			name:     "comma-separated argument",
			args:     []string{"GCA_003003725.1,GCF_000005845.2"},
			wantAccs: []string{"GCA_003003725.1", "GCF_000005845.2"},
		},
		{
			name:     "accessions file",
			file:     "GCA_003003725.1\n\nGCF_000005845.2\n",
			wantAccs: []string{"GCA_003003725.1", "GCF_000005845.2"},
		},
		{
			name:     "stdin",
			args:     []string{"--accessions-file", "-"},
			stdin:    "GCA_003003725.1\n",
			wantAccs: []string{"GCA_003003725.1"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("NCBI_API_KEY", "")
			gotAccs, _ := stubDownloadGenomes(t, genomedl.BatchResult{}, nil)
			args := append([]string{"-o", t.TempDir()}, tt.args...)
			if tt.file != "" {
				path := filepath.Join(t.TempDir(), "accs.txt")
				if err := os.WriteFile(path, []byte(tt.file), 0o644); err != nil {
					t.Fatal(err)
				}
				args = append(args, "--accessions-file", path)
			}
			cmd := newDownloadGenomesCmd()
			cmd.SetIn(strings.NewReader(tt.stdin))
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(args)
			if err := cmd.Execute(); err != nil {
				t.Fatalf("Execute() error = %v", err)
			}
			if !reflect.DeepEqual(*gotAccs, tt.wantAccs) {
				t.Fatalf("accessions = %v, want %v", *gotAccs, tt.wantAccs)
			}
		})
	}
}

func TestDownloadGenomesCommandPassesOptions(t *testing.T) {
	t.Setenv("NCBI_API_KEY", "from-env")
	_, gotOpts := stubDownloadGenomes(t, genomedl.BatchResult{}, nil)
	outDir := t.TempDir()
	cmd := newDownloadGenomesCmd()
	var stderr bytes.Buffer
	cmd.SetOut(io.Discard)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"GCA_003003725.1", "-o", outDir, "--flat", "--wrap", "60", "-t", "4", "--attempts", "5",
		"--retry-delay-min", "1s", "--retry-delay-max", "2s", "--download-stall-timeout", "1m", "--lookup-batch-size", "50", "-v"})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	want := genomedl.BatchOptions{
		OutputDir:       outDir,
		Flat:            true,
		Wrap:            60,
		Threads:         4,
		Attempts:        5,
		RetryDelayMin:   time.Second,
		RetryDelayMax:   2 * time.Second,
		StallTimeout:    time.Minute,
		LookupBatchSize: 50,
		APIKey:          "from-env",
	}
	got := *gotOpts
	if got.ProgressWriter == nil || got.WarningWriter == nil || got.StatusWriter == nil {
		t.Fatalf("progress and warning writers not set: %+v", got)
	}
	got.ProgressWriter, got.WarningWriter, got.StatusWriter = nil, nil, nil
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("options = %+v, want %+v", got, want)
	}
}

func TestDownloadGenomesCommandDefaults(t *testing.T) {
	t.Setenv("NCBI_API_KEY", "")
	_, gotOpts := stubDownloadGenomes(t, genomedl.BatchResult{}, nil)
	cmd := newDownloadGenomesCmd()
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.SetArgs([]string{"GCA_003003725.1", "-o", t.TempDir()})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("Execute() error = %v", err)
	}
	got := *gotOpts
	if got.Flat || got.Wrap != 0 || got.Threads != 1 || got.ProgressWriter != nil || got.StatusWriter == nil {
		t.Fatalf("default options = %+v, want sharded, unwrapped, 1 thread, quiet apart from 5%% status lines", got)
	}
}

func TestDownloadGenomesCommandReportsSummaryAndError(t *testing.T) {
	result := genomedl.BatchResult{
		Genomes:    make([]genomedl.GenomeResult, 4),
		Downloaded: 2, AlreadyDownloaded: 1, NotFound: 1,
	}
	failure := errors.New("1 genome not downloaded")
	stubDownloadGenomes(t, result, failure)
	cmd := newDownloadGenomesCmd()
	var stderr bytes.Buffer
	cmd.SetOut(io.Discard)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"GCA_003003725.1", "-o", t.TempDir()})
	if err := cmd.Execute(); !errors.Is(err, failure) {
		t.Fatalf("Execute() error = %v, want %v", err, failure)
	}
	if !strings.Contains(stderr.String(), "genomes: 2 downloaded, 1 already downloaded, 1 not found, 0 failed") {
		t.Fatalf("stderr = %q", stderr.String())
	}
	if strings.Contains(stderr.String(), "Usage:") {
		t.Fatalf("usage printed for a download failure: %q", stderr.String())
	}
}

func TestDownloadGenomesCommandArgumentErrors(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no output dir", []string{"GCA_003003725.1"}, `required flag(s) "output-dir" not set`},
		{"no accessions", []string{"-o", "out"}, "download-genomes requires a genome accession or --accessions-file"},
		{"both inputs", []string{"GCA_003003725.1", "-o", "out", "--accessions-file", "x"}, "not both"},
		{"empty list entry", []string{"GCA_003003725.1,", "-o", "out"}, "contains an empty genome accession"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			stubDownloadGenomes(t, genomedl.BatchResult{}, nil)
			cmd := newDownloadGenomesCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tt.args)
			if err := cmd.Execute(); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("Execute() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}
