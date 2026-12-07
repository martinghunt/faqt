package genomedl

import (
	"bufio"
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/gzip"
	"github.com/martinghunt/faqt/fasta"
	"github.com/martinghunt/faqt/internal/closeutil"
	"github.com/martinghunt/faqt/seqio"
)

const (
	defaultDatasetsLinksURL  = "https://api.ncbi.nlm.nih.gov/datasets/v2/genome/links"
	defaultDatasetsReportURL = "https://api.ncbi.nlm.nih.gov/datasets/v2/genome/dataset_report"

	// DefaultBatchThreads is the default number of genomes downloaded at once.
	DefaultBatchThreads = 1
	// DefaultBatchAttempts is the default number of tries for each genome and
	// each lookup request.
	DefaultBatchAttempts = 3
	// DefaultBatchRetryDelayMin and DefaultBatchRetryDelayMax bound the random
	// delay between failed tries.
	DefaultBatchRetryDelayMin = 5 * time.Second
	DefaultBatchRetryDelayMax = 20 * time.Second
	// DefaultBatchStallTimeout aborts a genome download that receives no data
	// for this long.
	DefaultBatchStallTimeout = 5 * time.Minute
	// DefaultBatchLookupSize is the number of accessions in each request for
	// download locations. NCBI takes roughly 30-60ms per accession and its
	// gateway gives up after about 20 seconds, so larger requests fail.
	DefaultBatchLookupSize = 100

	lookupTimeout = 2 * time.Minute
	// NCBI allows 3 requests per second without an API key and 10 with one.
	lookupInterval       = 350 * time.Millisecond
	lookupIntervalAPIKey = 110 * time.Millisecond
	maxMD5ChecksumsBytes = 4 << 20
	fastaReadBufferSize  = 1 << 20
)

// GenomeStatus is the outcome for one genome in a batch download.
type GenomeStatus string

const (
	// GenomeDownloaded means the genome was downloaded by this run.
	GenomeDownloaded GenomeStatus = "downloaded"
	// GenomeAlreadyDownloaded means an earlier run had already downloaded it.
	GenomeAlreadyDownloaded GenomeStatus = "already-downloaded"
	// GenomeNotFound means NCBI has no genomic FASTA for the accession.
	GenomeNotFound GenomeStatus = "not-found"
	// GenomeFailed means every try failed. Rerunning tries again.
	GenomeFailed GenomeStatus = "failed"
)

// BatchOptions controls DownloadGenomes.
type BatchOptions struct {
	// OutputDir receives the genomes, the manifest and the resume state.
	OutputDir string
	// Flat writes every genome directly into OutputDir instead of sharding
	// them into subdirectories such as GCA/003/003.
	Flat bool
	// Wrap is the FASTA line width. The default 0 writes each sequence on one
	// line, which compresses better than NCBI's 80-column files.
	Wrap int
	// Threads is the number of genomes downloaded at once. Default 1.
	Threads int
	// Attempts is the number of tries for each genome and each lookup.
	Attempts int
	// RetryDelayMin and RetryDelayMax bound the delay between tries.
	RetryDelayMin time.Duration
	RetryDelayMax time.Duration
	// StallTimeout aborts a genome download that receives no data for this
	// long.
	StallTimeout time.Duration
	// LookupBatchSize is the number of accessions in each NCBI lookup.
	LookupBatchSize int
	// APIKey is sent to the NCBI Datasets API, which then allows more
	// requests per second.
	APIKey string
	// ProgressWriter receives a line for each genome. If nil, progress is not
	// reported.
	ProgressWriter io.Writer
	// WarningWriter receives non-fatal warnings. If nil, they are suppressed.
	WarningWriter io.Writer
	// StatusWriter receives a timestamped line each time another 5% of the
	// genomes have finished, whether downloaded, not found or failed. If nil,
	// these are not reported.
	StatusWriter io.Writer
}

// GenomeResult is the outcome for one genome.
type GenomeResult struct {
	// Accession is the accession as given, normalized to upper case.
	Accession string
	// ResolvedAccession is the versioned accession downloaded. It differs
	// from Accession when that has no version. It is set when Path is.
	ResolvedAccession string
	Status            GenomeStatus
	// Path is the genome file relative to OutputDir, using forward slashes.
	// It is set when Status is GenomeDownloaded or GenomeAlreadyDownloaded.
	Path        string
	MD5         string
	NumSeqs     int
	TotalLength int64
	Error       string
}

// BatchResult summarizes a batch download.
type BatchResult struct {
	// Genomes has one result per distinct input accession, in input order.
	Genomes           []GenomeResult
	Downloaded        int
	AlreadyDownloaded int
	NotFound          int
	Failed            int
}

