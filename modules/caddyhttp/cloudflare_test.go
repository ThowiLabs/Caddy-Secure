package caddyhttp

import (
	"net/http/httptest"
	"net/netip"
	"testing"
	"time"
)

func testCloudflarePrefixes(t *testing.T) []netip.Prefix {
	t.Helper()
	prefixes := parseCloudflareRanges("173.245.48.0/20\n103.21.244.0/22\n2400:cb00::/32\n2606:4700::/32\n")
	if len(prefixes) != 4 {
		t.Fatalf("expected 4 test prefixes, got %d", len(prefixes))
	}
	return prefixes
}

func TestResolveRealClientIPWithRanges(t *testing.T) {
	prefixes := testCloudflarePrefixes(t)
	cases := []struct {
		name           string
		remoteAddr     string
		cfConnectingIP string
		want           string
	}{
		{"direct, no header", "198.51.100.9:52314", "", "198.51.100.9"},
		{"direct, spoofed header ignored", "198.51.100.9:52314", "203.0.113.7", "198.51.100.9"},
		{"cloudflare proxy", "173.245.48.10:443", "203.0.113.7", "203.0.113.7"},
		{"cloudflare proxy, invalid header", "173.245.48.10:443", "not-an-ip", "173.245.48.10"},
		{"cloudflare proxy, no header", "173.245.48.10:443", "", "173.245.48.10"},
		{"cloudflared tunnel", "127.0.0.1:8090", "203.0.113.7", "203.0.113.7"},
		{"cloudflared tunnel ipv6 loopback", "[::1]:8090", "2001:db8::1", "2001:db8::1"},
		{"loopback, no header", "127.0.0.1:8090", "", "127.0.0.1"},
		{"private proxy, header ignored", "10.0.0.5:1234", "203.0.113.7", "10.0.0.5"},
		{"cloudflare proxy ipv6", "[2606:4700::1]:443", "2001:db8::1", "2001:db8::1"},
		{"mapped ipv4 socket", "[::ffff:173.245.48.10]:443", "203.0.113.7", "203.0.113.7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "https://example.com/", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.cfConnectingIP != "" {
				req.Header.Set("CF-Connecting-IP", tc.cfConnectingIP)
			}
			got := resolveRealClientIPWithRanges(req, prefixes)
			if got.String() != tc.want {
				t.Fatalf("resolveRealClientIPWithRanges() = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestParseCloudflareRanges(t *testing.T) {
	prefixes := parseCloudflareRanges("173.245.48.0/20\n\nnot-a-cidr\n2400:cb00::/32\n")
	if len(prefixes) != 2 {
		t.Fatalf("expected 2 prefixes, got %d", len(prefixes))
	}
}

func TestEmbeddedCloudflarePrefixes(t *testing.T) {
	prefixes := newCloudflareRangeSet().get()
	if len(prefixes) != 22 {
		t.Fatalf("expected 22 embedded Cloudflare prefixes, got %d", len(prefixes))
	}
	for _, ip := range []string{"173.245.48.5", "104.16.0.1", "2606:4700::1", "2c0f:f248::1"} {
		addr := netip.MustParseAddr(ip)
		found := false
		for _, p := range prefixes {
			if p.Contains(addr) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("expected %s to be inside the embedded Cloudflare ranges", ip)
		}
	}
	addr := netip.MustParseAddr("8.8.8.8")
	for _, p := range prefixes {
		if p.Contains(addr) {
			t.Errorf("8.8.8.8 must not be inside the Cloudflare ranges")
		}
	}
}

func TestDetermineTrustedProxyCloudflare(t *testing.T) {
	srv := &Server{}
	cases := []struct {
		name        string
		remoteAddr  string
		header      string
		wantTrusted bool
		wantIP      string
	}{
		{"proxy", "173.245.48.10:443", "203.0.113.7", true, "203.0.113.7"},
		{"spoof", "198.51.100.9:443", "203.0.113.7", false, "198.51.100.9"},
		{"tunnel", "127.0.0.1:8090", "203.0.113.7", true, "203.0.113.7"},
		{"direct", "198.51.100.9:443", "", false, "198.51.100.9"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "https://example.com/", nil)
			req.RemoteAddr = tc.remoteAddr
			if tc.header != "" {
				req.Header.Set("CF-Connecting-IP", tc.header)
			}
			trusted, ip := determineTrustedProxy(req, srv)
			if trusted != tc.wantTrusted || ip != tc.wantIP {
				t.Fatalf("determineTrustedProxy() = (%v, %q), want (%v, %q)", trusted, ip, tc.wantTrusted, tc.wantIP)
			}
		})
	}
}

func TestRequestGuardResolvedIP(t *testing.T) {
	g := newRequestGuard()
	now := time.Now()
	realA := netip.MustParseAddr("203.0.113.7")
	realB := netip.MustParseAddr("203.0.113.8")
	// Exhaust A's burst (120 tokens), releasing each time so only the
	// token bucket, not the concurrency limit, is hit.
	for i := 0; i < guardBurst; i++ {
		release, ok := g.acquireAddr(realA, now)
		if !ok {
			t.Fatalf("acquire %d for A should succeed", i)
		}
		release()
	}
	if _, ok := g.acquireAddr(realA, now); ok {
		t.Fatalf("A should be rate-limited after exhausting its burst")
	}
	// B is a different real client IP behind the same edge IP, so it
	// must have its own bucket.
	release, ok := g.acquireAddr(realB, now)
	if !ok {
		t.Fatalf("B should have its own bucket")
	}
	release()
}
