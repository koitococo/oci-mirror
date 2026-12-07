package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	registry "github.com/google/go-containerregistry/pkg/v1/remote/transport"
)

const maxManifestBytes = 4 << 20

var manifestTypes = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

type mirrorCache struct {
	*cacheStorage
	ctx       context.Context
	cancel    context.CancelFunc
	upstream  *upstreamPool
	quota     fetchQuota
	blobMu    sync.Mutex
	blobTasks map[cacheKey]*blobFlight
}

type cacheScope struct {
	downstream, source string
}

type cacheKey struct {
	cacheScope
	reference string
}

func repositoryScope(repo resolvedRepository) cacheScope {
	return cacheScope{downstream: repo.downstream, source: repo.source.Name()}
}

type manifest struct {
	mediaType, digest string
	body              []byte
}

func newMirrorCache(ctx context.Context, dir string, transport http.RoundTripper, limits cacheLimits, upstreamLimit upstreamLimits, auth upstreamAuth) (*mirrorCache, error) {
	if err := limits.validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	upstream, err := newUpstreamPool(ctx, transport, upstreamLimit, auth)
	if err != nil {
		cancel()
		return nil, err
	}
	store, err := openCacheStorage(ctx, dir, limits)
	if err != nil {
		cancel()
		return nil, err
	}
	return &mirrorCache{
		cacheStorage: store,
		ctx:          ctx, cancel: cancel, upstream: upstream,
		quota:     fetchQuota{limits: limits, origin: make(map[string]*originUsage)},
		blobTasks: make(map[cacheKey]*blobFlight),
	}, nil
}

func (c *mirrorCache) close() error {
	c.cancel()
	c.quota.close()
	return c.cacheStorage.close()
}

// backendRetry rechecks the backend without upstream fallback, before any
// bytes have been committed to the client.
type backendRetry func()

func (retry backendRetry) applies(err error) bool {
	if retry == nil {
		return false
	}
	status := fetchUpstreamStatus(err)
	return status != 0 && status != http.StatusOK
}

func (c *mirrorCache) serve(w http.ResponseWriter, r *http.Request, read readRequest, retry backendRetry) {
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	switch read.kind {
	case "manifests":
		c.serveManifest(w, r, read.repository, read.reference, retry)
	case "blobs":
		c.serveBlob(w, r, read.repository, read.reference, retry)
	case "tags":
		c.serveTags(w, r, read.repository)
	}
}

