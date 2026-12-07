# faqt

`faqt` is a command line interface and Go library for reading, writing, and manipulating biological sequence data. It is intentionally sequence-only: every supported input format normalizes into a minimal record with no annotation model, no feature graph, and no sequence reconstruction from annotations. It is a Go reimplementation of the python [Fastaq](https://github.com/sanger-pathogens/Fastaq). This repository was developed with substantial coding assistance from [OpenAI Codex](https://openai.com/codex) and [Claude Code](https://claude.com/claude-code), which helped with implementation, refactoring, tests, documentation, and benchmarking under human direction and review.

## Install

The simplest way to install `faqt` is to download the latest prebuilt binary from the GitHub releases page:

- https://github.com/martinghunt/faqt/releases/latest

Choose the archive or binary matching your OS and CPU architecture.
Release pages also include a SHA-256 checksum file named like `faqt-v0.2.1-checksums.txt`.
Use it to verify downloaded archives before installing.

After installing, check the version with:

```bash
faqt --version
```

To update an installed release binary in place:

```bash
faqt update
faqt update --check
```

`faqt update` checks the latest GitHub release, verifies the downloaded release archive against the published SHA-256 checksum file, and replaces the installed binary when a newer release is available. Local `dev` builds are not updated unless you pass `--force`.

If you want to build locally instead:

```bash
./build.sh
```

That builds `faqt` for the current OS and architecture into `./build/faqt` or `./build/faqt.exe`.
Local builds report version `dev` unless you pass an explicit release version.

## Command Line Usage

`faqt` currently provides these command-line tasks:

- `faqt to-fasta`: convert supported input formats to FASTA
- `faqt interleave`: interleave two sequence files
- `faqt to-perfect-reads`: simulate perfect FASTQ reads from a reference
- `faqt make-random-contigs`: make random FASTA contigs
- `faqt stats`: report assembly-style sequence statistics (reimplementation of [assembly-stats](https://github.com/sanger-pathogens/assembly-stats)), or one row per sequence with `--per-sequence`
- `faqt check`: read every sequence record and report parser or decompression errors
- `faqt download`: download genome or sequence data by accession
- `faqt download-genomes`: download many genome assemblies as FASTA into a directory, resuming after interruptions
- `faqt download-reads`: download run FASTQ files from ENA or with [`sracha`](https://rnabioco.github.io/sracha-rs/)
- `faqt update`: update the installed `faqt` binary from the latest GitHub release

Use `faqt -h` or `faqt --help` for top-level help. Use `-h` or `--help` after a command name to see command-specific flags and examples, for example:

```bash
faqt to-fasta --help
faqt stats -h
```

`faqt check [files...]` prints tab-separated results: filename, `OK` or `ERROR`,
and a record count or error message. It defaults to stdin, accepts `-` explicitly,
and stops at the first error with a nonzero exit status. Empty inputs fail because
their format cannot be detected.

Use `--all-errors` to continue across files and report recoverable problems within
each file: FASTA NUL bytes (one diagnostic per contiguous run, including headers),
and FASTQ sequence/quality length mismatches. GFF3 embedded FASTA is checked the
same way; its line numbers are relative to the FASTA section. Other parser errors,
damaged record structure, and decompression failures stop the affected file;
checking continues with the next input. Both modes leave input untouched and
exit nonzero if any error is found. FASTA sequence diagnostics include the contig
name, 1-based inclusive sequence positions, byte count, and line/column range.
Sequence positions include the invalid bytes and exclude line breaks and trimmed
surrounding whitespace. Runs spanning wrapped lines are reported together;
header errors use header column ranges instead of sequence positions.

Sequence alphabet validation is **off by default**. Add `--alphabet dna`,
`--alphabet rna`, or `--alphabet protein` to enable it. Existing parser, NUL,
and decompression checks run regardless of this option. All alphabets accept
upper- and lowercase letters:

| Alphabet | Accepted symbols |
| --- | --- |
| `dna` | `ACGTRYSWKMBDHVN` |
| `rna` | `ACGURYSWKMBDHVN` |
| `protein` | `A`–`Z`, including ambiguity codes `B/J/X/Z` and residues `O/U`, plus `*` for stop |

`--allow-gaps` additionally accepts `-` and `.` and requires `--alphabet`.
Invalid-character diagnostics identify the record, 1-based inclusive sequence
positions, run length, and first invalid byte. `--all-errors` reports all invalid
runs across records. These checks examine normalized sequences returned by the
parsers, excluding headers, quality strings, and annotations. They cannot detect
characters a parser discards during normalization, such as non-letter characters
in GenBank/EMBL sequence sections. Positions include gap and invalid bytes.

```bash
faqt check assembly.fa.gz reads.fastq.gz
faqt check --all-errors assembly.fa.gz reads.fastq.gz
faqt check --alphabet dna --all-errors assembly.fa.gz
faqt check --alphabet protein proteins.fa
faqt check --alphabet dna --allow-gaps alignment.fa
cat assembly.fa | faqt check
```

Checks use faqt's sequence parsers and, when parsing can reach the end of the
input, read through compression trailers to detect corruption. They cover
sequence parsing rather than annotations or alignment correctness. Biological
alphabet checking is enabled only with `--alphabet`. Inputs are never modified.

Command-line input can be any supported sequence format:

- FASTA
- FASTQ
- GenBank
- EMBL
- GFF3 sequence from `##FASTA`
- SAM
- BAM
- Clustal
- PHYLIP
- AGC v3 archives

Compressed input files are handled automatically by content, not filename. `faqt` can read:

- uncompressed files
- gzip
- bzip2
- xz
- zstd

AGC is the exception: it requires an uncompressed, seekable local file because its index is stored at the end of the archive. AGC already compresses its sequence data internally.

For file output, compression is chosen by output filename suffix or by `--compress` when a command supports it:

- `.gz` gives gzip output
- `.bz2` gives bzip2 output
- `.xz` gives xz output
- `.zst` gives zstd output

When writing to `stdout`, output is uncompressed unless compression is explicitly requested.

For command-line I/O, `-` means standard streams:

- use `-` as the input path to read from `stdin`
- use `-` as the output path to write to `stdout`
- `to-fasta` defaults to `stdin`/`stdout` when paths are not given

Examples:

```bash
faqt to-fasta reads.fq.gz > out.fa
faqt to-fasta --input aln.aln --remove-dashes
faqt to-fasta genomes.agc -o all-genomes.fa
faqt to-fasta genomes.agc --sample sampleA -o sampleA.fa
faqt interleave reads_1.fq reads_2.fq -o reads_interleaved.fq --suffix1 /1 --suffix2 /2
faqt to-perfect-reads ref.fa --out reads.fq --coverage 50 --read-length 150
faqt to-perfect-reads ref.fa --forward-out reads_1.fq --reverse-out reads_2.fq --mean-insert 300 --insert-std 30 --coverage 50 --read-length 150
faqt make-random-contigs 10 500 -o contigs.fa --seed 1
faqt download GCF_000001405.40 -o genome.gff3
faqt download GCF_000001405.40 -o genome.gff3.gz
faqt download GCF_000001405.40 -o genome.fa --format fasta
faqt download GCF_000001405.40 -o genome.gbff --format genbank
faqt download GCA_009834985.1 -o genome.embl --format embl
faqt download U49845.1 -o genbank-sequence.fa
faqt download AAA98665.1 -o genbank-protein.fa
faqt download JABRPF000000000.1 -o wgs-contigs.fa
faqt download WP_002248791.1 -o protein.fa
faqt download WP_002248791.1 --nucleotide -o cds.fa
faqt download WP_002248791.1 --nucleotide=all --source all -o all-cds.fa
faqt download WP_002248791.1 --nucleotide --assembly GCF_000191525.1 -o cds.fa
faqt download-genomes --accessions-file assemblies.txt -o genomes
faqt download-genomes GCA_003003725.1,GCF_000005845.2 -o genomes --threads 4
faqt download-reads ERR123456 -o reads
faqt download-reads ERR123456,ERR123457 -o reads
faqt download-reads ERR123456,ERR123457 --merge --prefix sampleA -o reads
faqt download-reads --accessions-file runs.txt -o reads
faqt download-reads ERR123456 --prefix sampleA -o reads
faqt download-reads ERR123456 --prefix sampleA --ena-meta -o reads
faqt download-reads ERR123456 --method ena,sracha --sracha-bin /path/to/sracha -o reads
faqt download-reads ERR123456 --download-stall-timeout 10m -o reads
cat reads.gb | faqt to-fasta
faqt to-fasta -i - -o out.fa < reads.embl
faqt stats assembly.fa
faqt stats -t assembly.fa
faqt stats genomes.agc
faqt stats --combine-inputs assembly1.fa assembly2.fa genomes.agc
faqt stats --per-sequence assembly.fa
faqt stats -p -u reads.fastq.gz
```

### Statistics Output

`faqt stats` reports one result per input, and one per AGC sample, covering total length, sequence count, mean length, longest and shortest sequence, N count, gap count, GC content and the N50 to N90 values. Gaps are runs of one or more consecutive Ns, so `NNAANN` counts four Ns in two gaps.

GC is a percentage of A+C+G+T, leaving Ns, gaps and ambiguity codes out of the denominator, which is the convention [seqkit](https://bioinf.shenwei.me/seqkit/) `fx2tab --gc` uses. A draft assembly padded with Ns therefore reports the GC of the sequence that was actually called, and a sequence of nothing but Ns reports `0.00`. Case is ignored, so soft-masked sequence counts, and U counts as T.

`--per-sequence` (`-p`) reports one tab-delimited row per sequence instead, with the columns `file`, `name`, `length`, `N_count`, `Gaps` and `GC`:

```
file	name	length	N_count	Gaps	GC
assembly.fa	contig1	45210	120	2	41.83
assembly.fa	contig2	8801	0	0	39.12
```

The `file` column is the input path, or `path:sample` for an AGC sample, so sequences sharing a name across inputs stay distinguishable. Rows stream as they are read, nothing is held in memory, and `-l` filters short sequences as it does for the aggregate report. The header is dropped by `-u`; `-s` and `--combine-inputs` are rejected, because both describe a whole input rather than one sequence.

### Download Behavior

`faqt download` routes accessions by type:

- `GCA_` and `GCF_` accessions use genome download.
- Other accessions use sequence FASTA download.

Genome downloads:

- Supported formats are `auto`, `fasta`, `gff3`, `genbank`, and `embl`.
- `gb`, `gbk`, and `gbff` are accepted as aliases for `genbank`.
- `auto` is the default and writes an available annotation file before falling back to FASTA.
- EMBL genome downloads are fetched from ENA.
- FASTA output uses `--wrap`; the default `0` writes unwrapped sequence lines.
- Compression suffixes are handled separately from biological format suffixes: `.gz`, `.bz2`, `.xz`, and `.zst` choose output compression.
- If downloaded content conflicts with a recognized biological suffix such as `.fa`, `.gff3`, `.gbff`, or `.embl`, the command writes the requested path and prints a non-fatal warning.

Sequence accession downloads:

- Output is FASTA only.
- `--db` accepts `auto`, `protein`, `nuccore`, `nucleotide`, or `sequences`.
- `--db auto` routes common protein accessions such as `WP_002248791.1` and INSDC protein accessions such as `AAA98665.1` to NCBI Protein.
- `--db auto` routes INSDC nucleotide accessions such as `U49845.1` and `AF086833.2` to NCBI Nucleotide.
- WGS/TSA/TLS master accessions such as `JABRPF000000000.1` are expanded to component contig/scaffold records and written as multi-record FASTA.
- `--nucleotide` downloads the first RefSeq CDS nucleotide sequence linked from a protein accession.
- `--nucleotide=all` writes all matching CDS records.
- `--source` accepts `refseq`, `insdc`, or `all` and defaults to `refseq`.
- `--assembly` filters nucleotide CDS rows to one assembly accession.
- Set `NCBI_API_KEY` and `NCBI_EMAIL`, or pass `--api-key` and `--email`, when you want those values sent with sequence requests.

Batch genome downloads:

- `download-genomes` accepts one `GCA_` or `GCF_` assembly accession, a comma-separated list, or `--accessions-file` with one accession per line (`-` reads stdin). Duplicates are ignored.
- An accession without a version, such as `GCA_003003725`, is resolved to NCBI's current version, such as `GCA_003003725.1`, when it is first downloaded. The file is named after that version. The version then stays fixed for that output directory: a rerun keeps it even if NCBI has since released a newer one, while a new output directory gets the newest. Accessions that resolve to the same version, such as `GCA_003003725` and `GCA_003003725.1`, share one download.
- Download locations are looked up from the NCBI Datasets API in batches of `--lookup-batch-size` (default `100`) while earlier genomes download. Each genome's `*_genomic.fna.gz` is then fetched from the NCBI genomes FTP site over HTTPS.
- Each genome is checked as it arrives against NCBI's `md5checksums.txt`, which covers NCBI's original file, and against the gzip checksum. It is rewritten as gzipped FASTA with no line wrapping, which compresses noticeably better than NCBI's 80-column lines. `--wrap` sets a line width instead. Sequence names and descriptions are unchanged.
- Output is sharded by accession number: `GCA_003003725.1` is written to `OUTDIR/GCA/003/003/GCA_003003725.1.fa.gz`. Each directory holds at most 1000 assembly numbers, so directories stay small without a directory per genome. `--flat` writes every genome directly into `OUTDIR`.
- `OUTDIR/manifest.tsv` lists every downloaded genome from this run's accessions, in input order, with the columns `accession` (as given), `resolved_accession` (the version downloaded), `file` (relative to `OUTDIR`), `md5` (of the written file), `n_seqs` and `total_length`. `OUTDIR/failed.tsv` lists accessions that were `not-found` or `failed`, with the error, and is removed once a rerun downloads them all. The command exits non-zero when any genome was not downloaded.
- Downloads are resumable. A genome's file appears at its final path only once it is complete and verified, and is then recorded in `OUTDIR/.faqt-download-genomes/progress.tsv`. After an interruption, a crash or failures, rerun the same command: recorded genomes are skipped without contacting NCBI, and the rest, including earlier failures, are tried again. A rerun with different accessions downloads only the new ones.
- An output directory keeps the layout options it was created with; a rerun with a different `--flat` or `--wrap` is refused. A lock file stops two runs writing to the same directory at once.
- Genomes download one at a time by default; `--threads` downloads several at once. Each genome and lookup is tried `--attempts` times (default `3`), waiting between `--retry-delay-min` and `--retry-delay-max`, and a genome download is abandoned if no data arrives for `--download-stall-timeout` (default `5m`).
- Set `NCBI_API_KEY` or pass `--api-key` to send an NCBI API key with lookups, which raises NCBI's request-rate limit. `-v` reports each genome as it finishes. Whether or not `-v` is given, a timestamped line is written to stderr each time another 5% of the genomes finish, with counts of genomes downloaded, already downloaded, not found and failed.

Read downloads:

- `download-reads` accepts one ENA/SRA run accession, a comma-separated list, or `--accessions-file` with one run accession per line.
- Files are written directly under `--output-dir`.
- Without `--prefix`, ENA filenames are used, usually `RUN_ACCESSION_1.fastq.gz` and `RUN_ACCESSION_2.fastq.gz` for paired reads or one ENA FASTQ filename for single-end reads.
- With `--prefix sampleA` and one run accession, paired reads become `sampleA_1.fastq.gz` and `sampleA_2.fastq.gz`; single-end reads become `sampleA.fastq.gz`.
- With `--prefix sampleA` and multiple run accessions, each run uses `sampleA_RUN_ACCESSION` as its effective prefix.
- Pass `--merge` with multiple run accessions to concatenate each read direction into one output. With `--prefix sampleA`, paired reads become `sampleA_1.fastq.gz` and `sampleA_2.fastq.gz`, and single-end reads become `sampleA.fastq.gz`. Without `--prefix`, the merged outputs use the `merged` prefix. Per-run FASTQs are removed after a successful merge; pass `--keep-originals` to retain them.
- The default `--method ena` queries ENA for FASTQ URLs, MD5 sums, and byte counts, downloads the gzipped FASTQs directly, checks MD5 sums, and validates gzip content.
- Direct ENA downloads have no fixed whole-file timeout; `--download-stall-timeout` aborts only when no bytes arrive for the configured duration, defaulting to `5m`.
- `--method ena,sracha` tries direct ENA first and falls back to [`sracha`](https://rnabioco.github.io/sracha-rs/); `--method sracha` forces `sracha`.
- Failed attempts wait a random delay between `--retry-delay-min` and `--retry-delay-max`, defaulting to `5s` and `20s`.
- `sracha` is found on `PATH` unless `--sracha-bin` is supplied.
- `--sracha-threads` and `--sracha-connections` control the `-t` and `--connections` arguments, defaulting to `1` and `1`.
- For `sracha`, `faqt` chooses the split mode from the ENA FASTQ manifest so paired, single-end, and paired-with-unpaired output names stay compatible with ENA metadata.
- ENA metadata JSON is not written by default; pass `--ena-meta` to write it as a JSON list in `RUN_ACCESSION_ena_meta.json` in no-prefix mode or `sampleA_ena_meta.json` with `--prefix sampleA`. With `--merge`, metadata from every run is written in input order to `merged_ena_meta.json`, or `PREFIX_ena_meta.json` when `--prefix` is set. Pass `--ena-meta-single-object` to use a top-level JSON object for non-merged, single-run metadata files; this option is ignored with `--merge`.
- Pass `--verbose` to report progress to stderr, including rate-limited direct ENA byte progress every 30 seconds and once at completion.

## Public API

Use `faqt` as a Go library by importing the package that matches the level of control you need. Most applications should start with `seqio`, which provides the public sequence record type, streaming readers and writers, compression-aware path helpers, and format detection.

```go
import "github.com/martinghunt/faqt/seqio"
```

The core record is intentionally minimal:

```go
type SeqRecord struct {
    Name        string
    Description string
    Seq         []byte
    Qual        []byte // nil unless FASTQ
}
```

All supported inputs normalize to this record. `Qual` is `nil` unless the source has FASTQ-style qualities. Apart from the write-only `insdc` package below, the library does not expose annotation models, feature graphs, or metadata maps.

### Reading Records

`seqio.OpenPath` opens a path, detects compression from magic bytes, detects the biological format from content, and returns a streaming reader. Use `"-"` to read from standard input.

An input holding no data has no format to detect, so `seqio.OpenPath` fails with `seqio.ErrEmptyInput`. Use `seqio.OpenPathAllowEmpty` where no records is a valid answer; it returns a reader over no records instead.

```go
package main

import (
	"fmt"
	"io"
	"log"

	"github.com/martinghunt/faqt/seqio"
)

func main() {
	reader, err := seqio.OpenPath("reads.fq.gz")
	if err != nil {
		log.Fatal(err)
	}
	if closer, ok := reader.(io.Closer); ok {
		defer closer.Close()
	}

	for {
		rec, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Fatal(err)
		}
		fmt.Printf("%s\t%d\n", rec.Name, len(rec.Seq))
	}
}
```

Use `seqio.OpenReader` when you already have an `io.Reader`.

For small inputs where an in-memory representation is useful, `seqio.ReadAllPath` returns records in file order and `seqio.ReadAllByNamePath` returns records keyed by name:

```go
records, err := seqio.ReadAllByNamePath("refs.fa.gz")
if err != nil {
	log.Fatal(err)
}
fmt.Println(len(records["ref1"].Seq))
```

Supported input formats are FASTA, FASTQ, Clustal, PHYLIP, SAM, BAM, GenBank, EMBL, and GFF3 sequence from the `##FASTA` section. For SAM and BAM, alignment data are ignored except for the reverse-strand flag, which causes sequence and quality to be reversed back to original read orientation. GFF3 inputs without a `##FASTA` section return an error.

### Reading AGC Archives

AGC archives contain multiple named genome samples and require random access. Open a local archive, select one sample, and read its contigs as normal `SeqRecord` values:

```go
archive, err := agc.OpenPath("genomes.agc")
if err != nil {
	log.Fatal(err)
}
defer archive.Close()

reader, err := archive.OpenSample("sample1")
if err != nil {
	log.Fatal(err)
}
for {
	record, err := reader.Read()
	if err == io.EOF {
		break
	}
	if err != nil {
		log.Fatal(err)
	}
	fmt.Printf("%s\t%d\n", record.Name, len(record.Seq))
}
```

Use `Archive.Samples` to list names in archive order, `Archive.IterateSamples` to process every genome with explicit sample boundaries, or `Archive.OpenAll` for one flat record stream. `OpenSample` preserves original contig names. `OpenAll` prepends `sample.` to each contig name and keeps all contigs from one sample adjacent. `agc.OpenReaderAt` supports other random-access backends when their exact size is known.

AGC input is detected from archive contents rather than its filename. `seqio.OpenPath` automatically uses the flat all-samples view, so record-oriented operations work without special handling. AGC cannot be read from stdin or an ordinary `io.Reader`, and externally compressed AGC files are not supported; AGC already provides internal compression.

### Writing Records

`seqio.CreatePath` creates a streaming writer for FASTA or FASTQ. Compression is selected from the output suffix by default, or explicitly with `seqio.WithCompression`. Use `"-"` to write to standard output; standard output is uncompressed unless compression is explicitly requested.

```go
writer, err := seqio.CreatePath("out.fa.gz", seqio.FASTA, seqio.WithWrap(60))
if err != nil {
	log.Fatal(err)
}
defer writer.Close()

err = writer.Write(&seqio.SeqRecord{
	Name: "read1",
	Seq:  []byte("ACGT"),
})
if err != nil {
	log.Fatal(err)
}
```

For common cases, the format-specific helpers make the output format explicit:

```go
writer, err := seqio.CreateFASTAPath("out.fa.gz", seqio.WithWrap(60))
if err != nil {
	log.Fatal(err)
}
defer writer.Close()
```

Available writer formats are `seqio.FASTA` and `seqio.FASTQ`. FASTA writers support `seqio.WithWrap(width)`. Output compression can be forced with `seqio.WithCompression(seqio.CompressGzip)`, `seqio.CompressBzip2`, `seqio.CompressXZ`, `seqio.CompressZstd`, or disabled with `seqio.CompressNone`.

### Transforming Streams

Use `seqio.Process` when you already have a reader and writer, or `seqio.TransformPath` for path-based streaming transforms.

```go
err := seqio.TransformPath(
	"reads.fa",
	"reads.rc.fa",
	seqio.FASTA,
	func(rec *seqio.SeqRecord) (*seqio.SeqRecord, error) {
		out := *rec
		out.Seq = seq.ReverseComplement(rec.Seq)
		return &out, nil
	},
	seqio.WithWrap(60),
)
if err != nil {
	log.Fatal(err)
}
```

For straight conversion to FASTA:

```go
err := seqio.ToFASTAPath("reads.fq.gz", "reads.fa", seqio.WithWrap(60))
if err != nil {
	log.Fatal(err)
}
```

Returning `nil` from a transform skips that record.

### Interleaving Streams

Use `seqio.Interleave` when you already have readers and a writer. It writes alternating records from the first and second inputs, and returns an error if either input has an unmatched record.

```go
err := seqio.Interleave(
	reader1,
	reader2,
	writer,
	seqio.InterleaveOptions{Suffix1: "/1", Suffix2: "/2"},
)
if err != nil {
	log.Fatal(err)
}
```

For path-based use, `seqio.InterleavePath` detects input formats and compression from contents, infers FASTA or FASTQ output from the first pair, and applies normal output compression options.

### Lower-Level Format Packages

The format packages expose direct readers and writers where available:

- `fasta` and `fastq`: format-specific readers and writers
- `clustal`, `phylip`, `sam`, `bam`, `genbank`, `embl`, `gff3`: format-specific readers
- `agc`: random-access archive and per-sample sequence readers

Use these when the input format is already known and you do not need `seqio` format or compression detection.

### Writing Annotated GenBank and EMBL

The `insdc` package writes annotated records, with features, as GenBank or EMBL. It is write-only: faqt's GenBank and EMBL readers stay sequence-only. Output matches Biopython's `SeqIO.write(record, handle, "genbank")` and `"embl"` byte for byte, so `insdc.Record` mirrors the parts of Biopython's `SeqRecord` those writers read. It embeds the usual `seqio.SeqRecord` for the name, description and sequence, and adds the record ID and the annotation.

```go
record := &insdc.Record{
	SeqRecord:   seqio.SeqRecord{Name: "contig_1", Description: "an example", Seq: []byte("ATGAAATAA")},
	ID:          "contig_1",
	Annotations: insdc.Annotations{MoleculeType: "DNA", Topology: "linear", DataFileDivision: "BCT"},
	Features: []insdc.Feature{{
		Type:     "CDS",
		Location: insdc.Span(0, 9, 1), // 0-based start, exclusive end, strand
		Qualifiers: []insdc.Qualifier{
			{Key: "locus_tag", Values: []insdc.Value{insdc.Text("EX_00001")}},
			{Key: "transl_table", Values: []insdc.Value{insdc.Int("11")}},
			{Key: "pseudo", Values: []insdc.Value{insdc.Flag()}},
		},
	}},
}
if err := insdc.WriteGenBank(os.Stdout, record); err != nil {
	log.Fatal(err)
}
```

Use `insdc.NewGenBankWriter` and `insdc.NewEMBLWriter` to write records one at a time. Output was checked against Biopython 1.88; Biopython 1.79 to 1.88 write the same files, and 1.78 differs only in not writing the GenBank `DBSOURCE` line.

### Sequence Utilities

The `seq` package provides byte-slice sequence helpers:

- `seq.ReverseComplement`
- `seq.Subseq`
- `seq.FindGaps`
- `seq.CountComposition`
- `seq.NormalizeDNA`
- `seq.TranslateCodon`
- `seq.Translate`

The `orf` package provides ORF finding:

- `orf.FindORFs`

### Statistics and Generated Data

The `stats` package computes assembly-style sequence statistics from any supported input format:

```go
s, err := stats.FromPath("assembly.fa.gz", 0)
if err != nil {
	log.Fatal(err)
}
fmt.Print(s.String(stats.FormatHuman))
```

Use `stats.RenderMany` to render multiple `stats.Stats` values in a shared output format. The available formats are `stats.FormatHuman`, `stats.FormatTab`, `stats.FormatTabNoHeader`, and `stats.FormatGreppy`.

`stats.PerSequence` streams one `stats.SeqStats` per sequence instead of aggregating, and `stats.WritePerSequence` renders those rows as a tab-delimited table:

```go
err := stats.PerSequence([]string{"assembly.fa"}, 1, func(s stats.SeqStats) error {
	fmt.Printf("%s has GC %.2f\n", s.Name, s.GCPercent)
	return nil
})
if err != nil {
	log.Fatal(err)
}
```

GC percentages come from `seq.CountComposition`, which counts A, C, G, T, Ns and runs of Ns in one pass; `Composition.GCPercent` divides G+C by A+C+G+T.

An empty input, or one with no sequences at or above the minimum length, gives a result of all zeroes rather than an error.

`stats.FromPaths` returns one result per ordinary input and one result per AGC sample by default. Set its combine argument to `true`, or pass `faqt stats --combine-inputs`, to treat every record across all inputs and AGC samples as one combined dataset.

Random FASTA contigs can be generated through the `randomcontigs` package:

```go
seed := int64(1)
err := randomcontigs.GenerateToPath("contigs.fa", randomcontigs.Options{
	Contigs:     10,
	Length:      500,
	Seed:        &seed,
	FirstNumber: 1,
})
if err != nil {
	log.Fatal(err)
}
```

Perfect FASTQ reads can be simulated from a streaming reference reader with the `perfectreads` package:

```go
reader, err := seqio.OpenPath("ref.fa")
if err != nil {
	log.Fatal(err)
}
if closer, ok := reader.(io.Closer); ok {
	defer closer.Close()
}
writer, err := seqio.CreateFASTQPath("reads.fq.gz")
if err != nil {
	log.Fatal(err)
}
defer writer.Close()

report, err := perfectreads.GenerateSingle(reader, writer, perfectreads.Options{
	Coverage:   50,
	ReadLength: 150,
	Seed:       1,
})
if err != nil {
	log.Fatal(err)
}
_ = report
```

The `genomedl` package exposes `genomedl.DownloadGenome(accession, outPath)` for downloading one genome accession. Use `genomedl.DownloadGenomeContext(ctx, accession, outPath, options)` when callers need cancellation or request deadlines. By default it writes an available annotation file (GFF3 with embedded FASTA, GenBank/GBFF, or EMBL), and falls back to FASTA when no annotation file is available. Use `genomedl.DownloadGenomeFASTA(accession, outPath, options)` when downstream code expects sequence-only FASTA output. Use `genomedl.DownloadGenomeWithOptions` with `GenomeFormatGFF3`, `GenomeFormatGenBank`, or `GenomeFormatEMBL` to request annotation formats. Set `DownloadOptions.Wrap` to control FASTA wrapping; the zero value disables wrapping.

The `seqdl` package exposes `seqdl.DownloadAccession(accession, outPath, options)` and `seqdl.DownloadAccessions(accessions, outPath, options)` for downloading accession FASTA from NCBI EFetch. Downloaded content is streamed through `seqio` and written as FASTA.

The `readdl` package exposes `readdl.DownloadReads(ctx, runAccession, options)` for downloading gzipped run FASTQ files. It uses `ichsm` for ENA read metadata lookup and supports direct ENA downloads with MD5 validation or [`sracha`](https://rnabioco.github.io/sracha-rs/) downloads with gzip validation. Set `DownloadOptions.WriteMetadata` to write ENA metadata as a JSON list, or additionally set `DownloadOptions.MetadataSingleObject` for the legacy single-object shape. `MergeResults` combines metadata lists when its input results include metadata. Set `DownloadOptions.DownloadStallTimeout` to tune the direct ENA idle timeout. Set `DownloadOptions.DownloadProgressInterval` to tune verbose direct ENA progress cadence.

### Assembly comparison and minimizers

The `align` package compares assembled genomes in pure Go, preserving repeat
placements and producing symmetric results when the two inputs are exchanged.
Prepare reusable genomes with `align.Prepare` or `align.ReadGenome`, then call
`align.Compare(ctx, a, b, align.DefaultOptions())`. Results include contig-local
coordinates, strand, identity, and run-length encoded alignment operations.

See [the assembly comparison guide](align/README.md) for the API, symmetry
contract, sensitivity limits, scoring, and resource handling. The previous
`mapper` and `mapping` packages and old `align` API have been removed. This is a
breaking library change. The independent `minimizer` package remains available
for sketching and indexing sequences.

### Output Layers

There are three output layers:

1. `SeqRecord.String()` for convenience and debugging.
2. `SeqRecord.WriteTo(io.Writer)` for efficient low-level output.
3. `seqio.Writer` for configurable output with format, wrapping, and compression control.

Prefer `seqio.Writer` for normal library use. `String()` emits FASTQ if `Qual != nil`, otherwise FASTA, and does not wrap sequence lines.

### Supported Formats and Compression

Input format detection is content-based after decompression. Compression detection uses magic bytes, not filenames. Supported input compression:

- uncompressed
- gzip
- bzip2
- xz
- zstd

AGC v3 archives are content-detected separately and require an uncompressed seekable path or an `io.ReaderAt` with a known size.

Output compression is selected by path suffix or `seqio.WithCompression`:

- `.gz` for gzip
- `.bz2` for bzip2
- `.xz` for xz
- `.zst` for zstd

## Development and Building

Run the test suite before considering changes complete:

```bash
go test ./...
```

For a normal local build, run:

```bash
./build.sh
```

For a cross-platform release build:

```bash
./build.sh --release --version v1.2.3
```

That produces binaries for:

- `darwin/amd64`
- `darwin/arm64`
- `linux/amd64`
- `linux/arm64`
- `windows/amd64`
- `windows/arm64`

Release artifact names include the version, for example:

- `faqt-v1.2.3-darwin-arm64.tar.gz`
- `faqt-v1.2.3-linux-amd64.tar.gz`
- `faqt-v1.2.3-windows-amd64.exe.zip`
- `faqt-v1.2.3-checksums.txt`

You can also build a specific target without using release mode:

```bash
./build.sh --os linux --arch arm64
```

The test suite covers multi-record parsing, compression-aware I/O, GFF3 error handling, stdin/stdout behavior, sequence utilities, random contig generation, ORF detection, and CLI conversion.
