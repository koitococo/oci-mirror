package main

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
)

func TestBlobPartialClaimReservesFullSize(t *testing.T) {
	q := newPartialTestQuota(t, 12, 8)
	key := cacheKey{reference: "blob"}
	p := savePartialForTest(t, q, key, "origin", 3, 8)

	u := acquirePartialTestQuota(t, q, "origin")
	defer q.release("origin", u)
	if err := q.reserve(u, 4); err != nil {
		t.Fatal(err)
	}
	if got, err := q.claimPartial(key, "origin", u, -1); !errors.Is(err, errCacheFull) || got.path != "" {
		t.Fatalf("claim with competing staging: got %q, %v; want empty checkpoint and cache-full error", got.path, err)
	}
	q.releaseStaging(u, 4)
	got, err := q.claimPartial(key, "origin", u, -1)
	if err != nil || got != p {
		t.Fatalf("claim after release: got %+v, %v; want %+v", got, err, p)
	}
	defer q.releaseStaging(u, got.total)
	if _, err := os.Stat(got.path); err != nil {
		t.Fatal(err)
	}
	if again, err := q.claimPartial(key, "origin", u, -1); err != nil || again.path != "" {
		t.Fatalf("claimed checkpoint twice: got %q, %v", again.path, err)
	}
	if err := q.reserve(u, 1); !errors.Is(err, errCacheFull) {
		t.Fatalf("claim did not reserve the full size: %v", err)
	}
}

func TestBlobPartialEvictionOrder(t *testing.T) {
	q := newPartialTestQuota(t, 10, 8)
	oldest := savePartialForTest(t, q, cacheKey{reference: "B1"}, "B", 3, 4)
	olderA := savePartialForTest(t, q, cacheKey{reference: "A1"}, "A", 2, 3)
	newerA := savePartialForTest(t, q, cacheKey{reference: "A2"}, "A", 3, 4)

	a := acquirePartialTestQuota(t, q, "A")
	defer q.release("A", a)
	if err := q.reserve(a, 4); err != nil {
		t.Fatal(err)
	}
	defer q.releaseStaging(a, 4)
	if _, err := os.Stat(olderA.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oldest matching-origin checkpoint was not evicted: %v", err)
	}
	if _, err := os.Stat(oldest.path); err != nil {
		t.Fatalf("evicted a different origin under per-origin pressure: %v", err)
	}

	c := acquirePartialTestQuota(t, q, "C")
	defer q.release("C", c)
	if err := q.reserve(c, 2); err != nil {
		t.Fatal(err)
	}
	defer q.releaseStaging(c, 2)
	if _, err := os.Stat(oldest.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("globally oldest checkpoint was not evicted: %v", err)
	}
	if _, err := os.Stat(newerA.path); err != nil {
		t.Fatalf("evicted a newer checkpoint unnecessarily: %v", err)
	}
}

func TestBlobPartialFailedUnlinkRetainsCharge(t *testing.T) {
	q := newPartialTestQuota(t, 6, 6)
	key := cacheKey{reference: "blob"}
	path := t.TempDir()
	child := filepath.Join(path, "cannot-unlink-nonempty-dir")
	if err := os.WriteFile(child, []byte("1234"), 0o600); err != nil {
		t.Fatal(err)
	}
	u := acquirePartialTestQuota(t, q, "origin")
	defer q.release("origin", u)
	if err := q.reserve(u, 6); err != nil {
		t.Fatal(err)
	}
	if !q.savePartial(key, "origin", u, blobPartial{path: path, size: 4, total: 6}, 6) {
		t.Fatal("checkpoint refused below cap")
	}
	if _, err := q.claimPartial(key, "origin", u, 5); !errors.Is(err, errCacheStorage) {
		t.Fatalf("mismatched checkpoint could not be unlinked: got %v, want cache storage error", err)
	}
	if err := q.reserve(u, 3); !errors.Is(err, errCacheFull) {
		t.Fatalf("failed eviction released the byte charge: %v", err)
	}
	if err := os.Remove(child); err != nil {
		t.Fatal(err)
	}
	if got, err := q.claimPartial(key, "origin", u, 5); err != nil || got.path != "" {
		t.Fatalf("mismatched checkpoint: got %q, %v; want empty checkpoint and no error", got.path, err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("mismatched checkpoint not removed: %v", err)
	}
}

func TestBlobPartialCountCapAndShutdown(t *testing.T) {
	q := newPartialTestQuota(t, maxIdleBlobPartials+2, maxIdleBlobPartials+2)
	oldest := savePartialForTest(t, q, cacheKey{reference: "oldest"}, "origin", 1, 2)
	var latest blobPartial
	for i := range maxIdleBlobPartials {
		latest = savePartialForTest(t, q, cacheKey{reference: strconv.Itoa(i)}, "origin", 1, 2)
	}
	if _, err := os.Stat(oldest.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("oldest checkpoint was not evicted at count cap: %v", err)
	}
	if _, err := os.Stat(latest.path); err != nil {
		t.Fatalf("new checkpoint was not retained at count cap: %v", err)
	}
	q.close()
	if _, err := os.Stat(latest.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("checkpoint survived shutdown: %v", err)
	}
}

func newPartialTestQuota(t *testing.T, global, origin int64) *fetchQuota {
	t.Helper()
	q := &fetchQuota{
		limits: cacheLimits{fetches: 4, upstreamFetches: 4, stagingBytes: global, upstreamStagingBytes: origin},
		origin: make(map[string]*originUsage),
	}
	t.Cleanup(q.close)
	return q
}

func acquirePartialTestQuota(t *testing.T, q *fetchQuota, origin string) *originUsage {
	t.Helper()
	u, err := q.acquire(origin)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

func savePartialForTest(t *testing.T, q *fetchQuota, key cacheKey, origin string, size, reserved int64) blobPartial {
	t.Helper()
	u := acquirePartialTestQuota(t, q, origin)
	defer q.release(origin, u)
	p := blobPartial{path: filepath.Join(t.TempDir(), "blob"), etag: `"blob"`, size: size, total: reserved}
	if err := os.WriteFile(p.path, make([]byte, size), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := q.reserve(u, reserved); err != nil {
		t.Fatal(err)
	}
	if !q.savePartial(key, origin, u, p, reserved) {
		t.Fatal("checkpoint was refused")
	}
	return p
}
