package sra

import (
	"context"
	"crypto/md5" // #nosec G501 -- matches ENA-provided checksum format
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btraven00/hapiq/pkg/cache"
	"github.com/btraven00/hapiq/pkg/downloaders"
)

// TestSRADownloadWithMD5HonorsCache verifies that SRADownloader.downloadWithMD5
// — which implements its own inline cache flow rather than delegating to
// common.Fetch — honors the blob cache across runs.
func TestSRADownloadWithMD5HonorsCache(t *testing.T) {
	const blobPath = "/vol1/fastq/SRR000001/SRR000001.fastq.gz"
	content := []byte("SRA blob content for cache contract test")
	sum := md5.Sum(content) // #nosec G401 -- test fixture md5
	expectedMD5 := hex.EncodeToString(sum[:])

	var hits int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == blobPath {
			atomic.AddInt64(&hits, 1)
		}
		_, _ = w.Write(content)
	}))
	t.Cleanup(srv.Close)

	c, err := cache.Open(cache.Config{Dir: t.TempDir(), LinkStrategy: cache.StrategyHardlink})
	if err != nil {
		t.Fatalf("cache.Open: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	d := NewSRADownloader()
	ctx := cache.WithCache(context.Background(), c)
	url := srv.URL + blobPath

	dest1 := filepath.Join(t.TempDir(), "out.fastq.gz")
	fi1, err := d.downloadWithMD5(ctx, url, dest1, expectedMD5)
	if err != nil {
		t.Fatalf("run 1: %v", err)
	}
	if fi1.CacheHit {
		t.Fatal("run 1: expected cache miss")
	}
	if got, _ := os.ReadFile(dest1); string(got) != string(content) {
		t.Fatal("run 1: content mismatch")
	}
	if _, err := os.Stat(dest1 + ".part"); !os.IsNotExist(err) {
		t.Fatalf("run 1: .part left behind (stat err=%v)", err)
	}
	if h := atomic.LoadInt64(&hits); h != 1 {
		t.Fatalf("run 1: expected 1 server hit, got %d", h)
	}

	dest2 := filepath.Join(t.TempDir(), "out.fastq.gz")
	fi2, err := d.downloadWithMD5(ctx, url, dest2, expectedMD5)
	if err != nil {
		t.Fatalf("run 2: %v", err)
	}
	if !fi2.CacheHit {
		t.Fatal("run 2: expected cache hit")
	}
	if got, _ := os.ReadFile(dest2); string(got) != string(content) {
		t.Fatal("run 2: content mismatch")
	}
	if h := atomic.LoadInt64(&hits); h != 1 {
		t.Fatalf("run 2: cache hit must not contact server; total hits=%d", h)
	}
}

// TestSRADownloadWithMD5NoCache verifies the function still works without a
// cache attached to ctx.
func TestSRADownloadWithMD5NoCache(t *testing.T) {
	content := []byte("SRA blob content")
	sum := md5.Sum(content) // #nosec G401 -- test fixture md5
	expectedMD5 := hex.EncodeToString(sum[:])

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(content)
	}))
	t.Cleanup(srv.Close)

	d := NewSRADownloader()
	dest := filepath.Join(t.TempDir(), "out.fastq.gz")
	fi, err := d.downloadWithMD5(context.Background(), srv.URL+"/blob", dest, expectedMD5)
	if err != nil {
		t.Fatalf("no-cache: %v", err)
	}
	if fi.CacheHit {
		t.Fatal("no-cache: must not report CacheHit")
	}
	if got, _ := os.ReadFile(dest); string(got) != string(content) {
		t.Fatal("no-cache: content mismatch")
	}
}

// A transfer cut off mid-body on every attempt is an error, leaves nothing at
// dest and keeps the .part for a later run.
func TestSRADownloadWithMD5Truncated(t *testing.T) {
	fastRetry(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "100")
		_, _ = w.Write([]byte("abc"))
	}))
	t.Cleanup(srv.Close)

	dest := filepath.Join(t.TempDir(), "out.fastq.gz")
	if _, err := NewSRADownloader().downloadWithMD5(context.Background(), srv.URL+"/blob", dest, ""); err == nil {
		t.Fatal("truncated transfer: want an error")
	}
	if _, err := os.Stat(dest); !os.IsNotExist(err) {
		t.Fatalf("truncated file left at dest (stat err=%v)", err)
	}
	if _, err := os.Stat(dest + ".part"); err != nil {
		t.Fatalf(".part not kept: %v", err)
	}
}

// rewriteTransport sends every request to srv, whatever host it names.
type rewriteTransport struct{ srv *httptest.Server }

func (t rewriteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.URL.Scheme, r.URL.Host = "http", strings.TrimPrefix(t.srv.URL, "http://")
	return http.DefaultTransport.RoundTrip(r)
}

// A file already on disk under SkipExisting comes back as Skipped and counted.
func TestSRADownloadSkipExistingReportsFile(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/ena/portal/api/filereport" {
			t.Errorf("unexpected fetch %s", r.URL)
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte("run_accession\tfastq_ftp\tfastq_md5\tfastq_bytes\n" +
			"SRR1\tftp.sra.ebi.ac.uk/vol1/SRR1/SRR1_1.fastq.gz\tabc\t4\n"))
	}))
	t.Cleanup(srv.Close)

	out := t.TempDir()
	target := filepath.Join(out, "SRR1", "SRR1_1.fastq.gz")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte("have"), 0o644); err != nil {
		t.Fatal(err)
	}

	d := NewSRADownloader(WithVerbose(true))
	d.client = &http.Client{Transport: rewriteTransport{srv}}
	res, err := d.Download(context.Background(), &downloaders.DownloadRequest{
		ID: "SRR1", OutputDir: out, Options: &downloaders.DownloadOptions{SkipExisting: true, IncludeRaw: true},
	})
	if err != nil || !res.Success {
		t.Fatalf("err=%v errors=%v", err, res.Errors)
	}
	if len(res.Files) != 1 || !res.Files[0].Skipped || res.Files[0].Path != target || res.FilesSkipped != 1 {
		t.Fatalf("files=%+v skipped=%d, want one skipped %s", res.Files, res.FilesSkipped, target)
	}
}

// A filereport that fails once with 500 is retried, not reported as an error.
func TestFetchRunInfoRetries500(t *testing.T) {
	b, m := retryBackoff, retryMaxBackoff
	retryBackoff, retryMaxBackoff = time.Millisecond, time.Millisecond
	t.Cleanup(func() { retryBackoff, retryMaxBackoff = b, m })

	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls == 1 {
			http.Error(w, "busy", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte("run_accession\tfastq_ftp\tfastq_md5\tfastq_bytes\n" +
			"SRR1\tftp.sra.ebi.ac.uk/vol1/SRR1/SRR1_1.fastq.gz\tabc\t4\n"))
	}))
	t.Cleanup(srv.Close)

	d := NewSRADownloader()
	d.client = &http.Client{Transport: rewriteTransport{srv}}
	runs, err := d.fetchRunInfo(context.Background(), "SRR1")
	if err != nil || len(runs) != 1 || calls != 2 {
		t.Fatalf("runs=%v err=%v calls=%d, want 1 run after 2 calls", runs, err, calls)
	}
}
