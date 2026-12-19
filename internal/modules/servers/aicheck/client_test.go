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

func TestReputationUsesHTTP1WhenServerOffersHTTP2(t *testing.T) {
	h := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != 1 {
			t.Errorf("negotiated %s", r.Proto)
		}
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
		if r, _, err := lookup(t.Context(), hc, h.URL, netip.MustParseAddr("8.8.8.8"), time.Now); err != nil || r.Score == nil || *r.Score != 63 {
			t.Fatalf("%+v %v", r, err)
		}
	}
}

func TestLookupAndTraceValidation(t *testing.T) {
	for _, body := range []string{
		`{`, `null`, `{}`, `{"ip":"8.8.8.8"}`, `{"ip":"8.8.8.8","trust_score":null}`,
		`{"ip":"8.8.8.8","trust_score":"63"}`, `{"ip":"8.8.8.8","trust_score":-1}`, `{"ip":"8.8.8.8","trust_score":101}`,
		`{"ip":"1.1.1.1","trust_score":63}`, `{"ip":"8.8.8.8","trust_score":63} {}`, strings.Repeat("x", (64<<10)+1),
	} {
		hc := memClient(func(*http.Request) (int, http.Header, string) { return 200, nil, body })
		if _, _, err := lookup(t.Context(), hc, "http://rep.test", netip.MustParseAddr("8.8.8.8"), time.Now); err == nil {
			t.Errorf("invalid reputation accepted: %q", body[:min(len(body), 60)])
		}
	}
	for _, ip := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		hc := memClient(func(r *http.Request) (int, http.Header, string) {
			if r.URL.Path != "/api/iprisk/"+ip {
				t.Errorf("path %s", r.URL.Path)
			}
			return 200, nil, `{"ip":"` + ip + `","trust_score":0,"countryCode":"ru","is_vpn":null,"is_proxy":false}`
		})
		if r, _, err := lookup(t.Context(), hc, "http://rep.test", netip.MustParseAddr(ip), time.Now); err != nil || r.Score == nil || *r.Score != 0 || r.Country != "RU" || r.VPN != nil || r.Proxy == nil || *r.Proxy {
			t.Fatalf("%s: %+v %v", ip, r, err)
		}
	}
	for _, body := range []string{"", "ip=", "ip=bad", "ip=127.0.0.1", "ip=10.0.0.1", "ip=100.64.0.1", "ip=::1", "ip=fe80::1%en0", "ip=192.0.2.1", "ip=240.1.1.1", "ip=2001:db8::1", "ip=8.8.8.8\nip=1.1.1.1", strings.Repeat("x", 8193)} {
		hc := memClient(func(*http.Request) (int, http.Header, string) { return 200, nil, body })
		if _, _, err := observe(t.Context(), hc, "http://trace.test"); err == nil {
			t.Errorf("invalid trace accepted: %q", body[:min(len(body), 60)])
		}
	}
}

func TestLookupCIDRCachedResponse(t *testing.T) {
	for _, tt := range []struct {
		name, queried, returned, cidr string
		valid                         bool
	}{
		{"production", "87.121.82.109", "87.121.82.209", "87.121.82.0/24", true},
		{"ipv6", "2606:4700:4700::1111", "2606:4700:4700::1001", "2606:4700:4700::/48", true},
		{"exact IP", "8.8.8.8", "8.8.8.8", "8.8.8.0/24", true},
		{"mapped returned IP", "8.8.8.8", "::ffff:8.8.8.9", "8.8.8.0/24", true},
		{"missing CIDR", "87.121.82.109", "87.121.82.209", "", false},
		{"malformed CIDR", "87.121.82.109", "87.121.82.209", "bad", false},
		{"noncanonical CIDR", "87.121.82.109", "87.121.82.209", "87.121.82.109/24", false},
		{"queried IP outside CIDR", "8.8.8.8", "87.121.82.209", "87.121.82.0/24", false},
		{"returned IP outside CIDR", "87.121.82.109", "8.8.8.8", "87.121.82.0/24", false},
		{"private returned IP", "8.8.8.8", "10.0.0.1", "0.0.0.0/0", false},
		{"unspecified range", "8.8.8.8", "1.1.1.1", "0.0.0.0/0", false},
		{"wrong address family", "8.8.8.8", "8.8.8.8", "2606:4700:4700::/48", false},
	} {
		hc := memClient(func(*http.Request) (int, http.Header, string) {
			return 200, nil, `{"ip":"` + tt.returned + `","cidr":"` + tt.cidr + `","trust_score":86,"countryCode":"fi"}`
		})
		r, _, err := lookup(t.Context(), hc, "http://rep.test", netip.MustParseAddr(tt.queried), time.Now)
		if !tt.valid {
			if err == nil {
				t.Errorf("%s: unrelated reputation accepted", tt.name)
			}
		} else if err != nil || r.IP != tt.queried || r.CIDR != tt.cidr || r.Score == nil || *r.Score != 86 {
			t.Errorf("%s: %+v %v", tt.name, r, err)
		}
	}
}

func TestLookupRateLimitAndBoundedRetries(t *testing.T) {
	now := time.Date(2026, 11, 15, 0, 0, 0, 0, time.UTC)
	for _, header := range []string{"7200", now.Add(2 * time.Hour).Format(http.TimeFormat), "bad"} {
		calls := 0
		hc := memClient(func(*http.Request) (int, http.Header, string) {
			calls++
			return 429, http.Header{"Retry-After": {header}}, ""
		})
		_, until, err := lookup(t.Context(), hc, "http://rep.test", netip.MustParseAddr("8.8.8.8"), func() time.Time { return now })
		want := now.Add(2 * time.Hour)
		if header == "bad" {
			want = now.Add(time.Hour)
		}
		if err == nil || calls != 1 || !until.Equal(want) {
			t.Fatalf("429 (%s): calls=%d until=%v err=%v", header, calls, until, err)
		}
	}
	calls := 0
	hc := memClient(func(*http.Request) (int, http.Header, string) { calls++; return 503, nil, "" })
	if _, _, err := lookup(t.Context(), hc, "http://rep.test", netip.MustParseAddr("8.8.8.8"), time.Now); err == nil || calls != 2 {
		t.Fatalf("503 calls=%d err=%v", calls, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := lookup(ctx, hc, "http://rep.test", netip.MustParseAddr("8.8.8.8"), time.Now); err == nil {
		t.Fatal("cancel ignored")
	}
}