// ErrBatchIncomplete is returned, wrapped, when some genomes were not
// downloaded. The other genomes are still downloaded and listed in the
// manifest.
var ErrBatchIncomplete = errors.New("some genomes were not downloaded")

var errDownloadStalled = errors.New("download stalled")

// DownloadGenomes downloads many assemblies using the default downloader. See
// Downloader.DownloadGenomes.
func DownloadGenomes(ctx context.Context, accessions []string, opts BatchOptions) (BatchResult, error) {
	return NewDownloader().DownloadGenomes(ctx, accessions, opts)
}

// DownloadGenomes downloads the genomic FASTA of each GCA_ or GCF_ assembly
// accession into opts.OutputDir, rewriting it gzipped with opts.Wrap
// line wrapping.
//
// An accession without a version, such as GCA_003003725, is resolved to NCBI's
// current version when first downloaded. The version is then fixed for that
// output directory: reruns keep it even if NCBI releases a newer one. When
// several accessions resolve to the same version, it is downloaded once.
//
// Download locations are looked up from NCBI in batches, ahead of the
// downloads. Each file is checked against NCBI's MD5 checksum as it streams
// and only appears at its final path once complete. Progress is recorded under
// BatchStateDir, so rerunning with the same accessions and output directory
// after a crash or interruption continues where the earlier run stopped.
//
// At the end, BatchManifestFile lists every genome downloaded for these
// accessions, including by earlier runs, and BatchFailedFile lists those that
// were not. If any genome was not downloaded, the returned error wraps
// ErrBatchIncomplete.
func (d *Downloader) DownloadGenomes(ctx context.Context, accessions []string, opts BatchOptions) (result BatchResult, err error) {
	if ctx == nil {
		return BatchResult{}, fmt.Errorf("nil context")
	}
	opts, err = normalizeBatchOptions(opts)
	if err != nil {
		return BatchResult{}, err
	}
	accs, err := cleanBatchAccessions(accessions)
	if err != nil {
		return BatchResult{}, err
	}
	// Lookups and downloads run on separate goroutines, and the writers are
	// often all stderr, so serialize every message.
	var outputMu sync.Mutex
	opts.ProgressWriter = lockWriter(opts.ProgressWriter, &outputMu)
	opts.WarningWriter = lockWriter(opts.WarningWriter, &outputMu)
	opts.StatusWriter = lockWriter(opts.StatusWriter, &outputMu)

	stateDir := filepath.Join(opts.OutputDir, BatchStateDir)
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		return BatchResult{}, err
	}
	unlock, err := lockDir(filepath.Join(stateDir, batchLockFile), func(msg string) { warnf(opts.WarningWriter, "%s", msg) })
	if err != nil {
		return BatchResult{}, err
	}
	defer unlock()

	layout := batchLayoutShard
	if opts.Flat {
		layout = batchLayoutFlat
	}
	if err := checkOrWriteBatchConfig(stateDir, batchConfig{Version: batchStateVersion, Layout: layout, Wrap: opts.Wrap}); err != nil {
		return BatchResult{}, err
	}
	progress, done, err := openProgressLog(filepath.Join(stateDir, batchProgressFile))
	if err != nil {
		return BatchResult{}, err
	}
	defer closeutil.CloseWithError(&err, progress)

	run := &batchRun{
		d:        d,
		opts:     opts,
		client:   d.batchHTTPClient(),
		progress: progress,
		done:     done,
		tasks:    make(map[string]*genomeTask),
		index:    make(map[string]int, len(accs)),
		results:  make([]GenomeResult, len(accs)),
		total:    len(accs),
	}
	// Genomes recorded by earlier runs can be shared by new accessions that
	// resolve to the same version.
	for _, rec := range done {
		if _, ok := run.tasks[rec.Resolved]; !ok {
			run.tasks[rec.Resolved] = &genomeTask{resolved: rec.Resolved, finished: true, status: GenomeAlreadyDownloaded, rec: rec}
		}
	}
	var pending []string
	for i, acc := range accs {
		run.index[acc] = i
		run.results[i].Accession = acc
		if rec, ok := done[acc]; ok {
			run.results[i] = resultFromRecord(rec, GenomeAlreadyDownloaded)
			continue
		}
		pending = append(pending, acc)
	}
	if len(accs) > len(pending) {
		progressf(opts.ProgressWriter, "%d of %d genomes already downloaded", len(accs)-len(pending), len(accs))
	}
	run.finished.Store(int64(len(accs) - len(pending)))
	// When resuming, report only the steps this run reaches.
	run.statusStep = statusStep(run.finished.Load(), run.total)

	run.execute(ctx, pending)

	result = summarizeBatch(run.results)
	if writeErr := writeManifest(filepath.Join(opts.OutputDir, BatchManifestFile), accs, run.done); writeErr != nil {
		return result, writeErr
	}
	if ctx.Err() != nil {
		return result, ctx.Err()
	}
	if writeErr := writeFailed(filepath.Join(opts.OutputDir, BatchFailedFile), result.Genomes); writeErr != nil {
		return result, writeErr
	}
	if missing := result.NotFound + result.Failed; missing > 0 {
		return result, fmt.Errorf("%w: %d of %d genomes (%d not found, %d failed); see %s, and rerun to retry",
			ErrBatchIncomplete, missing, len(accs), result.NotFound, result.Failed, filepath.Join(opts.OutputDir, BatchFailedFile))
	}
	return result, nil
}

