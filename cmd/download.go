// Package cmd provides command-line interface commands for the hapiq tool.
package cmd

import (
	"context"
	"crypto/md5" // #nosec G501 -- used for checksum verification only
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/btraven00/hapiq/pkg/downloaders"
	"github.com/btraven00/hapiq/pkg/downloaders/biostudies"
	"github.com/btraven00/hapiq/pkg/downloaders/cellxgene"
	"github.com/btraven00/hapiq/pkg/downloaders/common"
	"github.com/btraven00/hapiq/pkg/downloaders/ensembl"
	"github.com/btraven00/hapiq/pkg/downloaders/experimenthub"
	"github.com/btraven00/hapiq/pkg/downloaders/figshare"
	"github.com/btraven00/hapiq/pkg/downloaders/geo"
	"github.com/btraven00/hapiq/pkg/downloaders/hca"
	"github.com/btraven00/hapiq/pkg/downloaders/huggingface"
	"github.com/btraven00/hapiq/pkg/downloaders/scanpy"
	"github.com/btraven00/hapiq/pkg/downloaders/scperturb"
	"github.com/btraven00/hapiq/pkg/downloaders/sra"
	"github.com/btraven00/hapiq/pkg/downloaders/tenx"
	urldownloader "github.com/btraven00/hapiq/pkg/downloaders/url"
	"github.com/btraven00/hapiq/pkg/downloaders/vcp"
	"github.com/btraven00/hapiq/pkg/downloaders/zenodo"
)

// No need for local constants, using shared ones from constants.go

var (
	outputDir            string
	excludeRaw           bool
	excludeSupplementary bool
	maxConcurrent        int
	resumeDownload       bool
	skipExisting         bool
	nonInteractive       bool
	downloadTimeout      int
	downloadConnections  int
	customFilters        map[string]string
	includeExts          string
	excludeExts          string
	maxFileSizeStr       string
	filenameGlob         string
	subset               string
	organism             string
	dryRun               bool
	limitFiles           int
	includeSRA           bool
	expectedHash         string
	forceOverwrite       bool
	directoryMode        bool
)

// downloadCmd represents the download command.
var downloadCmd = &cobra.Command{
	Use:   "download (<source> <id> | <url>)",
	Short: "Download datasets from scientific data repositories",
	Long: `Download datasets from various scientific data repositories with comprehensive
metadata tracking and provenance information.

With a single argument, the source and ID are read from a repository URL
(BioStudies/ArrayExpress, GEO, SRA/ENA, Zenodo, Figshare, Hugging Face,
CELLxGENE); any other http(s) or ftp URL is fetched with the url source.

Supported sources:
  geo         - NCBI Gene Expression Omnibus (GSE, GSM, GPL, GDS)
  sra         - Raw FASTQ via ENA HTTPS mirror (PRJNA, SRR, ERR, DRR, SRX)
  figshare    - Figshare articles, collections, and projects
  zenodo      - Zenodo research data repository (DOIs, record IDs)
  ensembl     - Ensembl Genomes databases (bacteria, fungi, metazoa, plants, protists)
  vcp         - CZI Virtual Cell Platform (24-char hex IDs)
  scperturb   - scPerturb compendium (AuthorYear or AuthorYear_SubsetID)
  experimenthub - Bioconductor ExperimentHub (EH<digits>)
  biostudies  - EBI BioStudies (S-<COLL><digits>, E-<TYPE>-<digits>)
  hca         - Human Cell Atlas Data Portal (project UUID)
  cellxgene   - CZ CELLxGENE Discover (collection or dataset UUID, or Discover URL)
  scanpy      - Curated scanpy.datasets entries (e.g. pbmc3k, paul15, visium_sge/<sample_id>, ebi_expression_atlas/<accession>)
  10x         - 10x Genomics example datasets (page slug, e.g. 10k-hgmm-5p-gemx)
  hf          - Hugging Face Hub datasets (<owner>/<name>[@<revision>])
  url         - Direct HTTP/HTTPS download (URL is the ID)

Examples:
  hapiq download geo GSE123456 --out ./datasets
  hapiq download geo GSE123456 --out ./data --parallel 4
  hapiq download figshare 12345678 --out ./datasets
  hapiq download figshare 12345678 --out ./data --exclude-raw --exclude-supplementary --quiet
  hapiq download ensembl bacteria:47:pep --out ./datasets
  hapiq download ensembl fungi:47:gff3:saccharomyces_cerevisiae --out ./data
  hapiq download zenodo 10.5281/zenodo.123456 --out ./data --quiet
  hapiq download biostudies S-BSST1502 --out ./data
  hapiq download biostudies E-MTAB-8077 --out ./data --include-ext .mtx,.h5,.h5ad
  hapiq download cellxgene 0d281971-11ea-4f85-9c0f-a3a4a7b4f888 --out ./data
  hapiq download hca cc95ff89-2e68-4a08-a234-480eca21ce79 --out ./data --include-ext .h5,.h5ad
  hapiq download url https://example.com/data.h5ad --out ./data
  hapiq download scanpy pbmc3k --out ./data
  hapiq download scanpy visium_sge/V1_Human_Heart --out ./data
  hapiq download https://www.ebi.ac.uk/biostudies/arrayexpress/studies/E-MTAB-14004 --out ./data`,
	Args: cobra.RangeArgs(1, 2),
	RunE: runDownload,
}

