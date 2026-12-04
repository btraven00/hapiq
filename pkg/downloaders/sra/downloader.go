// Package sra downloads raw sequencing reads (FASTQ) from the ENA/SRA
// via EBI's public HTTPS mirror. No special tools (sra-tools, fasterq-dump)
// are required.
//
// Supported input accessions:
//   - PRJNA*, PRJNB*, PRJEB*  – BioProject (all runs in the project)
//   - SRR*, ERR*, DRR*        – individual SRA runs
//   - SRX*, ERX*, DRX*        – SRA experiments (→ all runs)
//   - SRS*, ERS*, DRS*        – SRA samples (→ all runs)
//
// For GEO series (GSE*), use the GEO downloader with --include-sra.
package sra

import (
	"context"
	"crypto/md5"    // #nosec G501 -- MD5 used for checksum verification only, as provided by ENA
	"crypto/sha256" // sha256 is the cache key
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/btraven00/hapiq/internal/version"
	"github.com/btraven00/hapiq/pkg/cache"
	"github.com/btraven00/hapiq/pkg/downloaders"
	"github.com/btraven00/hapiq/pkg/downloaders/common"
)

// SRADownloader implements Downloader for SRA/ENA datasets.
type SRADownloader struct {
	client  *http.Client
	timeout time.Duration
	verbose bool
}

// Option configures the SRADownloader.
type Option func(*SRADownloader)

// WithTimeout sets the HTTP timeout.
func WithTimeout(t time.Duration) Option {
	return func(d *SRADownloader) {
		d.timeout = t
		common.SetIdleTimeout(d.client, t)
	}
}

// WithVerbose enables verbose output.
func WithVerbose(v bool) Option {
	return func(d *SRADownloader) { d.verbose = v }
}

// NewSRADownloader creates a new SRADownloader.
func NewSRADownloader(opts ...Option) *SRADownloader {
	d := &SRADownloader{
		client:  &http.Client{Timeout: 60 * time.Second},
		timeout: 60 * time.Second,
	}
	for _, o := range opts {
		o(d)
	}
	return d
}

// GetSourceType returns the source type identifier.
func (d *SRADownloader) GetSourceType() string { return "sra" }

var sraPattern = regexp.MustCompile(`^(PRJ[NEDB][A-Z]?\d+|[ESDB]RR\d+|[ESDB]RX\d+|[ESDB]RS\d+)$`)

// Validate checks the accession format.
func (d *SRADownloader) Validate(_ context.Context, id string) (*downloaders.ValidationResult, error) {
	clean := strings.ToUpper(strings.TrimSpace(id))
	result := &downloaders.ValidationResult{
		ID:         clean,
		SourceType: d.GetSourceType(),
		Valid:      sraPattern.MatchString(clean),
	}
	if !result.Valid {
		result.Errors = []string{fmt.Sprintf("unrecognized SRA/BioProject accession format: %q", id)}
	}
	return result, nil
}

// GetMetadata fetches run-level metadata from the ENA filereport API.
func (d *SRADownloader) GetMetadata(ctx context.Context, id string) (*downloaders.Metadata, error) {
	runs, err := d.fetchRunInfo(ctx, strings.ToUpper(strings.TrimSpace(id)))
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, fmt.Errorf("no runs found for %s in ENA", id)
	}

	var (
		totalBytes int64
		fileCount  int
	)
	for _, r := range runs {
		for _, f := range r.Files {
			totalBytes += f.Bytes
			fileCount++
		}
	}

	meta := &downloaders.Metadata{
		Source:    d.GetSourceType(),
		ID:        id,
		FileCount: fileCount,
		TotalSize: totalBytes,
		Custom:    map[string]any{"runs": runs},
	}
	if len(runs) > 0 {
		meta.Title = fmt.Sprintf("%d SRA run(s) for %s", len(runs), id)
	}
	return meta, nil
}