func normalizeBatchOptions(opts BatchOptions) (BatchOptions, error) {
	if strings.TrimSpace(opts.OutputDir) == "" {
		return opts, fmt.Errorf("empty output directory")
	}
	if opts.Wrap < 0 {
		return opts, fmt.Errorf("wrap width must be at least 0")
	}
	positive := []struct {
		value *int
		def   int
		name  string
	}{
		{&opts.Threads, DefaultBatchThreads, "threads"},
		{&opts.Attempts, DefaultBatchAttempts, "attempts"},
		{&opts.LookupBatchSize, DefaultBatchLookupSize, "lookup batch size"},
	}
	for _, p := range positive {
		if *p.value < 0 {
			return opts, fmt.Errorf("%s must be at least 1", p.name)
		}
		if *p.value == 0 {
			*p.value = p.def
		}
	}
	if opts.RetryDelayMin == 0 && opts.RetryDelayMax == 0 {
		opts.RetryDelayMin, opts.RetryDelayMax = DefaultBatchRetryDelayMin, DefaultBatchRetryDelayMax
	}
	if opts.RetryDelayMin < 0 || opts.RetryDelayMax < opts.RetryDelayMin {
		return opts, fmt.Errorf("retry delays must satisfy 0 <= min <= max")
	}
	if opts.StallTimeout < 0 {
		return opts, fmt.Errorf("stall timeout must not be negative")
	}
	if opts.StallTimeout == 0 {
		opts.StallTimeout = DefaultBatchStallTimeout
	}
	return opts, nil
}

// cleanBatchAccessions validates and normalizes accessions, dropping
// duplicates but keeping input order.
func cleanBatchAccessions(accessions []string) ([]string, error) {
	seen := make(map[string]bool, len(accessions))
	out := make([]string, 0, len(accessions))
	var bad []string
	var firstErr error
	for _, raw := range accessions {
		acc, err := cleanBatchAccession(raw)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			bad = append(bad, raw)
			continue
		}
		if !seen[acc] {
			seen[acc] = true
			out = append(out, acc)
		}
	}
	if len(bad) > 0 {
		return nil, fmt.Errorf("%d invalid accession(s), first: %w", len(bad), firstErr)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no accessions given")
	}
	return out, nil
}

func resultFromRecord(rec genomeRecord, status GenomeStatus) GenomeResult {
	return GenomeResult{
		Accession:         rec.Accession,
		ResolvedAccession: rec.Resolved,
		Status:            status,
		Path:              rec.Path,
		MD5:               rec.MD5,
		NumSeqs:           rec.NumSeqs,
		TotalLength:       rec.TotalLength,
	}
}

func summarizeBatch(results []GenomeResult) BatchResult {
	summary := BatchResult{Genomes: results}
	for _, res := range results {
		switch res.Status {
		case GenomeDownloaded:
			summary.Downloaded++
		case GenomeAlreadyDownloaded:
			summary.AlreadyDownloaded++
		case GenomeNotFound:
			summary.NotFound++
		case GenomeFailed:
			summary.Failed++
		}
	}
	return summary
}

type batchRun struct {
	d        *Downloader
	opts     BatchOptions
	client   *http.Client
	progress *progressLog

	mu       sync.Mutex
	done     map[string]genomeRecord // by input accession
	tasks    map[string]*genomeTask  // by versioned accession
	index    map[string]int
	results  []GenomeResult
	total    int
	finished atomic.Int64
	// statusStep is the last 5% step reported to StatusWriter.
	statusMu   sync.Mutex
	statusStep int64

	lastRequest time.Time
}

// genomeTask is one versioned assembly. Several input accessions can share
// it, such as GCA_003003725 and GCA_003003725.1, and it is downloaded once
// however many there are, even when they arrive in different lookup batches.
type genomeTask struct {
	resolved string

	// Guarded by batchRun.mu. Once finished is set, status, rec and err no
	// longer change.
	inputs   []string
	finished bool
	status   GenomeStatus
	rec      genomeRecord
	err      error
}

type genomeJob struct {
	task   *genomeTask
	folder *url.URL
}

