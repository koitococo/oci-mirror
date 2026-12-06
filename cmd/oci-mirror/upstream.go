package main

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
)

func upstreamRedirect(next *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("too many upstream redirects")
	}
	if !strings.EqualFold(next.URL.Host, via[0].URL.Host) {
		next.Header.Del("Authorization")
	}
	next.Header.Del("Referer")
	return nil
}

type upstreamFullBlobKey struct{}

func getUpstream(ctx context.Context, client *http.Client, repo name.Repository, kind, ref, accept string) (*http.Response, error) {
	return requestUpstream(ctx, client, repo, kind, ref, accept, nil)
}

func requestUpstream(ctx context.Context, client *http.Client, repo name.Repository, kind, ref, accept string, partial *blobPartial) (*http.Response, error) {
	ranged := partial != nil && partial.size > 0
	if kind == "blobs" && !ranged {
		ctx = context.WithValue(ctx, upstreamFullBlobKey{}, true)
	}
	u := upstreamResourceURL(repo, kind, ref)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, diagnoseFailure("upstream_request", "request_construction_failed", err)
	}
	if accept != "" {
		req.Header.Set("Accept", accept)
	}
	if ranged {
		setBlobRange(req, partial.size, partial.etag)
	}
	return doUpstream(client, req, ranged)
}

func upstreamResourceURL(repo name.Repository, kind, ref string) url.URL {
	return url.URL{Scheme: "https", Host: repo.RegistryStr(), Path: "/v2/" + repo.RepositoryStr() + "/" + kind + "/" + ref}
}

func doUpstream(client *http.Client, req *http.Request, ranged bool) (*http.Response, error) {
	const stage = "upstream_request"
	resp, err := client.Do(req)
	if err != nil {
		return nil, diagnoseAt(stage, err)
	}
	if resp.StatusCode != http.StatusOK &&
		!(ranged && (resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusRequestedRangeNotSatisfiable)) {
		resp.Body.Close()
		return nil, diagnoseFailure(stage, "upstream_http_status", &upstreamStatus{resp.StatusCode}, appendUpstreamHost(nil, resp.Request)...)
	}
	return resp, nil
}

type upstreamStatus struct{ status int }

func (e *upstreamStatus) Error() string { return fmt.Sprintf("upstream HTTP %d", e.status) }

var dnsPattern = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?)+$`)

func checkUpstreamHost(host string) error {
	if ip, err := netip.ParseAddr(host); err == nil {
		if ip.Zone() != "" || !publicIP(ip.Unmap()) {
			return errPublicIP
		}
		return nil
	}
	if len(host) > 253 || !dnsPattern.MatchString(strings.ToLower(host)) {
		return errPublicURL
	}
	return nil
}

type publicTransport struct {
	transport *http.Transport
	fullBlob  *http.Transport
}

var (
	errPublicURL  = errors.New("upstream URL must use HTTPS/443 with a DNS hostname or IP address")
	errPublicIP   = errors.New("upstream URL must not use a non-public IP literal")
	errPrivateDNS = errors.New("upstream DNS returned an address outside the egress policy")
)

func (p publicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u := req.URL
	if u.Scheme != "https" || u.User != nil || (u.Port() != "" && u.Port() != "443") {
		return nil, errPublicURL
	}
	if err := checkUpstreamHost(u.Hostname()); err != nil {
		return nil, err
	}
	if req.Context().Value(upstreamFullBlobKey{}) != nil {
		return p.fullBlob.RoundTrip(req)
	}
	return p.transport.RoundTrip(req)
}

func newPublicTransport(privateDNSHosts map[string]struct{}) http.RoundTripper {
	dialer := net.Dialer{
		Timeout:   5 * time.Second,
		KeepAlive: 30 * time.Second,
		// Resolve hostnames without libc interpreting noncanonical numeric names as IPs.
		Resolver: &net.Resolver{PreferGo: true},
	}
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.DisableCompression = true
	base.ResponseHeaderTimeout = 15 * time.Second
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || port != "443" {
			return nil, errPublicURL
		}
		if err := checkUpstreamHost(host); err != nil {
			return nil, err
		}
		if _, err := netip.ParseAddr(host); err == nil {
			return dialer.DialContext(ctx, network, address)
		}
		ips, err := dialer.Resolver.LookupNetIP(ctx, "ip", host+".")
		if err != nil {
			return nil, err
		}
		_, privateAllowed := privateDNSHosts[strings.ToLower(host)]
		for _, ip := range ips {
			ip = ip.Unmap()
			if !publicIP(ip) && !(privateAllowed && ip.IsPrivate()) {
				return nil, errPrivateDNS
			}
		}
		dialErr := errors.New("upstream DNS returned no addresses")
		for _, ip := range ips {
			// Dial the checked address; TLS still verifies the original URL hostname.
			conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.Unmap().String(), port))
			if err == nil {
				return conn, nil
			}
			dialErr = err
		}
		return nil, dialErr
	}
	// Transport timeouts are set per connection pool, not per request.
	fullBlob := base.Clone()
	fullBlob.ResponseHeaderTimeout = 60 * time.Second
	return publicTransport{transport: base, fullBlob: fullBlob}
}

var (
	publicIPv6      = netip.MustParsePrefix("2000::/3")
	specialNetworks = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"), netip.MustParsePrefix("100.64.0.0/10"),
		netip.MustParsePrefix("192.0.0.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("192.88.99.0/24"), netip.MustParsePrefix("198.18.0.0/15"),
		netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"),
		netip.MustParsePrefix("240.0.0.0/4"), netip.MustParsePrefix("2001::/23"),
		netip.MustParsePrefix("2001:db8::/32"), netip.MustParsePrefix("2002::/16"), netip.MustParsePrefix("3fff::/20"),
	}
)

func publicIP(ip netip.Addr) bool {
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !publicIPv6.Contains(ip)) {
		return false
	}
	for _, prefix := range specialNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