// Download fetches the FASTQ files with MD5 verification.
func (d *SRADownloader) Download(ctx context.Context, req *downloaders.DownloadRequest) (*downloaders.DownloadResult, error) {
	start := time.Now()
	result := &downloaders.DownloadResult{Files: []downloaders.FileInfo{}}

	id := strings.ToUpper(strings.TrimSpace(req.ID))
	runs, err := d.fetchRunInfo(ctx, id)
	if err != nil {
		result.Errors = append(result.Errors, err.Error())
		return result, nil
	}
	if len(runs) == 0 {
		result.Warnings = append(result.Warnings, fmt.Sprintf("no runs found for %s in ENA", id))
		result.Success = true
		return result, nil
	}

	opts := req.Options

	// Dry-run: enumerate without downloading.
	if opts != nil && opts.DryRun {
		return d.dryRun(runs, opts, result), nil
	}

	if err := common.EnsureDirectory(req.OutputDir); err != nil {
		result.Errors = append(result.Errors, err.Error())
		return result, nil
	}

	// Collect all files across runs, apply filters, respect --limit-files.
	type pendingFile struct {
		run  RunInfo
		file ENAFile
	}
	var pending []pendingFile
	for _, run := range runs {
		for _, f := range run.Files {
			if opts == nil || downloaders.ShouldDownload(f.Name, f.Bytes, opts) {
				pending = append(pending, pendingFile{run, f})
			}
		}
	}
	if opts != nil && opts.LimitFiles > 0 && len(pending) > opts.LimitFiles {
		if d.verbose {
			fmt.Printf("ℹ️  --limit-files %d: downloading %d of %d files\n",
				opts.LimitFiles, opts.LimitFiles, len(pending))
		}
		pending = pending[:opts.LimitFiles]
	}

	// Parallel download with configurable concurrency.
	concurrency := 2 // conservative default for large FASTQ files
	if opts != nil && opts.MaxConcurrent > 0 {
		concurrency = opts.MaxConcurrent
	}

	type dlResult struct {
		fi  *downloaders.FileInfo
		err error
		msg string
	}

	sem := make(chan struct{}, concurrency)
	dlResults := make(chan dlResult, len(pending))
	var wg sync.WaitGroup

	for _, p := range pending {
		p := p
		runDir := filepath.Join(req.OutputDir, p.run.RunAccession)
		if err := common.EnsureDirectory(runDir); err != nil {
			dlResults <- dlResult{err: err, msg: fmt.Sprintf("mkdir %s", runDir)}
			continue
		}

		targetPath := filepath.Join(runDir, p.file.Name)

		if opts != nil && opts.SkipExisting {
			if fi, ok := common.SkippedFile(targetPath, p.file.Name, p.file.HTTPSURL()); ok {
				if d.verbose {
					fmt.Printf("⏭️  Skipping existing: %s\n", p.file.Name)
				}
				result.Files = append(result.Files, fi) // workers only send on dlResults
				result.FilesSkipped++
				continue
			}
		}

		wg.Add(1)
		go func() {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			if d.verbose {
				fmt.Printf("⬇️  %s (%s)\n", p.file.Name, common.FormatBytes(p.file.Bytes))
			}

			fi, err := d.downloadWithMD5(ctx, p.file.HTTPSURL(), targetPath, p.file.MD5)
			if err != nil {
				dlResults <- dlResult{err: err, msg: p.file.Name}
				return
			}
			// downloadWithMD5 checked the file against ENA's md5 on every path.
			if p.file.MD5 != "" {
				fi.SourceChecksum = "md5:" + p.file.MD5
			}
			dlResults <- dlResult{fi: fi}
		}()
	}

	go func() {
		wg.Wait()
		close(dlResults)
	}()

	for r := range dlResults {
		if r.err != nil {
			result.Errors = append(result.Errors,
				fmt.Sprintf("failed to download %s: %v", r.msg, r.err))
		} else if r.fi != nil {
			result.Files = append(result.Files, *r.fi)
			result.BytesDownloaded += r.fi.Size
		}
	}

	result.Duration = time.Since(start)
	result.BytesTotal = result.BytesDownloaded
	result.Success = len(result.Errors) == 0

	// Write witness file.
	if req.Metadata != nil {
		witness := &downloaders.WitnessFile{
			HapiqVersion:  version.String(),
			DownloadTime:  start,
			Source:        d.GetSourceType(),
			OriginalID:    req.ID,
			Metadata:      req.Metadata,
			Files:         make([]downloaders.FileWitness, len(result.Files)),
			DownloadStats: &downloaders.DownloadStats{Duration: result.Duration, BytesDownloaded: result.BytesDownloaded},
			Options:       req.Options,
		}
		for i, f := range result.Files {
			witness.Files[i] = downloaders.FileWitness(f)
		}
		if err := common.WriteWitnessFile(req.OutputDir, witness); err != nil {
			result.Warnings = append(result.Warnings, fmt.Sprintf("witness file: %v", err))
		} else {
			result.WitnessFile = filepath.Join(req.OutputDir, "hapiq.json")
		}
	}

	return result, nil
}

