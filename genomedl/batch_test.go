package genomedl

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeNCBI serves the Datasets genome links endpoint and an NCBI-style genomes
// FTP tree over HTTP.
type fakeNCBI struct {
	t      *testing.T
	server *httptest.Server

	mu sync.Mutex
	// genomes maps accession to the uncompressed FASTA served for it.
	genomes map[string]string
	// badMD5 makes md5checksums.txt give a wrong checksum for the accession
	// this many more times.
	badMD5 map[string]int
	// noMD5 makes md5checksums.txt return 404.
	noMD5 bool
	// truncate makes the genome response stop half way through this many
	// more times.
	truncate map[string]int
	// lookupFailures makes this many more lookups return 500.
	lookupFailures int
	// reportFailures makes this many more version reports return 500.
	reportFailures int
	// reportPageSize caps the reports in each dataset_report page, as NCBI
	// pages its responses.
	reportPageSize int

	reports [][]string

	lookups       [][]string
	downloads     map[string]int
	lookupAPIKeys []string
}

func newFakeNCBI(t *testing.T, genomes map[string]string) *fakeNCBI {
	t.Helper()
	f := &fakeNCBI{
		t:         t,
		genomes:   genomes,
		badMD5:    map[string]int{},
		truncate:  map[string]int{},
		downloads: map[string]int{},
	}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeNCBI) downloader() *Downloader {
	d := NewDownloader()
	d.DatasetsLinksURL = f.server.URL + "/datasets/v2/genome/links"
	d.DatasetsReportURL = f.server.URL + "/datasets/v2/genome/dataset_report"
	d.HTTPClient = f.server.Client()
	d.Sleep = func(ctx context.Context, _ time.Duration) error { return ctx.Err() }
	return d
}

func (f *fakeNCBI) gzipped(acc string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	_, _ = gz.Write([]byte(f.genomes[acc]))
	_ = gz.Close()
	return buf.Bytes()
}

func folderName(acc string) string { return acc + "_ASM1v1" }

func (f *fakeNCBI) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/datasets/v2/genome/links" {
		f.serveLinks(w, r)
		return
	}
	if r.URL.Path == "/datasets/v2/genome/dataset_report" {
		f.serveReport(w, r)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/genomes/all/"), "/")
	if len(parts) != 2 {
		http.NotFound(w, r)
		return
	}
	acc := strings.TrimSuffix(parts[0], "_ASM1v1")
	if _, ok := f.genomes[acc]; !ok {
		http.NotFound(w, r)
		return
	}
	data := f.gzipped(acc)
	switch parts[1] {
	case "md5checksums.txt":
		if f.noMD5 {
			http.NotFound(w, r)
			return
		}
		sum := md5.Sum(data)
		if f.badMD5[acc] > 0 {
			f.badMD5[acc]--
			sum = md5.Sum([]byte("wrong"))
		}
		_, _ = io.WriteString(w, "0123456789abcdef0123456789abcdef  ./"+folderName(acc)+"_assembly_report.txt\n")
		_, _ = io.WriteString(w, hex.EncodeToString(sum[:])+"  ./"+folderName(acc)+"_genomic.fna.gz\n")
	case folderName(acc) + "_genomic.fna.gz":
		f.downloads[acc]++
		if f.truncate[acc] > 0 {
			f.truncate[acc]--
			data = data[:len(data)/2]
		}
		_, _ = w.Write(data)
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeNCBI) serveLinks(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "want POST", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		Accessions []string `json:"accessions"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.lookups = append(f.lookups, req.Accessions)
	f.lookupAPIKeys = append(f.lookupAPIKeys, r.Header.Get("api-key"))
	if f.lookupFailures > 0 {
		f.lookupFailures--
		http.Error(w, "error forwarding request", http.StatusInternalServerError)
		return
	}
	type link struct {
		Accession    string `json:"accession"`
		LinkType     string `json:"assembly_link_type"`
		ResourceLink string `json:"resource_link"`
	}
	var resp struct {
		AssemblyLinks []link `json:"assembly_links"`
	}
	for _, acc := range req.Accessions {
		if _, ok := f.genomes[acc]; !ok {
			continue
		}
		resp.AssemblyLinks = append(resp.AssemblyLinks,
			link{Accession: acc, LinkType: "ASSEMBLY_NUCCORE_GENBANK", ResourceLink: "https://www.ncbi.nlm.nih.gov/nuccore/"},
			link{Accession: acc, LinkType: "FTP_LINK", ResourceLink: f.server.URL + "/genomes/all/" + folderName(acc) + "/"},
		)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// serveReport resolves each accession without a version to the highest
// version served, paging the results like NCBI does.
func (f *fakeNCBI) serveReport(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Accessions      []string `json:"accessions"`
		ReturnedContent string   `json:"returned_content"`
		PageSize        int      `json:"page_size"`
		PageToken       string   `json:"page_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if req.ReturnedContent != "ASSM_ACC" {
		http.Error(w, "want ASSM_ACC", http.StatusBadRequest)
		return
	}
	f.reports = append(f.reports, req.Accessions)
	if f.reportFailures > 0 {
		f.reportFailures--
		http.Error(w, "error forwarding request", http.StatusInternalServerError)
		return
	}
	var all []string
	for _, acc := range req.Accessions {
		best, bestVersion := "", 0
		for known := range f.genomes {
			base, version, _ := splitVersion(known)
			if base == acc && version > bestVersion {
				best, bestVersion = known, version
			}
		}
		if best != "" {
			all = append(all, best)
		}
	}
	pageSize := req.PageSize
	if f.reportPageSize > 0 && f.reportPageSize < pageSize {
		pageSize = f.reportPageSize
	}
	start := 0
	if req.PageToken != "" {
		start, _ = strconv.Atoi(req.PageToken)
	}
	end := min(start+pageSize, len(all))
	type report struct {
		Accession string `json:"accession"`
	}
	resp := struct {
		Reports       []report `json:"reports,omitempty"`
		TotalCount    int      `json:"total_count,omitempty"`
		NextPageToken string   `json:"next_page_token,omitempty"`
	}{TotalCount: len(all)}
	for _, acc := range all[start:end] {
		resp.Reports = append(resp.Reports, report{Accession: acc})
	}
	if end > start {
		// Like NCBI, give a token even when this page reaches the end.
		resp.NextPageToken = strconv.Itoa(end)
	}
	_ = json.NewEncoder(w).Encode(resp)
}

