package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestBlobRateWindows(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(t.Context())
		defer cancel(nil)
		const minRate = 10 << 10
		progress := watchBlobRate(ctx, cancel, minRate, nil)
		windowBytes := make([]byte, 60*minRate)

		time.Sleep(59 * time.Second)
		synctest.Wait()
		if err := ctx.Err(); err != nil {
			t.Fatalf("canceled before first full window: %v", err)
		}
		_, _ = progress.Write(windowBytes)
		time.Sleep(time.Second)
		synctest.Wait()
		if err := ctx.Err(); err != nil {
			t.Fatalf("canceled at exactly the threshold: %v", err)
		}

		_, _ = progress.Write(windowBytes[:len(windowBytes)-1])
		time.Sleep(time.Minute)
		synctest.Wait()
		if got := context.Cause(ctx); !errors.Is(got, errBlobTooSlow) {
			t.Fatalf("cause after under-speed second window = %v", got)
		}
	})
}

func TestBlobTransferTimeLimits(t *testing.T) {
	for _, tc := range []struct {
		name           string
		delay, timeout time.Duration
		minRate        int64
		want           error
	}{
		{"no total timeout and rate check disabled", 11 * time.Minute, 0, 0, nil},
		{"configured total timeout", time.Hour, 30 * time.Second, 0, context.DeadlineExceeded},
		{"stalled body canceled by rate check", time.Hour, 0, 10 << 10, errBlobTooSlow},
		{"small blob before first full window", time.Second, 0, 10 << 10, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				repo, err := resolveRepository("quay.example.com/team/image")
				if err != nil {
					t.Fatal(err)
				}
				const digest = "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"
				key := cacheKey{cacheScope: repositoryScope(repo), reference: digest}
				transport := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
					resp := &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: http.NoBody, Request: r}
					if r.URL.Path != "/v2/" {
						resp.ContentLength = 3
						resp.Body = io.NopCloser(&delayedBlobBody{ctx: r.Context(), delay: tc.delay, data: strings.NewReader("abc")})
					}
					return resp, nil
				})
				cache, err := newMirrorCache(t.Context(), t.TempDir(), transport, cacheLimits{
					manifestBytes: 4096, manifestEntries: 16, blobBytes: 4096, blobEntries: 16,
					stagingBytes: 4096, upstreamStagingBytes: 4096, fetches: 2, upstreamFetches: 2,
					blobDownloadTimeout: tc.timeout, blobMinBytesPerSecond: tc.minRate,
				}, upstreamLimits{registries: 1, scopes: 1, burst: 16, requestsPerSecond: 100}, upstreamAuth{})
				if err != nil {
					t.Fatal(err)
				}
				defer cache.close()
				_, err = cache.downloadBlob(repo, key, newBlobFlight())
				if !errors.Is(err, tc.want) {
					t.Fatalf("download error = %v; want %v", err, tc.want)
				}
				if tc.want == errBlobTooSlow && blobFailure(err).reason != "blob_download_too_slow" {
					t.Fatalf("wrong diagnostic reason: %v", blobFailure(err).reason)
				}
			})
		})
	}
}

type delayedBlobBody struct {
	ctx   context.Context
	delay time.Duration
	data  io.Reader
}

func (b *delayedBlobBody) Read(p []byte) (int, error) {
	if b.delay > 0 {
		timer := time.NewTimer(b.delay)
		b.delay = 0
		defer timer.Stop()
		select {
		case <-b.ctx.Done():
			return 0, b.ctx.Err()
		case <-timer.C:
		}
	}
	return b.data.Read(p)
}
