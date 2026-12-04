package main

import (
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
)

func TestBlobDownloadLimit(t *testing.T) {
	const largeBlob = 5830470417
	for _, tc := range []struct {
		name      string
		cap       int64
		perOrigin int64
		want      int64
		dimension string
	}{
		{"no cap allows large layer with sufficient quota", 0, 6 << 30, 6 << 30, "cache-upstream-staging-bytes"},
		{"default upstream quota still bounds downloads", 0, 4 << 30, 4 << 30, "cache-upstream-staging-bytes"},
		{"explicit cap bounds downloads", 2 << 30, 6 << 30, 2 << 30, blobMaxBytesFlag},
		{"quota below explicit cap still applies", 6 << 30, 4 << 30, 4 << 30, "cache-upstream-staging-bytes"},
		{"explicit cap equal to layer size", largeBlob, 6 << 30, largeBlob, blobMaxBytesFlag},
	} {
		t.Run(tc.name, func(t *testing.T) {
			limit, dimension := blobDownloadLimit(cacheLimits{
				maxBlobBytes: tc.cap, blobBytes: 16 << 30, stagingBytes: 8 << 30, upstreamStagingBytes: tc.perOrigin,
			})
			if limit != tc.want || dimension != tc.dimension {
				t.Fatalf("limit = %d (%s), want %d (%s)", limit, dimension, tc.want, tc.dimension)
			}
		})
	}
}

func TestCopyVerifiedBlobUnknownLengthAtLimit(t *testing.T) {
	const digest = "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
	for _, tc := range []struct {
		name, body string
		quotaBound bool
		wantExcess bool
	}{
		{"exactly at cap", "abc", false, false},
		{"over single blob cap", "abcd", false, true},
		{"over staging quota", "abcd", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file, err := os.CreateTemp(t.TempDir(), "blob-")
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			upstream := &http.Response{StatusCode: http.StatusOK, ContentLength: -1, Body: io.NopCloser(strings.NewReader(tc.body))}
			n, err := copyVerifiedBlob(t.Context(), file, upstream, nil, digest, 3, false, tc.quotaBound, nil, &blobPartial{})
			if !tc.wantExcess {
				if err != nil || n != 3 {
					t.Fatalf("written = %d, error = %v; want 3, nil", n, err)
				}
				return
			}
			var failure *blobTransferFailure
			if !errors.As(err, &failure) || failure.reason != "upstream_blob_excess" || failure.offset != 3 || errors.Is(err, errCacheFull) != tc.quotaBound {
				t.Fatalf("unexpected transfer failure: %#v", err)
			}
		})
	}
}
