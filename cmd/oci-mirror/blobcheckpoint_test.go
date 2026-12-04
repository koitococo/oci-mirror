package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"testing/iotest"
)

func TestBlobCrossFlightCheckpoint(t *testing.T) {
	const (
		registry = "quay.example.com"
		blob     = "abcdef"
		etag     = `"version-1"`
		signed   = "/signed-blob?token=first-flight"
		fresh    = "/signed-blob?token=next-flight"
	)
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(blob)))
	canonical := "/v2/team/image/blobs/" + digest
	type exchange struct {
		uri, byteRange string
		status         int
		contentRange   string
		length         int64
		body           string
		responseETag   string
		location       string
	}
	full := exchange{uri: canonical, status: http.StatusOK, length: 6, body: blob}
	prefix := exchange{uri: canonical, status: http.StatusOK, length: 6, body: "ab"}
	failedResume := exchange{uri: canonical, byteRange: "bytes=2-"}
	suffix := exchange{uri: canonical, byteRange: "bytes=2-", status: http.StatusPartialContent, contentRange: "bytes 2-5/6", length: 4, body: "cdef"}
	failedAtFour := exchange{uri: canonical, byteRange: "bytes=4-"}
	for _, tc := range []struct {
		name    string
		flights [][]exchange
	}{
		{
			name: "starts next flight at canonical registry rather than prior redirect",
			flights: [][]exchange{
				{
					{uri: canonical, status: http.StatusTemporaryRedirect},
					{uri: signed, status: http.StatusOK, length: 6, body: "ab"},
					failedResume, failedResume, failedResume,
				},
				{
					{uri: canonical, byteRange: "bytes=2-", status: http.StatusTemporaryRedirect, location: fresh},
					{uri: fresh, byteRange: "bytes=2-", status: http.StatusPartialContent, contentRange: "bytes 2-5/6", length: 4, body: "cdef"},
				},
			},
		},
		{
			name: "invalid content range falls back to full GET",
			flights: [][]exchange{
				{prefix, failedResume, failedResume, failedResume},
				{{uri: canonical, byteRange: "bytes=2-", status: http.StatusPartialContent, contentRange: "bytes 1-5/6", length: 5, body: "bcdef"}, full},
			},
		},
		{
			name: "range ignored uses full response without another GET",
			flights: [][]exchange{
				{prefix, failedResume, failedResume, failedResume},
				{{uri: canonical, byteRange: "bytes=2-", status: http.StatusOK, length: 6, body: blob}},
			},
		},
		{
			name: "unsatisfiable range falls back to full GET",
			flights: [][]exchange{
				{prefix, failedResume, failedResume, failedResume},
				{{uri: canonical, byteRange: "bytes=2-", status: http.StatusRequestedRangeNotSatisfiable}, full},
			},
		},
		{
			name: "changed validator falls back to full GET",
			flights: [][]exchange{
				{prefix, failedResume, failedResume, failedResume},
				{{uri: canonical, byteRange: "bytes=2-", status: http.StatusPartialContent, contentRange: "bytes 2-5/6", length: 4, body: "cdef", responseETag: `"version-2"`}, full},
			},
		},
		{
			name: "weak ETag does not retain prefix",
			flights: [][]exchange{
				{{uri: canonical, status: http.StatusOK, length: 6, body: "ab", responseETag: `W/"version-1"`}},
				{full},
			},
		},
		{
			name: "failed retry before headers preserves checkpoint",
			flights: [][]exchange{
				{prefix, failedResume, failedResume, failedResume},
				{failedResume},
				{suffix},
			},
		},
		{
			name: "interrupted immediate suffix advances retained offset",
			flights: [][]exchange{
				{prefix, {uri: canonical, byteRange: "bytes=2-", status: http.StatusPartialContent, contentRange: "bytes 2-5/6", length: 4, body: "cd"}, failedAtFour, failedAtFour},
				{{uri: canonical, byteRange: "bytes=4-", status: http.StatusPartialContent, contentRange: "bytes 4-5/6", length: 2, body: "ef"}},
			},
		},
		{
			name: "digest mismatch discards checkpoint without publishing",
			flights: [][]exchange{
				{prefix, failedResume, failedResume, failedResume},
				{{uri: canonical, byteRange: "bytes=2-", status: http.StatusPartialContent, contentRange: "bytes 2-5/6", length: 4, body: "cdeg"}},
				{full},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, err := resolveRepository(registry + "/team/image")
			if err != nil {
				t.Fatal(err)
			}
			key := cacheKey{cacheScope: repositoryScope(repo), reference: digest}
			var pending []exchange
			transport := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
				resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}
				if r.URL.RequestURI() == "/v2/" {
					return resp, nil
				}
				if len(pending) == 0 {
					t.Fatalf("unexpected upstream request: %s %s (Range %q)", r.Method, r.URL, r.Header.Get("Range"))
				}
				step := pending[0]
				pending = pending[1:]
				wantIfRange := ""
				if step.byteRange != "" {
					wantIfRange = etag
				}
				if r.Method != http.MethodGet || r.URL.Host != registry || r.URL.RequestURI() != step.uri ||
					r.Header.Get("Range") != step.byteRange || r.Header.Get("If-Range") != wantIfRange {
					t.Fatalf("upstream request = %s %s (Range %q, If-Range %q); want GET %s%s (Range %q, If-Range %q)",
						r.Method, r.URL, r.Header.Get("Range"), r.Header.Get("If-Range"), registry, step.uri, step.byteRange, wantIfRange)
				}
				if step.status == 0 {
					return nil, io.ErrUnexpectedEOF
				}
				resp.StatusCode = step.status
				if step.status == http.StatusTemporaryRedirect {
					resp.Header.Set("Location", signed)
					if step.location != "" {
						resp.Header.Set("Location", step.location)
					}
					return resp, nil
				}
				resp.ContentLength = step.length
				resp.Header.Set("ETag", etag)
				if step.responseETag != "" {
					resp.Header.Set("ETag", step.responseETag)
				}
				if step.contentRange != "" {
					resp.Header.Set("Content-Range", step.contentRange)
				}
				var body io.Reader = strings.NewReader(step.body)
				if int64(len(step.body)) < step.length {
					body = io.MultiReader(body, iotest.ErrReader(io.ErrUnexpectedEOF))
				}
				resp.Body = io.NopCloser(body)
				return resp, nil
			})
			cache, err := newMirrorCache(t.Context(), t.TempDir(), transport, cacheLimits{
				manifestBytes: 4096, manifestEntries: 16, blobBytes: 4096, blobEntries: 16,
				stagingBytes: 6, upstreamStagingBytes: 6, fetches: 2, upstreamFetches: 2,
			}, upstreamLimits{registries: 1, scopes: 1, burst: 16, requestsPerSecond: 100}, upstreamAuth{})
			if err != nil {
				t.Fatal(err)
			}
			defer cache.close()

			for i, steps := range tc.flights {
				pending = steps
				_, err := cache.downloadBlob(repo, key, newBlobFlight())
				if len(pending) != 0 {
					t.Fatalf("flight %d skipped %d upstream requests (error: %v)", i+1, len(pending), err)
				}
				if i == len(tc.flights)-1 {
					if err != nil {
						t.Fatalf("final flight did not publish blob: %v", err)
					}
					break
				}
				if err == nil {
					t.Fatalf("flight %d unexpectedly succeeded", i+1)
				}
				f, openErr := cache.blobs.open(t.Context(), key)
				if openErr == nil {
					_ = f.Close()
				}
				if !errors.Is(openErr, os.ErrNotExist) {
					t.Fatalf("blob cache after failed flight %d: open error = %v; want not exist", i+1, openErr)
				}
			}
			f, err := cache.blobs.open(t.Context(), key)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			got, err := io.ReadAll(f)
			if err != nil || string(got) != blob {
				t.Fatalf("published blob = %q, %v; want %q", got, err, blob)
			}
		})
	}
}