// resolveDownloadArgs turns "<source> <id>" or a single "<url>" into a source
// and ID. A single URL is mapped by downloaders.FromURL.
func resolveDownloadArgs(args []string) (sourceType, id string, err error) {
	if len(args) == 2 {
		return args[0], args[1], nil
	}
	if directoryMode { // --directory only applies to the url source
		return "url", args[0], nil
	}
	sourceType, id, ok := downloaders.FromURL(args[0])
	if !ok {
		return "", "", fmt.Errorf("a single argument must be an http(s) or ftp URL, got %q; "+
			"use the two-argument form: hapiq download <source> <id>", args[0])
	}
	return sourceType, id, nil
}

func runDownload(_ *cobra.Command, args []string) error {
	// --timeout is a per-request stall limit (see common.SetIdleTimeout), not a
	// deadline for the run: a multi-GB download may legitimately take hours.
	ctx, err := withConnections(context.Background())
	if err != nil {
		return err
	}
	sourceType, id, err := resolveDownloadArgs(args)
	if err != nil {
		return err
	}
	if len(args) == 1 && !quiet {
		_, _ = fmt.Fprintf(os.Stderr, "Detected source: %s (%s)\n", sourceType, id)
	}

	if err := validateAndPrepareDownload(); err != nil {
		return err
	}

	// --directory declares the intent, so the URL is canonicalised to the
	// trailing-slash form the url downloader recognises. Doing it once here
	// means validation, metadata and download all agree on what this ID is,
	// instead of each re-deriving it (and disagreeing when the slash is
	// missing).
	if directoryMode {
		if sourceType != "url" {
			return fmt.Errorf("--directory applies to the url source, not %q", sourceType)
		}
		if !strings.HasSuffix(id, "/") {
			id += "/"
		}
	}

	ctx, closeCache := attachCache(ctx, quiet)
	defer closeCache()

	printDownloadInfo(sourceType, id)

	validationResult, err := validateSourceAndID(ctx, sourceType, id)
	if err != nil {
		return err
	}

	metadata, err := getAndDisplayMetadata(ctx, sourceType, validationResult.ID)
	if err != nil {
		return err
	}

	downloadRequest := createDownloadRequest(validationResult, metadata)

	result, err := performDownload(ctx, sourceType, downloadRequest)
	if err != nil {
		return err
	}

	if expectedHash != "" {
		if err := verifyExpectedHash(result, outputDir, expectedHash); err != nil {
			return err
		}
	}

	displayResults(result)

	if output == outputFormatJSON {
		if err := outputJSON(result); err != nil {
			return err
		}
	}

	if !result.Success {
		return fmt.Errorf("download completed with errors")
	}

	if dryRun {
		_, _ = fmt.Fprintf(os.Stderr, "\n✅ Dry-run complete. Use without --dry-run to download.\n")
		return nil
	}

	if len(result.Files) == 0 {
		_, _ = fmt.Fprintf(os.Stderr, "\n⚠️  No files were downloaded.\n")
		return fmt.Errorf("no files downloaded")
	}

	if countCacheHits(result) < downloadedFiles(result) {
		_, _ = fmt.Fprintf(os.Stderr, "\n🎉 Download completed successfully!\n")
	}
	return nil
}

func validateAndPrepareDownload() error {
	if outputDir == "" {
		return fmt.Errorf("output directory must be specified with --out flag")
	}

	// A dry-run writes nothing, so it must not need a writable --out either.
	if !dryRun {
		if err := os.MkdirAll(outputDir, defaultDirPermissions); err != nil {
			return fmt.Errorf("failed to create output directory: %w", err)
		}
	}

	return initializeDownloaders()
}