// execute resolves and looks up download locations in batches on one
// goroutine and downloads genomes on opts.Threads others, so that downloads
// start as soon as the first batch is resolved and lookups overlap with
// downloads.
func (r *batchRun) execute(ctx context.Context, pending []string) {
	jobs := make(chan genomeJob, r.opts.LookupBatchSize)
	var workers sync.WaitGroup
	for i := 0; i < r.opts.Threads; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range jobs {
				if ctx.Err() != nil {
					continue
				}
				r.downloadGenome(ctx, job)
			}
		}()
	}

	for start := 0; start < len(pending) && ctx.Err() == nil; start += r.opts.LookupBatchSize {
		end := min(start+r.opts.LookupBatchSize, len(pending))
		r.resolveChunk(ctx, pending[start:end], jobs)
	}
	close(jobs)
	workers.Wait()
}

// resolveChunk queues downloads for one batch of input accessions. Accessions
// without a version are first resolved to NCBI's current version. A genome
// already downloaded, or already queued for another accession, is shared
// rather than downloaded again.
func (r *batchRun) resolveChunk(ctx context.Context, chunk []string, jobs chan<- genomeJob) {
	resolved := make(map[string]string, len(chunk))
	var versionless []string
	for _, acc := range chunk {
		if hasVersion(acc) {
			resolved[acc] = acc
		} else {
			versionless = append(versionless, acc)
		}
	}
	if len(versionless) > 0 {
		var versions map[string]string
		err := r.ncbiRequest(ctx, fmt.Sprintf("resolving versions of %d accessions", len(versionless)), func() error {
			var err error
			versions, err = r.d.resolveAssemblyVersions(ctx, r.client, versionless, r.opts.APIKey)
			return err
		})
		if err != nil && ctx.Err() != nil {
			return
		}
		for _, acc := range versionless {
			switch v, ok := versions[acc]; {
			case err != nil:
				r.recordFailure(acc, GenomeFailed, fmt.Errorf("resolve current version: %w", err))
			case !ok:
				r.recordFailure(acc, GenomeNotFound, fmt.Errorf("NCBI has no current version of this assembly"))
			default:
				resolved[acc] = v
			}
		}
	}

	var tasks []*genomeTask
	for _, acc := range chunk {
		if v, ok := resolved[acc]; ok {
			if task := r.attach(acc, v); task != nil && !r.recoverExisting(task) {
				tasks = append(tasks, task)
			}
		}
	}
	if len(tasks) == 0 {
		return
	}

	lookup := make([]string, len(tasks))
	for i, task := range tasks {
		lookup[i] = task.resolved
	}
	var folders map[string]*url.URL
	err := r.ncbiRequest(ctx, fmt.Sprintf("looking up %d download locations", len(lookup)), func() error {
		var err error
		folders, err = r.d.lookupGenomeFolders(ctx, r.client, lookup, r.opts.APIKey)
		return err
	})
	if err != nil {
		if ctx.Err() != nil {
			return
		}
		for _, task := range tasks {
			r.finishTask(task, GenomeFailed, genomeRecord{}, fmt.Errorf("look up download location: %w", err))
		}
		return
	}
	for _, task := range tasks {
		folder, ok := folders[task.resolved]
		if !ok {
			r.finishTask(task, GenomeNotFound, genomeRecord{}, fmt.Errorf("NCBI returned no download location for %s", task.resolved))
			continue
		}
		select {
		case jobs <- genomeJob{task: task, folder: folder}:
		case <-ctx.Done():
			return
		}
	}
}

// attach adds input to the task for resolved. It returns the task if it is
// new and needs downloading, or nil if it already exists; when that task has
// already finished, its outcome is recorded for input straight away.
func (r *batchRun) attach(input, resolved string) *genomeTask {
	r.mu.Lock()
	task, ok := r.tasks[resolved]
	if !ok {
		task = &genomeTask{resolved: resolved, inputs: []string{input}}
		r.tasks[resolved] = task
		r.mu.Unlock()
		return task
	}
	if !task.finished {
		task.inputs = append(task.inputs, input)
		r.mu.Unlock()
		return nil
	}
	r.mu.Unlock()
	r.recordInput(input, task)
	return nil
}

// finishTask records the outcome of task for every input accession sharing it.
func (r *batchRun) finishTask(task *genomeTask, status GenomeStatus, rec genomeRecord, err error) {
	r.mu.Lock()
	task.status, task.rec, task.err = status, rec, err
	task.finished = true
	inputs := task.inputs
	task.inputs = nil
	r.mu.Unlock()
	for _, input := range inputs {
		r.recordInput(input, task)
	}
}