func (f *fakeNCBI) counts() (lookups int, downloads int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, n := range f.downloads {
		downloads += n
	}
	return len(f.lookups), downloads
}

var testGenomes = map[string]string{
	"GCA_003003725.1":  ">contig1 first contig\nACGTACGT\nACGT\n>contig2\nGGGG\nCC\n",
	"GCF_000005845.2":  ">NC_000913.3 Escherichia coli\nAAAA\nCCCC\nGGGG\nTT\n",
	"GCA_000001405.29": ">chr1\nNNNN\nACGT\n",
}

var testUnwrapped = map[string]string{
	"GCA_003003725.1":  ">contig1 first contig\nACGTACGTACGT\n>contig2\nGGGGCC\n",
	"GCF_000005845.2":  ">NC_000913.3 Escherichia coli\nAAAACCCCGGGGTT\n",
	"GCA_000001405.29": ">chr1\nNNNNACGT\n",
}

func readGzipFile(t *testing.T, path string) string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("Open(%s) error = %v", path, err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatalf("gzip.NewReader(%s) error = %v", path, err)
	}
	data, err := io.ReadAll(gz)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(data)
}

func fileMD5(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	sum := md5.Sum(data)
	return hex.EncodeToString(sum[:])
}

func readLines(t *testing.T, path string) []string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile(%s) error = %v", path, err)
	}
	return strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
}

func findTmpFiles(t *testing.T, dir string) []string {
	t.Helper()
	var tmps []string
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && strings.HasSuffix(path, batchTmpSuffix) {
			tmps = append(tmps, path)
		}
		return nil
	})
	return tmps
}

func testBatchOptions(outDir string) BatchOptions {
	return BatchOptions{OutputDir: outDir, LookupBatchSize: 2}
}

func TestBatchGenomePath(t *testing.T) {
	tests := []struct {
		acc  string
		flat bool
		want string
	}{
		{"GCA_003003725.1", false, "GCA/003/003/GCA_003003725.1.fa.gz"},
		{"GCF_000005845.2", false, "GCF/000/005/GCF_000005845.2.fa.gz"},
		{"GCA_000001405.29", false, "GCA/000/001/GCA_000001405.29.fa.gz"},
		{"GCA_003003725.1", true, "GCA_003003725.1.fa.gz"},
	}
	for _, tt := range tests {
		if got := batchGenomePath(tt.acc, tt.flat); got != tt.want {
			t.Errorf("batchGenomePath(%q, %v) = %q, want %q", tt.acc, tt.flat, got, tt.want)
		}
	}
}

func TestCleanBatchAccession(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr string
	}{
		{in: "GCA_003003725.1", want: "GCA_003003725.1"},
		{in: " gcf_000005845.2 ", want: "GCF_000005845.2"},
		{in: "gca_003003725", want: "GCA_003003725"},
		{in: "NC_000913.3", wantErr: "not a GCA_ or GCF_"},
		{in: "GCA_3003725.1", wantErr: "not a GCA_ or GCF_"},
		{in: "GCA_003003725.", wantErr: "not a GCA_ or GCF_"},
		{in: "GCA_003003725.1/../x", wantErr: "not a GCA_ or GCF_"},
	}
	for _, tt := range tests {
		got, err := cleanBatchAccession(tt.in)
		if tt.wantErr != "" {
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("cleanBatchAccession(%q) error = %v, want %q", tt.in, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("cleanBatchAccession(%q) = %q, %v, want %q", tt.in, got, err, tt.want)
		}
	}
}

func TestDownloadGenomesRejectsInvalidAccessionsUpFront(t *testing.T) {
	fake := newFakeNCBI(t, testGenomes)
	outDir := t.TempDir()
	_, err := fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_003003725.1", "GCA_00300372", "SRR1"}, testBatchOptions(outDir))
	if err == nil || !strings.Contains(err.Error(), "2 invalid accession(s)") {
		t.Fatalf("DownloadGenomes() error = %v, want invalid accession error", err)
	}
	if lookups, downloads := fake.counts(); lookups != 0 || downloads != 0 {
		t.Fatalf("lookups = %d, downloads = %d, want none", lookups, downloads)
	}
}

