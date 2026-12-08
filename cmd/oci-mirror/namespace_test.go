package main

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	namespaceTestRepo      = "rancher/rke2-runtime"
	namespaceTestHub       = "registry-1.docker.io"
	namespaceTestMedia     = "application/vnd.oci.image.manifest.v1+json"
	namespaceTestManifest  = `{"schemaVersion":2,"mediaType":"` + namespaceTestMedia + `","layers":[]}`
	namespaceTestQuery     = "?ns=docker.io"
	namespaceTestCanonical = "docker.io/" + namespaceTestRepo
	namespaceTestTags      = `{"name":"` + namespaceTestCanonical + `","tags":["latest"]}`
	namespaceTestMiss      = `{"errors":[{"code":"NAME_UNKNOWN","detail":{"name":"` + namespaceTestCanonical + `"}}]}`
	namespaceTestZotAuth   = "Bearer downstream-only"
)

func namespaceTestResponse(r *http.Request, status int, headers http.Header, body string) (*http.Response, error) {
	length := int64(len(body))
	if r.Method == http.MethodHead {
		body = ""
	}
	return &http.Response{
		StatusCode: status, Header: headers, Body: io.NopCloser(strings.NewReader(body)), ContentLength: length, Request: r,
	}, nil
}

func namespaceTestHandler(t *testing.T, policy fallbackPolicy, auth upstreamAuth, zot, upstream upstreamAuthRoundTripper) http.Handler {
	t.Helper()
	limits := cacheLimits{
		manifestBytes: 4096, manifestEntries: 16, blobBytes: 4096, blobEntries: 16,
		stagingBytes: 4096, upstreamStagingBytes: 4096, fetches: 2, upstreamFetches: 2,
	}
	cache, err := newMirrorCache(t.Context(), t.TempDir(), upstream, limits,
		upstreamLimits{registries: 4, scopes: 4, burst: 16, requestsPerSecond: 100}, auth)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cache.close() })
	return overlay(&url.URL{Scheme: "http", Host: "zot.example"}, policy, cache, zot)
}

func namespaceTestUnexpected(t *testing.T, target string) upstreamAuthRoundTripper {
	return func(r *http.Request) (*http.Response, error) {
		err := fmt.Errorf("unexpected %s request: %s %s", target, r.Method, r.URL)
		t.Error(err)
		return nil, err
	}
}

func namespaceTestRequest(handler http.Handler, method, target string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, target, nil)
	r.Header.Set("Authorization", namespaceTestZotAuth)
	r.AddCookie(&http.Cookie{Name: "downstream", Value: "private"})
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, r)
	return res
}

func namespaceTestProbe(t *testing.T, r *http.Request, respond upstreamAuthRoundTripper) (*http.Response, error) {
	t.Helper()
	if r.Method != http.MethodGet || r.URL.Host != "zot.example" ||
		r.URL.Path != "/v2/"+namespaceTestCanonical+"/tags/list" || r.URL.RawQuery != "n=1" ||
		r.Header.Get("Authorization") != namespaceTestZotAuth || r.Header.Get("Cookie") != "downstream=private" {
		return namespaceTestUnexpected(t, "Zot")(r)
	}
	return respond(r)
}

