package scperturb

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/btraven00/hapiq/pkg/downloaders"
)

// TestDownloadSkipExistingRecordsWitness: a file already on disk is listed
// as skipped in the result, still listed in hapiq.json, and not counted as
// downloaded there (FileWitness.Skipped is not serialized).
func TestDownloadSkipExistingRecordsWitness(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("Full index,Publication index,Zenodo ID,File Extension\nFoo2020_a,Foo2020,123,h5ad\n"))
	}))
	defer srv.Close()
	target, _ := url.Parse(srv.URL)

	d := NewScPerturbDownloader(WithVerbose(true))
	d.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		return http.DefaultTransport.RoundTrip(r)
	})}

	out := t.TempDir()
	existing := filepath.Join(out, "Foo2020_a.h5ad")
	if err := os.MkdirAll(filepath.Dir(existing), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(existing, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	res, err := d.Download(context.Background(), &downloaders.DownloadRequest{
		ID: "Foo2020", OutputDir: out,
		Options:  &downloaders.DownloadOptions{SkipExisting: true},
		Metadata: &downloaders.Metadata{ID: "Foo2020"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.FilesSkipped != 1 || len(res.Files) != 1 || !res.Files[0].Skipped || res.Files[0].Path != existing {
		t.Fatalf("want one skipped file %s, got skipped=%d files=%+v", existing, res.FilesSkipped, res.Files)
	}

	raw, err := os.ReadFile(filepath.Join(out, "hapiq.json"))
	if err != nil {
		t.Fatal(err)
	}
	var w downloaders.WitnessFile
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	if len(w.Files) != 1 || filepath.Join(out, w.Files[0].Path) != existing || w.DownloadStats.FilesDownloaded != 0 {
		t.Fatalf("witness: files=%+v stats=%+v", w.Files, w.DownloadStats)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// TestGetMetadataTotalSizeFromServer: the total is what the server reports
// for each file, not a per-file placeholder.
func TestGetMetadataTotalSizeFromServer(t *testing.T) {
	catalogOnce = sync.Once{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".h5ad") {
			w.Header().Set("Content-Length", "1234")
			return
		}
		_, _ = w.Write([]byte("Full index,Publication index,Zenodo ID,File Extension\nFoo2020_a,Foo2020,123,h5ad\nFoo2020_b,Foo2020,123,h5ad\n"))
	}))
	defer srv.Close()
	target, _ := url.Parse(srv.URL)

	d := NewScPerturbDownloader()
	d.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		r.URL.Scheme, r.URL.Host = target.Scheme, target.Host
		return http.DefaultTransport.RoundTrip(r)
	})}

	meta, err := d.GetMetadata(context.Background(), "Foo2020")
	if err != nil {
		t.Fatal(err)
	}
	if meta.TotalSize != 2*1234 {
		t.Fatalf("TotalSize = %d, want %d", meta.TotalSize, 2*1234)
	}
}
