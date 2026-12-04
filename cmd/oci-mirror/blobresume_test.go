package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

func TestBlobSameFlightResume(t *testing.T) {
	const (
		registry = "quay.example.com"
		etag     = `"version-1"`
		prefix   = 19
		quarter  = 1 << 18
	)
	blob := strings.Repeat("0123456789abcdefg", (1<<20)/17+64)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(blob)))
	canonical := "/v2/team/image/blobs/" + digest
	type suffix struct {
		bytes      int
		requestErr error
		readErr    error
		invalid    bool
	}
	for _, tc := range []struct {
		name     string
		suffixes []suffix
		succeeds bool
	}{
		{
			name: "three_retries_without_progress",
			suffixes: []suffix{
				{requestErr: io.ErrUnexpectedEOF},
				{}, // Clean EOF before any of the declared suffix bytes.
				{readErr: io.ErrUnexpectedEOF},
			},
		},
		{
			name: "one_byte_below_progress_threshold",
			suffixes: []suffix{
				{bytes: quarter, readErr: io.ErrUnexpectedEOF},
				{bytes: quarter},
				{bytes: 2*quarter - 1, readErr: io.ErrUnexpectedEOF},
			},
		},
		{
			name: "one_mib_progress_allows_fourth_retry",
			suffixes: []suffix{
				{bytes: quarter, readErr: io.ErrUnexpectedEOF},
				{bytes: quarter},
				{bytes: 2 * quarter, readErr: io.ErrUnexpectedEOF},
				{bytes: len(blob) - prefix - 4*quarter},
			},
			succeeds: true,
		},
		{
			name: "invalid_206_is_terminal_without_appending",
			suffixes: []suffix{
				{bytes: 3, readErr: io.ErrUnexpectedEOF},
				{invalid: true},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, err := resolveRepository(registry + "/team/image")
			if err != nil {
				t.Fatal(err)
			}
			key := cacheKey{cacheScope: repositoryScope(repo), reference: digest}
			started := make(chan struct{})
			requests, offset := 0, 0
			var invalidBody *strings.Reader
			transport := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}
				if r.URL.RequestURI() == "/v2/" {
					return resp, nil
				}
				attempt := requests
				requests++
				if attempt > len(tc.suffixes) {
					return nil, fmt.Errorf("unexpected upstream request %d: %s %s (Range %q)", attempt+1, r.Method, r.URL, r.Header.Get("Range"))
				}
				wantRange, wantIfRange := "", ""
				if attempt > 0 {
					wantRange, wantIfRange = fmt.Sprintf("bytes=%d-", offset), etag
				}
				if r.Method != http.MethodGet || r.URL.Host != registry || r.URL.RequestURI() != canonical ||
					r.Header.Get("Range") != wantRange || r.Header.Get("If-Range") != wantIfRange {
					t.Errorf("upstream request = %s %s (Range %q, If-Range %q); want GET %s%s (Range %q, If-Range %q)",
						r.Method, r.URL, r.Header.Get("Range"), r.Header.Get("If-Range"), registry, canonical, wantRange, wantIfRange)
					return nil, errors.New("bad fixture request")
				}
				if attempt == 1 {
					// Hold the first retry until the same downstream GET is streaming.
					select {
					case <-started:
					case <-r.Context().Done():
						t.Error("downstream GET did not start streaming before first retry completed")
						return nil, r.Context().Err()
					}
				}
				step := suffix{bytes: prefix, readErr: io.ErrUnexpectedEOF}
				if attempt > 0 {
					step = tc.suffixes[attempt-1]
					if step.requestErr != nil {
						return nil, step.requestErr
					}
					resp.StatusCode = http.StatusPartialContent
					start := offset
					if step.invalid {
						start-- // Overlaps the staged prefix; a 206 must begin exactly at offset.
					}
					resp.Header.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(blob)-1, len(blob)))
				}
				resp.Header.Set("ETag", etag)
				resp.ContentLength = int64(len(blob) - offset)
				if step.invalid {
					invalidBody = strings.NewReader(blob[offset:])
					resp.Body = io.NopCloser(invalidBody)
					return resp, nil
				}
				var body io.Reader = strings.NewReader(blob[offset : offset+step.bytes])
				offset += step.bytes
				if step.readErr != nil {
					body = io.MultiReader(body, iotest.ErrReader(step.readErr))
				}
				resp.Body = io.NopCloser(body)
				return resp, nil
			})
			cache, err := newMirrorCache(t.Context(), t.TempDir(), transport, cacheLimits{
				manifestBytes: 4096, manifestEntries: 16, blobBytes: int64(len(blob)), blobEntries: 1,
				stagingBytes: int64(len(blob)), upstreamStagingBytes: int64(len(blob)), fetches: 1, upstreamFetches: 1,
				blobDownloadTimeout: 5 * time.Second,
			}, upstreamLimits{registries: 1, scopes: 1, burst: 16, requestsPerSecond: 100}, upstreamAuth{})
			if err != nil {
				t.Fatal(err)
			}
			defer cache.close()

			w := &blobResumeRecorder{ResponseRecorder: httptest.NewRecorder(), started: started}
			abort := func() (recovered any) {
				defer func() { recovered = recover() }()
				r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, canonical, nil)
				cache.serveBlob(w, r, repo, digest, nil)
				return nil
			}()
			if want := 1 + len(tc.suffixes); requests != want {
				t.Errorf("upstream requests = %d; want %d (one initial GET)", requests, want)
			}
			if w.Code != http.StatusOK || w.Header().Get("Content-Length") != strconv.Itoa(len(blob)) {
				t.Errorf("downstream status = %d, Content-Length = %q; want 200 and %d", w.Code, w.Header().Get("Content-Length"), len(blob))
			}
			got := w.Body.String()
			if tc.succeeds {
				if abort != nil || got != blob {
					t.Errorf("downstream GET delivered %d bytes (content match %t, panic %v); want %d verified bytes", len(got), got == blob, abort, len(blob))
				}
				f, err := cache.blobs.open(t.Context(), key)
				if err != nil {
					t.Fatal(err)
				}
				defer f.Close()
				cached, err := io.ReadAll(f)
				if err != nil || string(cached) != blob {
					t.Errorf("published blob delivered %d bytes (content match %t, error %v); want %d verified bytes", len(cached), string(cached) == blob, err, len(blob))
				}
				return
			}

			if abort != http.ErrAbortHandler || len(got) < prefix || len(got) > offset || !strings.HasPrefix(blob, got) {
				t.Errorf("downstream GET delivered %d bytes (panic %v); want only a staged prefix of the blob before abort", len(got), abort)
			}
			if invalidBody != nil && invalidBody.Len() != len(blob)-offset {
				t.Errorf("invalid 206 body consumed %d bytes; want it rejected before copying any bytes", len(blob)-offset-invalidBody.Len())
			}
			f, err := cache.blobs.open(t.Context(), key)
			if err == nil {
				_ = f.Close()
			}
			if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("failed flight cache open error = %v; want not exist", err)
			}
		})
	}
}

type blobResumeRecorder struct {
	*httptest.ResponseRecorder
	started chan struct{}
}

func (w *blobResumeRecorder) Write(p []byte) (int, error) {
	n, err := w.ResponseRecorder.Write(p)
	if w.started != nil {
		close(w.started)
		w.started = nil
	}
	return n, err
}