func TestNamespaceAuthorizedCache(t *testing.T) {
	const blob = "public blob bytes"
	manifestDigest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(namespaceTestManifest)))
	blobDigest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(blob)))
	manifestPath := "/v2/" + namespaceTestRepo + "/manifests/latest"
	blobPath := "/v2/" + namespaceTestRepo + "/blobs/" + blobDigest
	const challenge = `Bearer realm="https://mirror.example/token",service="zot",scope="repository:` + namespaceTestCanonical + `:pull"`
	var probeCalls int
	probeStatus, probeBody := http.StatusOK, namespaceTestTags
	probeContentType, probeChallenge := "application/json", ""
	var probeErr error
	zot := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
		probeCalls++
		return namespaceTestProbe(t, r, func(r *http.Request) (*http.Response, error) {
			if probeErr != nil {
				return nil, probeErr
			}
			headers := http.Header{"Content-Type": {probeContentType}}
			if probeChallenge != "" {
				headers.Set("WWW-Authenticate", probeChallenge)
			}
			return namespaceTestResponse(r, probeStatus, headers, probeBody)
		})
	})
	var rejectUpstream atomic.Bool
	var manifests, blobHeads, blobGets atomic.Int32
	upstream := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
		if rejectUpstream.Load() {
			return namespaceTestUnexpected(t, "upstream")(r)
		}
		if r.URL.Scheme != "https" || r.URL.Host != namespaceTestHub || r.URL.RawQuery != "" ||
			r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			return namespaceTestUnexpected(t, "upstream")(r)
		}
		switch r.URL.Path {
		case "/v2/":
			return namespaceTestResponse(r, http.StatusOK, nil, "")
		case manifestPath:
			if r.Method != http.MethodGet {
				return namespaceTestUnexpected(t, "upstream")(r)
			}
			manifests.Add(1)
			return namespaceTestResponse(r, http.StatusOK, http.Header{"Content-Type": {namespaceTestMedia}}, namespaceTestManifest)
		case blobPath:
			switch r.Method {
			case http.MethodHead:
				blobHeads.Add(1)
			case http.MethodGet:
				blobGets.Add(1)
			default:
				return namespaceTestUnexpected(t, "upstream")(r)
			}
			return namespaceTestResponse(r, http.StatusOK, http.Header{
				"Content-Type": {"application/octet-stream"}, "Docker-Content-Digest": {blobDigest},
				"Content-Length": {strconv.Itoa(len(blob))},
			}, blob)
		default:
			return namespaceTestUnexpected(t, "upstream")(r)
		}
	})
	handler := namespaceTestHandler(t, fallbackPolicy{}, upstreamAuth{}, zot, upstream)
	for i, tc := range []struct {
		name, method, target, content, digest string
		manifests, heads, gets                int32
	}{
		{"cold manifest HEAD", http.MethodHead, manifestPath, namespaceTestManifest, manifestDigest, 1, 0, 0},
		{"pinned manifest GET on explicit path", http.MethodGet, "/v2/docker.io/" + namespaceTestRepo + "/manifests/latest", namespaceTestManifest, manifestDigest, 1, 0, 0},
		{"cold blob HEAD", http.MethodHead, blobPath, blob, blobDigest, 1, 1, 0},
		{"blob GET after HEAD", http.MethodGet, blobPath, blob, blobDigest, 1, 1, 1},
		{"cached blob HEAD on explicit path", http.MethodHead, "/v2/docker.io/" + namespaceTestRepo + "/blobs/" + blobDigest, blob, blobDigest, 1, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := namespaceTestRequest(handler, tc.method, tc.target+namespaceTestQuery)
			wantBody := tc.content
			if tc.method == http.MethodHead {
				wantBody = ""
			}
			if res.Code != http.StatusOK || res.Body.String() != wantBody ||
				res.Header().Get("Docker-Content-Digest") != tc.digest || res.Header().Get("Content-Length") != strconv.Itoa(len(tc.content)) {
				t.Fatalf("response = %d, headers %v, body %q", res.Code, res.Header(), res.Body)
			}
			if probeCalls != i+1 {
				t.Fatalf("Zot probes = %d, want %d", probeCalls, i+1)
			}
			if m, h, g := manifests.Load(), blobHeads.Load(), blobGets.Load(); m != tc.manifests || h != tc.heads || g != tc.gets {
				t.Fatalf("upstream Manifest, Blob HEAD, Blob GET counts = %d, %d, %d; want %d, %d, %d", m, h, g, tc.manifests, tc.heads, tc.gets)
			}
		})
	}

	rejectUpstream.Store(true)
	for _, tc := range []struct {
		name, body, contentType, challenge, wantChallenge string
		status, want                                      int
		err                                               error
	}{
		{name: "challenge", status: http.StatusUnauthorized, challenge: challenge, want: http.StatusUnauthorized, wantChallenge: challenge},
		{name: "denied", status: http.StatusForbidden, want: http.StatusForbidden},
		{name: "transport failure", err: errors.New("Zot transport failed"), want: http.StatusBadGateway},
		{name: "backend failure", status: http.StatusInternalServerError, want: http.StatusInternalServerError},
		{name: "redirect", status: http.StatusTemporaryRedirect, want: http.StatusBadGateway},
		{name: "untyped 404", status: http.StatusNotFound, body: `{}`, want: http.StatusBadGateway},
		{name: "different repo 404", status: http.StatusNotFound, body: strings.Replace(namespaceTestMiss, namespaceTestCanonical, "docker.io/other/repo", 1), want: http.StatusBadGateway},
		{name: "challenged 404", status: http.StatusNotFound, body: namespaceTestMiss, challenge: challenge, want: http.StatusBadGateway},
		{name: "invalid 200", status: http.StatusOK, body: `{"name":"` + namespaceTestCanonical + `","tags":true}`, want: http.StatusBadGateway},
		{name: "different repo 200", status: http.StatusOK, body: strings.Replace(namespaceTestTags, namespaceTestCanonical, "docker.io/other/repo", 1), want: http.StatusBadGateway},
		{name: "wrong media type 200", status: http.StatusOK, body: namespaceTestTags, contentType: "text/plain", want: http.StatusBadGateway},
		{name: "challenged 200", status: http.StatusOK, body: namespaceTestTags, challenge: challenge, want: http.StatusBadGateway},
	} {
		t.Run(tc.name+" blocks warm cache", func(t *testing.T) {
			probeStatus, probeBody, probeErr = tc.status, tc.body, tc.err
			probeContentType, probeChallenge = tc.contentType, tc.challenge
			if probeContentType == "" {
				probeContentType = "application/json"
			}
			coldManifestPath := "/v2/" + namespaceTestRepo + "/manifests/uncached"
			for _, path := range []string{manifestPath, blobPath, coldManifestPath} {
				before := probeCalls
				res := namespaceTestRequest(handler, http.MethodGet, path+namespaceTestQuery)
				if res.Code != tc.want || res.Header().Get("WWW-Authenticate") != tc.wantChallenge ||
					res.Header().Get("Docker-Content-Digest") != "" ||
					strings.Contains(res.Body.String(), namespaceTestManifest) || strings.Contains(res.Body.String(), blob) {
					t.Errorf("%s: response = %d, headers %v, body %q", path, res.Code, res.Header(), res.Body)
				}
				if probeCalls != before+1 {
					t.Errorf("%s: Zot probes = %d, want %d", path, probeCalls-before, 1)
				}
			}
		})
	}
}

