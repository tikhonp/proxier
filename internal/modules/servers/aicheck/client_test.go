package aicheck

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func memClient(fn func(*http.Request) (int, http.Header, string)) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		code, hdr, body := fn(r)
		if hdr == nil {
			hdr = http.Header{}
		}
		return &http.Response{StatusCode: code, Header: hdr, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
	})}
}

func TestClientLookupTraceCIDRAndRateLimit(t *testing.T) {
	// HTTP/1.1 forced even when server offers HTTP/2.
	h := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ok(t, r.ProtoMajor == 1, "negotiated %s", r.Proto)
		_, _ = io.WriteString(w, `{"ip":"8.8.8.8","trust_score":63,"countryCode":"us"}`)
	}))
	h.EnableHTTP2 = true
	h.StartTLS()
	defer h.Close()
	hc := New(Deps{}).HTTP
	tr := hc.Transport.(*http.Transport)
	tr.TLSClientConfig = h.Client().Transport.(*http.Transport).TLSClientConfig.Clone()
	defer tr.CloseIdleConnections()
	for range 2 {
		r, _, err := lookup(t.Context(), hc, h.URL, netip.MustParseAddr("8.8.8.8"), time.Now)
		ok(t, err == nil && r.Score != nil && *r.Score == 63, "%+v %v", r, err)
	}

	// Malformed reputation & trace responses rejected; valid IPv4 & IPv6 accepted.
	for _, body := range []string{
		`{`, `null`, `{}`, `{"ip":"8.8.8.8"}`, `{"ip":"8.8.8.8","trust_score":null}`, `{"ip":"8.8.8.8","trust_score":"63"}`,
		`{"ip":"8.8.8.8","trust_score":-1}`, `{"ip":"8.8.8.8","trust_score":101}`, `{"ip":"1.1.1.1","trust_score":63}`,
		`{"ip":"8.8.8.8","trust_score":63} {}`, strings.Repeat("x", (64<<10)+1),
	} {
		_, _, err := lookup(t.Context(), memClient(func(*http.Request) (int, http.Header, string) { return 200, nil, body }), "http://rep.test", netip.MustParseAddr("8.8.8.8"), time.Now)
		ok(t, err != nil, "accepted %q", body[:min(len(body), 60)])
	}
	for _, ip := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		c := memClient(func(r *http.Request) (int, http.Header, string) {
			ok(t, r.URL.Path == "/api/iprisk/"+ip, "path %s", r.URL.Path)
			return 200, nil, `{"ip":"` + ip + `","trust_score":0,"countryCode":"ru","is_vpn":null,"is_proxy":false}`
		})
		r, _, err := lookup(t.Context(), c, "http://rep.test", netip.MustParseAddr(ip), time.Now)
		ok(t, err == nil && r.Score != nil && *r.Score == 0 && r.Country == "RU" && r.VPN == nil && r.Proxy != nil && !*r.Proxy, "%s: %+v %v", ip, r, err)
	}
	for _, body := range []string{"", "ip=", "ip=bad", "ip=127.0.0.1", "ip=10.0.0.1", "ip=100.64.0.1", "ip=::1", "ip=fe80::1%en0", "ip=192.0.2.1", "ip=240.1.1.1", "ip=2001:db8::1", "ip=8.8.8.8\nip=1.1.1.1", strings.Repeat("x", 8193)} {
		_, _, err := observe(t.Context(), memClient(func(*http.Request) (int, http.Header, string) { return 200, nil, body }), "http://trace.test")
		ok(t, err != nil, "accepted trace %q", body[:min(len(body), 60)])
	}

	// CIDR-cached responses.
	for _, tt := range []struct {
		queried, returned, cidr string
		valid                   bool
	}{
		{"87.121.82.109", "87.121.82.209", "87.121.82.0/24", true},
		{"2606:4700:4700::1111", "2606:4700:4700::1001", "2606:4700:4700::/48", true},
		{"8.8.8.8", "8.8.8.8", "8.8.8.0/24", true},
		{"8.8.8.8", "::ffff:8.8.8.9", "8.8.8.0/24", true},
		{"87.121.82.109", "87.121.82.209", "", false},
		{"87.121.82.109", "87.121.82.209", "bad", false},
		{"87.121.82.109", "87.121.82.209", "87.121.82.109/24", false},
		{"8.8.8.8", "87.121.82.209", "87.121.82.0/24", false},
		{"87.121.82.109", "8.8.8.8", "87.121.82.0/24", false},
		{"8.8.8.8", "10.0.0.1", "0.0.0.0/0", false},
		{"8.8.8.8", "1.1.1.1", "0.0.0.0/0", false},
		{"8.8.8.8", "8.8.8.8", "2606:4700:4700::/48", false},
	} {
		c := memClient(func(*http.Request) (int, http.Header, string) {
			return 200, nil, `{"ip":"` + tt.returned + `","cidr":"` + tt.cidr + `","trust_score":86,"countryCode":"fi"}`
		})
		r, _, err := lookup(t.Context(), c, "http://rep.test", netip.MustParseAddr(tt.queried), time.Now)
		ok(t, (!tt.valid && err != nil) || (tt.valid && err == nil && r.IP == tt.queried && r.CIDR == tt.cidr && r.Score != nil && *r.Score == 86), "%+v: %+v %v", tt, r, err)
	}

	// Rate limit & bounded retries.
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	for _, hdr := range []string{"7200", now.Add(2 * time.Hour).Format(http.TimeFormat), "bad"} {
		calls := 0
		c := memClient(func(*http.Request) (int, http.Header, string) {
			calls++
			return 429, http.Header{"Retry-After": {hdr}}, ""
		})
		_, until, err := lookup(t.Context(), c, "http://rep.test", netip.MustParseAddr("8.8.8.8"), func() time.Time { return now })
		want := now.Add(2 * time.Hour)
		if hdr == "bad" {
			want = now.Add(time.Hour)
		}
		ok(t, err != nil && calls == 1 && until.Equal(want), "429 %s", hdr)
	}
	calls := 0
	c503 := memClient(func(*http.Request) (int, http.Header, string) { calls++; return 503, nil, "" })
	_, _, err503 := lookup(t.Context(), c503, "http://rep.test", netip.MustParseAddr("8.8.8.8"), time.Now)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, errCancel := lookup(ctx, c503, "http://rep.test", netip.MustParseAddr("8.8.8.8"), time.Now)
	ok(t, err503 != nil && calls == 2 && errCancel != nil, "503/cancel")
}
