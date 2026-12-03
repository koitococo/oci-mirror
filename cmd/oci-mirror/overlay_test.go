package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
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
