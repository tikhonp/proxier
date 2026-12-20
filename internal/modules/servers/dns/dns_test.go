package dns_test

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
	"golang.org/x/net/dns/dnsmessage"
)

const (
	waitZone = "proxier.test"
	waitName = "nl-1.hosts.proxier.test"
	waitIP   = "198.51.100.7"
)

var (
	gabe1 = dns.NameServer{Name: "gabe.ns.cloudflare.com", Addr: netip.MustParseAddrPort("108.162.193.114:53")}
	gabe2 = dns.NameServer{Name: "gabe.ns.cloudflare.com", Addr: netip.MustParseAddrPort("172.64.33.114:53")}
	tia   = dns.NameServer{Name: "tia.ns.cloudflare.com", Addr: netip.MustParseAddrPort("172.64.32.229:53")}
)

func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
func addrs(s ...string) []netip.Addr {
	out := make([]netip.Addr, len(s))
	for i, a := range s {
		out[i] = netip.MustParseAddr(a)
	}
	return out
}

type memLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *memLog) Info(f string, a ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(f, a...))
	l.mu.Unlock()
}
func (l *memLog) Warn(f string, a ...any) { l.Info("WARN "+f, a...) }
func (l *memLog) text() string            { l.mu.Lock(); defer l.mu.Unlock(); return strings.Join(l.lines, "\n") }

type fakeClock struct {
	mu         sync.Mutex
	start, now time.Time
}

func newFakeClock() *fakeClock {
	t := time.Date(2026, 11, 5, 17, 48, 25, 0, time.UTC)
	return &fakeClock{start: t, now: t}
}
func (c *fakeClock) Now() time.Time       { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) since() time.Duration { return c.Now().Sub(c.start) }
func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}

func served(time.Duration, dns.NameServer) ([]netip.Addr, error) { return addrs(waitIP), nil }
func seen(time.Duration, dns.Resolver) ([]netip.Addr, error)     { return addrs(waitIP), nil }

func waiterAt(c *fakeClock, ask func(time.Duration, dns.NameServer) ([]netip.Addr, error), lookup func(time.Duration, dns.Resolver) ([]netip.Addr, error)) dns.Waiter {
	w := dns.NewWaiter()
	w.Resolvers, w.Clock = []dns.Resolver{{Name: "Cloudflare"}, {Name: "Google"}}, c
	w.FindZone = func(_ context.Context, z string) (dns.Zone, error) {
		if z != waitZone {
			return dns.Zone{}, fmt.Errorf("zone %q", z)
		}
		return dns.Zone{Servers: []dns.NameServer{gabe1, gabe2, tia}, NegativeTTL: 30 * time.Minute}, nil
	}
	w.Ask = func(_ context.Context, ns dns.NameServer, _ string) ([]netip.Addr, error) { return ask(c.since(), ns) }
	w.Lookup = func(_ context.Context, r dns.Resolver, _ string) ([]netip.Addr, string, error) {
		a, err := lookup(c.since(), r)
		return a, "doh", err
	}
	return w
}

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
	resp := dnsmessage.Message{Header: dnsmessage.Header{ID: q.ID, Response: true, Authoritative: aa, RecursionAvailable: ra}, Questions: q.Questions}
	if ip, has := answers[strings.TrimSuffix(q.Questions[0].Name.String(), ".")]; has && q.Questions[0].Type == dnsmessage.TypeA {
		resp.Answers = []dnsmessage.Resource{{Header: dnsmessage.ResourceHeader{Name: q.Questions[0].Name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET, TTL: 60}, Body: &dnsmessage.AResource{A: netip.MustParseAddr(ip).As4()}}}
	} else {
		resp.RCode = dnsmessage.RCodeNameError
	}
	out, _ := resp.Pack()
	return out
}

func serveUDP(t *testing.T, addr string, fn func([]byte) []byte) string {
	pc, err := net.ListenPacket("udp", addr)
	if err != nil {
		t.Skipf("UDP %s unavailable: %v", addr, err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 512)
		for {
			if n, from, err := pc.ReadFrom(buf); err != nil {
				return
			} else if out := fn(buf[:n]); out != nil {
				_, _ = pc.WriteTo(out, from)
			}
		}
	}()
	return pc.LocalAddr().String()
}