func (c *mirrorCache) serveManifest(w http.ResponseWriter, r *http.Request, repo resolvedRepository, ref string, retry backendRetry) {
	key := cacheKey{repositoryScope(repo), ref}
	accept := r.Header.Values("Accept")
	m, err := c.manifests.get(r.Context(), key)
	if err != nil {
		setRequestCache(r.Context(), "error")
		readFetchFailed(w, r, repo, "manifests", ref, diagnoseAt("manifest_lookup", cacheStorageError(err)), nil)
		return
	}
	if m == nil {
		setRequestCache(r.Context(), "miss")
		var allowed []string
		for _, mediaType := range manifestTypes {
			if accepts(accept, mediaType) {
				allowed = append(allowed, mediaType)
			}
		}
		if len(allowed) == 0 {
			registryError(w, http.StatusNotAcceptable, "MANIFEST_UNKNOWN", "no supported manifest media type accepted")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
		defer cancel()
		m, err = c.fetchManifest(ctx, repo, key, allowed)
		if err != nil {
			readFetchFailed(w, r, repo, "manifests", ref, err, retry)
			return
		}
	} else {
		setRequestCache(r.Context(), "hit")
	}
	if !accepts(accept, m.mediaType) {
		registryError(w, http.StatusNotAcceptable, "MANIFEST_UNKNOWN", "pinned manifest media type not accepted")
		return
	}
	w.Header().Set("Content-Type", m.mediaType)
	w.Header().Set("Docker-Content-Digest", m.digest)
	w.Header().Set("Content-Length", strconv.Itoa(len(m.body)))
	w.Header().Set("Vary", "Accept")
	if r.Method == http.MethodGet {
		_, _ = w.Write(m.body)
	}
}

func (c *mirrorCache) fetchManifest(ctx context.Context, repo resolvedRepository, key cacheKey, allowed []string) (*manifest, error) {
	usage, err := c.quota.acquire(repo.logicalRegistry)
	if err != nil {
		return nil, diagnoseAt("quota_acquire", err)
	}
	defer c.quota.release(repo.logicalRegistry, usage)
	client, release, err := c.upstream.acquire(ctx, repo.source)
	if err != nil {
		return nil, diagnoseAt("upstream_acquire", err)
	}
	defer release()
	ref := key.reference
	resp, err := getUpstream(ctx, client, repo.source, "manifests", ref, strings.Join(allowed, ", "))
	if err != nil {
		return nil, diagnoseAt("upstream_get", err)
	}
	defer resp.Body.Close()
	mediaType, _, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil {
		return nil, manifestValidationFailure(resp, "invalid_content_type", err, "content_type_values", len(resp.Header.Values("Content-Type")))
	}
	if !slices.Contains(manifestTypes, mediaType) {
		return nil, manifestValidationFailure(resp, "unsupported_media_type", errors.New("unsupported upstream manifest media type"), "media_type", boundedMediaType(mediaType))
	}
	if !slices.Contains(allowed, mediaType) {
		return nil, manifestValidationFailure(resp, "upstream_media_type_not_accepted", &upstreamStatus{http.StatusNotAcceptable}, "media_type", mediaType)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		fields := []any{"bytes_read", len(body)}
		if resp.ContentLength >= 0 {
			fields = append(fields, "bytes_expected", resp.ContentLength)
		}
		return nil, &diagnosticError{stage: "manifest_body_read", upstreamStatus: resp.StatusCode, err: err, fields: appendUpstreamHost(fields, resp.Request)}
	}
	if len(body) > maxManifestBytes {
		return nil, manifestValidationFailure(resp, "manifest_too_large", errors.New("upstream manifest exceeded size limit"),
			"bytes_read", len(body), "bytes_limit", maxManifestBytes)
	}
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256(body))
	declared := resp.Header.Get("Docker-Content-Digest")
	if (digestPattern.MatchString(ref) && ref != digest) || (declared != "" && declared != digest) {
		fields := []any{"computed_digest", digest}
		if declared != "" {
			if digestPattern.MatchString(declared) {
				fields = append(fields, "declared_digest", declared)
			} else {
				fields = append(fields, "invalid_declared_digest", true)
			}
		}
		return nil, manifestValidationFailure(resp, "digest_mismatch", errors.New("upstream manifest digest mismatch"), fields...)
	}
	type descriptor struct {
		Digest string
		Size   *int64
	}
	var metadata struct {
		SchemaVersion int
		Config        descriptor
		Layers        []descriptor
	}
	if err := json.Unmarshal(body, &metadata); err != nil {
		var syntax *json.SyntaxError
		if errors.As(err, &syntax) {
			return nil, manifestValidationFailure(resp, "invalid_json", err, "json_offset", syntax.Offset)
		}
		return nil, manifestValidationFailure(resp, "invalid_json", err)
	}
	if metadata.SchemaVersion != 2 {
		return nil, manifestValidationFailure(resp, "unsupported_schema_version", errors.New("unsupported upstream manifest schema version"), "schema_version", metadata.SchemaVersion)
	}

	refs := make([]blobDescriptor, 0, len(metadata.Layers)+1)
	add := func(d descriptor) {
		if d.Size != nil && *d.Size >= 0 && digestPattern.MatchString(d.Digest) {
			refs = append(refs, blobDescriptor{digest: d.Digest, size: *d.Size})
		}
	}
	add(metadata.Config)
	for _, layer := range metadata.Layers {
		add(layer)
	}
	m := &manifest{mediaType: mediaType, digest: digest, body: body}
	published, err := c.manifests.publish(ctx, key, m, refs)
	if err != nil {
		return nil, diagnoseAt("manifest_publish", cacheStorageError(err))
	}
	if published == m {
		log.Printf("mirror manifest published digest=%s", digest)
	}
	return published, nil
}

func accepts(values []string, mediaType string) bool {
	if len(values) == 0 {
		return true
	}
	family, _, _ := strings.Cut(mediaType, "/")
	best, quality := -1, 0.0
	for _, value := range values {
		for entry := range strings.SplitSeq(value, ",") {
			candidate, params, err := mime.ParseMediaType(strings.TrimSpace(entry))
			if err != nil {
				continue
			}
			rank := -1
			switch candidate {
			case "*/*":
				rank = 0
			case family + "/*":
				rank = 1
			case mediaType:
				rank = 2
			}
			q := 1.0
			if raw, ok := params["q"]; ok {
				q, err = strconv.ParseFloat(raw, 64)
				if err != nil || !(q >= 0 && q <= 1) {
					continue
				}
			}
			if rank >= 0 && (rank > best || (rank == best && q > quality)) {
				best, quality = rank, q
			}
		}
	}
	return quality > 0
}

