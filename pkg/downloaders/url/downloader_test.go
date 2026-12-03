package url

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btraven00/hapiq/pkg/cache"
	"github.com/btraven00/hapiq/pkg/downloaders"
	"github.com/btraven00/hapiq/pkg/downloaders/common"
)

func TestGetSourceType(t *testing.T) {
	d := New()
	if got := d.GetSourceType(); got != "url" {
		t.Errorf("GetSourceType() = %q, want %q", got, "url")
	}
}

func TestValidate(t *testing.T) {
	d := New()
	ctx := context.Background()

	tests := []struct {
		id        string
		wantValid bool
	}{
		{"https://example.com/file.csv", true},
		{"http://example.com/file.csv", true},
		{"https://example.com", true},
		{"ftp://example.com/file.csv", true},
		{"sftp://example.com/file.csv", false},
		{"not-a-url", false},
		{"", false},
		{"https://", false},
	}

	for _, tt := range tests {
		t.Run(tt.id, func(t *testing.T) {
			result, err := d.Validate(ctx, tt.id)
			if err != nil {
				t.Fatalf("Validate() unexpected error: %v", err)
			}
			if result.Valid != tt.wantValid {
				t.Errorf("Validate(%q).Valid = %v, want %v", tt.id, result.Valid, tt.wantValid)
			}
			if !result.Valid && len(result.Errors) == 0 {
				t.Errorf("Validate(%q) invalid but no errors reported", tt.id)
			}
		})
	}
}

func TestGetMetadata(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.Header().Set("Content-Length", "12345")
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	d := New(WithTimeout(5 * time.Second))
	ctx := context.Background()
	rawURL := srv.URL + "/data.csv"

	meta, err := d.GetMetadata(ctx, rawURL)
	if err != nil {
		t.Fatalf("GetMetadata() error: %v", err)
	}
	if meta.Source != "url" {
		t.Errorf("Source = %q, want %q", meta.Source, "url")
	}
	if meta.ID != rawURL {
		t.Errorf("ID = %q, want %q", meta.ID, rawURL)
	}
	if meta.TotalSize != 12345 {
		t.Errorf("TotalSize = %d, want %d", meta.TotalSize, 12345)
	}
	if meta.FileCount != 1 {
		t.Errorf("FileCount = %d, want 1", meta.FileCount)
	}
}

func TestGetMetadata_SizeFromRangeWhenHeadRefused(t *testing.T) {
	// ENCODE-like: HEAD is refused, a ranged GET gives the total.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.Header.Get("Range") != "bytes=0-0" {
			t.Errorf("Range = %q", r.Header.Get("Range"))
		}
		w.Header().Set("Content-Range", "bytes 0-0/300577560")
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write([]byte("x"))
	}))
	defer srv.Close()

	meta, err := New(WithTimeout(5*time.Second)).GetMetadata(context.Background(), srv.URL+"/f.fastq.gz")
	if err != nil {
		t.Fatal(err)
	}
	if meta.TotalSize != 300577560 {
		t.Errorf("TotalSize = %d, want 300577560", meta.TotalSize)
	}
}

func TestGetMetadata_Unreachable(t *testing.T) {
	// Unreachable server: GetMetadata should return minimal metadata, not error.
	d := New(WithTimeout(100 * time.Millisecond))
	ctx := context.Background()
	meta, err := d.GetMetadata(ctx, "http://127.0.0.1:1")
	if err != nil {
		t.Fatalf("GetMetadata() should not error on HEAD failure, got: %v", err)
	}
	if meta.Source != "url" {
		t.Errorf("Source = %q, want %q", meta.Source, "url")
	}
}

func TestDownload_Basic(t *testing.T) {
	const body = "hello hapiq"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodHead:
			w.Header().Set("Content-Length", "11")
		case http.MethodGet:
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	d := New(WithTimeout(5*time.Second), WithVerbose(true))
	ctx := context.Background()
	rawURL := srv.URL + "/file.txt"

	meta := &downloaders.Metadata{Source: "url", ID: rawURL}
	req := &downloaders.DownloadRequest{ID: rawURL, OutputDir: dir, Metadata: meta}

	result, err := d.Download(ctx, req)
	if err != nil {
		t.Fatalf("Download() error: %v", err)
	}
	if !result.Success {
		t.Fatalf("Download() Success=false, errors: %v", result.Errors)
	}
	if len(result.Files) != 1 {
		t.Fatalf("Download() len(Files) = %d, want 1", len(result.Files))
	}
	fi := result.Files[0]
	if fi.Size != int64(len(body)) {
		t.Errorf("File.Size = %d, want %d", fi.Size, len(body))
	}
	if fi.Checksum == "" {
		t.Error("File.Checksum is empty")
	}
	if fi.ChecksumType != "sha256" {
		t.Errorf("File.ChecksumType = %q, want sha256", fi.ChecksumType)
	}
	if result.WitnessFile == "" {
		t.Error("WitnessFile is empty; expected hapiq.json to be written")
	}
	got, _ := os.ReadFile(fi.Path)
	if string(got) != body {
		t.Errorf("file content = %q, want %q", string(got), body)
	}
}