// dryRun lists what would be downloaded without writing anything.
func (d *SRADownloader) dryRun(runs []RunInfo, opts *downloaders.DownloadOptions, result *downloaders.DownloadResult) *downloaders.DownloadResult {
	count := 0
	for _, run := range runs {
		for _, f := range run.Files {
			if opts == nil || downloaders.ShouldDownload(f.Name, f.Bytes, opts) {
				if opts != nil && opts.LimitFiles > 0 && count >= opts.LimitFiles {
					break
				}
				result.Files = append(result.Files, downloaders.FileInfo{
					OriginalName: f.Name,
					SourceURL:    f.HTTPSURL(),
					Size:         f.Bytes,
					Checksum:     f.MD5,
					ChecksumType: "md5",
				})
				count++
			}
		}
	}
	result.Success = true
	return result
}

// downloadWithMD5 downloads a file and verifies the ENA-provided MD5. The
// transfer goes to targetPath+".part", which survives failures and is resumed
// with a Range request (also by a later run). Transient failures are retried
// with backoff. Once complete and verified, the .part is handed to the cache
// (keyed by sha256) when one is attached to ctx, and ends up at targetPath.
func (d *SRADownloader) downloadWithMD5(ctx context.Context, url, targetPath, expectedMD5 string) (*downloaders.FileInfo, error) {
	c := cache.FromContext(ctx)

	// Cache hit: materialize and verify md5 (in case the cached blob was
	// produced under a different ENA mirror; we still need to honour the
	// expected md5 for the witness).
	if c != nil {
		if sha256hex, sz, hit, err := c.Get(ctx, url); err == nil && hit {
			if matErr := c.Materialize(sha256hex, targetPath); matErr == nil {
				gotMD5, mdErr := fileMD5(targetPath)
				if mdErr == nil && (expectedMD5 == "" || gotMD5 == expectedMD5) {
					return &downloaders.FileInfo{
						Path:         targetPath,
						OriginalName: filepath.Base(targetPath),
						Size:         sz,
						Checksum:     sha256hex,
						ChecksumType: "sha256",
						SourceURL:    url,
						DownloadTime: time.Now(),
						CacheHit:     true,
					}, nil
				}
				// Cached blob does not match expected md5 — fall through and re-download.
				_ = os.Remove(targetPath)
			}
		}
	}

	// fetchOnce makes one request, appending to the .part when the server
	// honours a Range from its current size and rewriting it otherwise. retry
	// reports whether a failure is worth another attempt. A 416 for a
	// non-empty .part counts as done: the md5 check decides whether it is good.
	partPath := targetPath + ".part"
	fetchOnce := func() (retry bool, err error) {
		var have int64
		if st, statErr := os.Stat(partPath); statErr == nil {
			have = st.Size()
		}
		req, err := http.NewRequestWithContext(ctx, "GET", url, http.NoBody)
		if err != nil {
			return false, err
		}
		if have > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-", have))
		}

		resp, err := d.client.Do(req)
		if err != nil {
			return true, err
		}
		defer resp.Body.Close()

		flags := os.O_CREATE | os.O_WRONLY | os.O_TRUNC
		switch code := resp.StatusCode; {
		case code == http.StatusOK:
		case code == http.StatusPartialContent && have > 0 && rangeStart(resp.Header.Get("Content-Range")) == have:
			flags = os.O_WRONLY | os.O_APPEND
		case code == http.StatusRequestedRangeNotSatisfiable && have > 0:
			return false, nil
		case code == http.StatusPartialContent:
			_ = os.Remove(partPath) // a range we did not ask for; start from zero
			return true, fmt.Errorf("unexpected Content-Range %q for %s", resp.Header.Get("Content-Range"), url)
		default:
			retry = code == http.StatusForbidden || code == http.StatusRequestTimeout ||
				code == http.StatusTooManyRequests || code >= 500
			return retry, fmt.Errorf("HTTP %d for %s", code, url)
		}

		f, err := os.OpenFile(filepath.Clean(partPath), flags, 0o644) // #nosec G302 G304 -- constructed download path; a downloaded data file, readable like os.Create makes it
		if err != nil {
			return false, err
		}
		_, copyErr := io.Copy(f, resp.Body)
		if closeErr := f.Close(); copyErr == nil {
			copyErr = closeErr
		}
		if copyErr != nil {
			return true, fmt.Errorf("transfer: %w", copyErr)
		}
		return false, nil
	}

	var gotMD5, sha256hex string
	var size int64
	for restart := 0; ; restart++ {
		if err := retryFetch(ctx, partPath, fetchOnce); err != nil {
			return nil, err
		}
		var err error
		if gotMD5, sha256hex, size, err = hashFile(partPath); err != nil {
			return nil, err
		}
		if expectedMD5 == "" || gotMD5 == expectedMD5 {
			break
		}
		// A resumed .part can be bad (stale or spliced); start over once.
		_ = os.Remove(partPath)
		if restart == 1 {
			return nil, fmt.Errorf("MD5 mismatch for %s: got %s, want %s", filepath.Base(targetPath), gotMD5, expectedMD5)
		}
	}

	if c != nil && cachePut(ctx, c, url, partPath, sha256hex) == nil && c.Materialize(sha256hex, targetPath) == nil {
		_ = os.Remove(partPath)
	} else if err := os.Rename(partPath, targetPath); err != nil {
		return nil, err
	}

	return &downloaders.FileInfo{
		Path:         targetPath,
		OriginalName: filepath.Base(targetPath),
		Size:         size,
		Checksum:     sha256hex,
		ChecksumType: "sha256",
		SourceURL:    url,
		DownloadTime: time.Now(),
	}, nil
}

