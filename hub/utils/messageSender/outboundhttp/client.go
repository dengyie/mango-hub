// Package outboundhttp provides the HTTP client used by configurable notification senders.
package outboundhttp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"sort"
	"time"
)

var transport = func() *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = ipv6FirstDialContext(net.DefaultResolver.LookupIPAddr, dialer.DialContext)
	return t
}()

// NewClient returns an HTTP client that prefers IPv6 for dual-stack endpoints
// while still trying IPv4 when IPv6 is unavailable.
func NewClient(timeout time.Duration) *http.Client {
	return &http.Client{Transport: transport, Timeout: timeout}
}

var blockedSSRFPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("fec0::/10"),
}

// IsBlockedIP reports whether ip belongs to loopback, private, link-local,
// CGNAT, or other non-public address ranges that SSRF protection blocks.
func IsBlockedIP(ip net.IP) bool {
	if ip == nil || !ip.IsGlobalUnicast() || ip.IsPrivate() {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	for _, pfx := range blockedSSRFPrefixes {
		if pfx.Contains(addr) {
			return true
		}
	}
	return false
}

// ValidatePublicHTTPURL checks scheme/host/userinfo and rejects literal non-public IPs.
func ValidatePublicHTTPURL(rawURL string) error {
	parsed, err := url.Parse(rawURL)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Hostname() == "" || parsed.User != nil {
		return errors.New("only HTTP/HTTPS URLs without userinfo are allowed")
	}
	if ip := net.ParseIP(parsed.Hostname()); ip != nil && IsBlockedIP(ip) {
		return errors.New("requests to private or internal addresses are not allowed")
	}
	return nil
}

// NewSSRFProtectedClient returns an HTTP client that disables proxies, blocks
// private/internal destination IPs at dial time, and validates redirects.
func NewSSRFProtectedClient(timeout time.Duration) *http.Client {
	base := http.DefaultTransport.(*http.Transport).Clone()
	base.Proxy = nil
	base.Dial = nil
	base.DialTLS = nil
	base.DialTLSContext = nil
	dialer := &net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}
	base.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, fmt.Errorf("invalid address %q: %w", address, err)
		}
		var ips []net.IP
		if ip := net.ParseIP(host); ip != nil {
			ips = []net.IP{ip}
		} else {
			addrs, err := net.DefaultResolver.LookupIPAddr(ctx, host)
			if err != nil {
				return nil, fmt.Errorf("failed to resolve host %q: %w", host, err)
			}
			for _, a := range addrs {
				if a.IP != nil {
					ips = append(ips, a.IP)
				}
			}
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("host %q resolved to no IP addresses", host)
		}
		for _, ip := range ips {
			if IsBlockedIP(ip) {
				return nil, errors.New("requests to private or internal addresses are not allowed")
			}
		}
		var errs []error
		for _, ip := range ips {
			if network == "tcp4" && ip.To4() == nil {
				continue
			}
			if network == "tcp6" && ip.To4() != nil {
				continue
			}
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			errs = append(errs, dialErr)
		}
		if len(errs) == 0 {
			return nil, fmt.Errorf("no compatible IP address for %q", host)
		}
		return nil, errors.Join(errs...)
	}
	return &http.Client{
		Transport: base,
		Timeout:   timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("too many redirects")
			}
			return ValidatePublicHTTPURL(req.URL.String())
		},
	}
}

func ipv6FirstDialContext(
	lookup func(context.Context, string) ([]net.IPAddr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return dial(ctx, network, address)
		}

		addresses, err := lookup(ctx, host)
		if err != nil || len(addresses) == 0 {
			return dial(ctx, network, address)
		}
		sort.SliceStable(addresses, func(i, j int) bool {
			return addresses[i].IP.To4() == nil && addresses[j].IP.To4() != nil
		})

		var errs []error
		for _, ipAddr := range addresses {
			conn, err := dial(ctx, network, net.JoinHostPort(ipAddr.IP.String(), port))
			if err == nil {
				return conn, nil
			}
			errs = append(errs, err)
		}
		return nil, errors.Join(errs...)
	}
}
