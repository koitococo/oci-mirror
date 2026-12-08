package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
)

var (
	tagPattern    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type readRequest struct {
	kind, reference string
	repository      resolvedRepository
}

type mirrorRead struct{ read readRequest }

func (*mirrorRead) Error() string { return "request routed to Mirror cache" }

func newBackendTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.ResponseHeaderTimeout = 30 * time.Second
	return transport
}

type backendTransport struct{ base http.RoundTripper }

func backendLogMethod(method string) string {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut, http.MethodPatch,
		http.MethodDelete, http.MethodOptions, http.MethodConnect, http.MethodTrace:
		return method
	default:
		return "other"
	}
}

func (t backendTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return t.roundTrip(req, "primary")
}

func (t backendTransport) roundTrip(req *http.Request, source string) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		if source == "primary" && !errors.Is(req.Context().Err(), context.Canceled) {
			slog.WarnContext(req.Context(), "backend_transport_failed",
				"request_id", requestID(req.Context()), "method", backendLogMethod(req.Method),
				"source", source, "response_status", http.StatusBadGateway, "reason", logErrorReason(err))
		}
	} else if resp.StatusCode >= 500 && resp.StatusCode < 600 {
		slog.WarnContext(req.Context(), "backend_response_failed",
			"request_id", requestID(req.Context()), "method", backendLogMethod(req.Method),
			"source", source, "backend_status", resp.StatusCode, "reason", "backend_5xx")
	}
	return resp, err
}

func overlay(backend *url.URL, policy fallbackPolicy, cache *mirrorCache, transport http.RoundTripper) http.Handler {
	if transport == nil {
		transport = http.DefaultTransport
	}
	observed := backendTransport{base: transport}
	proxy := &httputil.ReverseProxy{
		Transport: observed,
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(backend)
			r.Out.Host = r.In.Host
			r.Out.URL.RawQuery = r.In.URL.RawQuery
			rewriteNamespaceProbe(r.Out)
			r.SetXForwarded()
			r.Out.Header.Set(requestIDHeader, requestID(r.Out.Context()))
		},
		ModifyResponse: func(resp *http.Response) error {
			// Keep the gateway's response ID, not any value returned by the backend.
			resp.Header.Del(requestIDHeader)
			resp.Trailer.Del(requestIDHeader)
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			registryError(w, http.StatusBadGateway, "UNAVAILABLE", "registry backend transport failed")
		},
	}
	localProxy := *proxy
	proxy.ModifyResponse = func(resp *http.Response) error {
		_ = localProxy.ModifyResponse(resp)
		if resp.Request != nil {
			if pull, _ := resp.Request.Context().Value(namespacePullKey{}).(*namespacePull); pull != nil {
				return namespaceProbeResult(resp, pull.read)
			}
		}
		if resp.StatusCode != http.StatusNotFound || resp.Request == nil {
			return nil
		}
		read, reason := policy.classify(resp.Request)
		if read.kind == "" {
			return nil
		}
		decision := backendMissDecision{reason: reason}
		if reason == "" {
			decision = checkBackendMiss(resp, read, observed)
		}
		if decision.reason != "" {
			decision.logSkipped(resp, read)
			return nil
		}
		slog.DebugContext(resp.Request.Context(), "backend_fallback",
			"request_id", requestID(resp.Request.Context()), "method", resp.Request.Method,
			"kind", read.kind, "backend_status", resp.StatusCode)
		return &mirrorRead{read}
	}
	proxy.ErrorHandler = func(w http.ResponseWriter, r *http.Request, err error) {
		if errors.Is(err, errNamespaceProbe) {
			registryError(w, http.StatusBadGateway, "UNAVAILABLE", errNamespaceProbe.Error())
			return
		}
		var miss *mirrorRead
		if !errors.As(err, &miss) {
			localProxy.ErrorHandler(w, r, err)
			return
		}
		if pull, _ := r.Context().Value(namespacePullKey{}).(*namespacePull); pull != nil {
			// ModifyResponse errors reach this handler with the rewritten
			// probe request. Serve the client's original method and headers.
			cache.serve(w, pull.original, miss.read, nil)
			return
		}
		var retry backendRetry
		if miss.read.repository.implicitDockerHub {
			retry = func() {
				w.Header().Del("Docker-Distribution-API-Version")
				// Use the original request and authorization; do not fall back
				// again if the backend still has no copy.
				localProxy.ServeHTTP(w, r)
			}
		}
		cache.serve(w, r, miss.read, retry)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		entry := requestLog{id: newLogID(), cache: "bypass"}
		w.Header().Set(requestIDHeader, entry.id)
		ctx := context.WithValue(r.Context(), requestLogKey{}, &entry)
		defer func() {
			slog.InfoContext(ctx, "http_request", "request_id", entry.id,
				"method", r.Method, "url", r.URL.EscapedPath(), "cache", entry.cache)
		}()
		r = r.WithContext(ctx)
		if serveNamespacePull(w, r, policy, proxy) {
			return
		}
		proxy.ServeHTTP(w, r)
	})
}