func TestNamespaceRejectsWithoutBackendOrUpstream(t *testing.T) {
	manifestPath := "/v2/" + namespaceTestRepo + "/manifests/latest"
	blobPath := "/v2/" + namespaceTestRepo + "/blobs/sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, method, target string
		policy               fallbackPolicy
		status               int
	}{
		{"empty ns", http.MethodGet, manifestPath + "?ns=", fallbackPolicy{}, http.StatusBadRequest},
		{"bare ns", http.MethodGet, manifestPath + "?ns", fallbackPolicy{}, http.StatusBadRequest},
		{"invalid percent escape", http.MethodHead, manifestPath + "?ns=docker.io%ZZ", fallbackPolicy{}, http.StatusBadRequest},
		{"duplicate ns", http.MethodGet, blobPath + "?ns=docker.io&ns=docker.io", fallbackPolicy{}, http.StatusBadRequest},
		{"extra parameter", http.MethodHead, blobPath + "?other=1&ns=docker.io", fallbackPolicy{}, http.StatusBadRequest},
		{"conflicting explicit registry", http.MethodGet, "/v2/ghcr.io/" + namespaceTestRepo + "/manifests/latest" + namespaceTestQuery, fallbackPolicy{}, http.StatusBadRequest},
		{"namespace with port", http.MethodGet, manifestPath + "?ns=docker.io:443", fallbackPolicy{}, http.StatusBadRequest},
		{"IP namespace", http.MethodGet, manifestPath + "?ns=192.0.2.10", fallbackPolicy{}, http.StatusBadRequest},
		{"unsupported method", http.MethodPut, manifestPath + namespaceTestQuery, fallbackPolicy{}, http.StatusBadRequest},
		{"unsupported resource", http.MethodGet, "/v2/" + namespaceTestRepo + "/tags/list" + namespaceTestQuery, fallbackPolicy{}, http.StatusBadRequest},
		{"denied registry", http.MethodGet, manifestPath + namespaceTestQuery, fallbackPolicy{denied: map[string]struct{}{"docker.io": {}}}, http.StatusNotFound},
		{"local-only repository", http.MethodHead, blobPath + namespaceTestQuery, fallbackPolicy{localOnlyPrefixes: map[string]struct{}{"rancher": {}}}, http.StatusNotFound},
		{"canonical local-only repository", http.MethodHead, blobPath + namespaceTestQuery, fallbackPolicy{localOnlyPrefixes: map[string]struct{}{"docker.io/rancher": {}}}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			handler := namespaceTestHandler(t, tc.policy, upstreamAuth{}, namespaceTestUnexpected(t, "Zot"), namespaceTestUnexpected(t, "upstream"))
			res := namespaceTestRequest(handler, tc.method, tc.target)
			if res.Code != tc.status {
				t.Fatalf("status = %d, want %d; body %q", res.Code, tc.status, res.Body)
			}
		})
	}
}

