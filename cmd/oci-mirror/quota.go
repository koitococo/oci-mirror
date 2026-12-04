package main

import (
	"container/list"
	"errors"
	"flag"
	"sync"
	"time"
)

var (
	errBusy      = errors.New("cold fetch limit reached")
	errCacheFull = errors.New("cache quota exhausted")
)

type quotaLimitError struct {
	dimension string
	err       error
}

func (e *quotaLimitError) Error() string { return e.err.Error() }
func (e *quotaLimitError) Unwrap() error { return e.err }

func quotaLimit(err error, dimension string) error {
	return &quotaLimitError{dimension: dimension, err: err}
}

const blobMaxBytesFlag = "cache-blob-max-bytes"

type cacheLimits struct {
	manifestBytes, blobBytes           int64
	maxBlobBytes                       int64
	manifestEntries, blobEntries       int
	blobSoftBytes                      int64
	blobSoftEntries                    int
	stagingBytes, upstreamStagingBytes int64
	fetches, upstreamFetches           int
	manifestTTL, blobTTL               time.Duration
	blobDownloadTimeout                time.Duration
	blobMinBytesPerSecond              int64
}

func cacheLimitFlags() *cacheLimits {
	l := new(cacheLimits)
	flag.Int64Var(&l.manifestBytes, "cache-manifest-bytes", 64<<20, "total pinned Manifest payload bytes")
	flag.IntVar(&l.manifestEntries, "cache-manifest-entries", 10000, "total Manifest digest records and Tag bindings")
	flag.DurationVar(&l.manifestTTL, "cache-manifest-ttl", 0, "maximum Manifest freshness before fetching upstream again (0 disables expiration)")
	flag.Int64Var(&l.blobBytes, "cache-blob-bytes", 16<<30, "hard limit on published Blob payload bytes")
	flag.Int64Var(&l.maxBlobBytes, blobMaxBytesFlag, 0, "maximum bytes per upstream Blob download (0 disables the per-Blob limit)")
	flag.DurationVar(&l.blobDownloadTimeout, "cache-blob-download-timeout", 0, "total upstream Blob download timeout (0 disables the total timeout)")
	flag.Int64Var(&l.blobMinBytesPerSecond, "cache-blob-min-bytes-per-second", 10<<10, "minimum average Blob download bytes per second in each one-minute window (0 disables)")
	flag.IntVar(&l.blobEntries, "cache-blob-entries", 10000, "hard limit on published Blob records")
	flag.Int64Var(&l.blobSoftBytes, "cache-blob-soft-bytes", 0, "Blob byte eviction target (0 uses the hard limit)")
	flag.IntVar(&l.blobSoftEntries, "cache-blob-soft-entries", 0, "Blob record eviction target (0 uses the hard limit)")
	flag.DurationVar(&l.blobTTL, "cache-blob-ttl", 0, "protect newly published Blobs from eviction for this duration (0 disables protection)")
	flag.Int64Var(&l.stagingBytes, "cache-staging-bytes", 8<<30, "global simultaneous Blob staging bytes")
	flag.Int64Var(&l.upstreamStagingBytes, "cache-upstream-staging-bytes", 4<<30, "Blob staging bytes per logical upstream registry")
	flag.IntVar(&l.fetches, "cache-fetches", 4, "maximum simultaneous cold requests")
	flag.IntVar(&l.upstreamFetches, "cache-upstream-fetches", 2, "maximum simultaneous cold requests per logical upstream registry")
	return l
}

func (l cacheLimits) validate() error {
	if l.manifestBytes <= 0 || l.blobBytes <= 0 || l.manifestEntries <= 0 || l.blobEntries <= 0 ||
		l.stagingBytes <= 0 || l.upstreamStagingBytes <= 0 || l.fetches <= 0 || l.upstreamFetches <= 0 {
		return errors.New("cache quota limits must be positive")
	}
	if l.maxBlobBytes < 0 {
		return errors.New(blobMaxBytesFlag + " must not be negative")
	}
	if l.blobDownloadTimeout < 0 {
		return errors.New("cache-blob-download-timeout must not be negative")
	}
	if l.blobMinBytesPerSecond < 0 {
		return errors.New("cache-blob-min-bytes-per-second must not be negative")
	}
	if l.manifestTTL < 0 {
		return errors.New("cache-manifest-ttl must not be negative")
	}
	if l.blobTTL < 0 {
		return errors.New("cache-blob-ttl must not be negative")
	}
	if l.blobSoftBytes < 0 || l.blobSoftBytes > l.blobBytes {
		return errors.New("cache-blob-soft-bytes must be between 0 and cache-blob-bytes")
	}
	if l.blobSoftEntries < 0 || l.blobSoftEntries > l.blobEntries {
		return errors.New("cache-blob-soft-entries must be between 0 and cache-blob-entries")
	}
	return nil
}

// originUsage lives while an upstream has active work or staged bytes.
// The caller holds a fetch slot through publication.
type originUsage struct {
	fetches int
	staging int64
	idle    int64
}

type fetchQuota struct {
	limits       cacheLimits
	mu           sync.Mutex
	work         sync.WaitGroup
	closed       bool
	active       int
	staged       int64
	origin       map[string]*originUsage
	idle         int64
	partials     map[cacheKey]*list.Element
	partialOrder list.List
}

func (q *fetchQuota) acquire(origin string) (*originUsage, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	u := q.origin[origin]
	if q.closed {
		return nil, quotaLimit(errBusy, "cache_shutdown")
	}
	if q.active >= q.limits.fetches {
		return nil, quotaLimit(errBusy, "cache-fetches")
	}
	if u != nil && u.fetches >= q.limits.upstreamFetches {
		return nil, quotaLimit(errBusy, "cache-upstream-fetches")
	}
	if u == nil {
		u = new(originUsage)
		q.origin[origin] = u
	}
	u.fetches++
	q.active++
	q.work.Add(1)
	return u, nil
}

func (q *fetchQuota) release(origin string, u *originUsage) {
	q.mu.Lock()
	u.fetches--
	q.active--
	if u.fetches == 0 && u.staging == 0 {
		delete(q.origin, origin)
	}
	q.mu.Unlock()
	q.work.Done()
}

func (q *fetchQuota) reserve(u *originUsage, size int64) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.makeStagingRoom(u, size, nil); err != nil {
		return err
	}
	q.staged += size
	u.staging += size
	return nil
}

func (q *fetchQuota) releaseStaging(u *originUsage, size int64) {
	q.mu.Lock()
	q.staged -= size
	u.staging -= size
	q.mu.Unlock()
}

func (q *fetchQuota) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.work.Wait()
	q.mu.Lock()
	defer q.mu.Unlock()
	q.evictPartials(nil, nil, q.idle)
}