func TestDownloadGenomesShardedUnwrapped(t *testing.T) {
	fake := newFakeNCBI(t, testGenomes)
	outDir := t.TempDir()
	accs := []string{"GCA_003003725.1", "GCA_999999999.1", "gcf_000005845.2", "GCA_003003725.1", "GCA_000001405.29"}

	var progress, warnings bytes.Buffer
	opts := testBatchOptions(outDir)
	opts.APIKey = "secret"
	opts.ProgressWriter = &progress
	opts.WarningWriter = &warnings
	result, err := fake.downloader().DownloadGenomes(context.Background(), accs, opts)
	if !errors.Is(err, ErrBatchIncomplete) {
		t.Fatalf("DownloadGenomes() error = %v, want ErrBatchIncomplete", err)
	}

	if result.Downloaded != 3 || result.NotFound != 1 || result.Failed != 0 || result.AlreadyDownloaded != 0 {
		t.Fatalf("result counts = %+v", result)
	}
	var gotOrder []string
	for _, g := range result.Genomes {
		gotOrder = append(gotOrder, g.Accession)
	}
	wantOrder := []string{"GCA_003003725.1", "GCA_999999999.1", "GCF_000005845.2", "GCA_000001405.29"}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("result order = %v, want %v", gotOrder, wantOrder)
	}

	for acc, want := range testUnwrapped {
		path := filepath.Join(outDir, filepath.FromSlash(batchGenomePath(acc, false)))
		if got := readGzipFile(t, path); got != want {
			t.Errorf("%s contents = %q, want %q", acc, got, want)
		}
	}

	manifest := readLines(t, filepath.Join(outDir, BatchManifestFile))
	wantManifest := []string{
		"accession\tresolved_accession\tfile\tmd5\tn_seqs\ttotal_length",
		"GCA_003003725.1\tGCA_003003725.1\tGCA/003/003/GCA_003003725.1.fa.gz\t" + fileMD5(t, filepath.Join(outDir, "GCA/003/003/GCA_003003725.1.fa.gz")) + "\t2\t18",
		"GCF_000005845.2\tGCF_000005845.2\tGCF/000/005/GCF_000005845.2.fa.gz\t" + fileMD5(t, filepath.Join(outDir, "GCF/000/005/GCF_000005845.2.fa.gz")) + "\t1\t14",
		"GCA_000001405.29\tGCA_000001405.29\tGCA/000/001/GCA_000001405.29.fa.gz\t" + fileMD5(t, filepath.Join(outDir, "GCA/000/001/GCA_000001405.29.fa.gz")) + "\t1\t8",
	}
	if !reflect.DeepEqual(manifest, wantManifest) {
		t.Fatalf("manifest =\n%s\nwant\n%s", strings.Join(manifest, "\n"), strings.Join(wantManifest, "\n"))
	}
	failed := readLines(t, filepath.Join(outDir, BatchFailedFile))
	if len(failed) != 2 || !strings.HasPrefix(failed[1], "GCA_999999999.1\tnot-found\t") {
		t.Fatalf("failed.tsv = %q", failed)
	}

	// Four accessions in lookups of two, each lookup sending the API key.
	if len(fake.lookups) != 2 || len(fake.lookups[0]) != 2 || len(fake.lookups[1]) != 2 {
		t.Fatalf("lookups = %v, want two lookups of two", fake.lookups)
	}
	for _, key := range fake.lookupAPIKeys {
		if key != "secret" {
			t.Fatalf("lookup api-key header = %q, want secret", key)
		}
	}
	if tmps := findTmpFiles(t, outDir); len(tmps) != 0 {
		t.Fatalf("temporary files left behind: %v", tmps)
	}
	if !strings.Contains(progress.String(), "[4/4]") {
		t.Fatalf("progress output = %q", progress.String())
	}
}

func TestDownloadGenomesFlatWrapped(t *testing.T) {
	fake := newFakeNCBI(t, testGenomes)
	outDir := t.TempDir()
	opts := testBatchOptions(outDir)
	opts.Flat = true
	opts.Wrap = 5
	if _, err := fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_003003725.1"}, opts); err != nil {
		t.Fatalf("DownloadGenomes() error = %v", err)
	}
	got := readGzipFile(t, filepath.Join(outDir, "GCA_003003725.1.fa.gz"))
	want := ">contig1 first contig\nACGTA\nCGTAC\nGT\n>contig2\nGGGGC\nC\n"
	if got != want {
		t.Fatalf("contents = %q, want %q", got, want)
	}
	if _, err := os.Stat(filepath.Join(outDir, BatchFailedFile)); !os.IsNotExist(err) {
		t.Fatalf("failed.tsv exists after a complete run: %v", err)
	}
}

func TestDownloadGenomesThreadsGiveSameResults(t *testing.T) {
	accs := []string{"GCA_003003725.1", "GCF_000005845.2", "GCA_000001405.29"}
	var manifests []string
	for _, threads := range []int{1, 4} {
		fake := newFakeNCBI(t, testGenomes)
		outDir := t.TempDir()
		opts := testBatchOptions(outDir)
		opts.Threads = threads
		if _, err := fake.downloader().DownloadGenomes(context.Background(), accs, opts); err != nil {
			t.Fatalf("threads=%d: DownloadGenomes() error = %v", threads, err)
		}
		data, err := os.ReadFile(filepath.Join(outDir, BatchManifestFile))
		if err != nil {
			t.Fatal(err)
		}
		manifests = append(manifests, string(data))
	}
	if manifests[0] != manifests[1] {
		t.Fatalf("manifests differ:\n%s\n%s", manifests[0], manifests[1])
	}
}

