// Automatic Cloudflare real-IP detection, with zero configuration.
//
// caddys rate-limits by client IP. By default that is the TCP peer
// address, which is correct for a direct connection. When Cloudflare sits
// in front, every visitor arrives from a Cloudflare edge IP (proxy mode)
// or from the local cloudflared process (tunnel mode), so the socket IP
// alone would lump all visitors into one bucket.
//
// resolveRealClientIP recovers the real visitor IP from the
// CF-Connecting-IP header, but only when the hop proves it is Cloudflare:
//
//   - proxy mode: the TCP peer IP is inside Cloudflare's published ranges
//     (https://www.cloudflare.com/ips-v4 and /ips-v6), and
//   - tunnel mode: the TCP peer is the loopback interface, which only the
//     cloudflared process on this same host can produce.
//
// A header alone is never trusted: anyone can send a forged
// CF-Connecting-IP directly to the origin, and from a non-Cloudflare,
// non-loopback peer it is ignored and the socket IP is used. When the
// header is missing or malformed, the socket IP is used as well.
//
// The published ranges are embedded at build time and refreshed in the
// background from Cloudflare's official lists every 24 hours, so no
// configuration, restart, or list maintenance is ever needed. If a
// refresh fails, the last known ranges keep being used.
package caddyhttp

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"sync"
	"time"
)

const (
	cloudflareIPv4ListURL = "https://www.cloudflare.com/ips-v4"
	cloudflareIPv6ListURL = "https://www.cloudflare.com/ips-v6"

	cloudflareRangesRefreshInterval = 24 * time.Hour
)

// embeddedCloudflarePrefixes is Cloudflare's published IP ranges, fetched
// from the official lists on 2026-11-20. They are the fallback used until
// the first background refresh, and whenever a refresh fails.
var embeddedCloudflarePrefixes = []string{
	// IPv4 (https://www.cloudflare.com/ips-v4)
	"173.245.48.0/20",
	"103.21.244.0/22",
	"103.22.200.0/22",
	"103.31.4.0/22",
	"141.101.64.0/18",
	"108.162.192.0/18",
	"190.93.240.0/20",
	"188.114.96.0/20",
	"197.234.240.0/22",
	"198.41.128.0/17",
	"162.158.0.0/15",
	"104.16.0.0/13",
	"104.24.0.0/14",
	"172.64.0.0/13",
	"131.0.72.0/22",
	// IPv6 (https://www.cloudflare.com/ips-v6)
	"2400:cb00::/32",
	"2606:4700::/32",
	"2803:f800::/32",
	"2405:b500::/32",
	"2405:8100::/32",
	"2a06:98c0::/29",
	"2c0f:f248::/32",
}

type cloudflareRangeSet struct {
	mu          sync.Mutex
	prefixes    []netip.Prefix
	lastAttempt time.Time
	refreshing  bool
}

func newCloudflareRangeSet() *cloudflareRangeSet {
	return &cloudflareRangeSet{
		prefixes:    parseCloudflareRanges(strings.Join(embeddedCloudflarePrefixes, "\n")),
		lastAttempt: time.Now(),
	}
}

var defaultCloudflareRanges = newCloudflareRangeSet()

// get returns a copy of the current ranges, kicking off a background
// refresh at most once every 24 hours. It never blocks on the network.
func (s *cloudflareRangeSet) get() []netip.Prefix {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.refreshing && time.Since(s.lastAttempt) >= cloudflareRangesRefreshInterval {
		s.lastAttempt = time.Now()
		s.refreshing = true
		go s.refresh()
	}
	out := make([]netip.Prefix, len(s.prefixes))
	copy(out, s.prefixes)
	return out
}

func (s *cloudflareRangeSet) refresh() {
	defer func() {
		s.mu.Lock()
		s.refreshing = false
		s.mu.Unlock()
	}()
	client := &http.Client{Timeout: 10 * time.Second}
	v4, err4 := fetchCloudflarePrefixes(client, cloudflareIPv4ListURL)
	v6, err6 := fetchCloudflarePrefixes(client, cloudflareIPv6ListURL)
	if err4 != nil || err6 != nil || len(v4) == 0 || len(v6) == 0 {
		return
	}
	s.mu.Lock()
	s.prefixes = append(append([]netip.Prefix{}, v4...), v6...)
	s.mu.Unlock()
}

func fetchCloudflarePrefixes(client *http.Client, url string) ([]netip.Prefix, error) {
	resp, err := client.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cloudflare IP list %s: unexpected status %s", url, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return nil, err
	}
	return parseCloudflareRanges(string(body)), nil
}

// parseCloudflareRanges parses one CIDR per line, skipping blank lines
// and anything malformed, so a partially broken list still yields the
// valid ranges instead of failing the whole refresh.
func parseCloudflareRanges(text string) []netip.Prefix {
	var prefixes []netip.Prefix
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(line)
		if err != nil {
			continue
		}
		prefixes = append(prefixes, prefix.Masked())
	}
	return prefixes
}

// resolveRealClientIP returns the verified real client IP for rate
// limiting and logging: the CF-Connecting-IP value when the TCP peer
// proves to be Cloudflare or the local cloudflared tunnel, and the
// socket IP otherwise. It never trusts a forwarding header on its own.
func resolveRealClientIP(r *http.Request) netip.Addr {
	return resolveRealClientIPWithRanges(r, defaultCloudflareRanges.get())
}

func resolveRealClientIPWithRanges(r *http.Request, prefixes []netip.Prefix) netip.Addr {
	socketIP, ok := socketIPFromRequest(r)
	if !ok {
		return netip.Addr{}
	}
	realIP, ok := cloudflareConnectingIP(r)
	if !ok {
		return socketIP
	}
	if socketIP.IsLoopback() {
		return realIP
	}
	for _, prefix := range prefixes {
		if prefix.Contains(socketIP) {
			return realIP
		}
	}
	return socketIP
}

func socketIPFromRequest(r *http.Request) (netip.Addr, bool) {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return netip.Addr{}, false
	}
	host, _, _ = strings.Cut(host, "%")
	ip, err := netip.ParseAddr(host)
	if err != nil {
		return netip.Addr{}, false
	}
	return ip.Unmap(), true
}

func cloudflareConnectingIP(r *http.Request) (netip.Addr, bool) {
	value := strings.TrimSpace(r.Header.Get("CF-Connecting-IP"))
	if value == "" {
		return netip.Addr{}, false
	}
	host, _, _ := strings.Cut(value, "%")
	ip, err := netip.ParseAddr(host)
	if err != nil {
		// Tolerate an "ip:port" form, although Cloudflare sends a bare IP.
		if h, _, err := net.SplitHostPort(value); err == nil {
			h, _, _ = strings.Cut(h, "%")
			ip, err = netip.ParseAddr(h)
			if err != nil {
				return netip.Addr{}, false
			}
		} else {
			return netip.Addr{}, false
		}
	}
	return ip.Unmap(), true
}