func (r *batchRun) recordInput(input string, task *genomeTask) {
	if task.status != GenomeDownloaded && task.status != GenomeAlreadyDownloaded {
		r.recordFailure(input, task.status, task.err)
		return
	}
	rec := task.rec
	rec.Accession = input
	if err := r.progress.add(rec); err != nil {
		r.recordFailure(input, GenomeFailed, fmt.Errorf("record progress: %w", err))
		return
	}
	r.mu.Lock()
	r.done[input] = rec
	r.results[r.index[input]] = resultFromRecord(rec, task.status)
	r.mu.Unlock()
	n := r.finishOne()
	name := input
	if input != rec.Resolved {
		name += " (" + rec.Resolved + ")"
	}
	progressf(r.opts.ProgressWriter, "[%d/%d] %s %s: %s", n, r.total, name, task.status, rec.Path)
}

func (r *batchRun) recordFailure(input string, status GenomeStatus, err error) {
	r.mu.Lock()
	r.results[r.index[input]] = GenomeResult{Accession: input, Status: status, Error: err.Error()}
	r.mu.Unlock()
	n := r.finishOne()
	progressf(r.opts.WarningWriter, "[%d/%d] %s %s: %v", n, r.total, input, status, err)
}

const statusSteps = 20 // report every 5%

func statusStep(finished int64, total int) int64 {
	if total <= 0 {
		return 0
	}
	return finished * statusSteps / int64(total)
}

// finishOne counts one more input accession as finished and reports to
// StatusWriter when that reaches a new 5% step. It returns the new count.
func (r *batchRun) finishOne() int64 {
	n := r.finished.Add(1)
	if r.opts.StatusWriter == nil {
		return n
	}
	step := statusStep(n, r.total)
	r.statusMu.Lock()
	defer r.statusMu.Unlock()
	if step > r.statusStep {
		r.statusStep = step
		r.reportStatus(n)
	}
	return n
}

func (r *batchRun) reportStatus(n int64) {
	r.mu.Lock()
	counts := summarizeBatch(r.results)
	r.mu.Unlock()
	_, _ = fmt.Fprintf(r.opts.StatusWriter, "%s %d%% of genomes finished (%d/%d): %d downloaded, %d already downloaded, %d not found, %d failed\n",
		time.Now().Format("2006-01-02 15:04:05"), n*100/int64(r.total), n, r.total,
		counts.Downloaded, counts.AlreadyDownloaded, counts.NotFound, counts.Failed)
}

// recoverExisting finishes task without downloading if its file is already at
// its final path, from a run that stopped before recording it.
func (r *batchRun) recoverExisting(task *genomeTask) bool {
	rel := batchGenomePath(task.resolved, r.opts.Flat)
	full := filepath.Join(r.opts.OutputDir, filepath.FromSlash(rel))
	if _, err := os.Stat(full); err != nil {
		return false
	}
	rec, err := summarizeGenomeFile(full)
	if err != nil {
		// Files only reach their final path once complete, so this one was
		// changed by something else. Download it again.
		warnf(r.opts.WarningWriter, "%s: existing file %s is unreadable (%v); downloading it again", task.resolved, full, err)
		return false
	}
	rec.Resolved = task.resolved
	rec.Path = rel
	r.finishTask(task, GenomeAlreadyDownloaded, rec, nil)
	return true
}

func (r *batchRun) downloadGenome(ctx context.Context, job genomeJob) {
	acc := job.task.resolved
	var err error
	for attempt := 1; attempt <= r.opts.Attempts; attempt++ {
		var rec genomeRecord
		rec, err = r.downloadGenomeOnce(ctx, job)
		if err == nil {
			r.finishTask(job.task, GenomeDownloaded, rec, nil)
			return
		}
		if errors.Is(err, os.ErrNotExist) {
			r.finishTask(job.task, GenomeNotFound, genomeRecord{}, fmt.Errorf("no genomic FASTA at %s", job.folder))
			return
		}
		if ctx.Err() != nil {
			return
		}
		if attempt < r.opts.Attempts {
			warnf(r.opts.WarningWriter, "%s: attempt %d of %d failed: %v", acc, attempt, r.opts.Attempts, err)
			if r.d.sleep(ctx, randomDelay(r.opts.RetryDelayMin, r.opts.RetryDelayMax)) != nil {
				return
			}
		}
	}
	r.finishTask(job.task, GenomeFailed, genomeRecord{}, err)
}