func TestDownloadGenomesResumeSkipsFinishedGenomes(t *testing.T) {
	fake := newFakeNCBI(t, testGenomes)
	outDir := t.TempDir()
	accs := []string{"GCA_003003725.1", "GCF_000005845.2"}
	d := fake.downloader()
	if _, err := d.DownloadGenomes(context.Background(), accs, testBatchOptions(outDir)); err != nil {
		t.Fatalf("first DownloadGenomes() error = %v", err)
	}
	firstManifest, _ := os.ReadFile(filepath.Join(outDir, BatchManifestFile))
	lookups, downloads := fake.counts()

	// Add a genome: only it is looked up and downloaded.
	accs = append(accs, "GCA_000001405.29")
	result, err := d.DownloadGenomes(context.Background(), accs, testBatchOptions(outDir))
	if err != nil {
		t.Fatalf("second DownloadGenomes() error = %v", err)
	}
	if result.AlreadyDownloaded != 2 || result.Downloaded != 1 {
		t.Fatalf("second run counts = %+v", result)
	}
	lookups2, downloads2 := fake.counts()
	if lookups2-lookups != 1 || downloads2-downloads != 1 {
		t.Fatalf("second run made %d lookups and %d downloads, want 1 and 1", lookups2-lookups, downloads2-downloads)
	}
	if got := fake.lookups[len(fake.lookups)-1]; !reflect.DeepEqual(got, []string{"GCA_000001405.29"}) {
		t.Fatalf("second run looked up %v", got)
	}
	secondManifest, _ := os.ReadFile(filepath.Join(outDir, BatchManifestFile))
	if !strings.HasPrefix(string(secondManifest), string(firstManifest)) || strings.Count(string(secondManifest), "\n") != 4 {
		t.Fatalf("manifest after resume =\n%s", secondManifest)
	}
}