func printDownloadInfo(sourceType, id string) {
	if quiet {
		return
	}

	_, _ = fmt.Fprintf(os.Stderr, "Downloading from %s: %s\n", sourceType, id)
	_, _ = fmt.Fprintf(os.Stderr, "Output directory: %s\n", outputDir)
	_, _ = fmt.Fprintf(os.Stderr, "Include raw data: %t\n", !excludeRaw)
	_, _ = fmt.Fprintf(os.Stderr, "Exclude supplementary: %t\n", excludeSupplementary)
	_, _ = fmt.Fprintf(os.Stderr, "Max concurrent: %d\n", maxConcurrent)
	_, _ = fmt.Fprintf(os.Stderr, "Non-interactive: %t\n", nonInteractive)
	_, _ = fmt.Fprintf(os.Stderr, "Timeout: %ds\n", downloadTimeout)
}

func validateSourceAndID(ctx context.Context, sourceType, id string) (*downloaders.ValidationResult, error) {
	validationResult, err := downloaders.Validate(ctx, sourceType, id)
	if err != nil {
		return nil, fmt.Errorf("failed to validate %s ID '%s': %w", sourceType, id, err)
	}

	if !validationResult.Valid {
		_, _ = fmt.Fprintf(os.Stderr, "❌ Validation failed for %s ID '%s':\n", sourceType, id)
		for _, errMsg := range validationResult.Errors {
			_, _ = fmt.Fprintf(os.Stderr, "   Error: %s\n", errMsg)
		}

		return nil, fmt.Errorf("invalid %s ID: %s", sourceType, id)
	}

	if len(validationResult.Warnings) > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "⚠️  Validation warnings for %s ID '%s':\n", sourceType, id)
		for _, warning := range validationResult.Warnings {
			_, _ = fmt.Fprintf(os.Stderr, "   Warning: %s\n", warning)
		}
	}

	if !quiet {
		_, _ = fmt.Fprintf(os.Stderr, "✅ ID validation successful\n")
	}

	return validationResult, nil
}

func getAndDisplayMetadata(ctx context.Context, sourceType, id string) (*downloaders.Metadata, error) {
	if !quiet {
		_, _ = fmt.Fprintf(os.Stderr, "🔍 Retrieving metadata...\n")
	}

	metadata, err := downloaders.GetMetadata(ctx, sourceType, id)
	if err != nil {
		return nil, fmt.Errorf("failed to get metadata for %s ID '%s': %w", sourceType, id, err)
	}

	displayMetadataSummary(metadata)

	return metadata, nil
}

func displayMetadataSummary(metadata *downloaders.Metadata) {
	_, _ = fmt.Fprintf(os.Stderr, "\n📊 Dataset Information:\n")
	_, _ = fmt.Fprintf(os.Stderr, "   Source: %s\n", metadata.Source)
	_, _ = fmt.Fprintf(os.Stderr, "   ID: %s\n", metadata.ID)
	_, _ = fmt.Fprintf(os.Stderr, "   Title: %s\n", metadata.Title)

	if metadata.Description != "" {
		_, _ = fmt.Fprintf(os.Stderr, "   Description: %s\n", truncateString(metadata.Description, maxDescriptionLength))
	}

	if len(metadata.Authors) > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "   Authors: %s\n", metadata.Authors[0])
		if len(metadata.Authors) > 1 {
			_, _ = fmt.Fprintf(os.Stderr, "            (+%d more)\n", len(metadata.Authors)-1)
		}
	}

	_, _ = fmt.Fprintf(os.Stderr, "   Files: %d\n", metadata.FileCount)
	_, _ = fmt.Fprintf(os.Stderr, "   Total size: %s\n", common.FormatBytes(metadata.TotalSize))

	if metadata.DOI != "" {
		_, _ = fmt.Fprintf(os.Stderr, "   DOI: %s\n", metadata.DOI)
	}

	if metadata.License != "" {
		_, _ = fmt.Fprintf(os.Stderr, "   License: %s\n", metadata.License)
	}

	if len(metadata.Collections) > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "\n📦 Collections:\n")
		for _, collection := range metadata.Collections {
			_, _ = fmt.Fprintf(os.Stderr, "   %s: %s (%d files, %s)\n",
				collection.Type, collection.Title, collection.FileCount,
				common.FormatEstimate(collection.EstimatedSize))
		}
	}
}

