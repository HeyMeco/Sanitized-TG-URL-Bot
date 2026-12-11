// Package netutil provides SSRF-safe HTTP clients, strict domain matching,
// and short-URL expansion helpers.
package netutil

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"syscall"
	"time"
)

// BrowserUserAgent is a standard desktop Chrome user-agent string used when
// calling services that reject Go's default User-Agent.
const BrowserUserAgent = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36"

// ErrBlockedAddress is returned when an outbound connection attempts to reach
// a loopback, private, link-local, or otherwise non-public IP address.
var ErrBlockedAddress = errors.New("outbound request to non-public IP address blocked")

// ErrBlockedScheme is returned when an HTTP client attempts to follow or fetch
// a URL whose scheme is not http or https.
var ErrBlockedScheme = errors.New("outbound request scheme must be http or https")

// IsPublicIP reports whether addr is a globally routable unicast IP address.
// Loopback, private (RFC 1918 / ULA), link-local (including cloud metadata
// 169.254.169.254), multicast, unspecified, and carrier-grade NAT (100.64/10)
// addresses return false.
func IsPublicIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() {
		return false
	}
	if addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		addr.IsInterfaceLocalMulticast() {
		return false
	}
	if addr.Is4() {
		b := addr.As4()
		// 0.0.0.0/8 ("this network")
		if b[0] == 0 {
			return false
		}
		// 100.64.0.0/10 (RFC 6598 CGNAT)
		if b[0] == 100 && b[1] >= 64 && b[1] <= 127 {
			return false
		}
		// 192.0.0.0/24, 192.0.2.0/24 (TEST-NET-1), 198.18.0.0/15 (benchmarking),
		// 198.51.100.0/24, 203.0.113.0/24, 240.0.0.0/4 (reserved / broadcast).
		if b[0] == 192 && b[1] == 0 && (b[2] == 0 || b[2] == 2) {
			return false
		}
		if b[0] == 198 && (b[1] == 18 || b[1] == 19) {
			return false
		}
		if b[0] == 198 && b[1] == 51 && b[2] == 100 {
			return false
		}
		if b[0] == 203 && b[1] == 0 && b[2] == 113 {
			return false
		}
		if b[0] >= 240 {
			return false
		}
	}
	return true
}

// NewSafeTransport returns an *http.Transport whose dialer rejects connections
// to non-public IP addresses at socket-creation time (defending against DNS
// rebinding and SSRF redirects).
func NewSafeTransport() *http.Transport {
	dialer := &net.Dialer{
		Timeout:   10 * time.Second,
		KeepAlive: 30 * time.Second,
		Control: func(network, address string, c syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return fmt.Errorf("invalid dial address %q: %w", address, err)
			}
			addr, err := netip.ParseAddr(host)
			if err != nil {
				return fmt.Errorf("invalid dial IP %q: %w", host, err)
			}
			if !IsPublicIP(addr) {
				return fmt.Errorf("%w: %s", ErrBlockedAddress, addr)
			}
			return nil
		},
	}

	return &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           dialer.DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
	}
}

// SafeCheckRedirect enforces http/https schemes and caps redirect chains at 10 hops.
func SafeCheckRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if !IsHTTPURL(req.URL) {
		return fmt.Errorf("%w: %q", ErrBlockedScheme, req.URL.Scheme)
	}
	return nil
}

// NewSafeClient creates an *http.Client using an SSRF-protected transport.
func NewSafeClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		Transport:     NewSafeTransport(),
		CheckRedirect: SafeCheckRedirect,
	}
}

// IsHTTPURL reports whether u is an absolute http or https URL with a host.
func IsHTTPURL(u *url.URL) bool {
	if u == nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return scheme == "http" || scheme == "https"
}

// StripPort returns the lowercased hostname without any port suffix.
func StripPort(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	if h, _, err := net.SplitHostPort(host); err == nil {
		return strings.Trim(h, "[]")
	}
	if h, _, ok := strings.Cut(host, ":"); ok && !strings.Contains(host, "]") {
		return h
	}
	return strings.TrimSuffix(host, ".")
}

// HostMatches reports whether host is exactly domain or a subdomain of domain.
// Unlike strings.HasSuffix, HostMatches("evil-tiktok.com", "tiktok.com") is false.
func HostMatches(host, domain string) bool {
	h := StripPort(host)
	d := StripPort(domain)
	if h == "" || d == "" {
		return false
	}
	return h == d || strings.HasSuffix(h, "."+d)
}

// ExpandURL follows HTTP redirects for shortURL and returns the final URL.
// It tries HEAD first and falls back to GET if the remote rejects HEAD
// (e.g., 405 Method Not Allowed, 403 Forbidden, or 501 Not Implemented).
func ExpandURL(ctx context.Context, client *http.Client, shortURL string) (string, error) {
	if client == nil {
		client = NewSafeClient(15 * time.Second)
	}
	u, err := url.Parse(shortURL)
	if err != nil || !IsHTTPURL(u) {
		return "", fmt.Errorf("invalid URL %q", shortURL)
	}

	do := func(method string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, method, shortURL, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("User-Agent", BrowserUserAgent)
		req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
		return client.Do(req)
	}

	resp, err := do(http.MethodHead)
	if err != nil {
		return "", fmt.Errorf("HEAD request failed for %s: %w", shortURL, err)
	}
	resp.Body.Close()

	if resp.StatusCode == http.StatusMethodNotAllowed ||
		resp.StatusCode == http.StatusForbidden ||
		resp.StatusCode == http.StatusNotImplemented ||
		resp.StatusCode == http.StatusBadRequest {
		resp, err = do(http.MethodGet)
		if err != nil {
			return "", fmt.Errorf("GET fallback failed for %s: %w", shortURL, err)
		}
		resp.Body.Close()
	}

	if resp.StatusCode >= http.StatusBadRequest {
		return "", fmt.Errorf("received status %d expanding %s", resp.StatusCode, shortURL)
	}
	return resp.Request.URL.String(), nil
}