func TestDownloadGenomesResumeAfterCrash(t *testing.T) {
	tests := []struct {
		name  string
		crash func(t *testing.T, outDir, progressPath string)
	}{
		{
			// The process died after renaming the file into place but
			// before recording it, part way through writing the log line.
			name: "file renamed but log line partly written",
			crash: func(t *testing.T, outDir, progressPath string) {
				lines := readLines(t, progressPath)
				if err := os.WriteFile(progressPath, []byte(lines[0]+"\n"+lines[1]+"\n"+lines[2][:10]), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "file renamed but log not written",
			crash: func(t *testing.T, outDir, progressPath string) {
				if err := os.Remove(progressPath); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			// The process died mid-download, leaving a temporary file.
			name: "temporary file left mid-download",
			crash: func(t *testing.T, outDir, progressPath string) {
				lines := readLines(t, progressPath)
				if err := os.WriteFile(progressPath, []byte(lines[0]+"\n"+lines[1]+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				final := filepath.Join(outDir, filepath.FromSlash(batchGenomePath("GCF_000005845.2", false)))
				if err := os.Rename(final, final+batchTmpSuffix); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(final+batchTmpSuffix, []byte("partial"), 0o644); err != nil {
					t.Fatal(err)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeNCBI(t, testGenomes)
			outDir := t.TempDir()
			accs := []string{"GCA_003003725.1", "GCF_000005845.2"}
			d := fake.downloader()
			if _, err := d.DownloadGenomes(context.Background(), accs, testBatchOptions(outDir)); err != nil {
				t.Fatalf("first DownloadGenomes() error = %v", err)
			}
			wantManifest, _ := os.ReadFile(filepath.Join(outDir, BatchManifestFile))
			if err := os.Remove(filepath.Join(outDir, BatchManifestFile)); err != nil {
				t.Fatal(err)
			}
			tt.crash(t, outDir, filepath.Join(outDir, BatchStateDir, batchProgressFile))
			_, downloadsBefore := fake.counts()

			if _, err := d.DownloadGenomes(context.Background(), accs, testBatchOptions(outDir)); err != nil {
				t.Fatalf("resumed DownloadGenomes() error = %v", err)
			}
			gotManifest, _ := os.ReadFile(filepath.Join(outDir, BatchManifestFile))
			if string(gotManifest) != string(wantManifest) {
				t.Fatalf("manifest after resume =\n%s\nwant\n%s", gotManifest, wantManifest)
			}
			_, downloadsAfter := fake.counts()
			wantDownloads := 0
			if strings.Contains(tt.name, "temporary") {
				wantDownloads = 1
			}
			if got := downloadsAfter - downloadsBefore; got != wantDownloads {
				t.Fatalf("resumed run downloaded %d genomes, want %d", got, wantDownloads)
			}
			if tmps := findTmpFiles(t, outDir); len(tmps) != 0 {
				t.Fatalf("temporary files left behind: %v", tmps)
			}

			// The log is whole again: a third run has nothing to do.
			lookups, downloads := fake.counts()
			if _, err := d.DownloadGenomes(context.Background(), accs, testBatchOptions(outDir)); err != nil {
				t.Fatalf("third DownloadGenomes() error = %v", err)
			}
			if lookups2, downloads2 := fake.counts(); lookups2 != lookups || downloads2 != downloads {
				t.Fatalf("third run made requests: lookups %d->%d, downloads %d->%d", lookups, lookups2, downloads, downloads2)
			}
		})
	}
}

func TestDownloadGenomesRetriesBadDownloads(t *testing.T) {
	tests := []struct {
		name          string
		setup         func(f *fakeNCBI)
		wantStatus    GenomeStatus
		wantDownloads int
		wantErr       string
	}{
		{
			name:          "md5 mismatch then success",
			setup:         func(f *fakeNCBI) { f.badMD5["GCA_003003725.1"] = 1 },
			wantStatus:    GenomeDownloaded,
			wantDownloads: 2,
		},
		{
			name:          "md5 mismatch every time",
			setup:         func(f *fakeNCBI) { f.badMD5["GCA_003003725.1"] = 99 },
			wantStatus:    GenomeFailed,
			wantDownloads: 3,
			wantErr:       "MD5 mismatch",
		},
		{
			name:          "truncated gzip then success",
			setup:         func(f *fakeNCBI) { f.truncate["GCA_003003725.1"] = 2 },
			wantStatus:    GenomeDownloaded,
			wantDownloads: 3,
		},
		{
			name:          "no md5checksums.txt",
			setup:         func(f *fakeNCBI) { f.noMD5 = true },
			wantStatus:    GenomeDownloaded,
			wantDownloads: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeNCBI(t, testGenomes)
			tt.setup(fake)
			outDir := t.TempDir()
			result, err := fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_003003725.1"}, testBatchOptions(outDir))
			if tt.wantStatus == GenomeFailed && !errors.Is(err, ErrBatchIncomplete) {
				t.Fatalf("DownloadGenomes() error = %v, want ErrBatchIncomplete", err)
			}
			if tt.wantStatus != GenomeFailed && err != nil {
				t.Fatalf("DownloadGenomes() error = %v", err)
			}
			got := result.Genomes[0]
			if got.Status != tt.wantStatus || !strings.Contains(got.Error, tt.wantErr) {
				t.Fatalf("result = %+v, want status %s and error containing %q", got, tt.wantStatus, tt.wantErr)
			}
			if _, downloads := fake.counts(); downloads != tt.wantDownloads {
				t.Fatalf("downloads = %d, want %d", downloads, tt.wantDownloads)
			}
			final := filepath.Join(outDir, filepath.FromSlash(batchGenomePath("GCA_003003725.1", false)))
			_, statErr := os.Stat(final)
			if (tt.wantStatus == GenomeDownloaded) != (statErr == nil) {
				t.Fatalf("final file exists = %v, want %v", statErr == nil, tt.wantStatus == GenomeDownloaded)
			}
			if tt.wantStatus == GenomeDownloaded {
				if got := readGzipFile(t, final); got != testUnwrapped["GCA_003003725.1"] {
					t.Fatalf("contents = %q", got)
				}
			}
			if tmps := findTmpFiles(t, outDir); len(tmps) != 0 {
				t.Fatalf("temporary files left behind: %v", tmps)
			}
		})
	}
}

func TestDownloadGenomesLookupFailures(t *testing.T) {
	fake := newFakeNCBI(t, testGenomes)
	fake.lookupFailures = 2
	outDir := t.TempDir()
	result, err := fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_003003725.1"}, testBatchOptions(outDir))
	if err != nil || result.Downloaded != 1 {
		t.Fatalf("after two lookup failures: result = %+v, error = %v", result, err)
	}

	fake = newFakeNCBI(t, testGenomes)
	fake.lookupFailures = 99
	outDir = t.TempDir()
	result, err = fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_003003725.1", "GCF_000005845.2"}, testBatchOptions(outDir))
	if !errors.Is(err, ErrBatchIncomplete) || result.Failed != 2 {
		t.Fatalf("with lookups always failing: result = %+v, error = %v", result, err)
	}
	if lookups, _ := fake.counts(); lookups != DefaultBatchAttempts {
		t.Fatalf("lookups = %d, want %d", lookups, DefaultBatchAttempts)
	}
	if !strings.Contains(result.Genomes[0].Error, "500") {
		t.Fatalf("error = %q", result.Genomes[0].Error)
	}
}

func TestDownloadGenomesRefusesChangedLayout(t *testing.T) {
	tests := []struct {
		name    string
		change  func(*BatchOptions)
		wantErr string
	}{
		{"flat", func(o *BatchOptions) { o.Flat = true }, "uses the sharded layout"},
		{"wrap", func(o *BatchOptions) { o.Wrap = 60 }, "wrap width 0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeNCBI(t, testGenomes)
			outDir := t.TempDir()
			d := fake.downloader()
			if _, err := d.DownloadGenomes(context.Background(), []string{"GCA_003003725.1"}, testBatchOptions(outDir)); err != nil {
				t.Fatal(err)
			}
			opts := testBatchOptions(outDir)
			tt.change(&opts)
			_, err := d.DownloadGenomes(context.Background(), []string{"GCF_000005845.2"}, opts)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("DownloadGenomes() error = %v, want %q", err, tt.wantErr)
			}
		})
	}
}

func TestDownloadGenomesRefusesLockedDirectory(t *testing.T) {
	fake := newFakeNCBI(t, testGenomes)
	outDir := t.TempDir()
	stateDir := filepath.Join(outDir, BatchStateDir)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, err := lockDir(filepath.Join(stateDir, batchLockFile), func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	_, err = fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_003003725.1"}, testBatchOptions(outDir))
	if err == nil || !strings.Contains(err.Error(), "another download") {
		t.Fatalf("DownloadGenomes() error = %v, want lock error", err)
	}
	unlock()
	if _, err := fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_003003725.1"}, testBatchOptions(outDir)); err != nil {
		t.Fatalf("DownloadGenomes() after unlock error = %v", err)
	}
}

func TestDownloadGenomesCancelledWritesManifestOnly(t *testing.T) {
	fake := newFakeNCBI(t, testGenomes)
	outDir := t.TempDir()
	d := fake.downloader()
	if _, err := d.DownloadGenomes(context.Background(), []string{"GCA_003003725.1"}, testBatchOptions(outDir)); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := d.DownloadGenomes(ctx, []string{"GCA_003003725.1", "GCF_000005845.2"}, testBatchOptions(outDir))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DownloadGenomes() error = %v, want context.Canceled", err)
	}
	manifest := readLines(t, filepath.Join(outDir, BatchManifestFile))
	if len(manifest) != 2 || !strings.HasPrefix(manifest[1], "GCA_003003725.1\t") {
		t.Fatalf("manifest = %q", manifest)
	}
	if _, err := os.Stat(filepath.Join(outDir, BatchFailedFile)); !os.IsNotExist(err) {
		t.Fatalf("failed.tsv written for a cancelled run: %v", err)
	}
}

func TestFindMD5(t *testing.T) {
	input := "4c40c861d887c361b6cb135c723de151  ./annotation_hashes.txt\n" +
		"A2D92559E9BC254401ECE64A57FE9659  ./GCA_1_ASM_genomic.fna.gz\n" +
		"badline\n"
	got, err := findMD5(strings.NewReader(input), "GCA_1_ASM_genomic.fna.gz")
	if err != nil || got != "a2d92559e9bc254401ece64a57fe9659" {
		t.Fatalf("findMD5() = %q, %v", got, err)
	}
	got, err = findMD5(strings.NewReader(input), "missing.fna.gz")
	if err != nil || got != "" {
		t.Fatalf("findMD5(missing) = %q, %v", got, err)
	}
}

func TestParseGenomeFolder(t *testing.T) {
	tests := []struct {
		link    string
		want    string
		wantErr bool
	}{
		{link: "https://ftp.ncbi.nlm.nih.gov/genomes/all/GCA/003/003/725/GCA_003003725.1_ASM300372v1/", want: "https://ftp.ncbi.nlm.nih.gov/genomes/all/GCA/003/003/725/GCA_003003725.1_ASM300372v1/"},
		{link: "https://ftp.ncbi.nlm.nih.gov/genomes/all/GCA/003/003/725/GCA_003003725.1_ASM300372v1", want: "https://ftp.ncbi.nlm.nih.gov/genomes/all/GCA/003/003/725/GCA_003003725.1_ASM300372v1/"},
		{link: "https://ftp.ncbi.nlm.nih.gov/genomes/all/GCA/003/003/725/GCA_003003725.2_ASM300372v2/", wantErr: true},
		{link: "ftp://ftp.ncbi.nlm.nih.gov/genomes/all/GCA/003/003/725/GCA_003003725.1_ASM300372v1/", wantErr: true},
	}
	for _, tt := range tests {
		got, err := parseGenomeFolder("GCA_003003725.1", tt.link)
		if tt.wantErr {
			if err == nil {
				t.Errorf("parseGenomeFolder(%q) = %v, want error", tt.link, got)
			}
			continue
		}
		if err != nil || got.String() != tt.want {
			t.Errorf("parseGenomeFolder(%q) = %v, %v, want %q", tt.link, got, err, tt.want)
		}
	}
}

func TestOpenProgressLogDropsPartialLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "progress.tsv")
	content := strings.Join(manifestHeader, "\t") + "\n" +
		"GCA_003003725\tGCA_003003725.1\tGCA/003/003/GCA_003003725.1.fa.gz\tabc\t2\t18\n" +
		"GCF_000005845.2\tGCF_000005845.2\tGCF/000"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	log, done, err := openProgressLog(path)
	if err != nil {
		t.Fatalf("openProgressLog() error = %v", err)
	}
	if len(done) != 1 || done["GCA_003003725"].NumSeqs != 2 || done["GCA_003003725"].Resolved != "GCA_003003725.1" {
		t.Fatalf("done = %+v", done)
	}
	if err := log.add(genomeRecord{Accession: "GCF_000005845.2", Resolved: "GCF_000005845.2", Path: "p", MD5: "m", NumSeqs: 1, TotalLength: 5}); err != nil {
		t.Fatal(err)
	}
	if err := log.Close(); err != nil {
		t.Fatal(err)
	}
	lines := readLines(t, path)
	if len(lines) != 3 || lines[2] != "GCF_000005845.2\tGCF_000005845.2\tp\tm\t1\t5" {
		t.Fatalf("progress log = %q", lines)
	}
}