func TestZonesRemoveAndManualCheck(t *testing.T) {
	zones := []string{"proxier.test", "hosts.proxier.test", "example.org"}
	for name, want := range map[string]string{
		"nl-1.hosts.proxier.test": "hosts.proxier.test", "panel.proxier.test": "proxier.test", "proxier.test": "proxier.test",
		"NL-1.Hosts.Proxier.Test.": "hosts.proxier.test", "deep.sub.example.org": "example.org", "notproxier.test": "", "proxier.test.evil.net": "", "other.net": "", "": "",
	} {
		got, found := dns.ZoneFor(name, zones)
		ok(t, got == want && found == (want != ""), "ZoneFor(%q)=%q", name, got)
	}
	z, found := dns.ZoneFor("a.example.org", nil)
	ok(t, !found && z == "" && slices.Equal(dns.SplitZones(" a.com, ,b.org ,"), []string{"a.com", "b.org"}), "ZoneFor/SplitZones")

	f := cloudflaretest.New(t, "tok", waitZone, "example.org")
	drv, _ := f.Driver(t, waitZone)
	z1, cov1, e1 := drv.Covers(t.Context(), waitName)
	_, cov2, e2 := drv.Covers(t.Context(), "nl-1.example.org")
	ok(t, e1 == nil && cov1 && z1 == waitZone && e2 == nil && !cov2 && len(f.Calls()) == 0, "Covers")
	rec, err := drv.Ensure(t.Context(), waitName, waitIP, "nl-1", true)
	rem, kept, e3 := drv.Remove(t.Context(), rec, "nl-1", waitIP)
	rem2, _, e4 := drv.Remove(t.Context(), rec, "nl-1", waitIP)
	ok(t, err == nil && e3 == nil && rem && kept.Reason == "" && len(f.Records(waitZone)) == 0 && e4 == nil && rem2, "remove own/gone")
	rec, _ = drv.Ensure(t.Context(), waitName, waitIP, "nl-1", true)
	for _, tc := range []struct {
		want string
		mut  func(*cloudflaretest.Record)
	}{
		{"points to 203.0.113.99", func(r *cloudflaretest.Record) { r.Content = "203.0.113.99" }},
		{"comment changed", func(r *cloudflaretest.Record) { r.Content, r.Comment = waitIP, "mine now" }},
		{"comment changed", func(r *cloudflaretest.Record) { r.Comment = "proxier:de-2" }},
	} {
		f.Change(rec.RecordID, tc.mut)
		rem, kept, err := drv.Remove(t.Context(), rec, "nl-1", waitIP)
		ok(t, err == nil && !rem && kept.Reason == tc.want && len(f.Records(waitZone)) == 1, "kept %q", tc.want)
	}
	f.Change(rec.RecordID, func(r *cloudflaretest.Record) { r.Comment = "proxier:nl-1" })
	f.Fail("DELETE /zones/{zone}/dns_records/{id}", 404)
	rem, _, err = drv.Remove(t.Context(), rec, "nl-1", waitIP)
	ok(t, err == nil && rem, "delete 404")

	const ip = "203.0.113.10"
	world := func(records map[string][]netip.Addr, nsDown bool) (dns.Waiter, *[]string) {
		var asked []string
		return dns.Waiter{
			Resolvers: []dns.Resolver{{Name: "Cloudflare"}, {Name: "Google"}},
			FindZone: func(_ context.Context, zone string) (dns.Zone, error) {
				asked = append(asked, "NS "+zone)
				if zone != "example.org" {
					return dns.Zone{}, errors.New("no NS records")
				}
				return dns.Zone{Servers: []dns.NameServer{{Name: "ns1", Addr: netip.MustParseAddrPort("192.0.2.1:53")}, {Name: "ns2", Addr: netip.MustParseAddrPort("192.0.2.2:53")}}}, nil
			},
			Ask: func(_ context.Context, ns dns.NameServer, name string) ([]netip.Addr, error) {
				asked = append(asked, ns.Name+" "+name)
				if nsDown {
					return nil, errors.New("i/o timeout")
				}
				return records[name], nil
			},
			Lookup: func(_ context.Context, r dns.Resolver, name string) ([]netip.Addr, string, error) {
				asked = append(asked, r.Name+" "+name)
				return records[name], "doh", nil
			},
		}, &asked
	}
	for _, c := range []struct {
		name, zone, said string
		records          []netip.Addr
		nsDown, good     bool
		wantAsked        []string
	}{
		{"a.b.example.org", "example.org", "ns1 answered 203.0.113.10; ns2 answered 203.0.113.10", addrs(ip), false, true, []string{"NS b.example.org", "NS example.org", "ns1 a.b.example.org", "ns2 a.b.example.org"}},
		{"a.b.example.org", "example.org", "ns1 answered nothing", nil, false, false, nil},
		{"a.b.example.org", "example.org", "answered 198.51.100.1", addrs("198.51.100.1"), false, false, nil},
		{"a.b.example.org", "example.org", "answered 198.51.100.1, 203.0.113.10", addrs(ip, "198.51.100.1"), false, false, nil},
		{"example.org", "example.org", "203.0.113.10", addrs(ip), false, true, nil},
		{"vpn.example.org", "example.org", "Google answered " + ip, addrs(ip), true, true, nil},
		{"vpn.other.net", "", "Cloudflare answered 198.51.100.1", addrs("198.51.100.1"), false, false, nil},
	} {
		w, asked := world(map[string][]netip.Addr{c.name: c.records}, c.nsDown)
		res, err := w.Check(t.Context(), c.name, ip)
		ok(t, err == nil && res.OK == c.good && res.Zone == c.zone && strings.Contains(res.Said, c.said) &&
			(c.wantAsked == nil || slices.Equal(*asked, c.wantAsked)), "check %s: %+v", c.name, res)
	}
	w, asked := world(nil, false)
	ok(t, w.Apex(t.Context(), "vpn.example.org") == "example.org" && !slices.Contains(*asked, "NS vpn.example.org") && w.Apex(t.Context(), "vpn.other.net") == "", "Apex")
}

