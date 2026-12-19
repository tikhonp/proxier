package dns_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"golang.org/x/net/dns/dnsmessage"
)

const (
	waitZone = "proxier.test"
	waitName = "nl-1.hosts.proxier.test"
	waitIP   = "198.51.100.7"
)

type memLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *memLog) Info(f string, a ...any) { l.add(fmt.Sprintf(f, a...)) }
func (l *memLog) Warn(f string, a ...any) { l.add("WARN " + fmt.Sprintf(f, a...)) }
func (l *memLog) add(s string)            { l.mu.Lock(); l.lines = append(l.lines, s); l.mu.Unlock() }
func (l *memLog) text() string            { l.mu.Lock(); defer l.mu.Unlock(); return strings.Join(l.lines, "\n") }

func fastWaiter(rs ...dns.Resolver) dns.Waiter {
	return dns.Waiter{
		Resolvers: rs, Every: 5 * time.Millisecond, Timeout: 300 * time.Millisecond,
		FindZone: func(context.Context, string) (dns.Zone, error) {
			return dns.Zone{Servers: []dns.NameServer{{Name: "ns.example", Addr: netip.MustParseAddrPort("192.0.2.53:53")}}}, nil
		},
		Ask: func(context.Context, dns.NameServer, string) ([]netip.Addr, error) { return addrs(waitIP), nil },
	}
}

func dnsAnswer(wire []byte, aa, ra, forbidRD bool, answers map[string]string) []byte {
	var q dnsmessage.Message
	if q.Unpack(wire) != nil || len(q.Questions) != 1 || (forbidRD && q.RecursionDesired) {
		return nil
	}
	resp := dnsmessage.Message{
		Header:    dnsmessage.Header{ID: q.ID, Response: true, Authoritative: aa, RecursionAvailable: ra},
		Questions: q.Questions,
	}
	name := strings.TrimSuffix(q.Questions[0].Name.String(), ".")
	if ip, ok := answers[name]; ok && q.Questions[0].Type == dnsmessage.TypeA {
		resp.Answers = []dnsmessage.Resource{{
			Header: dnsmessage.ResourceHeader{Name: q.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60},
			Body:   &dnsmessage.AResource{A: netip.MustParseAddr(ip).As4()},
		}}
	} else {
		resp.RCode = dnsmessage.RCodeNameError
	}
	out, _ := resp.Pack()
	return out
}

func TestWaitForBothResolvers(t *testing.T) {
	cf, g := dns.Resolver{Name: "Cloudflare"}, dns.Resolver{Name: "Google"}
	ip := netip.MustParseAddr(waitIP)
	var mu sync.Mutex
	googleSeesIt := 3

	lookup := func(_ context.Context, r dns.Resolver, _ string) ([]netip.Addr, string, error) {
		mu.Lock()
		defer mu.Unlock()
		if r.Name == "Google" {
			googleSeesIt--
			if googleSeesIt > 0 {
				return nil, "doh", nil
			}
		}
		return []netip.Addr{ip}, "doh", nil
	}

	w := fastWaiter(cf, g)
	w.Lookup = lookup
	log := &memLog{}
	if err := w.Wait(t.Context(), waitZone, waitName, waitIP, log); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if !strings.Contains(log.text(), "Cloudflare (doh) answered "+waitIP) || !strings.Contains(log.text(), "Google (doh) answered nothing") {
		t.Errorf("log:\n%s", log.text())
	}

	// Stale answer names who saw what and waits full timeout.
	w.Lookup = func(_ context.Context, r dns.Resolver, _ string) ([]netip.Addr, string, error) {
		if r.Name == "Google" {
			return addrs("203.0.113.1"), "doh", nil
		}
		return []netip.Addr{ip}, "doh", nil
	}
	start := time.Now()
	err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil)
	if !errors.Is(err, dns.ErrNotVisible) || !strings.Contains(err.Error(), "Google answered 203.0.113.1") || !strings.Contains(err.Error(), "Cloudflare answered "+waitIP) {
		t.Fatalf("stale: %v", err)
	}
	if d := time.Since(start); d < 250*time.Millisecond || d > 2*time.Second {
		t.Errorf("gave up after %s", d)
	}

	// Failing resolver is named.
	w.Lookup = func(_ context.Context, r dns.Resolver, _ string) ([]netip.Addr, string, error) {
		if r.Name == "Google" {
			return nil, "udp", errors.New("i/o timeout")
		}
		return []netip.Addr{ip}, "doh", nil
	}
	if err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil); !errors.Is(err, dns.ErrNotVisible) || !strings.Contains(err.Error(), "Google failed: i/o timeout") {
		t.Errorf("failing: %v", err)
	}

	// Cancel returns immediately.
	slow := fastWaiter(cf)
	slow.Every, slow.Timeout = time.Hour, time.Hour
	slow.Lookup = func(context.Context, dns.Resolver, string) ([]netip.Addr, string, error) { return nil, "doh", nil }
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- slow.Wait(ctx, waitZone, waitName, waitIP, nil) }()
	time.Sleep(30 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancel: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Wait ignored cancel")
	}

	if err := w.Wait(t.Context(), waitZone, waitName, "not-an-ip", nil); err == nil {
		t.Error("bad IP accepted")
	}
}