func createDownloadRequest(
	validationResult *downloaders.ValidationResult,
	metadata *downloaders.Metadata,
) *downloaders.DownloadRequest {
	maxSize, _ := parseSize(maxFileSizeStr)

	downloadOptions := &downloaders.DownloadOptions{
		IncludeRaw:           !excludeRaw,
		ExcludeSupplementary: excludeSupplementary,
		MaxConcurrent:        maxConcurrent,
		Resume:               resumeDownload,
		SkipExisting:         skipExisting,
		NonInteractive:       nonInteractive,
		Force:                forceOverwrite,
		CustomFilters:        customFilters,
		IncludeExts:          splitCSV(includeExts),
		ExcludeExts:          splitCSV(excludeExts),
		MaxFileSize:          maxSize,
		FilenameGlob:         filenameGlob,
		Subset:               splitCSV(subset),
		Organism:             organism,
		DryRun:               dryRun,
		LimitFiles:           limitFiles,
		IncludeSRA:           includeSRA,
	}

	return &downloaders.DownloadRequest{
		ID:        validationResult.ID,
		OutputDir: outputDir,
		Options:   downloadOptions,
		Metadata:  metadata,
	}
}

// splitCSV splits a comma-separated string into a slice, ignoring empty parts.
func splitCSV(s string) []string {
	if s == "" {
		return nil
	}
	parts := strings.Split(s, ",")
	result := parts[:0]
	for _, p := range parts {
		if p = strings.TrimSpace(p); p != "" {
			result = append(result, p)
		}
	}
	return result
}

// parseSize parses a human-readable size string (e.g. "500MB", "2GB") into bytes.
// Returns 0 with no error for an empty string.
func parseSize(s string) (int64, error) {
	if s == "" {
		return 0, nil
	}
	s = strings.TrimSpace(s)
	units := map[string]int64{
		"B": 1, "KB": 1 << 10, "MB": 1 << 20, "GB": 1 << 30, "TB": 1 << 40,
	}
	for suffix, mult := range units {
		if strings.HasSuffix(strings.ToUpper(s), suffix) {
			numStr := strings.TrimSuffix(strings.ToUpper(s), suffix)
			var n float64
			if _, err := fmt.Sscanf(strings.TrimSpace(numStr), "%f", &n); err != nil {
				return 0, fmt.Errorf("invalid size %q: %w", s, err)
			}
			return int64(n * float64(mult)), nil
		}
	}
	// Bare number → bytes
	var n int64
	if _, err := fmt.Sscanf(s, "%d", &n); err != nil {
		return 0, fmt.Errorf("invalid size %q: %w", s, err)
	}
	return n, nil
}

func performDownload(
	ctx context.Context,
	sourceType string,
	request *downloaders.DownloadRequest,
) (*downloaders.DownloadResult, error) {
	if !quiet {
		_, _ = fmt.Fprintf(os.Stderr, "\n⬇️  Starting download...\n")
	}

	return downloaders.Download(ctx, sourceType, request)
}

func displayResults(result *downloaders.DownloadResult) {
	_, _ = fmt.Fprintf(os.Stderr, "\n📋 Download Results:\n")

	if result.Success {
		_, _ = fmt.Fprintf(os.Stderr, "   Status: ✅ Success\n")
	} else {
		_, _ = fmt.Fprintf(os.Stderr, "   Status: ❌ Failed\n")
	}

	_, _ = fmt.Fprintf(os.Stderr, "   Duration: %v\n", result.Duration.Round(time.Second))
	filesLabel := "Files downloaded"
	if dryRun {
		filesLabel = "Files that would be downloaded"
	}
	downloaded := downloadedFiles(result)
	_, _ = fmt.Fprintf(os.Stderr, "   %s: %d\n", filesLabel, downloaded)
	if skipped := len(result.Files) - downloaded; skipped > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "   Files already present: %d\n", skipped)
	}
	cacheHits := countCacheHits(result)
	if cacheHits > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "   Cache hits: %d/%d (no network traffic)\n", cacheHits, downloaded)
	}
	_, _ = fmt.Fprintf(os.Stderr, "   Data downloaded: %s\n", common.FormatBytes(result.BytesDownloaded))

	if result.BytesTotal > 0 && downloaded == len(result.Files) { // skipped bytes count in BytesTotal only
		percentage := float64(result.BytesDownloaded) / float64(result.BytesTotal) * percentageMultiplier
		_, _ = fmt.Fprintf(os.Stderr, "   Completion: %.1f%%\n", percentage)
	}

	if result.Duration.Seconds() > 0 {
		speed := float64(result.BytesDownloaded) / result.Duration.Seconds()
		_, _ = fmt.Fprintf(os.Stderr, "   Average speed: %s/s\n", common.FormatBytes(int64(speed)))
	}

	if result.WitnessFile != "" {
		_, _ = fmt.Fprintf(os.Stderr, "   Witness file: %s\n", result.WitnessFile)
	}

	displayWarningsAndErrors(result)
	displayFileList(result)
}

