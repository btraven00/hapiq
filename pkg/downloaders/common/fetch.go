package common

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/btraven00/hapiq/pkg/cache"
)

// Tunables for polling a server that answers 202 Accepted, meaning the resource
// is being generated server-side (e.g. figshare large-file downloads). The GET
// is re-issued after a growing backoff until a final status arrives, the budget
// is exhausted, or the context is cancelled. Declared as vars so tests can
// shrink the delays.
var (
	acceptedInitialBackoff = 2 * time.Second
	acceptedMaxBackoff     = 30 * time.Second
	acceptedMaxRetries     = 30
)

// FetchOptions parameterises Fetch.
type FetchOptions struct {
	// Client is the HTTP client to use on cache miss. Defaults to http.DefaultClient.
	Client *http.Client
	// ExtraHeaders are added to the outbound request on cache miss.
	ExtraHeaders map[string]string
}

// FetchResult is returned by Fetch.
type FetchResult struct {
	// ContentType is the HTTP Content-Type header value (empty on cache hit).
	ContentType string
	// SHA256 is the hex-encoded sha256 of the file content.
	SHA256 string
	// Filename is the filename advertised by the GET response's
	// Content-Disposition header, if any (empty on cache hit or when the
	// server provides none). Callers may use it to rename the destination,
	// since the final filename is often only revealed after redirects that a
	// pre-fetch HEAD request does not expose.
	Filename string
	// PeerURL is the base URL of the LAN peer that served this file, or ""
	// when the bytes came from the local cache or the origin URL.
	PeerURL string
	// N is the number of bytes in the file.
	N int64
	// Hit is true when the file did not come from its origin server — either
	// the local cache or a peer cache supplied it.
	Hit bool
}

// Fetch downloads rawURL to destPath, consulting the local cache when one is
// attached to ctx. On a cache hit the blob is materialized without a network
// round-trip. On a miss the response is streamed to a tmp file while computing
// sha256 in parallel; if a cache is present the blob is promoted before
// materializing to destPath.
func Fetch(ctx context.Context, rawURL, destPath string, opts FetchOptions) (FetchResult, error) {
	client := opts.Client
	if client == nil {
		client = http.DefaultClient
	}

	c := cache.FromContext(ctx)

	// ── cache hit path ────────────────────────────────────────────────────────
	if c != nil {
		hash, size, hit, err := c.Get(ctx, rawURL)
		if err != nil {
			return FetchResult{}, fmt.Errorf("cache get: %w", err)
		}
		if hit {
			if err := c.Materialize(hash, destPath); err != nil {
				return FetchResult{}, fmt.Errorf("materialize: %w", err)
			}
			// No HTTP response on a hit; recover the filename recorded at store time
			// so callers can still name the file by its Content-Disposition.
			cachedName, _ := c.Filename(ctx, rawURL)
			return FetchResult{
				SHA256:   hash,
				N:        size,
				Filename: cachedName,
				Hit:      true,
			}, nil
		}
	}

	// ── LAN peer path ─────────────────────────────────────────────────────────
	// A peer is just another hapiq cache. Because blobs are addressed by
	// sha256 and verified below, consulting an untrusted peer is safe: the
	// worst case is a wasted round-trip and a fall through to the origin.
	if peers := cache.PeersFromContext(ctx); peers.Len() > 0 {
		if res, ok := fetchFromPeers(ctx, peers, rawURL, destPath, c); ok {
			return res, nil
		}
	}

	// ── cache miss / no-cache path ────────────────────────────────────────────
	var tmpPath string
	var sha256hex string
	var contentType string
	var filename string
	var n int64

	if c != nil {
		// Stream to a tmp file inside the cache dir so promotion is an atomic rename.
		tmpFile, err := c.NewTmpFile()
		if err != nil {
			return FetchResult{}, fmt.Errorf("create tmp: %w", err)
		}
		tmpPath = tmpFile.Name()

		n, sha256hex, contentType, filename, err = fetchToFile(ctx, client, rawURL, opts.ExtraHeaders, tmpFile)
		if closeErr := tmpFile.Close(); closeErr != nil && err == nil {
			err = closeErr
		}
		if err != nil {
			_ = os.Remove(tmpPath)
			return FetchResult{}, err
		}

		if err := c.Put(ctx, rawURL, tmpPath, sha256hex); err != nil {
			// Quota or disk error: fall through to direct write without cache.
			_, _ = fmt.Fprintf(os.Stderr, "cache: warning: skipping cache: %v\n", err)
			// tmpPath was either removed by Put or still exists; clean up.
			_ = os.Remove(tmpPath)
			return directFetch(ctx, client, rawURL, destPath, opts.ExtraHeaders)
		}

		// Persist the resolved filename so a later cache hit can reproduce it.
		_ = c.RecordFilename(ctx, rawURL, filename)

		if err := c.Materialize(sha256hex, destPath); err != nil {
			return FetchResult{}, fmt.Errorf("materialize: %w", err)
		}
	} else {
		// No cache: stream directly to destPath.
		f, err := os.Create(filepath.Clean(destPath)) // #nosec G304 -- caller-controlled destination
		if err != nil {
			return FetchResult{}, err
		}
		n, sha256hex, contentType, filename, err = fetchToFile(ctx, client, rawURL, opts.ExtraHeaders, f)
		_ = f.Close()
		if err != nil {
			_ = os.Remove(destPath)
			return FetchResult{}, err
		}
	}

	return FetchResult{
		ContentType: contentType,
		SHA256:      sha256hex,
		Filename:    filename,
		N:           n,
		Hit:         false,
	}, nil
}

