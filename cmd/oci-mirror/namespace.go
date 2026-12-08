package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type namespacePullKey struct{}

type namespacePull struct {
	original *http.Request
	read     readRequest
}

var errNamespaceProbe = errors.New("unexpected registry authorization response")

func serveNamespacePull(w http.ResponseWriter, r *http.Request, policy fallbackPolicy, proxy http.Handler) bool {
	if r.URL.RawQuery == "" || !strings.HasPrefix(r.URL.Path, "/v2/") {
		return false
	}
	query, err := url.ParseQuery(r.URL.RawQuery)
	namespaces, present := query["ns"]
	if !present && (err == nil || !hasNamespaceKey(r.URL.RawQuery)) {
		return false
	}
	isSelf := policy.self != "" && len(namespaces) == 1 && strings.EqualFold(namespaces[0], policy.self)
	if err != nil || len(namespaces) != 1 || len(query) != 1 || (!isSelf && !registryDNS(namespaces[0])) {
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		registryError(w, http.StatusBadRequest, "NAME_INVALID", "expected a single ns query parameter containing a registry DNS hostname")
		return true
	}
	if isSelf {
		if _, kind, _ := registryReadPath(r, true); kind != "" {
			// The endpoint is the requested Registry, not a mirror of another
			// Registry. Keep the repository as sent and use the Zot-first path.
			target := *r.URL
			target.RawQuery, target.ForceQuery = "", false
			r.URL = &target
			proxy.ServeHTTP(w, r)
			return true
		}
		w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
		registryError(w, http.StatusBadRequest, "NAME_INVALID", "ns requires a manifest or blob GET/HEAD")
		return true
	}
	w.Header().Set("Docker-Distribution-API-Version", "registry/2.0")
	read, reason := policy.classifyRead(r, logicalRegistry(namespaces[0]))
	if read.kind == "" || reason == "invalid_repository" {
		registryError(w, http.StatusBadRequest, "NAME_INVALID", "ns requires a manifest or blob GET/HEAD and a repository matching the registry namespace")
		return true
	}
	if reason != "" {
		slog.DebugContext(r.Context(), "namespace_pull_denied", "request_id", requestID(r.Context()),
			"repository", read.repository.downstream, "reason", reason)
		registryError(w, http.StatusNotFound, "NAME_UNKNOWN", "repository not available through namespace pulls")
		return true
	}
	pull := &namespacePull{original: r, read: read}
	proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), namespacePullKey{}, pull)))
	return true
}

// ParseQuery can discard a malformed ns pair; do not route it to Zot.
func hasNamespaceKey(raw string) bool {
	for field := range strings.SplitSeq(raw, "&") {
		key, _, _ := strings.Cut(field, "=")
		if decoded, err := url.QueryUnescape(key); err == nil && decoded == "ns" {
			return true
		}
	}
	return false
}

func rewriteNamespaceProbe(out *http.Request) {
	pull, _ := out.Context().Value(namespacePullKey{}).(*namespacePull)
	if pull == nil {
		return
	}
	// Zot applies the same repository pull authorization to tags/list before
	// handling storage. The auth probe must not depend on any local manifest.
	out.Method = http.MethodGet
	out.URL.Path = "/v2/" + pull.read.repository.downstream + "/tags/list"
	out.URL.RawPath, out.URL.RawQuery, out.URL.ForceQuery = "", "n=1", false
	out.Body, out.GetBody, out.ContentLength = nil, nil, 0
	out.Trailer, out.TransferEncoding = nil, nil
	for _, header := range []string{
		"Range", "If-Match", "If-None-Match", "If-Modified-Since", "If-Unmodified-Since", "If-Range",
		"Accept-Encoding", "Content-Length", "Content-Type", "Content-Encoding", "Expect", "Connection", "Upgrade",
	} {
		out.Header.Del(header)
	}
	out.Header.Set("Accept", "application/json")
}

func namespaceProbeResult(resp *http.Response, read readRequest) error {
	switch resp.StatusCode {
	case http.StatusOK:
		const maxProbeBytes = 16 << 10
		types := resp.Header.Values("Content-Type")
		if resp.Body != nil && len(types) == 1 && len(resp.Header.Values("WWW-Authenticate")) == 0 && resp.ContentLength <= maxProbeBytes {
			if mediaType, _, err := mime.ParseMediaType(types[0]); err == nil && mediaType == "application/json" {
				body, err := io.ReadAll(io.LimitReader(resp.Body, maxProbeBytes+1))
				if err == nil && len(body) <= maxProbeBytes && validNamespaceTags(body, read.repository.downstream) {
					return &mirrorRead{read}
				}
			}
		}
	case http.StatusNotFound:
		// A typed, same-repository miss from the trusted backend means
		// authorization passed; we do not use its storage result.
		if backendMissMetadataRejection(resp) == "" &&
			backendTypedMiss(resp, readRequest{kind: "tags", repository: read.repository}) != notBackendMiss {
			return &mirrorRead{read}
		}
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil
	default:
		if resp.StatusCode >= 500 && resp.StatusCode < 600 {
			return nil
		}
	}
	return errNamespaceProbe
}

func validNamespaceTags(body []byte, repository string) bool {
	fields := backendJSONObject(body)
	var tags []string
	return backendStringMatches(fields["name"], repository) && json.Unmarshal(fields["tags"], &tags) == nil
}

func (c *mirrorCache) serveColdBlobHead(w http.ResponseWriter, r *http.Request, repo resolvedRepository, digest string) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	length, err := c.fetchBlobHead(ctx, repo, digest)
	if err != nil {
		readFetchFailed(w, r, repo, "blobs", digest, err, nil)
		return
	}
	setBlobHeaders(w, digest)
	if length >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(length, 10))
	}
	w.WriteHeader(http.StatusOK)
}

func (c *mirrorCache) fetchBlobHead(ctx context.Context, repo resolvedRepository, digest string) (int64, error) {
	usage, err := c.quota.acquire(repo.logicalRegistry)
	if err != nil {
		return -1, diagnoseAt("quota_acquire", err)
	}
	defer c.quota.release(repo.logicalRegistry, usage)
	client, release, err := c.upstream.acquire(ctx, repo.source)
	if err != nil {
		return -1, diagnoseAt("upstream_acquire", err)
	}
	defer release()
	u := upstreamResourceURL(repo.source, "blobs", digest)
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, u.String(), nil)
	if err != nil {
		return -1, diagnoseAt("upstream_request", err)
	}
	resp, err := doUpstream(client, req, false)
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	return resp.ContentLength, nil
}
