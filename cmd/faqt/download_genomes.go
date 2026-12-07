package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"github.com/martinghunt/faqt/genomedl"
	"github.com/spf13/cobra"
)

var downloadGenomes = genomedl.DownloadGenomes

func newDownloadGenomesCmd() *cobra.Command {
	var (
		outputDir      string
		accessionsFile string
		opts           = genomedl.BatchOptions{
			Threads:         genomedl.DefaultBatchThreads,
			Attempts:        genomedl.DefaultBatchAttempts,
			RetryDelayMin:   genomedl.DefaultBatchRetryDelayMin,
			RetryDelayMax:   genomedl.DefaultBatchRetryDelayMax,
			StallTimeout:    genomedl.DefaultBatchStallTimeout,
			LookupBatchSize: genomedl.DefaultBatchLookupSize,
		}
		verbose bool
	)
	cmd := &cobra.Command{
		Use:   "download-genomes [ACCESSION[,ACCESSION...]]",
		Short: "Download many genome assemblies as FASTA into a directory",
		Long: `Download the genomic FASTA of many GCA_ or GCF_ assembly accessions into an
output directory, written gzipped and, by default, unwrapped. An accession
without a version, such as GCA_003003725, gets NCBI's current version.

Genomes are sharded into subdirectories by accession number, for example
OUTDIR/GCA/003/003/GCA_003003725.1.fa.gz, unless --flat is given.
OUTDIR/manifest.tsv lists each downloaded genome and its file, and
OUTDIR/failed.tsv lists any that were not downloaded. A line is written to
stderr each time another 5% of the genomes finish.

Progress is recorded as genomes finish. After an interruption or crash, rerun
the same command to continue where it stopped.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			arg := ""
			if len(args) > 0 {
				arg = args[0]
			}
			accessions, err := accessionInput{command: "download-genomes", noun: "genome accession"}.read(arg, accessionsFile, cmd.InOrStdin())
			if err != nil {
				return err
			}
			// Arguments are valid from here on; a failure is not a usage error.
			cmd.SilenceUsage = true
			if opts.APIKey == "" {
				opts.APIKey = os.Getenv("NCBI_API_KEY")
			}
			opts.OutputDir = outputDir
			opts.WarningWriter = cmd.ErrOrStderr()
			opts.StatusWriter = cmd.ErrOrStderr()
			if verbose {
				opts.ProgressWriter = cmd.ErrOrStderr()
			}

			// Stop cleanly on Ctrl-C so the manifest is written; a hard kill
			// is also safe, as a rerun resumes from the progress log.
			ctx, stop := signal.NotifyContext(cmdContext(cmd), os.Interrupt, syscall.SIGTERM)
			defer stop()
			result, err := downloadGenomes(ctx, accessions, opts)
			if len(result.Genomes) > 0 {
				fmt.Fprintf(cmd.ErrOrStderr(), "genomes: %d downloaded, %d already downloaded, %d not found, %d failed\n",
					result.Downloaded, result.AlreadyDownloaded, result.NotFound, result.Failed)
			}
			return err
		},
	}
	cmd.Flags().StringVarP(&outputDir, "output-dir", "o", "", "Output directory (required)")
	cmd.Flags().StringVar(&accessionsFile, "accessions-file", "", "File of assembly accessions, one per line; use - for stdin")
	cmd.Flags().BoolVar(&opts.Flat, "flat", false, "Write all genomes directly into the output directory instead of sharded subdirectories")
	cmd.Flags().IntVar(&opts.Wrap, "wrap", 0, "FASTA wrap width; default 0 disables wrapping")
	cmd.Flags().IntVarP(&opts.Threads, "threads", "t", opts.Threads, "Number of genomes to download at once")
	cmd.Flags().IntVar(&opts.Attempts, "attempts", opts.Attempts, "Tries for each genome and each NCBI lookup")
	cmd.Flags().DurationVar(&opts.RetryDelayMin, "retry-delay-min", opts.RetryDelayMin, "Minimum delay between failed tries")
	cmd.Flags().DurationVar(&opts.RetryDelayMax, "retry-delay-max", opts.RetryDelayMax, "Maximum delay between failed tries")
	cmd.Flags().DurationVar(&opts.StallTimeout, "download-stall-timeout", opts.StallTimeout, "Abort a genome download if no data arrives for this long")
	cmd.Flags().IntVar(&opts.LookupBatchSize, "lookup-batch-size", opts.LookupBatchSize, "Accessions per NCBI download-location lookup")
	cmd.Flags().StringVar(&opts.APIKey, "api-key", "", "NCBI API key; defaults to NCBI_API_KEY")
	cmd.Flags().BoolVarP(&verbose, "verbose", "v", false, "Report each genome to stderr")
	_ = cmd.MarkFlagRequired("output-dir")
	return cmd
}

func cmdContext(cmd *cobra.Command) context.Context {
	if ctx := cmd.Context(); ctx != nil {
		return ctx
	}
	return context.Background()
}