// versionedGenomes has two versions of one assembly, so that an accession
// without a version must resolve to the higher one.
var versionedGenomes = map[string]string{
	"GCA_000000001.1": ">old\nAAAA\n",
	"GCA_000000001.2": ">new\nCCCC\nGG\n",
	"GCF_000005845.2": ">NC_000913.3 Escherichia coli\nAAAA\nCCCC\nGGGG\nTT\n",
}

func manifestRows(t *testing.T, outDir string) map[string][]string {
	t.Helper()
	rows := map[string][]string{}
	for _, line := range readLines(t, filepath.Join(outDir, BatchManifestFile))[1:] {
		fields := strings.Split(line, "\t")
		rows[fields[0]] = fields
	}
	return rows
}

func TestDownloadGenomesResolvesVersionlessAccessions(t *testing.T) {
	fake := newFakeNCBI(t, versionedGenomes)
	fake.reportPageSize = 1 // the three resolvable accessions span pages
	outDir := t.TempDir()
	accs := []string{"GCA_000000001", "gcf_000005845", "GCA_000000009", "GCA_000000001.1"}
	opts := testBatchOptions(outDir)
	opts.LookupBatchSize = 10
	result, err := fake.downloader().DownloadGenomes(context.Background(), accs, opts)
	if !errors.Is(err, ErrBatchIncomplete) {
		t.Fatalf("DownloadGenomes() error = %v, want ErrBatchIncomplete", err)
	}
	if result.Downloaded != 3 || result.NotFound != 1 {
		t.Fatalf("result counts = %+v", result)
	}
	// Only the accessions without a version are resolved.
	if len(fake.reports) != 2 || !reflect.DeepEqual(fake.reports[0], []string{"GCA_000000001", "GCF_000005845", "GCA_000000009"}) {
		t.Fatalf("version reports = %v, want two pages for the versionless accessions", fake.reports)
	}

	rows := manifestRows(t, outDir)
	wantResolved := map[string]string{
		"GCA_000000001":   "GCA_000000001.2",
		"GCF_000005845":   "GCF_000005845.2",
		"GCA_000000001.1": "GCA_000000001.1",
	}
	for acc, resolved := range wantResolved {
		row, ok := rows[acc]
		if !ok || row[1] != resolved || row[2] != batchGenomePath(resolved, false) {
			t.Errorf("manifest row for %s = %v, want resolved %s", acc, row, resolved)
		}
	}
	if got := readGzipFile(t, filepath.Join(outDir, "GCA/000/000/GCA_000000001.2.fa.gz")); got != ">new\nCCCCGG\n" {
		t.Fatalf("GCA_000000001.2 contents = %q", got)
	}
	if got := result.Genomes[0]; got.ResolvedAccession != "GCA_000000001.2" {
		t.Fatalf("result = %+v", got)
	}
	failed := readLines(t, filepath.Join(outDir, BatchFailedFile))
	if len(failed) != 2 || !strings.HasPrefix(failed[1], "GCA_000000009\tnot-found\t") {
		t.Fatalf("failed.tsv = %q", failed)
	}

	// A rerun needs no NCBI requests for the resolved accessions: only the
	// one that was not found is tried again.
	reports, lookups := len(fake.reports), len(fake.lookups)
	_, downloads := fake.counts()
	if _, err := fake.downloader().DownloadGenomes(context.Background(), accs, opts); !errors.Is(err, ErrBatchIncomplete) {
		t.Fatalf("rerun error = %v", err)
	}
	if got := fake.reports[len(fake.reports)-1]; len(fake.reports) != reports+1 || !reflect.DeepEqual(got, []string{"GCA_000000009"}) {
		t.Fatalf("rerun version reports = %v", fake.reports[reports:])
	}
	if _, downloads2 := fake.counts(); len(fake.lookups) != lookups || downloads2 != downloads {
		t.Fatalf("rerun looked up or downloaded genomes again")
	}
}