func TestAuthoritativeNegativeTTLAndTransports(t *testing.T) {
	c, first := newFakeClock(), time.Duration(-1)
	w := waiterAt(c, func(at time.Duration, ns dns.NameServer) ([]netip.Addr, error) {
		if (ns == tia && at < 3*time.Second) || (ns == gabe2 && at < 7*time.Second) {
			return nil, nil
		}
		return addrs(waitIP), nil
	}, func(at time.Duration, _ dns.Resolver) ([]netip.Addr, error) {
		if first < 0 {
			first = at
		}
		return addrs(waitIP), nil
	})
	log := &memLog{}
	want := "gabe.ns.cloudflare.com (172.64.33.114) answered nothing\ntia.ns.cloudflare.com (172.64.32.229) answered nothing\n" +
		"proxier.test's nameservers (gabe.ns.cloudflare.com, tia.ns.cloudflare.com) answer " + waitIP + "\nCloudflare (doh) answered " + waitIP + "\nGoogle (doh) answered " + waitIP
	ok(t, w.Wait(t.Context(), waitZone, waitName, waitIP, log) == nil && first == 8*time.Second && log.text() == want, "auth wait:\n%s", log.text())

	c, asked := newFakeClock(), false
	w = waiterAt(c, func(time.Duration, dns.NameServer) ([]netip.Addr, error) { return addrs("203.0.113.1"), nil },
		func(time.Duration, dns.Resolver) ([]netip.Addr, error) { asked = true; return nil, nil })
	err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil)
	ctx, cancel := context.WithCancel(t.Context())
	wCancel := waiterAt(newFakeClock(), func(time.Duration, dns.NameServer) ([]netip.Addr, error) { cancel(); return nil, nil }, seen)
	ok(t, errors.Is(err, dns.ErrNotVisible) && strings.Contains(err.Error(), "proxier.test's own nameservers don't serve it: gabe.ns.cloudflare.com (108.162.193.114) answered 203.0.113.1") &&
		!asked && c.since() == 10*time.Minute && errors.Is(wCancel.Wait(ctx, waitZone, waitName, waitIP, nil), context.Canceled), "auth timeout/cancel")

	// Settle fallbacks (unreachable NS, non-AA, single dead NS, FindZone fail, empty zone).
	for _, tc := range []struct {
		zone, log string
		findErr   error
		ask       func(time.Duration, dns.NameServer) ([]netip.Addr, error)
	}{
		{waitZone, "Can't ask gabe.ns.cloudflare.com (108.162.193.114) about " + waitName + ": UDP: i/o timeout; TCP: i/o timeout; asking the public resolvers in 10 s instead", nil, func(time.Duration, dns.NameServer) ([]netip.Addr, error) {
			return nil, errors.New("UDP: i/o timeout; TCP: i/o timeout")
		}},
		{waitZone, "the answer is not authoritative: something on the way answered instead; asking the public resolvers in 10 s instead", nil, func(time.Duration, dns.NameServer) ([]netip.Addr, error) { return nil, dns.ErrNotAuthoritative }},
		{waitZone, "Can't ask tia.ns.cloudflare.com (172.64.32.229)", nil, func(_ time.Duration, ns dns.NameServer) ([]netip.Addr, error) {
			if ns == tia {
				return nil, errors.New("i/o timeout")
			}
			return addrs(waitIP), nil
		}},
		{waitZone, "Can't find proxier.test's nameservers: Cloudflare: HTTP 502; asking the public resolvers in 10 s instead", errors.New("Cloudflare: HTTP 502"), nil},
		{"", "zone is not known", nil, nil},
	} {
		c, first := newFakeClock(), time.Duration(-1)
		w := waiterAt(c, tc.ask, func(at time.Duration, _ dns.Resolver) ([]netip.Addr, error) {
			if first < 0 {
				first = at
			}
			return addrs(waitIP), nil
		})
		if tc.findErr != nil {
			w.FindZone = func(context.Context, string) (dns.Zone, error) { return dns.Zone{}, tc.findErr }
		}
		l := &memLog{}
		ok(t, w.Wait(t.Context(), tc.zone, waitName, waitIP, l) == nil && first == 10*time.Second && strings.Contains(l.text(), tc.log), "settle %s:\n%s", tc.log, l.text())
	}

	// Default negTTL, cached negative extension, fail after negTTL+margin, and non-extending cases.
	c = newFakeClock()
	w = waiterAt(c, nil, func(at time.Duration, _ dns.Resolver) ([]netip.Addr, error) {
		if at < 20*time.Minute {
			return nil, nil
		}
		return addrs(waitIP), nil
	})
	w.FindZone = func(context.Context, string) (dns.Zone, error) { return dns.Zone{}, errors.New("no NS records") }
	ok(t, w.Wait(t.Context(), waitZone, waitName, waitIP, nil) == nil && c.since() == 20*time.Minute, "default negTTL")

	c, log = newFakeClock(), &memLog{}
	w = waiterAt(c, served, func(at time.Duration, r dns.Resolver) ([]netip.Addr, error) {
		if r.Name == "Cloudflare" && at < 25*time.Minute {
			return nil, nil
		}
		return addrs(waitIP), nil
	})
	warn := "WARN Cloudflare still answers nothing after 10 min: probably a negative answer cached before the record existed, which the zone lets resolvers keep for 30 min; waiting up to 21 min more"
	ok(t, w.Wait(t.Context(), waitZone, waitName, waitIP, log) == nil && c.since() == 25*time.Minute && strings.Count(log.text(), warn) == 1 && strings.Count(log.text(), "\n") == 4, "extend")

	for _, tc := range []struct {
		wantDur time.Duration
		wantErr string
		zeroTTL bool
		google  func() ([]netip.Addr, error)
	}{
		{31 * time.Minute, "Cloudflare answered nothing (probably a cached negative answer: the zone lets resolvers keep one for 30 min); Google answered " + waitIP, false, func() ([]netip.Addr, error) { return addrs(waitIP), nil }},
		{10 * time.Minute, "", false, func() ([]netip.Addr, error) { return addrs("203.0.113.1"), nil }},
		{10 * time.Minute, "", false, func() ([]netip.Addr, error) { return nil, errors.New("i/o timeout") }},
		{10 * time.Minute, "", true, func() ([]netip.Addr, error) { return nil, nil }},
	} {
		c = newFakeClock()
		w = waiterAt(c, served, func(_ time.Duration, r dns.Resolver) ([]netip.Addr, error) {
			if r.Name == "Google" {
				return tc.google()
			}
			return nil, nil
		})
		if tc.zeroTTL {
			w.FindZone = func(context.Context, string) (dns.Zone, error) { return dns.Zone{Servers: []dns.NameServer{tia}}, nil }
		}
		err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil)
		ok(t, errors.Is(err, dns.ErrNotVisible) && c.since() == tc.wantDur && strings.Contains(err.Error(), tc.wantErr) && (!tc.zeroTTL || !strings.Contains(err.Error(), "probably")), "negTTL %v: %v", tc.wantDur, err)
	}

	// Port 53 UDP, TCP fallback, AA check.
	for _, tc := range []struct {
		log     string
		aa, udp bool
	}{
		{"proxier.test's nameservers (ns.local) answer " + waitIP, true, true},
		{"proxier.test's nameservers (ns.local) answer " + waitIP, true, false},
		{"WARN Can't ask ns.local (127.0.0.1) about " + waitName + ": the answer is not authoritative", false, true},
	} {
		ans := func(wire []byte) []byte {
			return dnsAnswer(wire, tc.aa, false, true, map[string]string{waitName: waitIP})
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		ok(t, err == nil, "%v", err)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				go func() {
					defer func() { _ = conn.Close() }()
					var n [2]byte
					if _, err := io.ReadFull(conn, n[:]); err == nil {
						body := make([]byte, binary.BigEndian.Uint16(n[:]))
						if _, err := io.ReadFull(conn, body); err == nil {
							out := ans(body)
							_, _ = conn.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(out))), out...))
						}
					}
				}()
			}
		}()
		addr := netip.MustParseAddrPort(ln.Addr().String())
		if tc.udp {
			serveUDP(t, addr.String(), ans)
		}
		w := waiterAt(newFakeClock(), nil, seen)
		w.Ask, w.FindZone = nil, func(context.Context, string) (dns.Zone, error) {
			return dns.Zone{Servers: []dns.NameServer{{Name: "ns.local", Addr: addr}}}, nil
		}
		l := &memLog{}
		ok(t, w.Wait(t.Context(), waitZone, waitName, waitIP, l) == nil && strings.Contains(l.text(), tc.log), "port53:\n%s", l.text())
	}

	// Real-clock Waiter + DoH + UDP fallback.
	cf, g := dns.Resolver{Name: "Cloudflare"}, dns.Resolver{Name: "Google"}
	ip, rem := netip.MustParseAddr(waitIP), 3
	wf := fastWaiter(cf, g)
	wf.Lookup = func(_ context.Context, r dns.Resolver, _ string) ([]netip.Addr, string, error) {
		if r.Name == "Google" && rem > 1 {
			rem--
			return nil, "doh", nil
		}
		return []netip.Addr{ip}, "doh", nil
	}
	l := &memLog{}
	ok(t, wf.Wait(t.Context(), waitZone, waitName, waitIP, l) == nil && strings.Contains(l.text(), "Google (doh) answered nothing"), "retries")
	for _, tc := range []struct {
		want string
		gRes func() ([]netip.Addr, string, error)
	}{
		{"Google answered 203.0.113.1", func() ([]netip.Addr, string, error) { return addrs("203.0.113.1"), "doh", nil }},
		{"Google failed: i/o timeout", func() ([]netip.Addr, string, error) { return nil, "udp", errors.New("i/o timeout") }},
	} {
		wf.Lookup = func(_ context.Context, r dns.Resolver, _ string) ([]netip.Addr, string, error) {
			if r.Name == "Google" {
				return tc.gRes()
			}
			return []netip.Addr{ip}, "doh", nil
		}
		err := wf.Wait(t.Context(), waitZone, waitName, waitIP, nil)
		ok(t, errors.Is(err, dns.ErrNotVisible) && strings.Contains(err.Error(), tc.want), "%s: %v", tc.want, err)
	}
	slow := fastWaiter(cf)
	slow.Every, slow.Timeout = time.Hour, time.Hour
	slow.Lookup = func(context.Context, dns.Resolver, string) ([]netip.Addr, string, error) { return nil, "doh", nil }
	ctx2, cancel2 := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- slow.Wait(ctx2, waitZone, waitName, waitIP, nil) }()
	time.Sleep(30 * time.Millisecond)
	cancel2()
	ok(t, wf.Wait(t.Context(), waitZone, waitName, "not-an-ip", nil) != nil && errors.Is(<-done, context.Canceled), "badip/cancel")

	dohSrv := func(answers map[string]string) (*httptest.Server, *int) {
		var mu sync.Mutex
		hits := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			hits++
			mu.Unlock()
			wire, err := base64.RawURLEncoding.DecodeString(r.URL.Query().Get("dns"))
			out := dnsAnswer(wire, false, true, false, answers)
			if r.Header.Get("Accept") != "application/dns-message" || err != nil || out == nil {
				http.Error(w, "bad", 400)
				return
			}
			w.Header().Set("Content-Type", "application/dns-message")
			_, _ = w.Write(out)
		}))
		t.Cleanup(srv.Close)
		return srv, &hits
	}
	udp := serveUDP(t, "127.0.0.1:0", func(b []byte) []byte { return dnsAnswer(b, true, true, false, map[string]string{waitName: waitIP}) })
	good, goodHits := dohSrv(map[string]string{waitName: waitIP})
	empty, _ := dohSrv(nil)
	dead := httptest.NewServer(http.NotFoundHandler())
	deadURL := dead.URL
	dead.Close()
	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", 500) }))
	t.Cleanup(broken.Close)

	w = fastWaiter(dns.Resolver{Name: "Cloudflare", DoH: good.URL, UDP: "127.0.0.1:1"}, dns.Resolver{Name: "Google", DoH: good.URL, UDP: "127.0.0.1:1"})
	w.HTTP, l = good.Client(), &memLog{}
	ok(t, w.Wait(t.Context(), waitZone, waitName, waitIP, l) == nil && *goodHits >= 2 && strings.Contains(l.text(), "Cloudflare (doh) answered "+waitIP), "DoH")
	w = fastWaiter(dns.Resolver{Name: "Cloudflare", DoH: empty.URL, UDP: udp})
	w.HTTP, l = empty.Client(), &memLog{}
	ok(t, errors.Is(w.Wait(t.Context(), waitZone, waitName, waitIP, l), dns.ErrNotVisible) && !strings.Contains(l.text(), "udp"), "NXDOMAIN")
	for _, tc := range []struct {
		doh string
		hc  *http.Client
	}{{deadURL, nil}, {broken.URL, broken.Client()}} {
		w = fastWaiter(dns.Resolver{Name: "Google", DoH: tc.doh, UDP: udp})
		w.HTTP, l = tc.hc, &memLog{}
		ok(t, w.Wait(t.Context(), waitZone, waitName, waitIP, l) == nil && strings.Contains(l.text(), "Google (udp) answered "+waitIP), "UDP fallback")
	}
	w = fastWaiter(dns.Resolver{Name: "Google", DoH: deadURL, UDP: "127.0.0.1:1"})
	w.Timeout = 100 * time.Millisecond
	err = w.Wait(t.Context(), waitZone, waitName, waitIP, nil)
	ok(t, errors.Is(err, dns.ErrNotVisible) && strings.Contains(err.Error(), "DoH:") && strings.Contains(err.Error(), "UDP:"), "both down")
}