// ncbiRequest calls call, retrying failures, and spaces requests to keep
// within NCBI's rate limit. Only the lookup goroutine calls it.
func (r *batchRun) ncbiRequest(ctx context.Context, what string, call func() error) error {
	interval := lookupInterval
	if r.opts.APIKey != "" {
		interval = lookupIntervalAPIKey
	}
	var err error
	for attempt := 1; attempt <= r.opts.Attempts; attempt++ {
		if wait := interval - time.Since(r.lastRequest); wait > 0 {
			if err := r.d.sleep(ctx, wait); err != nil {
				return err
			}
		}
		r.lastRequest = time.Now()
		if err = call(); err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt < r.opts.Attempts {
			warnf(r.opts.WarningWriter, "%s, attempt %d of %d failed: %v", what, attempt, r.opts.Attempts, err)
			if err := r.d.sleep(ctx, randomDelay(r.opts.RetryDelayMin, r.opts.RetryDelayMax)); err != nil {
				return err
			}
		}
	}
	return err
}

type genomeReportResponse struct {
	Reports []struct {
		Accession string `json:"accession"`
	} `json:"reports"`
	TotalCount    int    `json:"total_count"`
	NextPageToken string `json:"next_page_token"`
}

// resolveAssemblyVersions asks NCBI Datasets for the current version of each
// accession without a version, returning, for example, GCF_000005845 ->
// GCF_000005845.2. Accessions NCBI does not know are absent from the result.
func (d *Downloader) resolveAssemblyVersions(ctx context.Context, client *http.Client, accs []string, apiKey string) (map[string]string, error) {
	wanted := make(map[string]bool, len(accs))
	for _, acc := range accs {
		wanted[acc] = true
	}
	resolved := make(map[string]string, len(accs))
	best := make(map[string]int, len(accs))
	pageToken := ""
	seen := 0
	for {
		var page genomeReportResponse
		err := d.postDatasetsJSON(ctx, client, d.datasetsReportURL(), apiKey, map[string]any{
			"accessions":       accs,
			"returned_content": "ASSM_ACC",
			"page_size":        len(accs),
			"page_token":       pageToken,
		}, &page)
		if err != nil {
			return nil, fmt.Errorf("NCBI Datasets genome report: %w", err)
		}
		for _, report := range page.Reports {
			base, version, ok := splitVersion(strings.ToUpper(report.Accession))
			if ok && wanted[base] && version > best[base] {
				best[base] = version
				resolved[base] = strings.ToUpper(report.Accession)
			}
		}
		seen += len(page.Reports)
		// NCBI returns a page token even when the page held every report.
		if page.NextPageToken == "" || len(page.Reports) == 0 || seen >= page.TotalCount {
			return resolved, nil
		}
		pageToken = page.NextPageToken
	}
}

type genomeLinksResponse struct {
	AssemblyLinks []struct {
		Accession    string `json:"accession"`
		LinkType     string `json:"assembly_link_type"`
		ResourceLink string `json:"resource_link"`
	} `json:"assembly_links"`
}

// lookupGenomeFolders asks NCBI Datasets for the FTP directory of each
// versioned accession. Accessions NCBI does not know are absent from the
// result.
func (d *Downloader) lookupGenomeFolders(ctx context.Context, client *http.Client, accs []string, apiKey string) (map[string]*url.URL, error) {
	var links genomeLinksResponse
	if err := d.postDatasetsJSON(ctx, client, d.datasetsLinksURL(), apiKey, map[string]any{"accessions": accs}, &links); err != nil {
		return nil, fmt.Errorf("NCBI Datasets genome links: %w", err)
	}
	wanted := make(map[string]bool, len(accs))
	for _, acc := range accs {
		wanted[acc] = true
	}
	folders := make(map[string]*url.URL, len(accs))
	for _, link := range links.AssemblyLinks {
		acc := strings.ToUpper(link.Accession)
		if link.LinkType != "FTP_LINK" || !wanted[acc] {
			continue
		}
		folder, err := parseGenomeFolder(acc, link.ResourceLink)
		if err != nil {
			return nil, err
		}
		folders[acc] = folder
	}
	return folders, nil
}