func TestNamespaceZotMissUsesUpstreamAuthFile(t *testing.T) {
	const (
		tokenHost     = "auth.docker.io"
		basic         = "Basic dXNlcjpwYXNz"
		privateBearer = "Bearer private-token"
	)
	manifestPath := "/v2/" + namespaceTestRepo + "/manifests/latest"
	authfile := filepath.Join(t.TempDir(), "auth.json")
	if err := os.WriteFile(authfile, []byte(`{"auths":{"https://index.docker.io/v1/":{"auth":"dXNlcjpwYXNz"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	var probes, tokenCalls, manifestCalls int
	zot := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
		probes++
		return namespaceTestProbe(t, r, func(r *http.Request) (*http.Response, error) {
			return namespaceTestResponse(r, http.StatusNotFound, http.Header{"Content-Type": {"application/json"}}, namespaceTestMiss)
		})
	})
	upstream := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != "https" || r.Header.Get("Cookie") != "" || probes != 1 {
			return namespaceTestUnexpected(t, "upstream")(r)
		}
		authorization := r.Header.Get("Authorization")
		switch r.URL.Host {
		case tokenHost:
			if r.URL.Path == "/token" && r.URL.Query().Get("scope") == "repository:"+namespaceTestRepo+":pull" && authorization == basic {
				tokenCalls++
				return namespaceTestResponse(r, http.StatusOK, nil, `{"token":"private-token"}`)
			}
		case namespaceTestHub:
			if r.URL.Path == "/v2/" && authorization == "" {
				return namespaceTestResponse(r, http.StatusUnauthorized, http.Header{
					"Www-Authenticate": {`Bearer realm="https://` + tokenHost + `/token",service="registry"`},
				}, "")
			}
			if r.Method == http.MethodGet && r.URL.Path == manifestPath && r.URL.RawQuery == "" && authorization == privateBearer {
				manifestCalls++
				return namespaceTestResponse(r, http.StatusOK, http.Header{"Content-Type": {namespaceTestMedia}}, namespaceTestManifest)
			}
		}
		return namespaceTestUnexpected(t, "upstream")(r)
	})
	handler := namespaceTestHandler(t, fallbackPolicy{}, upstreamAuth{file: loadUpstreamAuthFile(authfile)}, zot, upstream)
	res := namespaceTestRequest(handler, http.MethodGet, manifestPath+namespaceTestQuery)
	if res.Code != http.StatusOK || res.Body.String() != namespaceTestManifest {
		t.Fatalf("response = %d, body %q", res.Code, res.Body)
	}
	if probes != 1 || tokenCalls != 1 || manifestCalls != 1 {
		t.Errorf("Zot probes, authfile token requests, authenticated manifest fetches = %d, %d, %d; want one of each", probes, tokenCalls, manifestCalls)
	}
}

func TestSelfNamespaceZotFirst(t *testing.T) {
	const (
		self         = "r.ltkk.run"
		manifestPath = "/v2/docker.io/library/alpine/manifests/latest"
		hubPath      = "/v2/library/alpine/manifests/latest"
		challenge    = `Bearer realm="https://auth.example/token",service="Zot"`
	)
	blobPath := "/v2/docker.io/library/alpine/blobs/sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, method, path, query, self string
		zot, want, zotCalls             int
		fallback                        bool
	}{
		{"Zot hit", http.MethodGet, manifestPath, "?ns=" + self, self, 200, 200, 1, false},
		{"Zot miss", http.MethodGet, manifestPath, "?ns=" + self, self, 404, 200, 2, true},
		{"Zot challenge", http.MethodGet, manifestPath, "?ns=" + self, self, 401, 401, 1, false},
		{"Blob HEAD miss", http.MethodHead, blobPath, "?ns=" + self, self, 404, 404, 1, false},
		{"bare local path", http.MethodGet, "/v2/private/app/manifests/latest", "?ns=" + self, self, 200, 200, 1, false},
		{"case insensitive self", http.MethodGet, manifestPath, "?ns=R.LTKK.RUN", self, 200, 200, 1, false},
		{"self upstream with ns", http.MethodGet, "/v2/" + self + "/library/alpine/manifests/latest", "?ns=" + self, self, 404, 404, 1, false},
		{"self upstream without ns", http.MethodGet, "/v2/" + self + "/library/alpine/manifests/latest", "", self, 404, 404, 1, false},
		{"undefined self", http.MethodGet, manifestPath, "?ns=" + self, "", 0, 400, 0, false},
		{"extra parameter", http.MethodGet, manifestPath, "?ns=" + self + "&other=1", self, 0, 400, 0, false},
		{"duplicate ns", http.MethodGet, manifestPath, "?ns=" + self + "&ns=" + self, self, 0, 400, 0, false},
		{"unsupported method", http.MethodPut, manifestPath, "?ns=" + self, self, 0, 400, 0, false},
		{"unsupported resource", http.MethodGet, "/v2/docker.io/library/alpine/tags/list", "?ns=" + self, self, 0, 400, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			segments := strings.Split(strings.TrimPrefix(tc.path, "/v2/"), "/")
			repo := strings.Join(segments[:len(segments)-2], "/")
			miss := fmt.Sprintf(`{"errors":[{"code":"NAME_UNKNOWN","detail":{"name":%q}}]}`, repo)
			var zotCalls, upstreamManifests atomic.Int32
			zot := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
				call := zotCalls.Add(1)
				method := tc.method
				if call == 2 && tc.fallback {
					method = http.MethodHead
				}
				if int(call) > tc.zotCalls || r.Method != method || r.URL.Host != "zot.example" ||
					r.URL.Path != tc.path || r.URL.RawQuery != "" || r.URL.ForceQuery ||
					r.Header.Get("Authorization") != namespaceTestZotAuth || r.Header.Get("Cookie") != "downstream=private" {
					return namespaceTestUnexpected(t, "Zot")(r)
				}
				headers := http.Header{"Content-Type": {"application/json"}, "X-Zot-Test": {"original"}}
				body := "Zot response"
				switch tc.zot {
				case http.StatusNotFound:
					body = miss
				case http.StatusUnauthorized:
					headers.Set("WWW-Authenticate", challenge)
				}
				return namespaceTestResponse(r, tc.zot, headers, body)
			})
			upstream := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
				if !tc.fallback || zotCalls.Load() != int32(tc.zotCalls) ||
					r.URL.Scheme != "https" || r.URL.Host != namespaceTestHub || r.URL.RawQuery != "" ||
					r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					return namespaceTestUnexpected(t, "upstream")(r)
				}
				switch {
				case r.URL.Path == "/v2/":
					return namespaceTestResponse(r, http.StatusOK, nil, "")
				case r.Method == http.MethodGet && r.URL.Path == hubPath:
					upstreamManifests.Add(1)
					return namespaceTestResponse(r, http.StatusOK, http.Header{"Content-Type": {namespaceTestMedia}}, namespaceTestManifest)
				default:
					return namespaceTestUnexpected(t, "upstream")(r)
				}
			})
			handler := namespaceTestHandler(t, fallbackPolicy{self: tc.self}, upstreamAuth{}, zot, upstream)
			res := namespaceTestRequest(handler, tc.method, tc.path+tc.query)
			if res.Code != tc.want || zotCalls.Load() != int32(tc.zotCalls) {
				t.Fatalf("status %d, Zot calls %d; want %d, %d; body %q", res.Code, zotCalls.Load(), tc.want, tc.zotCalls, res.Body)
			}
			switch {
			case tc.fallback:
				if upstreamManifests.Load() != 1 || res.Body.String() != namespaceTestManifest || res.Header().Get("X-Zot-Test") != "" {
					t.Fatalf("expected one upstream manifest; got %d, body %q, headers %v", upstreamManifests.Load(), res.Body, res.Header())
				}
			case tc.zotCalls > 0:
				wantBody := "Zot response"
				if tc.zot == http.StatusNotFound {
					wantBody = miss
				}
				if tc.method == http.MethodHead {
					wantBody = ""
				}
				if res.Header().Get("X-Zot-Test") != "original" || res.Body.String() != wantBody {
					t.Fatalf("expected original Zot response, got body %q, headers %v", res.Body, res.Header())
				}
				if tc.zot == http.StatusUnauthorized && res.Header().Get("WWW-Authenticate") != challenge {
					t.Fatalf("Zot challenge not preserved: %v", res.Header())
				}
			}
		})
	}
}
