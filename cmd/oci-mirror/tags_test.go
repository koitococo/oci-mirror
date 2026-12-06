package main

import (
	"encoding/json"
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

func TestOverlayTags(t *testing.T) {
	const repo = "docker.io/library/alpine"
	const hubPath = "/v2/library/alpine/tags/list"
	const auth = "Basic ZG93bnN0cmVhbTpwYXNzd29yZA=="
	for _, tc := range []struct {
		name, repository, method, query, detail                string
		policy                                                 fallbackPolicy
		backendStatus, probeStatus, upstreamStatus, wantStatus int
		paginate, foreignLink                                  bool
	}{
		{name: "distribution miss and pagination", detail: `{"Name":%q}`, backendStatus: 404, upstreamStatus: 200, wantStatus: 200, query: "n=1", paginate: true},
		{name: "reject foreign continuation", detail: `{"Name":%q}`, backendStatus: 404, upstreamStatus: 200, wantStatus: 502, query: "n=1", foreignLink: true},
		{name: "Zot confirmed miss", detail: `{"name":%q}`, backendStatus: 404, probeStatus: 404, upstreamStatus: 200, wantStatus: 200},
		{name: "local hit does not merge", backendStatus: 200, wantStatus: 200, query: "n=1"},
		{name: "generic backend 404", backendStatus: 404, wantStatus: 404},
		{name: "Zot storage failure", detail: `{"name":%q}`, backendStatus: 404, probeStatus: 500, wantStatus: 404, query: "n=1"},
		{name: "short name", repository: "alpine", detail: `{"Name":%q}`, backendStatus: 404, wantStatus: 404},
		{name: "denied", detail: `{"Name":%q}`, policy: fallbackPolicy{denied: map[string]struct{}{"docker.io": {}}}, backendStatus: 404, wantStatus: 404},
		{name: "not allowed", detail: `{"Name":%q}`, policy: fallbackPolicy{allowed: map[string]struct{}{"ghcr.io": {}}}, backendStatus: 404, wantStatus: 404},
		{name: "local only", detail: `{"Name":%q}`, policy: fallbackPolicy{localOnlyPrefixes: map[string]struct{}{"docker.io/library": {}}}, backendStatus: 404, wantStatus: 404},
		{name: "HEAD", method: http.MethodHead, detail: `{"Name":%q}`, backendStatus: 404, wantStatus: 404},
		{name: "arbitrary query", query: "random=1", detail: `{"Name":%q}`, backendStatus: 404, wantStatus: 404},
		{name: "unauthorized", backendStatus: 401, wantStatus: 401},
		{name: "forbidden", backendStatus: 403, wantStatus: 403},
		{name: "upstream not found", detail: `{"Name":%q}`, backendStatus: 404, upstreamStatus: 404, wantStatus: 404},
		{name: "upstream failure", detail: `{"Name":%q}`, backendStatus: 404, upstreamStatus: 500, wantStatus: 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository := tc.repository
			if repository == "" {
				repository = repo
			}
			method := tc.method
			if method == "" {
				method = http.MethodGet
			}
			path := "/v2/" + repository + "/tags/list"
			backendBody := `{"error":"original backend response"}`
			if tc.detail != "" {
				backendBody = fmt.Sprintf(`{"errors":[{"code":"NAME_UNKNOWN","message":"repository name not known to registry","detail":%s}]}`, fmt.Sprintf(tc.detail, repository))
			} else if tc.backendStatus == 200 {
				backendBody = fmt.Sprintf(`{"name":%q,"tags":["local"]}`, repository)
			}
			var lists, probes, upstreamCalls, upstreamLists atomic.Int32
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != auth {
					t.Error("backend did not receive downstream authorization")
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Zot-Test", "original")
				if tc.backendStatus == 401 {
					w.Header().Set("WWW-Authenticate", `Basic realm="Zot"`)
				}
				switch r.URL.Path {
				case path:
					page := lists.Add(1)
					wantQuery := tc.query
					if tc.paginate && page == 2 {
						wantQuery = "last=first&n=1"
					}
					if r.Method != method || r.URL.RawQuery != wantQuery {
						t.Errorf("backend request = %s %s, want %s %s?%s", r.Method, r.URL, method, path, wantQuery)
					}
					if tc.backendStatus == 200 {
						w.Header().Set("Link", "<"+path+`?n=1&last=local>; rel="next"`)
					}
					w.WriteHeader(tc.backendStatus)
					if r.Method != http.MethodHead {
						_, _ = io.WriteString(w, backendBody)
					}
				case "/v2/" + repository + "/manifests/latest":
					probes.Add(1)
					if r.Method != http.MethodHead || r.URL.RawQuery != "" || tc.probeStatus == 0 {
						t.Errorf("unexpected backend probe %s %s", r.Method, r.URL)
						w.WriteHeader(500)
						return
					}
					w.WriteHeader(tc.probeStatus)
				default:
					t.Errorf("unexpected backend request %s %s", r.Method, r.URL)
					w.WriteHeader(500)
				}
			}))
			defer backend.Close()
			backendURL, err := url.Parse(backend.URL)
			if err != nil {
				t.Fatal(err)
			}
			hub := upstreamAuthRoundTripper(func(r *http.Request) (*http.Response, error) {
				upstreamCalls.Add(1)
				if tc.upstreamStatus == 0 || r.URL.Scheme != "https" || r.URL.Host != "registry-1.docker.io" {
					t.Errorf("unexpected upstream request %s %s", r.Method, r.URL)
					return nil, errors.New("unexpected upstream request")
				}
				if r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
					t.Error("downstream credentials reached upstream")
				}
				status, body := http.StatusOK, ""
				header := http.Header{"Content-Type": {"application/json"}}
				switch r.URL.Path {
				case "/v2/":
				case hubPath:
					page := upstreamLists.Add(1)
					status = tc.upstreamStatus
					wantQuery := tc.query
					body = `{"name":"library/alpine","tags":["first"]}`
					if tc.foreignLink {
						header.Set("Link", `<https://example.com/v2/library/alpine/tags/list?n=1&last=first>; rel="next"`)
					} else if tc.paginate && page == 1 {
						header.Set("Link", `<https://registry-1.docker.io/v2/library/alpine/tags/list?n=1&last=first>; rel="next"`)
					} else if tc.paginate && page == 2 {
						wantQuery = "last=first&n=1"
						body = `{"name":"library/alpine","tags":["second"]}`
					}
					wantValues, _ := url.ParseQuery(wantQuery)
					if r.Method != http.MethodGet || r.URL.Query().Encode() != wantValues.Encode() {
						t.Errorf("upstream request = %s %s, want GET %s?%s", r.Method, r.URL, hubPath, wantQuery)
					}
					if status != 200 {
						body = `{"errors":[{"code":"NAME_UNKNOWN","message":"upstream not found"}]}`
					}
				default:
					t.Errorf("unexpected upstream path %q", r.URL.Path)
					return nil, errors.New("unexpected upstream path")
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), ContentLength: int64(len(body)), Request: r}, nil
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
			handler := overlay(backendURL, tc.policy, cache, backend.Client().Transport)
			request := func(target string) *httptest.ResponseRecorder {
				r := httptest.NewRequest(method, target, nil)
				r.Header.Set("Authorization", auth)
				r.Header.Set("Cookie", "session=downstream")
				res := httptest.NewRecorder()
				handler.ServeHTTP(res, r)
				if res.Code != tc.wantStatus {
					t.Fatalf("status = %d, want %d; body = %q", res.Code, tc.wantStatus, res.Body)
				}
				return res
			}
			checkPage := func(res *httptest.ResponseRecorder, tag string) {
				var body struct {
					Name string   `json:"name"`
					Tags []string `json:"tags"`
				}
				if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil || body.Name != repository || len(body.Tags) != 1 || body.Tags[0] != tag {
					t.Fatalf("invalid tags page %q: %v", res.Body, err)
				}
			}
			target := path
			if tc.query != "" {
				target += "?" + tc.query
			}
			res := request(target)
			wantLists, wantUpstreamLists := int32(1), int32(0)
			switch {
			case tc.upstreamStatus == 0:
				if upstreamCalls.Load() != 0 || res.Header().Get("X-Zot-Test") != "original" || method != http.MethodHead && res.Body.String() != backendBody {
					t.Errorf("backend response not preserved: %s %v; upstream calls %d", res.Body, res.Header(), upstreamCalls.Load())
				}
				if tc.backendStatus == 401 && res.Header().Get("WWW-Authenticate") != `Basic realm="Zot"` {
					t.Error("backend challenge not preserved")
				}
				if tc.backendStatus == 200 && res.Header().Get("Link") != "<"+path+`?n=1&last=local>; rel="next"` {
					t.Errorf("local pagination link not preserved: %v", res.Header())
				}
			case tc.foreignLink:
				wantUpstreamLists = 1
				if res.Header().Get("Link") != "" {
					t.Errorf("rejected continuation was forwarded: %q", res.Header().Get("Link"))
				}
			case tc.upstreamStatus == 200:
				wantUpstreamLists = 1
				checkPage(res, "first")
				if tc.paginate {
					link := res.Header().Get("Link")
					wantLink := "<" + path + `?last=first&n=1>; rel="next"`
					if link != wantLink {
						t.Fatalf("Link = %q, want %q", link, wantLink)
					}
					next := request(strings.SplitN(strings.TrimPrefix(link, "<"), ">", 2)[0])
					checkPage(next, "second")
					if next.Header().Get("Link") != "" {
						t.Errorf("last page has next link %q", next.Header().Get("Link"))
					}
					wantLists, wantUpstreamLists = 2, 2
				}
			default:
				wantUpstreamLists = 1
				if tc.upstreamStatus == 404 && !strings.Contains(res.Body.String(), `"NAME_UNKNOWN"`) {
					t.Errorf("upstream miss did not produce NAME_UNKNOWN: %s", res.Body)
				}
			}
			if lists.Load() != wantLists || upstreamLists.Load() != wantUpstreamLists {
				t.Errorf("backend/upstream list calls = %d/%d, want %d/%d", lists.Load(), upstreamLists.Load(), wantLists, wantUpstreamLists)
			}
			wantProbes := int32(0)
			if tc.probeStatus != 0 {
				wantProbes = 1
			}
			if probes.Load() != wantProbes {
				t.Errorf("backend probe calls = %d, want %d", probes.Load(), wantProbes)
			}
		})
	}
}