// fetchFromPeers resolves rawURL against the peer set and, on a hit, streams the
// blob to destPath. It reports false for every failure — a peer is an
// optimisation, never a reason for a download to fail.
func fetchFromPeers(ctx context.Context, peers *cache.Peers, rawURL, destPath string, c *cache.Cache) (FetchResult, bool) {
	hit, ok := peers.Resolve(ctx, rawURL)
	if !ok {
		return FetchResult{}, false
	}

	// A magnet is tried first and is strictly optional: any failure falls
	// through to the same peer's HTTP blob below.
	if hit.Magnet != "" {
		if res, ok := fetchViaMagnet(ctx, peers, hit, rawURL, destPath, c); ok {
			return res, true
		}
	}

	client := peers.Client()
	headers := peers.Headers()

	// Without a local cache there is nothing to promote into, so stream
	// straight to the destination and verify before keeping it.
	if c == nil {
		f, err := os.Create(filepath.Clean(destPath)) // #nosec G304 -- caller-controlled destination
		if err != nil {
			return FetchResult{}, false
		}
		n, gotHash, _, _, err := streamToFile(ctx, client, hit.BlobURL(), headers, f)
		_ = f.Close()
		if err != nil || gotHash != hit.SHA256 {
			warnPeer(hit, err, gotHash)
			_ = os.Remove(destPath)
			return FetchResult{}, false
		}
		return FetchResult{SHA256: gotHash, Filename: hit.Filename, N: n, Hit: true, PeerURL: hit.Base}, true
	}

	tmpFile, err := c.NewTmpFile()
	if err != nil {
		return FetchResult{}, false
	}
	tmpPath := tmpFile.Name()

	n, gotHash, _, _, err := streamToFile(ctx, client, hit.BlobURL(), headers, tmpFile)
	if closeErr := tmpFile.Close(); closeErr != nil && err == nil {
		err = closeErr
	}
	if err != nil || gotHash != hit.SHA256 {
		warnPeer(hit, err, gotHash)
		_ = os.Remove(tmpPath)
		return FetchResult{}, false
	}

	return keepPeerFile(ctx, c, hit, rawURL, tmpPath, destPath, n)
}

// warnPeer reports why a peer was skipped. A hash mismatch is worth shouting
// about: it means that peer is serving corrupt or forged content.
func warnPeer(hit cache.PeerHit, err error, gotHash string) {
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "cache: peer %s failed, falling back: %v\n", hit.Base, err)
		return
	}
	_, _ = fmt.Fprintf(os.Stderr, "cache: peer %s served content hashing to %s, expected %s — ignoring peer\n",
		hit.Base, gotHash, hit.SHA256)
}

// directFetch streams rawURL directly to destPath without cache involvement.
func directFetch(ctx context.Context, client *http.Client, rawURL, destPath string, extra map[string]string) (FetchResult, error) {
	f, err := os.Create(filepath.Clean(destPath)) // #nosec G304 -- caller-controlled destination
	if err != nil {
		return FetchResult{}, err
	}
	n, sha256hex, ct, filename, err := fetchToFile(ctx, client, rawURL, extra, f)
	_ = f.Close()
	if err != nil {
		_ = os.Remove(destPath)
		return FetchResult{}, err
	}
	return FetchResult{ContentType: ct, SHA256: sha256hex, Filename: filename, N: n}, nil
}

// streamToFile makes a GET request and copies the body into w, computing sha256
// as it goes. Returns (bytes written, sha256hex, Content-Type, filename, error),
// where filename is parsed from the GET response's Content-Disposition header
// (empty when the server provides none). The GET response is authoritative: it
// reflects the final hop after any redirects, which a pre-fetch HEAD often does
// not (e.g. storage backends that only set Content-Disposition on the redirect
// target).
func streamToFile(ctx context.Context, client *http.Client, rawURL string, extra map[string]string, w io.Writer) (int64, string, string, string, error) {
	resp, err := getWaitingForReady(ctx, client, rawURL, extra)
	if err != nil {
		return 0, "", "", "", err
	}
	return copyBody(rawURL, resp, w)
}