func (c *mirrorCache) serveBlob(w http.ResponseWriter, r *http.Request, repo resolvedRepository, digest string, retry backendRetry) {
	key := cacheKey{repositoryScope(repo), digest}
	defer c.blobs.pin(key)()
	f, err := c.blobs.open(r.Context(), key)
	if err == nil {
		setRequestCache(r.Context(), "hit")
		serveVerifiedBlob(w, r, digest, f)
		return
	}
	if !errors.Is(err, os.ErrNotExist) {
		setRequestCache(r.Context(), "error")
		blobRequestFailed(r.Context(), key, nil, "published_open", err)
		registryError(w, http.StatusInternalServerError, "UNKNOWN", "cannot open verified blob")
		return
	}
	setRequestCache(r.Context(), "miss")
	if r.Method == http.MethodHead {
		c.serveColdBlobHead(w, r, repo, digest)
		return
	}
	flight := c.joinBlobFlight(repo, key)
	if earlyBlobGET(r) {
		c.serveColdBlob(w, r, key, flight, retry)
		return
	}
	if err := flight.wait(r.Context()); err != nil {
		if r.Context().Err() == nil {
			blobFetchFailed(w, r.Context(), key, flight, err, retry)
		}
		return
	}
	c.servePublishedBlob(w, r, key, flight)
}

func (c *mirrorCache) joinBlobFlight(repo resolvedRepository, key cacheKey) *blobFlight {
	c.blobMu.Lock()
	defer c.blobMu.Unlock()
	if flight := c.blobTasks[key]; flight != nil {
		return flight
	}
	flight := newBlobFlight()
	c.blobTasks[key] = flight
	go func() {
		unpin := c.blobs.pin(key)
		defer unpin()
		expected, err := c.downloadBlob(repo, key, flight)
		if err != nil {
			failure := blobFailure(err)
			attrs := []any{
				"flight_id", flight.id, "repository", key.downstream, "digest", key.reference,
				"logical_registry", repo.logicalRegistry, "upstream_registry", repo.source.RegistryStr(),
				"stage", failure.stage, "reason", failure.reason,
			}
			attrs = appendDiagnosticFields(attrs, err)
			if expected >= 0 {
				attrs = append(attrs, "bytes_expected", expected)
			}
			if failure.offset >= 0 {
				attrs = append(attrs, "offset", failure.offset)
			}
			if failure.upstreamStatus != 0 {
				attrs = append(attrs, "upstream_status", failure.upstreamStatus)
			}
			if stage, reason := diagnosticDetails(err, ""); stage != "" && stage != failure.stage {
				attrs = append(attrs, "error_stage", stage)
				if reason != "io_error" && reason != failure.reason {
					attrs = append(attrs, "error_reason", reason)
				}
			}
			if limit := quotaDimension(err); limit != "" {
				attrs = append(attrs, "limit", limit)
			}
			level := slog.LevelWarn
			switch {
			case errors.Is(err, context.Canceled), fetchUpstreamStatus(err) == http.StatusNotFound:
				level = slog.LevelDebug
			case errors.Is(err, errBusy), errors.Is(err, errCacheFull):
				level = slog.LevelInfo
			}
			slog.Log(c.ctx, level, "blob_download_failed", attrs...)
		}
		// All staging ownership has been settled. Retire the flight before
		// notifying waiters so an immediate retry can claim its checkpoint.
		c.blobMu.Lock()
		delete(c.blobTasks, key)
		flight.finish(err)
		c.blobMu.Unlock()
	}()
	return flight
}

func (c *mirrorCache) servePublishedBlob(w http.ResponseWriter, r *http.Request, key cacheKey, flight *blobFlight) {
	f, err := c.blobs.open(r.Context(), key)
	if err != nil {
		blobRequestFailed(r.Context(), key, flight, "published_open", err)
		registryError(w, http.StatusInternalServerError, "UNKNOWN", "cannot open verified blob")
		return
	}
	serveVerifiedBlob(w, r, key.reference, f)
}

