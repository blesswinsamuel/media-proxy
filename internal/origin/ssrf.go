package origin

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"time"
)

var (
	cgnatPrefix     = netip.MustParsePrefix("100.64.0.0/10")
	thisNetPrefix   = netip.MustParsePrefix("0.0.0.0/8")
	benchmarkPrefix = netip.MustParsePrefix("198.18.0.0/15")
)

// IsBlockedIP reports whether ip belongs to a non-public, loopback, private,
// link-local, multicast, CGNAT, or metadata address range.
func IsBlockedIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() {
		return true
	}
	if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() || ip.IsMulticast() || ip.IsUnspecified() {
		return true
	}
	if ip.Is4() {
		if cgnatPrefix.Contains(ip) || thisNetPrefix.Contains(ip) || benchmarkPrefix.Contains(ip) {
			return true
		}
	}
	return false
}

// SafeDialContext returns a DialContext function that resolves DNS once,
// verifies all resolved IPs against IsBlockedIP (unless allowPrivate is true),
// and dials the validated IP directly to prevent DNS rebinding.
func SafeDialContext(allowPrivate bool, connectTimeout time.Duration) func(ctx context.Context, network, addr string) (net.Conn, error) {
	if connectTimeout <= 0 {
		connectTimeout = 3 * time.Second
	}
	dialer := &net.Dialer{
		Timeout:   connectTimeout,
		KeepAlive: 30 * time.Second,
	}
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid address %q: %v", ErrSSRFBlocked, addr, err)
		}

		if allowPrivate {
			return dialer.DialContext(ctx, network, addr)
		}

		// If host is already an IP literal, validate it directly.
		if ip, err := netip.ParseAddr(host); err == nil {
			if IsBlockedIP(ip) {
				return nil, fmt.Errorf("%w: ip %s is blocked", ErrSSRFBlocked, ip)
			}
			return dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
		}

		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		if err != nil {
			return nil, err
		}
		if len(ips) == 0 {
			return nil, fmt.Errorf("%w: no IPs resolved for %q", ErrSSRFBlocked, host)
		}
		for _, ip := range ips {
			if IsBlockedIP(ip) {
				return nil, fmt.Errorf("%w: host %q resolved to blocked IP %s", ErrSSRFBlocked, host, ip)
			}
		}

		// Dial the validated IP directly (DNS pinning against rebinding).
		var lastErr error
		for _, ip := range ips {
			target := net.JoinHostPort(ip.String(), port)
			conn, err := dialer.DialContext(ctx, network, target)
			if err == nil {
				return conn, nil
			}
			lastErr = err
		}
		return nil, lastErr
	}
}

// IsHostAllowed checks host against blocked and allowed glob lists.
func IsHostAllowed(host string, allowed, blocked []string) bool {
	h := strings.ToLower(strings.TrimSuffix(host, "."))
	if h == "" {
		return false
	}
	// Reject numeric IP obfuscation or localhost aliases immediately if not matched explicitly.
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".internal") || strings.HasSuffix(h, ".local") {
		// Only allow if explicitly listed in allowed (and not blocked).
		if len(allowed) == 0 {
			return false
		}
	}
	// Check raw integer IP tricks like http://2130706433/
	if _, err := strconv.ParseUint(h, 0, 32); err == nil {
		return false
	}

	for _, pat := range blocked {
		if matchHostGlob(h, pat) {
			return false
		}
	}
	if len(allowed) == 0 {
		return true
	}
	for _, pat := range allowed {
		if matchHostGlob(h, pat) {
			return true
		}
	}
	return false
}

func matchHostGlob(host, pattern string) bool {
	p := strings.ToLower(strings.TrimSpace(pattern))
	if p == "" {
		return false
	}
	if p == "*" {
		return true
	}
	if strings.HasPrefix(p, "*.") {
		suffix := p[1:] // ".example.com"
		if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
			return true
		}
	}
	matched, err := path.Match(p, host)
	return err == nil && matched
}
