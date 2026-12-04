package main

import (
	"container/list"
	"errors"
	"hash"
	"os"
)

const maxIdleBlobPartials = 128

// blobPartial is a resumable prefix, not a verified Blob.
type blobPartial struct {
	path, etag  string
	size, total int64
	hash        hash.Hash
}

type idleBlobPartial struct {
	blobPartial
	key    cacheKey
	origin string
	usage  *originUsage
}

// claimPartial upgrades the idle charge to the promised total before handing
// ownership of the file and hash back to the only flight for this key.
func (q *fetchQuota) claimPartial(key cacheKey, origin string, u *originUsage, expected int64) (blobPartial, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	e := q.partials[key]
	if e == nil {
		return blobPartial{}, nil
	}
	p := e.Value.(*idleBlobPartial)
	if p.origin != origin || (expected >= 0 && expected != p.total) {
		return blobPartial{}, cacheStorageError(q.removePartial(e, p))
	}
	if err := q.makeStagingRoom(u, p.total-p.size, e); err != nil {
		return blobPartial{}, err
	}
	q.untrackPartial(e, p)
	q.staged += p.total
	u.staging += p.total
	return p.blobPartial, nil
}

// savePartial takes ownership of the closed file and retains just the prefix's
// staging charge. The caller's same-key flight guarantees there is no idle entry.
// On refusal the caller still owns the file and its full staging charge.
func (q *fetchQuota) savePartial(key cacheKey, origin string, u *originUsage, p blobPartial, reserved int64) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	// Each checkpoint has a nonempty prefix. Reclaiming at least one byte
	// frees a checkpoint slot, or leaves the staging charge unchanged.
	if len(q.partials) == maxIdleBlobPartials && q.evictPartials(nil, nil, 1) > 0 {
		return false
	}
	if q.partials == nil {
		q.partials = make(map[cacheKey]*list.Element)
	}
	q.partials[key] = q.partialOrder.PushBack(&idleBlobPartial{p, key, origin, u})
	q.staged -= reserved - p.size
	u.staging -= reserved - p.size
	q.idle += p.size
	u.idle += p.size
	return true
}

// makeStagingRoom runs under q.mu. Don't evict useful checkpoints for a
// reservation that would still exceed the budget with only active work left.
func (q *fetchQuota) makeStagingRoom(u *originUsage, size int64, keep *list.Element) error {
	globalRoom := q.limits.stagingBytes - q.staged
	originRoom := q.limits.upstreamStagingBytes - u.staging
	if size <= globalRoom && size <= originRoom {
		return nil
	}
	var kept int64
	if keep != nil {
		kept = keep.Value.(*idleBlobPartial).size
	}
	if size > globalRoom+q.idle-kept {
		return quotaLimit(errCacheFull, "cache-staging-bytes")
	}
	if size > originRoom+u.idle-kept {
		return quotaLimit(errCacheFull, "cache-upstream-staging-bytes")
	}
	if q.evictPartials(u, keep, size-originRoom) > 0 {
		return quotaLimit(errCacheFull, "cache-upstream-staging-bytes")
	}
	if q.evictPartials(nil, keep, size-(q.limits.stagingBytes-q.staged)) > 0 {
		return quotaLimit(errCacheFull, "cache-staging-bytes")
	}
	return nil
}

// evictPartials returns the bytes still needed. A failed unlink keeps both
// the checkpoint and its charge in place, but doesn't block other evictions.
func (q *fetchQuota) evictPartials(u *originUsage, keep *list.Element, need int64) int64 {
	for e := q.partialOrder.Front(); need > 0 && e != nil; {
		next := e.Next()
		p := e.Value.(*idleBlobPartial)
		if e != keep && (u == nil || p.usage == u) && q.removePartial(e, p) == nil {
			need -= p.size
		}
		e = next
	}
	return need
}

func (q *fetchQuota) removePartial(e *list.Element, p *idleBlobPartial) error {
	if err := os.Remove(p.path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	q.untrackPartial(e, p)
	return nil
}

func (q *fetchQuota) untrackPartial(e *list.Element, p *idleBlobPartial) {
	q.partialOrder.Remove(e)
	delete(q.partials, p.key)
	q.staged -= p.size
	q.idle -= p.size
	p.usage.staging -= p.size
	p.usage.idle -= p.size
	if p.usage.fetches == 0 && p.usage.staging == 0 {
		delete(q.origin, p.origin)
	}
}