func run() error {
	listen := flag.String("listen", "127.0.0.1:15000", "listen IP address and port (defaults to loopback)")
	backendURL := flag.String("backend", "", "local-only Registry V2 HTTP or HTTPS origin (required)")
	self := flag.String("self", "", "public DNS hostname of this Registry (optional; matching ns uses Zot-first routing)")
	cacheDir := flag.String("cache-dir", "", "directory for the persistent Mirror cache (required)")
	limits := cacheLimitFlags()
	upstreamLimit := upstreamLimitFlags()
	authfile := flag.String("upstream-authfile", "", "read-only Docker/Skopeo auth file for upstream pulls (optional; reload with SIGHUP)")
	authfileWatch := flag.Bool("upstream-authfile-watch", false, "automatically reload the upstream auth file on change (Linux inotify)")
	authRealms := make(map[string]string)
	flag.Func("upstream-auth-realm", "trust an additional token host for a registry (registry=hostname; repeatable for different registries)", func(value string) error {
		reg, host, ok := strings.Cut(strings.ToLower(value), "=")
		if !ok || !registryDNS(reg) || !registryDNS(host) {
			return errors.New("expected registry=hostname using DNS names without ports")
		}
		reg = logicalRegistry(reg)
		if _, exists := authRealms[reg]; exists {
			return errors.New("only one additional token host per registry is supported")
		}
		authRealms[reg] = host
		return nil
	})
	policy := fallbackPolicy{
		allowed:           make(map[string]struct{}),
		denied:            make(map[string]struct{}),
		localOnlyPrefixes: make(map[string]struct{}),
	}
	flag.Func("allow-registry", "allow fallback for this logical registry hostname (repeatable; empty allows all non-denied registries)", registryFlag(policy.allowed))
	flag.Func("deny-registry", "deny fallback for this logical registry hostname (repeatable; takes precedence)", registryFlag(policy.denied))
	flag.Func("local-only-repository", "disable fallback for a downstream repository prefix, e.g. private/* (repeatable)", repositoryPrefixFlag(policy.localOnlyPrefixes))
	privateDNSHosts := make(map[string]struct{})
	flag.Func("private-dns-host", "exact upstream DNS hostname allowed to resolve to RFC 1918 or IPv6 ULA addresses (repeatable)", func(host string) error {
		if _, err := netip.ParseAddr(host); err == nil {
			return errors.New("must name a DNS host, not an IP literal")
		}
		if err := checkUpstreamHost(host); err != nil {
			return err
		}
		privateDNSHosts[strings.ToLower(host)] = struct{}{}
		return nil
	})
	flag.Parse()
	policy.self = strings.ToLower(*self)
	if policy.self != "" && !registryDNS(policy.self) {
		return errors.New("-self must be a DNS hostname without port or IP literal")
	}

	if _, err := netip.ParseAddrPort(*listen); err != nil {
		return errors.New("-listen must be an IP address with port")
	}
	backend, err := url.Parse(*backendURL)
	if err != nil || (backend.Scheme != "http" && backend.Scheme != "https") || backend.Hostname() == "" ||
		backend.User != nil || (backend.Path != "" && backend.Path != "/") ||
		backend.RawQuery != "" || backend.ForceQuery || backend.Fragment != "" {
		return errors.New("-backend must be a Registry V2 HTTP or HTTPS origin without credentials, path, query or fragment")
	}
	backend.Path, backend.RawPath = "", ""
	if backend.Host == *listen {
		return errors.New("-backend and -listen must not use the same address")
	}
	if *cacheDir == "" {
		return errors.New("-cache-dir is required")
	}
	if *authfileWatch && *authfile == "" {
		return errors.New("-upstream-authfile-watch requires -upstream-authfile")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	defer signal.Stop(reload)
	var authfileChanges <-chan struct{}
	if *authfileWatch {
		changes, stopWatch, err := watchAuthFile(*authfile)
		if err != nil {
			return fmt.Errorf("watch upstream auth file: %w", err)
		}
		defer stopWatch()
		authfileChanges = changes
	}
	transport := newBackendTransport()
	defer transport.CloseIdleConnections()
	auth := upstreamAuth{file: loadUpstreamAuthFile(*authfile), realms: authRealms}
	cache, err := newMirrorCache(ctx, *cacheDir, newPublicTransport(privateDNSHosts), *limits, *upstreamLimit, auth)
	if err != nil {
		return fmt.Errorf("open cache: %w", err)
	}
	defer func() {
		if err := cache.close(); err != nil {
			log.Printf("close cache: %v", err)
		}
	}()

	server := &http.Server{Addr: *listen, Handler: overlay(backend, policy, cache, transport), ReadHeaderTimeout: 10 * time.Second}
	done := make(chan error, 1)
	go func() { done <- server.ListenAndServe() }()
	log.Printf("mirror listen=%s backend=%s", *listen, backend.Host)
	for {
		select {
		case err := <-done:
			return err
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := server.Shutdown(shutdown); err != nil {
				_ = server.Close()
				return err
			}
			return nil
		case <-reload:
			cache.upstream.reloadAuthFile(*authfile)
		case _, ok := <-authfileChanges:
			if !ok {
				authfileChanges = nil
				continue
			}
			cache.upstream.reloadAuthFile(*authfile)
		}
	}
}

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}