func setBlobHeaders(w http.ResponseWriter, digest string) {
	w.Header().Set("Docker-Content-Digest", digest)
	w.Header().Set("ETag", `"`+digest+`"`)
	w.Header().Set("Content-Type", "application/octet-stream")
}

func serveVerifiedBlob(w http.ResponseWriter, r *http.Request, digest string, f *os.File) {
	defer f.Close()
	setBlobHeaders(w, digest)
	http.ServeContent(w, r, digest, time.Time{}, f)
}

func (c *mirrorCache) downloadBlob(repo resolvedRepository, key cacheKey, flight *blobFlight) (expected int64, result error) {
	ctx := c.ctx
	if timeout := c.quota.limits.blobDownloadTimeout; timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	stage, reason := "cache_open", ""
	expected = -1
	offset, status := int64(-1), 0
	defer func() {
		if result == nil {
			return
		}
		var failure *blobTransferFailure
		if errors.As(result, &failure) {
			return
		}
		stage, classified := diagnosticDetails(result, stage)
		if reason == "" {
			reason = classified
		}
		if upstreamStatus := fetchUpstreamStatus(result); upstreamStatus != 0 {
			status = upstreamStatus
		}
		result = &blobTransferFailure{stage: stage, reason: reason, offset: offset, upstreamStatus: status, err: result}
	}()
	f, err := c.blobs.open(ctx, key)
	if err == nil {
		stage = "cache_close"
		return expected, cacheStorageError(f.Close())
	}
	if !errors.Is(err, os.ErrNotExist) {
		return expected, cacheStorageError(err)
	}
	stage = "quota_acquire"
	usage, err := c.quota.acquire(repo.logicalRegistry)
	if err != nil {
		return expected, err
	}
	defer c.quota.release(repo.logicalRegistry, usage)

	stage = "manifest_lookup"
	size, known, err := c.manifests.blobSize(ctx, key)
	if err != nil {
		return expected, cacheStorageError(err)
	}
	if known {
		expected = size
	}
	stage = "upstream_acquire"
	client, release, err := c.upstream.acquire(ctx, repo.source)
	if err != nil {
		return expected, err
	}
	defer release()
	stage = "quota_reserve"
	partial, err := c.quota.claimPartial(key, repo.logicalRegistry, usage, expected)
	if err != nil {
		return expected, err
	}
	reserved, keepPartial := partial.total, partial.size > 0
	discardStaging := func() {
		if partial.path != "" {
			_ = os.Remove(partial.path)
		}
		if reserved > 0 {
			c.quota.releaseStaging(usage, reserved)
		}
		partial, reserved = blobPartial{}, 0
	}
	defer func() {
		if keepPartial && c.ctx.Err() == nil && c.quota.savePartial(key, repo.logicalRegistry, usage, partial, reserved) {
			return
		}
		discardStaging()
	}()
	stage = "upstream_get"
	requestCtx := ctx
	minRate := c.quota.limits.blobMinBytesPerSecond
	var cancelRate context.CancelCauseFunc
	if minRate > 0 {
		requestCtx, cancelRate = context.WithCancelCause(ctx)
		defer cancelRate(nil)
	}
	resp, err := requestUpstream(requestCtx, client, repo.source, "blobs", key.reference, "", &partial)
	if err != nil {
		return expected, err
	}
	if keepPartial && !validBlobSuffix(resp, partial.size, partial.total, partial.etag) {
		keepPartial = false
		discardStaging()
		// An origin that ignores Range can supply the replacement full body.
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			resp, err = getUpstream(requestCtx, client, repo.source, "blobs", key.reference, "")
			if err != nil {
				return expected, err
			}
		}
	}
	keepPartial = false
	status = resp.StatusCode
	defer func() {
		if resp != nil {
			_ = resp.Body.Close()
		}
	}()
	stage = "validate_length"
	if partial.size > 0 {
		expected, known = partial.total, true
	} else if known && resp.ContentLength >= 0 && expected != resp.ContentLength {
		return expected, diagnoseFailure(stage, "length_mismatch",
			errors.New("upstream blob length does not match the Manifest"), appendUpstreamHost([]any{"bytes_actual", resp.ContentLength}, resp.Request)...)
	}
	if !known && resp.ContentLength >= 0 {
		expected, known = resp.ContentLength, true
	}
	if maxBytes := c.quota.limits.maxBlobBytes; known && maxBytes > 0 && expected > maxBytes {
		reason = "blob_too_large"
		return expected, errors.New("upstream blob length above single-blob limit")
	}
	limit, limitDimension := blobDownloadLimit(c.quota.limits)
	stage = "quota_reserve"
	if known {
		if expected > limit {
			return expected, quotaLimit(errCacheFull, limitDimension)
		}
		limit = expected
	}
	if reserved == 0 {
		if err := c.quota.reserve(usage, limit); err != nil {
			return expected, err
		}
		reserved = limit
	}
	stage = "staging_create"
	var file *os.File
	if partial.size > 0 {
		file, err = os.OpenFile(partial.path, os.O_WRONLY|os.O_APPEND, 0)
		if err == nil {
			err = checkBlobFile(partial.path, partial.size, file.Stat)
		}
	} else {
		file, err = os.CreateTemp(c.staging, "blob-")
		if err == nil {
			partial.path = file.Name()
		}
	}
	if err != nil {
		if file != nil {
			_ = file.Close()
		}
		return expected, cacheStorageError(err)
	}
	// Close the shared staging reader before removing the stage and releasing
	// its reservation. No downstream network write holds that descriptor.
	defer flight.closeStaging()
	var progress io.Writer
	if known && expected > 1 {
		stage = "staging_open"
		reader, err := os.Open(file.Name())
		if err != nil {
			_ = file.Close()
			return expected, cacheStorageError(err)
		}
		flight.startStreaming(reader, expected, partial.size)
		progress = blobProgress{flight}
	}
	initial := resp
	resp = nil // The transfer owns the initial body, including on a resume.
	stage = "transfer"
	if cancelRate != nil {
		progress = watchBlobRate(requestCtx, cancelRate, minRate, progress)
	}
	resume := func(offset int64, etag string) (*http.Response, error) {
		return requestUpstream(requestCtx, client, repo.source, "blobs", key.reference, "", &blobPartial{size: offset, etag: etag})
	}
	n, err := copyVerifiedBlob(requestCtx, file, initial, resume, key.reference, limit, known, limitDimension != blobMaxBytesFlag, progress, &partial)
	resumable := checkpointOffset(err, expected)
	offset = n
	if cancelRate != nil {
		cancelRate(nil) // End the rate check before syncing or publishing.
		if context.Cause(requestCtx) == errBlobTooSlow {
			failureStage := stage
			if err != nil {
				failure := blobFailure(err)
				failureStage, offset, status = failure.stage, failure.offset, failure.upstreamStatus
			}
			err = newBlobTransferFailure(failureStage, "blob_download_too_slow", offset, status,
				diagnoseFailure(failureStage, "blob_download_too_slow", errBlobTooSlow, "min_bytes_per_second", minRate))
		}
	}
	if err != nil {
		if closeErr := file.Close(); closeErr == nil && resumable > 0 && blobIdentityEncoding(initial) {
			if etag := blobStrongETag(initial.Header); etag != "" {
				partial.size, partial.total, partial.etag = resumable, expected, etag
				keepPartial = true
			}
		}
		if errors.Is(err, errCacheFull) {
			err = quotaLimit(err, limitDimension)
		}
		return expected, err
	}
	stage = "staging_sync_close"
	syncErr := file.Sync()
	closeErr := file.Close()
	if err := errors.Join(syncErr, closeErr); err != nil {
		return expected, cacheStorageError(err)
	}
	stage = "before_publish"
	if err := ctx.Err(); err != nil {
		return expected, err
	}
	stage = "publish"
	if err := c.blobs.publish(ctx, key, file.Name(), n); err != nil {
		return expected, cacheStorageError(err)
	}
	log.Printf("mirror blob published digest=%s bytes=%d", key.reference, n)
	return expected, nil
}

