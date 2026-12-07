package genomedl

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"

	"github.com/martinghunt/faqt/internal/closeutil"
)

const (
	// BatchStateDir is the directory, inside the output directory, that holds
	// the state used to resume an interrupted batch download.
	BatchStateDir = ".faqt-download-genomes"
	// BatchManifestFile is the manifest of downloaded genomes, written to the
	// output directory at the end of every batch download.
	BatchManifestFile = "manifest.tsv"
	// BatchFailedFile lists the genomes a batch download could not download.
	BatchFailedFile = "failed.tsv"

	batchConfigFile   = "config.json"
	batchProgressFile = "progress.tsv"
	batchLockFile     = "lock"
	batchTmpSuffix    = ".tmp"
	batchFASTASuffix  = ".fa.gz"
	batchStateVersion = 1
	batchLayoutShard  = "sharded"
	batchLayoutFlat   = "flat"
)

var (
	manifestHeader = []string{"accession", "resolved_accession", "file", "md5", "n_seqs", "total_length"}
	failedHeader   = []string{"accession", "status", "error"}

	assemblyAccession          = regexp.MustCompile(`^GC[AF]_[0-9]{9}(\.[0-9]+)?$`)
	versionedAssemblyAccession = regexp.MustCompile(`^(GC[AF])_([0-9]{3})([0-9]{3})([0-9]{3})\.([0-9]+)$`)
)

// cleanBatchAccession normalizes accession and checks that it is a GenBank or
// RefSeq assembly accession, with a version, such as GCA_003003725.1, or
// without one, such as GCA_003003725.
func cleanBatchAccession(accession string) (string, error) {
	acc := strings.ToUpper(strings.TrimSpace(accession))
	if assemblyAccession.MatchString(acc) {
		return acc, nil
	}
	return "", fmt.Errorf("%q is not a GCA_ or GCF_ assembly accession", accession)
}

func hasVersion(accession string) bool {
	return strings.Contains(accession, ".")
}

// splitVersion splits GCA_003003725.1 into GCA_003003725 and 1.
func splitVersion(accession string) (base string, version int, ok bool) {
	m := versionedAssemblyAccession.FindStringSubmatch(accession)
	if m == nil {
		return "", 0, false
	}
	version, err := strconv.Atoi(m[5])
	if err != nil {
		return "", 0, false
	}
	return strings.SplitN(accession, ".", 2)[0], version, true
}

// batchGenomePath returns the output path of accession, relative to the output
// directory and using forward slashes. The sharded layout splits the first six
// digits into two directory levels, so GCA_003003725.1 is written to
// GCA/003/003/GCA_003003725.1.fa.gz. Each directory then holds at most 1000
// assembly numbers, without a directory per genome.
func batchGenomePath(accession string, flat bool) string {
	name := accession + batchFASTASuffix
	if flat {
		return name
	}
	m := versionedAssemblyAccession.FindStringSubmatch(accession)
	if m == nil {
		return name
	}
	return path.Join(m[1], m[2], m[3], name)
}

type batchConfig struct {
	Version int    `json:"version"`
	Layout  string `json:"layout"`
	Wrap    int    `json:"wrap"`
}

// checkOrWriteBatchConfig records the layout settings of a new output
// directory, or checks that they match the settings it was created with, so
// that one directory never mixes layouts.
func checkOrWriteBatchConfig(stateDir string, want batchConfig) error {
	configPath := filepath.Join(stateDir, batchConfigFile)
	data, err := os.ReadFile(configPath)
	if errors.Is(err, os.ErrNotExist) {
		data, err := json.MarshalIndent(want, "", "  ")
		if err != nil {
			return err
		}
		return writeFileAtomic(configPath, append(data, '\n'))
	}
	if err != nil {
		return err
	}
	var got batchConfig
	if err := json.Unmarshal(data, &got); err != nil {
		return fmt.Errorf("read %s: %w", configPath, err)
	}
	if got.Version != want.Version {
		return fmt.Errorf("%s was written by an incompatible faqt version (state version %d, want %d)", configPath, got.Version, want.Version)
	}
	if got.Layout != want.Layout {
		return fmt.Errorf("output directory uses the %s layout, but this run asks for %s; rerun with the same layout options or use a new output directory", got.Layout, want.Layout)
	}
	if got.Wrap != want.Wrap {
		return fmt.Errorf("output directory uses FASTA wrap width %d, but this run asks for %d; rerun with the same --wrap or use a new output directory", got.Wrap, want.Wrap)
	}
	return nil
}

// genomeRecord is one downloaded genome, as written to the progress log and
// the manifest.
type genomeRecord struct {
	Accession   string // as given, possibly without a version
	Resolved    string // the versioned accession that was downloaded
	Path        string // relative to the output directory, forward slashes
	MD5         string // of the output file
	NumSeqs     int
	TotalLength int64
}