func TestDownloadGenomesSharesOneDownloadBetweenAccessions(t *testing.T) {
	tests := []struct {
		name       string
		lookupSize int
		threads    int
	}{
		{"same lookup batch", 10, 1},
		// GCA_000000001.2 is queued while GCA_000000001's download may
		// still be running.
		{"separate lookup batches", 1, 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := newFakeNCBI(t, versionedGenomes)
			outDir := t.TempDir()
			opts := testBatchOptions(outDir)
			opts.LookupBatchSize = tt.lookupSize
			opts.Threads = tt.threads
			accs := []string{"GCA_000000001", "GCA_000000001.2"}
			result, err := fake.downloader().DownloadGenomes(context.Background(), accs, opts)
			if err != nil {
				t.Fatalf("DownloadGenomes() error = %v", err)
			}
			if fake.downloads["GCA_000000001.2"] != 1 {
				t.Fatalf("GCA_000000001.2 downloaded %d times, want 1", fake.downloads["GCA_000000001.2"])
			}
			rows := manifestRows(t, outDir)
			if len(rows) != 2 || rows["GCA_000000001"][2] != rows["GCA_000000001.2"][2] || rows["GCA_000000001"][3] != rows["GCA_000000001.2"][3] {
				t.Fatalf("manifest rows = %v, want both accessions sharing one file", rows)
			}
			for _, g := range result.Genomes {
				if g.ResolvedAccession != "GCA_000000001.2" {
					t.Fatalf("result = %+v", g)
				}
			}
		})
	}
}

