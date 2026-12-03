package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
)

func TestLocalOnlyRepositoryPreservesBackendManifestResponse(t *testing.T) {
	const repo = "private/team/app"
	digest := "sha256:" + strings.Repeat("a", 64)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			w.Header().Set("WWW-Authenticate", `Basic realm="registry"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch ref := r.URL.Path[strings.LastIndexByte(r.URL.Path, '/')+1:]; ref {
		case digest, "unpublished":
			w.WriteHeader(http.StatusNotFound)
			fmt.Fprintf(w, `{"errors":[{"code":"MANIFEST_UNKNOWN","detail":{"reference":%q}}]}`, ref)
		case "present":
			w.Header().Set("Docker-Content-Digest", digest)
			w.WriteHeader(http.StatusOK)
		case "forbidden":
			w.WriteHeader(http.StatusForbidden)
		case "unavailable":
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer backend.Close()
	backendURL, err := url.Parse(backend.URL)
	if err != nil {
		t.Fatal(err)
	}
	handler := overlay(backendURL, fallbackPolicy{localOnlyPrefixes: map[string]struct{}{"private": {}}}, nil, backend.Client().Transport)
	for _, tc := range []struct {
		method, ref, header, value string
		anonymous                  bool
		status                     int
	}{
		{http.MethodHead, digest, "Content-Type", "application/json", false, http.StatusNotFound},
		{http.MethodGet, "unpublished", "Content-Type", "application/json", false, http.StatusNotFound},
		{http.MethodHead, "present", "Docker-Content-Digest", digest, false, http.StatusOK},
		{http.MethodHead, digest, "WWW-Authenticate", `Basic realm="registry"`, true, http.StatusUnauthorized},
		{http.MethodHead, "forbidden", "", "", false, http.StatusForbidden},
		{http.MethodHead, "unavailable", "", "", false, http.StatusServiceUnavailable},
	} {
		t.Run(tc.method+"/"+tc.ref+"/"+http.StatusText(tc.status), func(t *testing.T) {
			req := httptest.NewRequest(tc.method, "/v2/"+repo+"/manifests/"+tc.ref, nil)
			if !tc.anonymous {
				req.SetBasicAuth("writer", "test")
			}
			resp := httptest.NewRecorder()
			handler.ServeHTTP(resp, req)
			if resp.Code != tc.status || resp.Header().Get(tc.header) != tc.value {
				t.Fatalf("got status %d and %s %q; want %d and %q", resp.Code, tc.header, resp.Header().Get(tc.header), tc.status, tc.value)
			}
			if tc.method == http.MethodGet && !strings.Contains(resp.Body.String(), `"code":"MANIFEST_UNKNOWN"`) {
				t.Fatalf("registry miss body not preserved: %s", resp.Body.String())
			}
		})
	}
}

func TestLocalOnlyRepositoryPrefix(t *testing.T) {
	policy := fallbackPolicy{localOnlyPrefixes: make(map[string]struct{})}
	add := repositoryPrefixFlag(policy.localOnlyPrefixes)
	for _, pattern := range []string{"private/*", "team/images/*", "ghcr.io/acme/*"} {
		if err := add(pattern); err != nil {
			t.Fatalf("valid pattern %q rejected: %v", pattern, err)
		}
	}
	for _, pattern := range []string{"private/app", "*", "/*", "private*", "private/**", "private/*/app", "private//*", "Private/*"} {
		if err := add(pattern); err == nil {
			t.Errorf("invalid pattern %q accepted", pattern)
		}
	}
	for _, tc := range []struct {
		repo string
		want bool
	}{
		{"private/app", true},
		{"private/team/app", true},
		{"team/images/app", true},
		{"ghcr.io/acme/app", true},
		{"private", false},
		{"private-other/app", false},
		{"team/images", false},
		{"team/images-other/app", false},
		{"docker.io/private/app", false},
	} {
		req := httptest.NewRequest(http.MethodHead, "/v2/"+tc.repo+"/manifests/latest", nil)
		_, got := policy.classify(req)
		want := ""
		if tc.want {
			want = "repository_local_only"
		}
		if got != want {
			t.Errorf("%s: fallback rejection %q, want %q", tc.repo, got, want)
		}
	}
}

func TestImplicitDockerHubReadPreservesZotMiss(t *testing.T) {
	const (
		repo     = "run-npu/ssh-helper"
		media    = "application/vnd.oci.image.manifest.v1+json"
		manifest = `{"schemaVersion":2,"mediaType":"` + media + `","layers":[]}`
	)
	for _, tc := range []struct {
		name, method, repository, resource string
		zot, hub, want, zotCalls           int
	}{
		{"implicit Hub 404", http.MethodGet, repo, "manifests/missing", 404, 404, 404, 3},
		{"implicit Hub 500", http.MethodGet, repo, "manifests/missing", 404, 500, 404, 3},
		{"implicit HEAD miss", http.MethodHead, repo, "manifests/missing", 404, 404, 404, 3},
		{"implicit public manifest", http.MethodGet, repo, "manifests/public", 404, 200, 200, 2},
		{"implicit missing blob", http.MethodGet, repo, "blobs/sha256:" + strings.Repeat("a", 64), 404, 404, 404, 2},
		{"explicit Hub 500", http.MethodGet, "docker.io/" + repo, "manifests/missing", 404, 500, 502, 2},
		{"explicit Hub endpoint 404", http.MethodGet, "registry-1.docker.io/" + repo, "manifests/missing", 404, 404, 404, 2},
		{"Zot hit", http.MethodGet, repo, "manifests/local", 200, 0, 200, 1},
		{"Zot unauthorized", http.MethodGet, repo, "manifests/private", 401, 0, 401, 1},
		{"Zot forbidden", http.MethodGet, repo, "manifests/private", 403, 0, 403, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			miss := fmt.Sprintf("{\"errors\":[{\"code\":\"NAME_UNKNOWN\",\"message\":\"repository name not known to registry\",\"detail\":{\"name\":%q}}]}\n", tc.repository)
			path := "/v2/" + tc.repository + "/" + tc.resource
			var zotCalls, hubCalls atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				zotCalls.Add(1)
				if r.URL.Path != path {
					t.Errorf("Zot path = %q, want %q", r.URL.Path, path)
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Zot-Test", "original")
				if tc.zot == http.StatusUnauthorized {
					w.Header().Set("WWW-Authenticate", `Basic realm="Zot"`)
				}
				w.WriteHeader(tc.zot)
				if r.Method == http.MethodGet {
					body := "Zot response"
					if tc.zot == http.StatusNotFound {
						body = miss
					}
					_, _ = io.WriteString(w, body)
				}
			}))
			defer backend.Close()
			backendURL, err := url.Parse(backend.URL)
			if err != nil {
				t.Fatal(err)
			}
			hubPath := "/v2/" + repo + "/" + tc.resource
			hub := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
				hubCalls.Add(1)
				if r.URL.Scheme != "https" || r.URL.Host != "registry-1.docker.io" || tc.hub == 0 {
					t.Errorf("unexpected upstream request %s %s", r.Method, r.URL)
					return nil, errors.New("unexpected upstream request")
				}
				status, body := http.StatusOK, ""
				switch r.URL.Path {
				case "/v2/":
				case hubPath:
					status, body = tc.hub, manifest
				default:
					t.Errorf("unexpected Hub path %q", r.URL.Path)
					return nil, errors.New("unexpected Hub path")
				}
				return &http.Response{
					StatusCode: status, Header: http.Header{"Content-Type": {media}},
					Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r,
				}, nil
			})
			limits := cacheLimits{
				manifestBytes: 4096, manifestEntries: 16, blobBytes: 4096, blobEntries: 16,
				stagingBytes: 4096, upstreamStagingBytes: 4096, fetches: 2, upstreamFetches: 2,
			}
			cache, err := newMirrorCache(t.Context(), t.TempDir(), hub, limits,
				upstreamLimits{registries: 1, scopes: 1, burst: 16, requestsPerSecond: 100}, upstreamAuth{})
			if err != nil {
				t.Fatal(err)
			}
			defer cache.close()
			res := httptest.NewRecorder()
			overlay(backendURL, fallbackPolicy{}, cache, backend.Client().Transport).
				ServeHTTP(res, httptest.NewRequest(tc.method, path, nil))
			if res.Code != tc.want {
				t.Errorf("status = %d, want %d; body = %q", res.Code, tc.want, res.Body)
			}
			body, zotHeader := res.Body.String(), res.Header().Get("X-Zot-Test")
			if tc.method == http.MethodHead && body != "" {
				t.Errorf("HEAD response unexpectedly sent a body: %q", body)
			}
			if tc.zot == http.StatusUnauthorized && res.Header().Get("WWW-Authenticate") != `Basic realm="Zot"` {
				t.Errorf("Zot authentication challenge not preserved: %v", res.Header())
			}
			switch {
			case tc.hub == 0:
				if body != "Zot response" || zotHeader != "original" || hubCalls.Load() != 0 {
					t.Errorf("expected Zot response with no upstream calls, got %q, Zot header %q, %d upstream calls", body, zotHeader, hubCalls.Load())
				}
			case tc.hub == http.StatusOK:
				if body != manifest || zotHeader != "" {
					t.Errorf("expected public manifest, got %q, Zot header %q", body, zotHeader)
				}
			case tc.repository == repo:
				if zotHeader != "original" || tc.method == http.MethodGet && body != miss {
					t.Errorf("expected original Zot miss %q, got %q, Zot header %q", miss, body, zotHeader)
				}
			default:
				if zotHeader != "" || body == miss {
					t.Errorf("expected explicit Hub error, got %q, Zot header %q", body, zotHeader)
				}
			}
			if got := int(zotCalls.Load()); got != tc.zotCalls {
				t.Errorf("Zot calls = %d, want %d", got, tc.zotCalls)
			}
		})
	}
}