// copyBody checks a full-content GET response and copies its body into w,
// hashing as it goes. It closes the body.
func copyBody(rawURL string, resp *http.Response, w io.Writer) (int64, string, string, string, error) {
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusForbidden {
		return 0, "", "", "", fmt.Errorf("HTTP 403 for %s (the server refused this client; some publishers block scripted downloads, so fetch it in a browser)", rawURL)
	}
	if resp.StatusCode != http.StatusOK {
		return 0, "", "", "", fmt.Errorf("HTTP %d for %s", resp.StatusCode, rawURL)
	}

	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(w, h), resp.Body)
	if err != nil {
		return 0, "", "", "", fmt.Errorf("read body: %w", err)
	}

	filename := FilenameFromContentDisposition(resp.Header.Get("Content-Disposition"))
	return n, hex.EncodeToString(h.Sum(nil)), resp.Header.Get("Content-Type"), filename, nil
}

// getWaitingForReady issues a GET for rawURL, transparently polling while the
// server answers 202 Accepted (the resource is still being generated). It
// returns the first response whose status is not 202, an error if the polling
// budget is exhausted while still 202, or the context error on cancellation.
// The caller owns resp.Body.
func getWaitingForReady(ctx context.Context, client *http.Client, rawURL string, extra map[string]string) (*http.Response, error) {
	backoff := acceptedInitialBackoff
	for attempt := 0; ; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "GET", rawURL, http.NoBody)
		if err != nil {
			return nil, err
		}
		// Without an Accept header Cloudflare treats the GET as a page view and
		// injects its analytics <script> into HTML files (seen on 10x's
		// web_summary.html: +361 bytes, md5 mismatch). */* gets the stored bytes.
		req.Header.Set("Accept", "*/*")
		for k, v := range extra {
			req.Header.Set(k, v)
		}

		resp, err := DoWithRetry(client, req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusAccepted {
			return resp, nil
		}

		// 202: resource not ready yet. Drain and close the body so the
		// connection can be reused, then back off before retrying.
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		if attempt >= acceptedMaxRetries {
			// ponytail: a bot challenge (Dataverse's firewall answers 202 with an
			// empty body) looks the same as a file being prepared, so name both.
			return nil, fmt.Errorf("server still returns HTTP 202 after %d attempts for %s: "+
				"either the file is still being prepared, or the server is serving a bot "+
				"challenge (Dataverse does this) and will not send the file to this network",
				attempt+1, rawURL)
		}

		_, _ = fmt.Fprintf(os.Stderr, "waiting for server to prepare %s (HTTP 202), retrying in %s...\n", rawURL, backoff)

		timer := time.NewTimer(backoff)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}

		if backoff *= 2; backoff > acceptedMaxBackoff {
			backoff = acceptedMaxBackoff
		}
	}
}

// retryBackoff is the wait before the first retry in DoWithRetry; it doubles
// per attempt. A var so tests can shrink it.
var retryBackoff = time.Second

// DoWithRetry sends a body-less request, retrying up to twice when no response
// arrives at all (TLS handshake timeout, connection reset, DNS hiccup). Any
// HTTP response, whatever its status, is returned as is.
// ponytail: transport errors only; a transfer that dies mid-body is not
// retried here, that needs resume (Range) support.
func DoWithRetry(client *http.Client, req *http.Request) (*http.Response, error) {
	ctx := req.Context()
	backoff := retryBackoff
	for attempt := 1; ; attempt++ {
		resp, err := client.Do(req) // #nosec G704 -- the caller chose the URL; this replaces a plain client.Do
		if err == nil || attempt == 3 || ctx.Err() != nil {
			return resp, err
		}
		_, _ = fmt.Fprintf(os.Stderr, "request failed (%v), retrying in %s...\n", err, backoff)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// ProbeSize asks for rawURL's size with a HEAD. When HEAD gives none (refused,
// or a redirect to storage that signs URLs for GET only, as ENCODE's S3 does),
// it asks for byte 0 and reads the total from Content-Range.
func ProbeSize(ctx context.Context, client *http.Client, rawURL string) (int64, error) {
	var last error
	for _, method := range []string{http.MethodHead, http.MethodGet} {
		req, err := http.NewRequestWithContext(ctx, method, rawURL, http.NoBody)
		if err != nil {
			return 0, err
		}
		if method == http.MethodGet {
			req.Header.Set("Range", "bytes=0-0")
		}
		resp, err := DoWithRetry(client, req)
		if err != nil {
			last = err
			continue
		}
		_ = resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusPartialContent:
			if _, total := ContentRange(resp.Header.Get("Content-Range")); total > 0 {
				return total, nil
			}
		case resp.StatusCode < 300 && resp.ContentLength > 0:
			return resp.ContentLength, nil
		}
		last = fmt.Errorf("%s: HTTP %d, no size given", method, resp.StatusCode)
	}
	return 0, last
}

// FilenameFromContentDisposition extracts the filename parameter from a
// Content-Disposition header value, returning "" if absent or unparseable.
func FilenameFromContentDisposition(cd string) string {
	if _, params, err := mime.ParseMediaType(cd); err == nil {
		return strings.TrimSpace(params["filename"])
	}
	return ""
}