func TestDownload_DryRun(t *testing.T) {
	getCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getCount++
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	d := New()
	ctx := context.Background()
	req := &downloaders.DownloadRequest{
		ID:        srv.URL + "/file.txt",
		OutputDir: dir,
		Options:   &downloaders.DownloadOptions{DryRun: true},
	}

	result, err := d.Download(ctx, req)
	if err != nil {
		t.Fatalf("Download() error: %v", err)
	}
	if !result.Success {
		t.Fatalf("DryRun returned Success=false")
	}
	if len(result.Files) != 1 {
		t.Fatalf("DryRun len(Files) = %d, want 1", len(result.Files))
	}
	if result.Files[0].Path != "" {
		t.Error("DryRun should not produce a real file path")
	}
	if getCount != 0 {
		t.Errorf("DryRun issued %d GET(s), want 0", getCount)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Errorf("DryRun wrote %d file(s) to disk, want 0", len(entries))
	}
}

func TestDownload_SkipExisting(t *testing.T) {
	getCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getCount++
			_, _ = w.Write([]byte("data"))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	// Pre-create the target file so SkipExisting kicks in.
	_ = os.WriteFile(filepath.Join(dir, "data.bin"), []byte("existing"), 0o644)

	d := New(WithTimeout(5 * time.Second))
	ctx := context.Background()
	req := &downloaders.DownloadRequest{
		ID:        srv.URL + "/data.bin",
		OutputDir: dir,
		Options:   &downloaders.DownloadOptions{SkipExisting: true},
		Metadata:  &downloaders.Metadata{},
	}

	result, err := d.Download(ctx, req)
	if err != nil {
		t.Fatalf("Download() error: %v", err)
	}
	if !result.Success {
		t.Fatalf("Download() Success=false")
	}
	if getCount != 0 {
		t.Errorf("SkipExisting issued %d GET(s), want 0", getCount)
	}
	if len(result.Files) != 1 || !result.Files[0].Skipped || result.FilesSkipped != 1 || result.BytesDownloaded != 0 {
		t.Fatalf("files %+v, skipped %d, bytes %d; want one skipped file, 0 bytes downloaded",
			result.Files, result.FilesSkipped, result.BytesDownloaded)
	}

	// The skipped file is still recorded in hapiq.json.
	w, err := common.LoadWitnessFile(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(w.Files) != 1 || w.Files[0].Path != "data.bin" || w.Files[0].ChecksumType != "sha256" {
		t.Errorf("hapiq.json files = %+v, want data.bin with a sha256", w.Files)
	}
}

func TestDownload_ContentDisposition(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", `attachment; filename="real-name.csv"`)
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte("csv,data"))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	d := New(WithTimeout(5 * time.Second))
	ctx := context.Background()
	req := &downloaders.DownloadRequest{ID: srv.URL + "/ugly?token=abc", OutputDir: dir}

	result, err := d.Download(ctx, req)
	if err != nil {
		t.Fatalf("Download() error: %v", err)
	}
	if !result.Success {
		t.Fatalf("Download() Success=false, errors: %v", result.Errors)
	}
	if result.Files[0].OriginalName != "real-name.csv" {
		t.Errorf("OriginalName = %q, want %q", result.Files[0].OriginalName, "real-name.csv")
	}
}

func TestDownload_ServerError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	d := New(WithTimeout(5 * time.Second))
	ctx := context.Background()
	req := &downloaders.DownloadRequest{ID: srv.URL + "/file.bin", OutputDir: dir}

	result, err := d.Download(ctx, req)
	if err != nil {
		t.Fatalf("Download() returned error: %v (want failure inside result)", err)
	}
	if result.Success {
		t.Error("Download() Success=true on server 500, want false")
	}
	if len(result.Errors) == 0 {
		t.Error("Download() no errors reported on server 500")
	}
}