// postDatasetsJSON posts body as JSON to an NCBI Datasets endpoint and decodes
// the JSON response into out.
func (d *Downloader) postDatasetsJSON(ctx context.Context, client *http.Client, endpoint, apiKey string, body, out any) (err error) {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	if apiKey != "" {
		req.Header.Set("api-key", apiKey)
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer closeutil.CloseWithError(&err, resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("request failed: %s", resp.Status)
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode response: %w", err)
	}
	return nil
}

// parseGenomeFolder checks that link is an HTTP(S) directory named after acc,
// such as .../GCA_003003725.1_ASM300372v1/.
func parseGenomeFolder(acc, link string) (*url.URL, error) {
	u, err := url.Parse(link)
	if err != nil {
		return nil, fmt.Errorf("invalid download location %q for %s: %w", link, acc, err)
	}
	if u.Scheme != "https" && u.Scheme != "http" {
		return nil, fmt.Errorf("unexpected download location %q for %s", link, acc)
	}
	if !strings.HasSuffix(u.Path, "/") {
		u.Path += "/"
	}
	if !strings.HasPrefix(path.Base(u.Path), acc+"_") {
		return nil, fmt.Errorf("download location %q for %s is not named after the accession", link, acc)
	}
	return u, nil
}

// downloadGenomeOnce streams one genome from NCBI into its temporary path,
// rewriting it as it arrives, then renames it into place if NCBI's MD5 matches
// the bytes received.
func (r *batchRun) downloadGenomeOnce(ctx context.Context, job genomeJob) (rec genomeRecord, err error) {
	fileName := path.Base(job.folder.Path) + "_genomic.fna.gz"
	fileURL := job.folder.JoinPath(fileName).String()
	rel := batchGenomePath(job.task.resolved, r.opts.Flat)
	final := filepath.Join(r.opts.OutputDir, filepath.FromSlash(rel))
	tmp := final + batchTmpSuffix
	if err := os.MkdirAll(filepath.Dir(final), 0o755); err != nil {
		return rec, err
	}

	wantMD5, err := r.d.fetchExpectedMD5(ctx, r.client, job.folder, fileName)
	if err != nil {
		return rec, fmt.Errorf("fetch md5checksums.txt: %w", err)
	}

	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	watchdog := newStallWatchdog(r.opts.StallTimeout, cancel)
	defer watchdog.stop()
	stalled := func(err error) error {
		if watchdog.stalled.Load() {
			return fmt.Errorf("no data received for %s from %s: %w", r.opts.StallTimeout, fileURL, errDownloadStalled)
		}
		return err
	}

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, fileURL, nil)
	if err != nil {
		return rec, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return rec, stalled(err)
	}
	defer closeutil.CloseWithError(&err, resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return rec, os.ErrNotExist
	}
	if resp.StatusCode != http.StatusOK {
		return rec, fmt.Errorf("download %s: %s", fileURL, resp.Status)
	}
	if wantMD5 == "" {
		warnf(r.opts.WarningWriter, "%s: no MD5 checksum for %s; relying on the gzip checksum alone", job.task.resolved, fileName)
	}

	inHash := md5.New()
	in := io.TeeReader(progressReader{Reader: resp.Body, progress: watchdog.progress}, inHash)
	stats, outMD5, err := rewriteGenomeToFile(in, tmp, r.opts.Wrap)
	if err != nil {
		_ = os.Remove(tmp)
		return rec, stalled(err)
	}
	if got := hex.EncodeToString(inHash.Sum(nil)); wantMD5 != "" && got != wantMD5 {
		_ = os.Remove(tmp)
		return rec, fmt.Errorf("MD5 mismatch for %s: got %s, want %s", fileURL, got, wantMD5)
	}
	if err := os.Rename(tmp, final); err != nil {
		_ = os.Remove(tmp)
		return rec, err
	}
	return genomeRecord{
		Resolved:    job.task.resolved,
		Path:        rel,
		MD5:         outMD5,
		NumSeqs:     stats.numSeqs,
		TotalLength: stats.totalLength,
	}, nil
}

type genomeStats struct {
	numSeqs     int
	totalLength int64
}

// rewriteGenomeToFile reads gzipped FASTA from in and writes it, gzipped and
// wrapped at wrap, to outPath, which is synced before returning. All of in is
// consumed, so a hash of in covers the whole input. It returns the MD5 of the
// file written.
func rewriteGenomeToFile(in io.Reader, outPath string, wrap int) (stats genomeStats, outMD5 string, err error) {
	out, err := os.Create(outPath)
	if err != nil {
		return stats, "", err
	}
	defer func() {
		if out != nil {
			_ = out.Close()
		}
	}()
	outHash := md5.New()
	writer, err := seqio.OpenWriter(io.MultiWriter(out, outHash), seqio.FASTA,
		seqio.WithCompression(seqio.CompressGzip), seqio.WithWrap(wrap))
	if err != nil {
		return stats, "", err
	}
	stats, err = copyGzippedFASTA(in, func(rec *seqio.SeqRecord) error { return writer.Write(rec) })
	if closeErr := writer.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return stats, "", err
	}
	if err := out.Sync(); err != nil {
		return stats, "", err
	}
	closeErr := out.Close()
	out = nil
	if closeErr != nil {
		return stats, "", closeErr
	}
	return stats, hex.EncodeToString(outHash.Sum(nil)), nil
}