func dohServer(t *testing.T, answers map[string]string) (*httptest.Server, *int) {
	t.Helper()
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		mu.Unlock()
		if r.Header.Get("Accept") != "application/dns-message" || r.Method != http.MethodGet {
			http.Error(w, "bad request", 400)
			return
		}
		wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
		out := dnsAnswer(wire, false, true, false, answers)
		if err != nil || out == nil {
			http.Error(w, "bad dns", 400)
			return
		}
		w.Header().Set("Content-Type", "application/dns-message")
		_, _ = w.Write(out)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func udpServer(t *testing.T, ip string) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			ans := map[string]string{}
			if ip != "" {
				ans[waitName] = ip
			}
			if out := dnsAnswer(buf[:n], true, true, false, ans); out != nil {
				_, _ = pc.WriteTo(out, from)
			}
		}
	}()
	return pc.LocalAddr().String()
}

func TestWaitOverDoHWithUDPFallback(t *testing.T) {
	good, goodHits := dohServer(t, map[string]string{waitName: waitIP})
	empty, _ := dohServer(t, nil)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", 500) }))
	t.Cleanup(broken.Close)
	udp := udpServer(t, waitIP)

	// DoH works for both.
	w := fastWaiter(dns.Resolver{Name: "Cloudflare", DoH: good.URL, UDP: "127.0.0.1:1"}, dns.Resolver{Name: "Google", DoH: good.URL, UDP: "127.0.0.1:1"})
	w.HTTP = good.Client()
	log := &memLog{}
	if err := w.Wait(t.Context(), waitZone, waitName, waitIP, log); err != nil || *goodHits < 2 ||
		!strings.Contains(log.text(), "Cloudflare (doh) answered "+waitIP) || !strings.Contains(log.text(), "Google (doh) answered "+waitIP) {
		t.Fatalf("DoH: err=%v hits=%d log:\n%s", err, *goodHits, log.text())
	}

	// NXDOMAIN over DoH does not fall back to UDP.
	w = fastWaiter(dns.Resolver{Name: "Cloudflare", DoH: empty.URL, UDP: udp})
	w.HTTP = empty.Client()
	log = &memLog{}
	if err := w.Wait(t.Context(), waitZone, waitName, waitIP, log); !errors.Is(err, dns.ErrNotVisible) || !strings.Contains(err.Error(), "Cloudflare answered nothing") || strings.Contains(log.text(), "udp") {
		t.Errorf("NXDOMAIN: %v\n%s", err, log.text())
	}

	// Unreachable DoH and HTTP 500 DoH fall back to UDP.
	for _, tc := range []struct {
		name, doh string
		hc        *http.Client
	}{
		{"unreachable", deadURL, nil},
		{"http 500", broken.URL, broken.Client()},
	} {
		w = fastWaiter(dns.Resolver{Name: "Google", DoH: tc.doh, UDP: udp})
		w.HTTP = tc.hc
		log = &memLog{}
		if err := w.Wait(t.Context(), waitZone, waitName, waitIP, log); err != nil || !strings.Contains(log.text(), "Google (udp) answered "+waitIP) {
			t.Errorf("%s fallback: %v\n%s", tc.name, err, log.text())
		}
	}

	// Both down names both transports.
	w = fastWaiter(dns.Resolver{Name: "Google", DoH: deadURL, UDP: "127.0.0.1:1"})
	w.Timeout = 100 * time.Millisecond
	if err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil); !errors.Is(err, dns.ErrNotVisible) || !strings.Contains(err.Error(), "DoH:") || !strings.Contains(err.Error(), "UDP:") {
		t.Errorf("both down: %v", err)
	}
}