func TestDownload_ForceOverwritesExisting(t *testing.T) {
	const newBody = "new content"
	getCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getCount++
			_, _ = w.Write([]byte(newBody))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	// Pre-create the target file with different content.
	_ = os.WriteFile(filepath.Join(dir, "file.txt"), []byte("old content"), 0o644)

	d := New(WithTimeout(5 * time.Second))
	ctx := context.Background()
	req := &downloaders.DownloadRequest{
		ID:        srv.URL + "/file.txt",
		OutputDir: dir,
		Options:   &downloaders.DownloadOptions{Force: true},
	}

	result, err := d.Download(ctx, req)
	if err != nil {
		t.Fatalf("Download() error: %v", err)
	}
	if !result.Success {
		t.Fatalf("Download() Success=false, errors: %v", result.Errors)
	}
	if getCount != 1 {
		t.Errorf("expected 1 GET with --force, got %d", getCount)
	}
	got, _ := os.ReadFile(filepath.Join(dir, "file.txt"))
	if string(got) != newBody {
		t.Errorf("file not overwritten: got %q, want %q", string(got), newBody)
	}
}

func TestDownload_NonInteractiveOverwritesExisting(t *testing.T) {
	const newBody = "new content"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(newBody))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "file.txt"), []byte("old content"), 0o644)

	d := New(WithTimeout(5 * time.Second))
	ctx := context.Background()
	req := &downloaders.DownloadRequest{
		ID:        srv.URL + "/file.txt",
		OutputDir: dir,
		Options:   &downloaders.DownloadOptions{NonInteractive: true},
	}

	result, err := d.Download(ctx, req)
	if err != nil {
		t.Fatalf("Download() error: %v", err)
	}
	if !result.Success {
		t.Fatalf("Download() Success=false")
	}
	got, _ := os.ReadFile(filepath.Join(dir, "file.txt"))
	if string(got) != newBody {
		t.Errorf("NonInteractive should overwrite: got %q, want %q", string(got), newBody)
	}
}

// TestDownload_ContentDispositionOnGET reproduces the case where the server
// advertises the real filename only on the GET response (e.g. a storage backend
// reached via redirect), not on the pre-fetch HEAD. The downloaded file must be
// named after the Content-Disposition filename, not the URL path basename.
func TestDownload_ContentDispositionOnGET(t *testing.T) {
	const body = "payload"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// HEAD intentionally omits Content-Disposition; only GET sets it.
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Disposition", `attachment; filename="real_name.zip"`)
			_, _ = w.Write([]byte(body))
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	d := New(WithTimeout(5 * time.Second))
	req := &downloaders.DownloadRequest{
		ID:        srv.URL + "/6154417", // extensionless basename, like a Dataverse datafile id
		OutputDir: dir,
		Options:   &downloaders.DownloadOptions{NonInteractive: true},
	}

	result, err := d.Download(context.Background(), req)
	if err != nil {
		t.Fatalf("Download() error: %v", err)
	}
	if !result.Success {
		t.Fatalf("Download() Success=false, errors: %v", result.Errors)
	}

	// File should be renamed to the Content-Disposition filename.
	got, err := os.ReadFile(filepath.Join(dir, "real_name.zip"))
	if err != nil {
		t.Fatalf("expected file named after Content-Disposition: %v", err)
	}
	if string(got) != body {
		t.Errorf("content = %q, want %q", string(got), body)
	}
	// The URL-basename fallback must NOT be left behind.
	if _, err := os.Stat(filepath.Join(dir, "6154417")); err == nil {
		t.Error("stale URL-basename file should not exist after rename")
	}
	if len(result.Files) != 1 || filepath.Base(result.Files[0].Path) != "real_name.zip" {
		t.Errorf("result file path = %+v, want basename real_name.zip", result.Files)
	}
}