func blobDownloadLimit(l cacheLimits) (int64, string) {
	limit, dimension := l.maxBlobBytes, blobMaxBytesFlag
	for _, candidate := range [...]struct {
		bytes int64
		name  string
	}{
		{l.blobBytes, "cache-blob-bytes"},
		{l.stagingBytes, "cache-staging-bytes"},
		{l.upstreamStagingBytes, "cache-upstream-staging-bytes"},
	} {
		if limit == 0 || candidate.bytes < limit {
			limit, dimension = candidate.bytes, candidate.name
		}
	}
	return limit, dimension
}

type blobProgress struct{ flight *blobFlight }

func (p blobProgress) Write(data []byte) (int, error) {
	p.flight.advance(len(data))
	return len(data), nil
}

func boundedMediaType(mediaType string) string {
	if len(mediaType) > 128 {
		return mediaType[:128]
	}
	return mediaType
}

func manifestValidationFailure(resp *http.Response, reason string, err error, fields ...any) error {
	return &diagnosticError{stage: "manifest_validate", reason: reason, upstreamStatus: resp.StatusCode, err: err, fields: appendUpstreamHost(fields, resp.Request)}
}

func readFetchFailed(w http.ResponseWriter, r *http.Request, repo resolvedRepository, kind, ref string, err error, retry backendRetry) {
	status, code, message := fetchFailureResponse(kind, err)
	event, fallbackStage := "manifest_request_failed", "manifest_fetch"
	if kind == "blobs" {
		event, fallbackStage = "blob_request_failed", "blob_fetch"
	} else if kind == "tags" {
		event, fallbackStage = "tags_request_failed", "tags_fetch"
	}
	stage, reason := diagnosticDetails(err, fallbackStage)
	ctx := r.Context()
	attrs := []any{
		"request_id", requestID(ctx), "repository", repo.downstream, "reference", ref,
		"logical_registry", repo.logicalRegistry, "upstream_registry", repo.source.RegistryStr(),
		"stage", stage, "reason", reason,
	}
	useBackend := retry.applies(err)
	if useBackend {
		attrs = append(attrs, "fallback", "backend")
	} else {
		attrs = append(attrs, "response_status", status)
	}
	attrs = appendDiagnosticFields(attrs, err)
	if upstreamStatus := diagnosticUpstreamStatus(err); upstreamStatus != 0 {
		attrs = append(attrs, "upstream_status", upstreamStatus)
	}
	if limit := quotaDimension(err); limit != "" {
		attrs = append(attrs, "limit", limit)
	}
	level := slog.LevelWarn
	switch {
	case ctx.Err() != nil, status == http.StatusNotFound, status == http.StatusNotAcceptable:
		level = slog.LevelDebug
	case errors.Is(err, errBusy), errors.Is(err, errCacheFull):
		level = slog.LevelInfo
	}
	slog.Log(ctx, level, event, attrs...)
	if useBackend {
		retry()
		return
	}
	registryError(w, status, code, message)
}