func displayWarningsAndErrors(result *downloaders.DownloadResult) {
	if len(result.Warnings) > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "\n⚠️  Warnings:\n")
		for _, warning := range result.Warnings {
			_, _ = fmt.Fprintf(os.Stderr, "   %s\n", warning)
		}
	}

	if len(result.Errors) > 0 {
		_, _ = fmt.Fprintf(os.Stderr, "\n❌ Errors:\n")
		for _, error := range result.Errors {
			_, _ = fmt.Fprintf(os.Stderr, "   %s\n", error)
		}
	}
}

func displayFileList(result *downloaders.DownloadResult) {
	if quiet {
		return
	}

	if len(result.Files) > 0 {
		label := "Downloaded Files"
		if dryRun {
			label = "Files that would be downloaded"
		}

		_, _ = fmt.Fprintf(os.Stderr, "\n📁 %s:\n", label)

		for i := range result.Files {
			file := &result.Files[i]
			name := file.OriginalName
			if name == "" {
				name = file.Path
			}

			if dryRun {
				if file.Size > 0 { // 0 or negative: the source gave no size
					_, _ = fmt.Fprintf(os.Stderr, "   %s (%s)\n", name, common.FormatBytes(file.Size))
				} else {
					_, _ = fmt.Fprintf(os.Stderr, "   %s\n", name)
				}
				if file.SourceURL != "" {
					_, _ = fmt.Fprintf(os.Stderr, "      → %s\n", file.SourceURL)
				}
			} else {
				cacheLabel := ""
				if file.CacheHit {
					cacheLabel = " [cached]"
				} else if file.Skipped {
					cacheLabel = " [already present]"
				}
				_, _ = fmt.Fprintf(os.Stderr, "   %s (%s)%s\n", file.Path, common.FormatBytes(file.Size), cacheLabel)
				if file.Checksum != "" {
					_, _ = fmt.Fprintf(os.Stderr, "      %s: %s\n", file.ChecksumType, file.Checksum)
				}
			}
		}
	}

	if dryRun && len(result.Collections) > 0 {
		for _, col := range result.Collections {
			_, _ = fmt.Fprintf(os.Stderr, "\n🧬 %s (%s):\n", col.Title, col.Type)
			maxShow := 20
			for i, s := range col.Samples {
				if i >= maxShow {
					_, _ = fmt.Fprintf(os.Stderr, "   ... and %d more\n", len(col.Samples)-maxShow)
					break
				}
				_, _ = fmt.Fprintf(os.Stderr, "   %s\n", s)
			}
		}
	}
}