// TestDownload_ContentDispositionFromCacheHit verifies that the
// Content-Disposition filename survives a cache hit, where no HTTP GET occurs
// and the filename must be recovered from the cache index.
func TestDownload_ContentDispositionFromCacheHit(t *testing.T) {
	const body = "payload"
	getCount := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getCount++
			w.Header().Set("Content-Disposition", `attachment; filename="real_name.zip"`)
			_, _ = w.Write([]byte(body))
		}
	}))
	defer srv.Close()

	c, err := cache.Open(cache.Config{Dir: t.TempDir(), LinkStrategy: cache.StrategyCopy})
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	defer c.Close()
	ctx := cache.WithCache(context.Background(), c)

	d := New(WithTimeout(5 * time.Second))
	url := srv.URL + "/6154417"

	// First download: cache miss, performs the GET, records the filename.
	dir1 := t.TempDir()
	r1, err := d.Download(ctx, &downloaders.DownloadRequest{
		ID: url, OutputDir: dir1,
		Options: &downloaders.DownloadOptions{NonInteractive: true},
	})
	if err != nil || !r1.Success {
		t.Fatalf("first Download failed: err=%v result=%+v", err, r1)
	}
	if _, err := os.Stat(filepath.Join(dir1, "real_name.zip")); err != nil {
		t.Fatalf("first download not named from Content-Disposition: %v", err)
	}
	if getCount != 1 {
		t.Fatalf("expected 1 GET on miss, got %d", getCount)
	}

	// Second download into a fresh dir: cache hit (no GET) must still produce
	// the Content-Disposition filename, not the URL basename.
	dir2 := t.TempDir()
	r2, err := d.Download(ctx, &downloaders.DownloadRequest{
		ID: url, OutputDir: dir2,
		Options: &downloaders.DownloadOptions{NonInteractive: true},
	})
	if err != nil || !r2.Success {
		t.Fatalf("second Download failed: err=%v result=%+v", err, r2)
	}
	if getCount != 1 {
		t.Errorf("expected no further GET on cache hit, got %d total", getCount)
	}
	if len(r2.Files) != 1 || !r2.Files[0].CacheHit {
		t.Errorf("expected a cache hit on second download, got %+v", r2.Files)
	}
	if _, err := os.Stat(filepath.Join(dir2, "real_name.zip")); err != nil {
		t.Errorf("cache-hit download not named from Content-Disposition: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir2, "6154417")); err == nil {
		t.Error("stale URL-basename file should not exist after cache-hit rename")
	}
}

func TestFilenameFromURL(t *testing.T) {
	tests := []struct {
		rawURL string
		want   string
	}{
		{"https://example.com/data.csv", "data.csv"},
		{"https://example.com/path/to/file.h5ad", "file.h5ad"},
		{"https://example.com/", "example.com"},
		{"https://example.com", "example.com"},
		{"not-a-url", "not-a-url"}, // url.Parse succeeds; base of the path is used
	}
	for _, tt := range tests {
		t.Run(tt.rawURL, func(t *testing.T) {
			got := filenameFromURL(tt.rawURL)
			if got != tt.want {
				t.Errorf("filenameFromURL(%q) = %q, want %q", tt.rawURL, got, tt.want)
			}
		})
	}
}

func TestNormalizeURL(t *testing.T) {
	tests := []struct {
		name   string
		rawURL string
		want   string
	}{
		{
			"figshare web host rewritten to api host",
			"https://figshare.com/ndownloader/files/44477939",
			"https://ndownloader.figshare.com/files/44477939",
		},
		{
			"figshare www prefix rewritten",
			"https://www.figshare.com/ndownloader/files/44477939",
			"https://ndownloader.figshare.com/files/44477939",
		},
		{
			"figshare api host left unchanged",
			"https://ndownloader.figshare.com/files/44477939",
			"https://ndownloader.figshare.com/files/44477939",
		},
		{
			"non-ndownloader figshare path left unchanged",
			"https://figshare.com/articles/dataset/foo/24049200",
			"https://figshare.com/articles/dataset/foo/24049200",
		},
		{
			"unrelated host left unchanged",
			"https://example.com/ndownloader/files/1",
			"https://example.com/ndownloader/files/1",
		},
		{
			"unparseable url returned verbatim",
			"://not a url",
			"://not a url",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := normalizeURL(tt.rawURL); got != tt.want {
				t.Errorf("normalizeURL(%q) = %q, want %q", tt.rawURL, got, tt.want)
			}
		})
	}
}

func TestOptions(t *testing.T) {
	d := New(WithVerbose(true), WithTimeout(30*time.Second))
	if !d.verbose {
		t.Error("WithVerbose(true) not applied")
	}
	// The timeout is a stall limit on the transport, not a cap on the request.
	if d.client.Timeout != 0 || d.client.Transport == nil {
		t.Errorf("WithTimeout should install the idle-timeout transport, got Timeout=%v", d.client.Timeout)
	}
}