func TestDownloadGenomesVersionlessReusesEarlierDownload(t *testing.T) {
	fake := newFakeNCBI(t, versionedGenomes)
	outDir := t.TempDir()
	d := fake.downloader()
	if _, err := d.DownloadGenomes(context.Background(), []string{"GCA_000000001.2"}, testBatchOptions(outDir)); err != nil {
		t.Fatal(err)
	}
	result, err := d.DownloadGenomes(context.Background(), []string{"GCA_000000001"}, testBatchOptions(outDir))
	if err != nil {
		t.Fatalf("DownloadGenomes() error = %v", err)
	}
	if result.AlreadyDownloaded != 1 || fake.downloads["GCA_000000001.2"] != 1 || len(fake.lookups) != 1 {
		t.Fatalf("result = %+v, downloads = %v, lookups = %v", result, fake.downloads, fake.lookups)
	}
	if row := manifestRows(t, outDir)["GCA_000000001"]; row[1] != "GCA_000000001.2" {
		t.Fatalf("manifest row = %v", row)
	}
}

func TestDownloadGenomesVersionResolutionFailure(t *testing.T) {
	fake := newFakeNCBI(t, versionedGenomes)
	fake.reportFailures = 99
	outDir := t.TempDir()
	result, err := fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_000000001", "GCF_000005845.2"}, testBatchOptions(outDir))
	if !errors.Is(err, ErrBatchIncomplete) {
		t.Fatalf("DownloadGenomes() error = %v", err)
	}
	if result.Failed != 1 || result.Downloaded != 1 || !strings.Contains(result.Genomes[0].Error, "resolve current version") {
		t.Fatalf("result = %+v", result)
	}
	if len(fake.reports) != DefaultBatchAttempts {
		t.Fatalf("version reports = %d, want %d", len(fake.reports), DefaultBatchAttempts)
	}
}

func TestStatusLinesEveryFivePercent(t *testing.T) {
	tests := []struct {
		name      string
		total     int
		already   int
		finish    int
		wantPcts  []string
		wantCount []string
	}{
		{name: "40 genomes", total: 40, finish: 40, wantPcts: []string{"5%", "10%", "50%", "95%", "100%"}, wantCount: []string{"(2/40)", "(4/40)", "(40/40)"}},
		{name: "fewer genomes than steps", total: 3, finish: 3, wantPcts: []string{"33%", "66%", "100%"}},
		{name: "resumed at 37%", total: 100, already: 37, finish: 63, wantPcts: []string{"40%", "100%"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var buf bytes.Buffer
			r := &batchRun{opts: BatchOptions{StatusWriter: &buf}, total: tt.total, results: make([]GenomeResult, tt.total)}
			r.finished.Store(int64(tt.already))
			r.statusStep = statusStep(int64(tt.already), tt.total)
			for i := 0; i < tt.finish; i++ {
				r.finishOne()
			}
			out := buf.String()
			lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
			wantLines := statusSteps - int(statusStep(int64(tt.already), tt.total))
			if tt.total < statusSteps {
				wantLines = tt.total
			}
			if len(lines) != wantLines {
				t.Fatalf("got %d status lines, want %d:\n%s", len(lines), wantLines, out)
			}
			for _, want := range append(tt.wantPcts, tt.wantCount...) {
				if !strings.Contains(out, " "+want+" ") && !strings.Contains(out, want+":") {
					t.Errorf("status output missing %q:\n%s", want, out)
				}
			}
			if tt.already > 0 && strings.Contains(out, " 35% ") {
				t.Errorf("resumed run repeated an earlier step:\n%s", out)
			}
		})
	}
}

func TestStatusLinesConcurrent(t *testing.T) {
	var buf bytes.Buffer
	var mu sync.Mutex
	w := writerFunc(func(p []byte) (int, error) {
		mu.Lock()
		defer mu.Unlock()
		return buf.Write(p)
	})
	r := &batchRun{opts: BatchOptions{StatusWriter: w}, total: 1000, results: make([]GenomeResult, 1000)}
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 125; i++ {
				r.finishOne()
			}
		}()
	}
	wg.Wait()
	lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
	if len(lines) != statusSteps {
		t.Fatalf("got %d status lines, want %d:\n%s", len(lines), statusSteps, buf.String())
	}
	for i, line := range lines {
		if want := fmt.Sprintf(" %d%% of genomes finished", 5*(i+1)); !strings.Contains(line, want) {
			t.Fatalf("line %d = %q, want %q: lines out of order", i, line, want)
		}
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func TestDownloadGenomesReportsStatus(t *testing.T) {
	fake := newFakeNCBI(t, testGenomes)
	var status bytes.Buffer
	opts := testBatchOptions(t.TempDir())
	opts.StatusWriter = &status
	if _, err := fake.downloader().DownloadGenomes(context.Background(), []string{"GCA_003003725.1", "GCA_999999999.1"}, opts); !errors.Is(err, ErrBatchIncomplete) {
		t.Fatalf("DownloadGenomes() error = %v", err)
	}
	if !strings.Contains(status.String(), "100% of genomes finished (2/2): 1 downloaded, 0 already downloaded, 1 not found, 0 failed") {
		t.Fatalf("status output = %q", status.String())
	}
}