func writeFetchError(w http.ResponseWriter, kind string, err error) {
	status, code, message := fetchFailureResponse(kind, err)
	registryError(w, status, code, message)
}

func fetchUpstreamStatus(err error) int {
	var upstream *upstreamStatus
	var transport *registry.Error
	if errors.As(err, &upstream) {
		return upstream.status
	}
	if errors.As(err, &transport) {
		return transport.StatusCode
	}
	return 0
}

func fetchFailureResponse(kind string, err error) (status int, code, message string) {
	upstreamStatus := fetchUpstreamStatus(err)
	switch {
	case errors.Is(err, errBusy):
		return http.StatusServiceUnavailable, "UNAVAILABLE", "global or upstream cold fetch limit reached"
	case errors.Is(err, errCacheFull):
		return http.StatusInsufficientStorage, "UNAVAILABLE", "Mirror cache quota exhausted"
	case errors.Is(err, errCacheStorage):
		return http.StatusInternalServerError, "UNKNOWN", "local Mirror cache failed"
	case errors.Is(err, errPublicURL), errors.Is(err, errPublicIP), errors.Is(err, errPrivateDNS):
		return http.StatusBadGateway, "UNAVAILABLE", "upstream rejected by egress policy"
	case upstreamStatus == http.StatusNotFound:
		code := "MANIFEST_UNKNOWN"
		switch kind {
		case "tags":
			code = "NAME_UNKNOWN"
		case "blobs":
			code = "BLOB_UNKNOWN"
		}
		return upstreamStatus, code, "content not found upstream"
	case upstreamStatus == http.StatusNotAcceptable && kind == "manifests":
		return upstreamStatus, "MANIFEST_UNKNOWN", "upstream manifest media type not accepted"
	default:
		return http.StatusBadGateway, "UNAVAILABLE", "upstream fetch or verification failed"
	}
}

func registryError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"errors": []map[string]string{{"code": code, "message": message}}})
}