func (r genomeRecord) fields() []string {
	return []string{r.Accession, r.Resolved, r.Path, r.MD5, strconv.Itoa(r.NumSeqs), strconv.FormatInt(r.TotalLength, 10)}
}

func parseGenomeRecord(line string) (genomeRecord, bool) {
	fields := strings.Split(line, "\t")
	if len(fields) != len(manifestHeader) || fields[0] == manifestHeader[0] {
		return genomeRecord{}, false
	}
	numSeqs, err := strconv.Atoi(fields[4])
	if err != nil {
		return genomeRecord{}, false
	}
	totalLength, err := strconv.ParseInt(fields[5], 10, 64)
	if err != nil {
		return genomeRecord{}, false
	}
	if _, _, ok := splitVersion(fields[1]); !ok {
		return genomeRecord{}, false
	}
	return genomeRecord{Accession: fields[0], Resolved: fields[1], Path: fields[2], MD5: fields[3], NumSeqs: numSeqs, TotalLength: totalLength}, true
}

// progressLog is the append-only record of genomes that have been completely
// downloaded. A genome is added only after its file has been renamed to its
// final path, and each line is synced before the next genome is recorded.
type progressLog struct {
	mu   sync.Mutex
	file *os.File
}

// openProgressLog reads the genomes already recorded in the log at path and
// opens it for appending. A partly written final line, left by a crash, is
// discarded.
func openProgressLog(path string) (*progressLog, map[string]genomeRecord, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, nil, err
	}
	done := make(map[string]genomeRecord)
	var validLength int64
	reader := bufio.NewReader(f)
	for {
		line, err := reader.ReadString('\n')
		if err == io.EOF {
			break // anything left is an incomplete final line
		}
		if err != nil {
			_ = f.Close()
			return nil, nil, err
		}
		validLength += int64(len(line))
		if rec, ok := parseGenomeRecord(strings.TrimSuffix(line, "\n")); ok {
			done[rec.Accession] = rec
		}
	}
	if err := f.Truncate(validLength); err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if _, err := f.Seek(validLength, io.SeekStart); err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	log := &progressLog{file: f}
	if validLength == 0 {
		if err := log.writeLine(manifestHeader); err != nil {
			_ = f.Close()
			return nil, nil, err
		}
	}
	return log, done, nil
}

func (l *progressLog) add(rec genomeRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.writeLine(rec.fields())
}

func (l *progressLog) writeLine(fields []string) error {
	if _, err := io.WriteString(l.file, strings.Join(fields, "\t")+"\n"); err != nil {
		return err
	}
	return l.file.Sync()
}

func (l *progressLog) Close() error {
	return l.file.Close()
}

// writeManifest writes, in accession order, the genomes in done.
func writeManifest(path string, accessions []string, done map[string]genomeRecord) error {
	var buf bytes.Buffer
	writeTSVLine(&buf, manifestHeader)
	for _, acc := range accessions {
		if rec, ok := done[acc]; ok {
			writeTSVLine(&buf, rec.fields())
		}
	}
	return writeFileAtomic(path, buf.Bytes())
}

// writeFailed writes the genomes that were not downloaded, or removes the file
// when there are none, so that a stale list never outlives a successful rerun.
func writeFailed(path string, results []GenomeResult) error {
	var buf bytes.Buffer
	writeTSVLine(&buf, failedHeader)
	failed := 0
	for _, res := range results {
		if res.Status == GenomeNotFound || res.Status == GenomeFailed {
			writeTSVLine(&buf, []string{res.Accession, string(res.Status), tsvField(res.Error)})
			failed++
		}
	}
	if failed == 0 {
		err := os.Remove(path)
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	return writeFileAtomic(path, buf.Bytes())
}

func writeTSVLine(buf *bytes.Buffer, fields []string) {
	buf.WriteString(strings.Join(fields, "\t"))
	buf.WriteByte('\n')
}

func tsvField(value string) string {
	return strings.NewReplacer("\t", " ", "\r", " ", "\n", " ").Replace(value)
}

// writeFileAtomic writes data to path through a temporary file and a rename, so
// readers see either the old or the new contents.
func writeFileAtomic(path string, data []byte) (err error) {
	tmp := path + batchTmpSuffix
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = os.Remove(tmp)
		}
	}()
	if err := writeAndSync(f, data); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func writeAndSync(f *os.File, data []byte) (err error) {
	defer closeutil.CloseWithError(&err, f)
	if _, err := f.Write(data); err != nil {
		return err
	}
	return f.Sync()
}