// Retry schedule for retryFetch and getFilereport; vars so tests can shrink
// them. Eight attempts back off 1+2+4+8+16+30+30 s, so a host that refuses
// connections for about a minute and a half (ftp.ebi.ac.uk does) is ridden out.
var (
	retryAttempts   = 8
	retryBackoff    = time.Second
	retryMaxBackoff = 30 * time.Second
)

// retryFetch runs fetchOnce until it succeeds, fails for good, or runs out of
// attempts, backing off between attempts. partPath is only read for the
// progress line.
func retryFetch(ctx context.Context, partPath string, fetchOnce func() (bool, error)) error {
	wait := retryBackoff
	for attempt := 1; ; attempt++ {
		retry, err := fetchOnce()
		if err == nil {
			return nil
		}
		if !retry || ctx.Err() != nil || attempt >= retryAttempts {
			return err
		}
		var have int64
		if st, statErr := os.Stat(partPath); statErr == nil {
			have = st.Size()
		}
		fmt.Fprintf(os.Stderr, "sra: %s attempt %d/%d failed (%s so far): %v; retrying in %s\n",
			filepath.Base(strings.TrimSuffix(partPath, ".part")), attempt, retryAttempts, common.FormatBytes(have), err, wait)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = min(wait*2, retryMaxBackoff)
	}
}

// rangeStart returns the first byte of a "bytes a-b/n" Content-Range, or -1.
func rangeStart(cr string) int64 {
	spec, ok := strings.CutPrefix(cr, "bytes ")
	if !ok {
		return -1
	}
	a, _, _ := strings.Cut(spec, "-")
	n, err := strconv.ParseInt(a, 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// cachePut hands the cache a hard link to partPath, since Put moves or
// deletes the file it is given; partPath itself survives any Put failure.
// ponytail: the link fails when the cache is on another filesystem, and the
// file is then just not cached; copy it in if that case matters.
func cachePut(ctx context.Context, c *cache.Cache, url, partPath, sha256hex string) error {
	tmp, err := c.NewTmpFile()
	if err != nil {
		return err
	}
	name := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(name)
	if err := os.Link(partPath, name); err != nil {
		return err
	}
	if err := c.Put(ctx, url, name, sha256hex); err != nil {
		_ = os.Remove(name)
		return err
	}
	return nil
}

// hashFile reads path once and returns its md5, sha256 and size.
func hashFile(path string) (md5hex, sha256hex string, size int64, err error) {
	f, err := os.Open(filepath.Clean(path)) // #nosec G304 -- constructed download path
	if err != nil {
		return "", "", 0, err
	}
	defer f.Close()
	mdHash := md5.New() // #nosec G401 -- ENA-provided MD5 checksum verification
	shaHash := sha256.New()
	size, err = io.Copy(io.MultiWriter(mdHash, shaHash), f)
	if err != nil {
		return "", "", 0, err
	}
	return hex.EncodeToString(mdHash.Sum(nil)), hex.EncodeToString(shaHash.Sum(nil)), size, nil
}

func fileMD5(path string) (string, error) {
	f, err := os.Open(filepath.Clean(path)) // #nosec G304 -- internal cache-materialized path
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := md5.New() // #nosec G401 -- ENA-provided MD5 verification
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