// copyGzippedFASTA passes each record of the gzipped FASTA in to visit, then
// reads in to its end. The gzip reader checks the CRC of every member.
func copyGzippedFASTA(in io.Reader, visit func(*seqio.SeqRecord) error) (stats genomeStats, err error) {
	gz, err := gzip.NewReader(in)
	if err != nil {
		return stats, fmt.Errorf("read gzip: %w", err)
	}
	defer closeutil.CloseWithError(&err, gz)
	reader := fasta.NewReader(bufio.NewReaderSize(gz, fastaReadBufferSize))
	for {
		rec, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			return stats, err
		}
		stats.numSeqs++
		stats.totalLength += int64(len(rec.Seq))
		if err := visit(rec); err != nil {
			return stats, err
		}
	}
	if stats.numSeqs == 0 {
		return stats, fmt.Errorf("genome contains no sequences")
	}
	if _, err := io.Copy(io.Discard, in); err != nil {
		return stats, err
	}
	return stats, nil
}

// summarizeGenomeFile reads a finished genome file to recover its manifest
// entry.
func summarizeGenomeFile(filePath string) (rec genomeRecord, err error) {
	f, err := os.Open(filePath)
	if err != nil {
		return rec, err
	}
	defer closeutil.CloseWithError(&err, f)
	h := md5.New()
	stats, err := copyGzippedFASTA(io.TeeReader(f, h), func(*seqio.SeqRecord) error { return nil })
	if err != nil {
		return rec, err
	}
	return genomeRecord{MD5: hex.EncodeToString(h.Sum(nil)), NumSeqs: stats.numSeqs, TotalLength: stats.totalLength}, nil
}

// fetchExpectedMD5 returns NCBI's MD5 of fileName from the md5checksums.txt in
// folder, or "" if the folder has no checksum for it.
func (d *Downloader) fetchExpectedMD5(ctx context.Context, client *http.Client, folder *url.URL, fileName string) (sum string, err error) {
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, folder.JoinPath("md5checksums.txt").String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer closeutil.CloseWithError(&err, resp.Body)
	if resp.StatusCode == http.StatusNotFound {
		return "", nil
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s", resp.Status)
	}
	return findMD5(io.LimitReader(resp.Body, maxMD5ChecksumsBytes), fileName)
}

// findMD5 finds fileName in md5sum-style lines such as
// "4c40c861d887c361b6cb135c723de151  ./name".
func findMD5(r io.Reader, fileName string) (string, error) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		fields := strings.Fields(scanner.Text())
		if len(fields) != 2 {
			continue
		}
		if strings.TrimPrefix(fields[1], "./") == fileName && len(fields[0]) == 2*md5.Size {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", scanner.Err()
}

func (d *Downloader) datasetsReportURL() string {
	if d != nil && d.DatasetsReportURL != "" {
		return d.DatasetsReportURL
	}
	return defaultDatasetsReportURL
}

func (d *Downloader) datasetsLinksURL() string {
	if d != nil && d.DatasetsLinksURL != "" {
		return d.DatasetsLinksURL
	}
	return defaultDatasetsLinksURL
}

// batchHTTPClient is the downloader's client without an overall timeout, which
// would cut off large genomes. Stalled downloads are caught by the stall
// watchdog and lookups have their own timeout.
func (d *Downloader) batchHTTPClient() *http.Client {
	client := *d.httpClient()
	client.Timeout = 0
	return &client
}

func (d *Downloader) sleep(ctx context.Context, delay time.Duration) error {
	if d != nil && d.Sleep != nil {
		return d.Sleep(ctx, delay)
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func randomDelay(minDelay, maxDelay time.Duration) time.Duration {
	if maxDelay <= minDelay {
		return minDelay
	}
	return minDelay + time.Duration(rand.Int63n(int64(maxDelay-minDelay)+1))
}

type progressReader struct {
	io.Reader
	progress func()
}

func (r progressReader) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if n > 0 {
		r.progress()
	}
	return n, err
}

type stallWatchdog struct {
	timeout time.Duration
	timer   *time.Timer
	stalled atomic.Bool
}

func newStallWatchdog(timeout time.Duration, cancel context.CancelFunc) *stallWatchdog {
	w := &stallWatchdog{timeout: timeout}
	w.timer = time.AfterFunc(timeout, func() {
		w.stalled.Store(true)
		cancel()
	})
	return w
}

func (w *stallWatchdog) progress() { w.timer.Reset(w.timeout) }
func (w *stallWatchdog) stop()     { w.timer.Stop() }

// lockWriter makes writes to w hold mu, so that messages from different
// goroutines never interleave.
func lockWriter(w io.Writer, mu *sync.Mutex) io.Writer {
	if w == nil {
		return nil
	}
	return lockedWriter{w: w, mu: mu}
}

type lockedWriter struct {
	w  io.Writer
	mu *sync.Mutex
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func progressf(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, format+"\n", args...)
	}
}

func warnf(w io.Writer, format string, args ...any) {
	if w != nil {
		_, _ = fmt.Fprintf(w, "warning: "+format+"\n", args...)
	}
}