// initializeDownloaders registers all available downloaders.
func initializeDownloaders() error {
	// Get NCBI API key from environment variable if available
	apiKey := os.Getenv("NCBI_API_KEY")

	// Register GEO downloader
	geoOptions := []geo.Option{
		geo.WithVerbose(!quiet),
		geo.WithTimeout(time.Duration(downloadTimeout) * time.Second),
	}

	if apiKey != "" {
		if !quiet {
			_, _ = fmt.Fprintf(os.Stderr, "Using NCBI API key for increased rate limits\n")
		}

		geoOptions = append(geoOptions, geo.WithAPIKey(apiKey))
	} else if !quiet {
		_, _ = fmt.Fprintf(os.Stderr, "No NCBI API key found. Set NCBI_API_KEY environment variable for higher rate limits\n")
	}

	geoDownloader := geo.NewGEODownloader(geoOptions...)
	if err := downloaders.Register(geoDownloader); err != nil {
		return fmt.Errorf("failed to register GEO downloader: %w", err)
	}

	// Register Figshare downloader
	figshareDownloader := figshare.NewFigshareDownloader(
		figshare.WithVerbose(!quiet),
		figshare.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(figshareDownloader); err != nil {
		return fmt.Errorf("failed to register Figshare downloader: %w", err)
	}

	// Register Zenodo downloader
	zenodoDownloader := zenodo.NewZenodoDownloader(
		zenodo.WithVerbose(!quiet),
		zenodo.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(zenodoDownloader); err != nil {
		return fmt.Errorf("failed to register Zenodo downloader: %w", err)
	}
	// Register Ensembl downloader
	ensemblDownloader := ensembl.NewEnsemblDownloader(
		ensembl.WithVerbose(!quiet),
		ensembl.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(ensemblDownloader); err != nil {
		return fmt.Errorf("failed to register Ensembl downloader: %w", err)
	}

	// Register SRA downloader (downloads FASTQs from ENA/EBI)
	sraDownloader := sra.NewSRADownloader(
		sra.WithVerbose(!quiet),
		sra.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(sraDownloader); err != nil {
		return fmt.Errorf("failed to register SRA downloader: %w", err)
	}

	// Register CZI downloader (Virtual Cell Platform)
	vcpToken := os.Getenv("VCP_TOKEN")
	cziDownloader := vcp.NewVCPDownloader(
		vcp.WithVerbose(!quiet),
		vcp.WithTimeout(time.Duration(downloadTimeout)*time.Second),
		vcp.WithToken(vcpToken),
	)
	if err := downloaders.Register(cziDownloader); err != nil {
		return fmt.Errorf("failed to register CZI downloader: %w", err)
	}

	// Register HCA downloader (Human Cell Atlas Data Portal via Azul)
	hcaDownloader := hca.NewHCADownloader(
		hca.WithVerbose(!quiet),
		hca.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(hcaDownloader); err != nil {
		return fmt.Errorf("failed to register HCA downloader: %w", err)
	}

	// Register CELLxGENE Discover downloader
	cxgDownloader := cellxgene.New(
		cellxgene.WithVerbose(!quiet),
		cellxgene.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(cxgDownloader); err != nil {
		return fmt.Errorf("failed to register CELLxGENE downloader: %w", err)
	}

	// Register BioStudies downloader (EBI BioStudies)
	bsDownloader := biostudies.NewBioStudiesDownloader(
		biostudies.WithVerbose(!quiet),
		biostudies.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(bsDownloader); err != nil {
		return fmt.Errorf("failed to register BioStudies downloader: %w", err)
	}

	// Register scPerturb downloader
	scpDownloader := scperturb.NewScPerturbDownloader(
		scperturb.WithVerbose(!quiet),
		scperturb.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(scpDownloader); err != nil {
		return fmt.Errorf("failed to register scPerturb downloader: %w", err)
	}

	// Register ExperimentHub downloader
	ehDownloader := experimenthub.NewExperimentHubDownloader(
		experimenthub.WithVerbose(!quiet),
		experimenthub.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(ehDownloader); err != nil {
		return fmt.Errorf("failed to register ExperimentHub downloader: %w", err)
	}

	// Register scanpy downloader (curated scanpy.datasets entries)
	scanpyDL := scanpy.New(
		scanpy.WithVerbose(!quiet),
		scanpy.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(scanpyDL); err != nil {
		return fmt.Errorf("failed to register scanpy downloader: %w", err)
	}

	// Register Hugging Face Hub downloader (datasets)
	hfOpts := []huggingface.Option{
		huggingface.WithVerbose(!quiet),
		huggingface.WithTimeout(time.Duration(downloadTimeout) * time.Second),
	}
	if token := os.Getenv("HF_TOKEN"); token != "" {
		hfOpts = append(hfOpts, huggingface.WithToken(token))
	}
	if err := downloaders.Register(huggingface.New(hfOpts...)); err != nil {
		return fmt.Errorf("failed to register Hugging Face downloader: %w", err)
	}

	// Register 10x Genomics downloader (from a saved dataset page JSON)
	tenxDL := tenx.New(
		tenx.WithVerbose(!quiet),
		tenx.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(tenxDL); err != nil {
		return fmt.Errorf("failed to register 10x downloader: %w", err)
	}

	// Register URL downloader (direct HTTP/HTTPS fetch)
	urlDL := urldownloader.New(
		urldownloader.WithVerbose(!quiet),
		urldownloader.WithTimeout(time.Duration(downloadTimeout)*time.Second),
	)
	if err := downloaders.Register(urlDL); err != nil {
		return fmt.Errorf("failed to register URL downloader: %w", err)
	}

	// Register aliases
	if err := downloaders.RegisterAlias("ncbi", "geo"); err != nil {
		return fmt.Errorf("failed to register NCBI alias: %w", err)
	}

	if err := downloaders.RegisterAlias("ena", "sra"); err != nil {
		return fmt.Errorf("failed to register ENA alias: %w", err)
	}

	if err := downloaders.RegisterAlias("huggingface", "hf"); err != nil {
		return fmt.Errorf("failed to register huggingface alias: %w", err)
	}

	if err := downloaders.RegisterAlias("10xgenomics", "10x"); err != nil {
		return fmt.Errorf("failed to register 10xgenomics alias: %w", err)
	}

	return nil
}

func countCacheHits(result *downloaders.DownloadResult) int {
	n := 0
	for _, f := range result.Files {
		if f.CacheHit {
			n++
		}
	}
	return n
}

// downloadedFiles counts the files this run fetched, leaving out those
// skipped as already present.
func downloadedFiles(result *downloaders.DownloadResult) int {
	n := 0
	for _, f := range result.Files {
		if !f.Skipped {
			n++
		}
	}
	return n
}

// verifyExpectedHash checks the downloaded file against an expected hash spec.
// It requires exactly one file to have been downloaded; fails otherwise.
// On mismatch it removes the file from the output directory before returning
// the error so the caller is not left with unverified data.
func verifyExpectedHash(result *downloaders.DownloadResult, outputDir, spec string) error {
	algo, expected, err := parseHashSpec(spec)
	if err != nil {
		return err
	}

	// Count non-dry-run files (dry-run files have no path).
	var files []downloaders.FileInfo
	for _, f := range result.Files {
		if f.Path != "" {
			files = append(files, f)
		}
	}

	if len(files) != 1 {
		return fmt.Errorf("--hash requires a single-file download, but %d files were downloaded; omit --hash for multi-file datasets", len(files))
	}

	f := files[0]

	// Resolve the path the downloader actually wrote. Downloaders store the
	// full destination in Path (already joined with the output dir), which may
	// be absolute or relative to the working directory. Use it verbatim when it
	// resolves to an existing file; only fall back to joining with outputDir
	// when it does not (e.g. a downloader that stored a bare basename), so we
	// never double-join the output dir onto an already-joined relative path.
	absPath := f.Path
	if _, err := os.Stat(absPath); err != nil && !filepath.IsAbs(absPath) {
		absPath = filepath.Join(outputDir, absPath)
	}

	var actual string
	switch algo {
	case "sha256":
		// Fetch already computed sha256; use it directly if available.
		if f.Checksum != "" && f.ChecksumType == "sha256" {
			actual = f.Checksum
		} else {
			actual, err = hashFile(absPath, sha256Writer)
			if err != nil {
				return fmt.Errorf("compute sha256: %w", err)
			}
		}
	case "md5":
		actual, err = hashFile(absPath, md5Writer)
		if err != nil {
			return fmt.Errorf("compute md5: %w", err)
		}
	}

	if !strings.EqualFold(actual, expected) {
		_ = os.Remove(absPath)
		return fmt.Errorf("hash mismatch for %s\n  expected %s:%s\n  got      %s:%s\nfile removed from output directory",
			f.OriginalName, algo, expected, algo, actual)
	}

	if !quiet {
		_, _ = fmt.Fprintf(os.Stderr, "   Hash verified (%s:%s)\n", algo, actual)
	}
	return nil
}

// parseHashSpec parses "<algo>:<hex>" into its components.
func parseHashSpec(spec string) (algo, hex string, err error) {
	parts := strings.SplitN(spec, ":", 2)
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", fmt.Errorf("--hash: expected <algo>:<hex>, got %q", spec)
	}
	algo = strings.ToLower(parts[0])
	switch algo {
	case "sha256", "md5":
	default:
		return "", "", fmt.Errorf("--hash: unsupported algorithm %q (supported: sha256, md5)", parts[0])
	}
	return algo, strings.ToLower(parts[1]), nil
}

// hashFile computes the hash of a file using the provided hash constructor.
func hashFile(path string, newHash func() io.Writer) (string, error) {
	f, err := os.Open(filepath.Clean(path)) // #nosec G304 -- user-supplied file path for hashing
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := newHash()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	type summer interface {
		Sum([]byte) []byte
	}
	s, ok := h.(summer)
	if !ok {
		return "", fmt.Errorf("hash does not implement Sum")
	}
	return hex.EncodeToString(s.Sum(nil)), nil
}

func sha256Writer() io.Writer { return sha256.New() }
func md5Writer() io.Writer    { return md5.New() } // #nosec G401 -- checksum verification only

// truncateString truncates a string to the specified length.
func truncateString(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}

	return s[:maxLen-3] + "..."
}

func outputJSON(result *downloaders.DownloadResult) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(result)
}

func init() {
	rootCmd.AddCommand(downloadCmd)

	// Output directory flag (required)
	downloadCmd.Flags().StringVar(&outputDir, "out", "", "output directory for downloaded files (required)")
	_ = downloadCmd.MarkFlagRequired("out")

	// Download behavior flags
	downloadCmd.Flags().BoolVar(&excludeRaw, "exclude-raw", false, "exclude raw data files (e.g., FASTQ, BAM)")
	downloadCmd.Flags().BoolVar(&excludeSupplementary, "exclude-supplementary", false, "exclude supplementary files")
	downloadCmd.Flags().IntVar(&maxConcurrent, "parallel", defaultConcurrentDL, "maximum number of concurrent downloads")
	downloadCmd.Flags().BoolVar(&resumeDownload, "resume", false, "resume interrupted downloads")
	downloadCmd.Flags().BoolVar(&skipExisting, "skip-existing", false, "skip files that already exist")
	downloadCmd.Flags().BoolVarP(&nonInteractive, "yes", "y", false, "non-interactive mode (auto-confirm prompts)")
	downloadCmd.Flags().BoolVar(&forceOverwrite, "force", false, "overwrite existing files without prompting")

	// Network and timeout flags
	downloadCmd.Flags().IntVarP(&downloadTimeout, "timeout", "t", defaultDownloadTimeoutSec,
		"seconds without any data received before a request is abandoned")
	addConnectionsFlag(downloadCmd)

	// File-level filters (Phase 1)
	downloadCmd.Flags().StringVar(&includeExts, "include-ext", "",
		"only download files with these extensions, comma-separated (e.g. .h5ad,.csv.gz)")
	downloadCmd.Flags().StringVar(&excludeExts, "exclude-ext", "",
		"skip files with these extensions, comma-separated (e.g. .bam,.fastq.gz)")
	downloadCmd.Flags().StringVar(&maxFileSizeStr, "max-file-size", "",
		"skip files larger than this size (e.g. 500MB, 2GB)")
	downloadCmd.Flags().StringVar(&filenameGlob, "filename-pattern", "",
		"only download filenames matching this glob pattern (e.g. '*.counts.*')")

	// Source-specific filters (Phase 2)
	downloadCmd.Flags().StringVar(&subset, "subset", "",
		"download only these sub-items, comma-separated (e.g. GSM123,GSM456 within a GSE)")
	downloadCmd.Flags().StringVar(&organism, "organism", "",
		"skip datasets whose organism doesn't contain this string (case-insensitive, e.g. 'Homo sapiens')")
	downloadCmd.Flags().BoolVar(&dryRun, "dry-run", false,
		"enumerate files that would be downloaded without writing anything to disk")
	downloadCmd.Flags().IntVar(&limitFiles, "limit-files", 0,
		"stop after downloading this many files — useful for testing (0 = no limit)")
	downloadCmd.Flags().BoolVar(&directoryMode, "directory", false,
		"treat the URL as a directory: read its JSON index and download every file listed "+
			"(url source only; a URL ending in / is treated this way anyway)")
	downloadCmd.Flags().BoolVar(&includeSRA, "raw", false,
		"also download raw FASTQ files via ENA/SRA (prompts for confirmation, use -y to skip)")

	// Legacy custom filters flag (kept for backward compatibility)
	downloadCmd.Flags().StringToStringVar(&customFilters, "filter", map[string]string{},
		"custom filters (e.g., --filter extension=.txt)")

	// Integrity verification
	downloadCmd.Flags().StringVar(&expectedHash, "hash", "",
		"expected file hash in <algo>:<hex> form (e.g. sha256:abc123..., md5:def456...); "+
			"fails if the downloaded file does not match; only valid for single-file downloads")
}

// addConnectionsFlag registers --connections on a command that downloads.
func addConnectionsFlag(c *cobra.Command) {
	c.Flags().IntVar(&downloadConnections, "connections", common.DefaultConnections,
		"parallel ranged requests per file, where the server supports them (up to --parallel × this in total)")
}

// withConnections puts --connections on ctx, where common.Fetch reads it.
func withConnections(ctx context.Context) (context.Context, error) {
	if downloadConnections < 1 {
		return ctx, fmt.Errorf("--connections must be at least 1, got %d", downloadConnections)
	}
	return common.WithConnections(ctx, downloadConnections), nil
}
