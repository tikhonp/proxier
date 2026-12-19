package dns_test

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/dns"
)

type fakeClock struct {
	mu         sync.Mutex
	start, now time.Time
}

func newFakeClock() *fakeClock {
	t := time.Date(2026, 11, 5, 17, 48, 25, 0, time.UTC)
	return &fakeClock{start: t, now: t}
}
func (c *fakeClock) Now() time.Time { c.mu.Lock(); defer c.mu.Unlock(); return c.now }
func (c *fakeClock) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
	return nil
}
func (c *fakeClock) since() time.Duration { return c.Now().Sub(c.start) }

var (
	gabe1 = dns.NameServer{Name: "gabe.ns.cloudflare.com", Addr: netip.MustParseAddrPort("108.162.193.114:53")}
	gabe2 = dns.NameServer{Name: "gabe.ns.cloudflare.com", Addr: netip.MustParseAddrPort("172.64.33.114:53")}
	tia   = dns.NameServer{Name: "tia.ns.cloudflare.com", Addr: netip.MustParseAddrPort("172.64.32.229:53")}
)

func waiterAt(c *fakeClock, ask func(time.Duration, dns.NameServer) ([]netip.Addr, error), lookup func(time.Duration, dns.Resolver) ([]netip.Addr, error)) dns.Waiter {
	w := dns.NewWaiter()
	w.Resolvers = []dns.Resolver{{Name: "Cloudflare"}, {Name: "Google"}}
	w.Clock = c
	w.FindZone = func(_ context.Context, zone string) (dns.Zone, error) {
		if zone != waitZone {
			return dns.Zone{}, fmt.Errorf("asked about zone %q", zone)
		}
		return dns.Zone{Servers: []dns.NameServer{gabe1, gabe2, tia}, NegativeTTL: 30 * time.Minute}, nil
	}
	w.Ask = func(_ context.Context, ns dns.NameServer, name string) ([]netip.Addr, error) {
		if name != waitName {
			return nil, fmt.Errorf("asked about %q", name)
		}
		return ask(c.since(), ns)
	}
	w.Lookup = func(_ context.Context, r dns.Resolver, _ string) ([]netip.Addr, string, error) {
		a, err := lookup(c.since(), r)
		return a, "doh", err
	}
	return w
}

func served(time.Duration, dns.NameServer) ([]netip.Addr, error) { return addrs(waitIP), nil }
func seen(time.Duration, dns.Resolver) ([]netip.Addr, error)     { return addrs(waitIP), nil }

func TestNoPublicQuestionBeforeTheNameserversServeTheRecord(t *testing.T) {
	c := newFakeClock()
	var first time.Duration = -1
	w := waiterAt(c,
		func(at time.Duration, ns dns.NameServer) ([]netip.Addr, error) {
			if (ns == tia && at < 3*time.Second) || (ns == gabe2 && at < 7*time.Second) {
				return nil, nil
			}
			return addrs(waitIP), nil
		},
		func(at time.Duration, _ dns.Resolver) ([]netip.Addr, error) {
			if first < 0 {
				first = at
			}
			return addrs(waitIP), nil
		})
	log := &memLog{}
	if err := w.Wait(t.Context(), waitZone, waitName, waitIP, log); err != nil {
		t.Fatalf("wait: %v\n%s", err, log.text())
	}
	if first != 8*time.Second {
		t.Errorf("first public question at %s", first)
	}
	want := strings.Join([]string{
		"gabe.ns.cloudflare.com (172.64.33.114) answered nothing",
		"tia.ns.cloudflare.com (172.64.32.229) answered nothing",
		"proxier.test's nameservers (gabe.ns.cloudflare.com, tia.ns.cloudflare.com) answer " + waitIP,
		"Cloudflare (doh) answered " + waitIP,
		"Google (doh) answered " + waitIP,
	}, "\n")
	if got := log.text(); got != want {
		t.Errorf("log:\n%s", got)
	}

	// Never served -> Timeout without touching public resolvers.
	c = newFakeClock()
	asked := false
	w = waiterAt(c,
		func(time.Duration, dns.NameServer) ([]netip.Addr, error) { return addrs("203.0.113.1"), nil },
		func(time.Duration, dns.Resolver) ([]netip.Addr, error) { asked = true; return nil, nil })
	err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil)
	if !errors.Is(err, dns.ErrNotVisible) || !strings.Contains(err.Error(), "proxier.test's own nameservers don't serve it: gabe.ns.cloudflare.com (108.162.193.114) answered 203.0.113.1") || asked || c.since() != 10*time.Minute {
		t.Errorf("err=%v asked=%v since=%s", err, asked, c.since())
	}

	// Cancel stops immediately.
	ctx, cancel := context.WithCancel(t.Context())
	w = waiterAt(newFakeClock(), func(time.Duration, dns.NameServer) ([]netip.Addr, error) { cancel(); return nil, nil }, seen)
	if err := w.Wait(ctx, waitZone, waitName, waitIP, nil); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}
}

func TestUnreachableNameserversFallBackToAPause(t *testing.T) {
	cases := []struct {
		name, zone, log string
		findZone        func(context.Context, string) (dns.Zone, error)
		ask             func(time.Duration, dns.NameServer) ([]netip.Addr, error)
	}{
		{"port 53 dropped", waitZone, "Can't ask gabe.ns.cloudflare.com (108.162.193.114) about " + waitName + ": UDP: i/o timeout; TCP: i/o timeout; asking the public resolvers in 10 s instead", nil,
			func(time.Duration, dns.NameServer) ([]netip.Addr, error) {
				return nil, errors.New("UDP: i/o timeout; TCP: i/o timeout")
			}},
		{"port 53 intercepted", waitZone, "the answer is not authoritative: something on the way answered instead; asking the public resolvers in 10 s instead", nil,
			func(time.Duration, dns.NameServer) ([]netip.Addr, error) { return nil, dns.ErrNotAuthoritative }},
		{"one address dropped", waitZone, "Can't ask tia.ns.cloudflare.com (172.64.32.229)", nil,
			func(_ time.Duration, ns dns.NameServer) ([]netip.Addr, error) {
				if ns == tia {
					return nil, errors.New("i/o timeout")
				}
				return addrs(waitIP), nil
			}},
		{"no nameservers found", waitZone, "Can't find proxier.test's nameservers: Cloudflare: HTTP 502; asking the public resolvers in 10 s instead",
			func(context.Context, string) (dns.Zone, error) { return dns.Zone{}, errors.New("Cloudflare: HTTP 502") }, nil},
		{"unknown zone", "", "zone is not known", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newFakeClock()
			var first time.Duration = -1
			w := waiterAt(c, tc.ask, func(at time.Duration, _ dns.Resolver) ([]netip.Addr, error) {
				if first < 0 {
					first = at
				}
				return addrs(waitIP), nil
			})
			if tc.findZone != nil {
				w.FindZone = tc.findZone
			}
			log := &memLog{}
			if err := w.Wait(t.Context(), tc.zone, waitName, waitIP, log); err != nil {
				t.Fatalf("wait: %v", err)
			}
			if first != 10*time.Second || !strings.Contains(log.text(), tc.log) {
				t.Errorf("first=%s log:\n%s", first, log.text())
			}
		})
	}

	// Without SOA, cached negative answer still gets DefaultNegativeTTL (30 min).
	c := newFakeClock()
	w := waiterAt(c, nil, func(at time.Duration, _ dns.Resolver) ([]netip.Addr, error) {
		if at < 20*time.Minute {
			return nil, nil
		}
		return addrs(waitIP), nil
	})
	w.FindZone = func(context.Context, string) (dns.Zone, error) { return dns.Zone{}, errors.New("no NS records") }
	if err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil); err != nil || c.since() != 20*time.Minute {
		t.Errorf("err=%v since=%s", err, c.since())
	}
}

func TestCachedNegativeAnswerOutlastsTheTimeout(t *testing.T) {
	c := newFakeClock()
	w := waiterAt(c, served, func(at time.Duration, r dns.Resolver) ([]netip.Addr, error) {
		if r.Name == "Cloudflare" && at < 25*time.Minute {
			return nil, nil
		}
		return addrs(waitIP), nil
	})
	log := &memLog{}
	if err := w.Wait(t.Context(), waitZone, waitName, waitIP, log); err != nil || c.since() != 25*time.Minute {
		t.Fatalf("wait: %v after %s\n%s", err, c.since(), log.text())
	}
	warn := "WARN Cloudflare still answers nothing after 10 min: probably a negative answer cached before the record existed, which the zone lets resolvers keep for 30 min; waiting up to 21 min more"
	if got := log.text(); strings.Count(got, warn) != 1 || strings.Count(got, "\n") != 4 {
		t.Errorf("log:\n%s", got)
	}

	// Still nothing after negative TTL + margin -> fails at 31 min.
	c = newFakeClock()
	w = waiterAt(c, served, func(_ time.Duration, r dns.Resolver) ([]netip.Addr, error) {
		if r.Name == "Cloudflare" {
			return nil, nil
		}
		return addrs(waitIP), nil
	})
	err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil)
	if !errors.Is(err, dns.ErrNotVisible) || c.since() != 31*time.Minute ||
		!strings.Contains(err.Error(), "Cloudflare answered nothing (probably a cached negative answer: the zone lets resolvers keep one for 30 min); Google answered "+waitIP) {
		t.Errorf("err=%v since=%s", err, c.since())
	}

	// Non-negative failure or zero negative TTL does not extend past 10 min.
	for name, tc := range map[string]struct {
		negTTL time.Duration
		google func() ([]netip.Addr, error)
		noProb bool
	}{
		"another IP": {30 * time.Minute, func() ([]netip.Addr, error) { return addrs("203.0.113.1"), nil }, false},
		"failing":    {30 * time.Minute, func() ([]netip.Addr, error) { return nil, errors.New("i/o timeout") }, false},
		"zero TTL":   {0, func() ([]netip.Addr, error) { return nil, nil }, true},
	} {
		c = newFakeClock()
		w = waiterAt(c, served, func(_ time.Duration, r dns.Resolver) ([]netip.Addr, error) {
			if r.Name == "Google" {
				return tc.google()
			}
			return nil, nil
		})
		if tc.negTTL == 0 {
			w.FindZone = func(context.Context, string) (dns.Zone, error) { return dns.Zone{Servers: []dns.NameServer{tia}}, nil }
		}
		if err := w.Wait(t.Context(), waitZone, waitName, waitIP, nil); !errors.Is(err, dns.ErrNotVisible) || c.since() != 10*time.Minute || (tc.noProb && strings.Contains(err.Error(), "probably")) {
			t.Errorf("%s: err=%v since=%s", name, err, c.since())
		}
	}
}

func nameserver(t *testing.T, aa, udp bool) netip.AddrPort {
	t.Helper()
	ans := func(wire []byte) []byte {
		return dnsAnswer(wire, aa, false, true, map[string]string{waitName: waitIP})
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				var n [2]byte
				if _, err := io.ReadFull(c, n[:]); err != nil {
					return
				}
				body := make([]byte, binary.BigEndian.Uint16(n[:]))
				if _, err := io.ReadFull(c, body); err != nil {
					return
				}
				out := ans(body)
				_, _ = c.Write(append(binary.BigEndian.AppendUint16(nil, uint16(len(out))), out...))
			}()
		}
	}()
	addr := netip.MustParseAddrPort(ln.Addr().String())
	if udp {
		pc, err := net.ListenPacket("udp", addr.String())
		if err != nil {
			t.Skipf("UDP port %d taken: %v", addr.Port(), err)
		}
		t.Cleanup(func() { _ = pc.Close() })
		go func() {
			buf := make([]byte, 512)
			for {
				n, from, err := pc.ReadFrom(buf)
				if err != nil {
					return
				}
				_, _ = pc.WriteTo(ans(buf[:n]), from)
			}
		}()
	}
	return addr
}

func TestAskTheNameserversOverPort53(t *testing.T) {
	for _, tc := range []struct {
		name    string
		aa, udp bool
		log     string
	}{
		{"UDP", true, true, "proxier.test's nameservers (ns.local) answer " + waitIP},
		{"TCP when UDP closed", true, false, "proxier.test's nameservers (ns.local) answer " + waitIP},
		{"without AA flag", false, true, "WARN Can't ask ns.local (127.0.0.1) about " + waitName + ": the answer is not authoritative"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			addr := nameserver(t, tc.aa, tc.udp)
			w := waiterAt(newFakeClock(), nil, seen)
			w.Ask = nil
			w.FindZone = func(context.Context, string) (dns.Zone, error) {
				return dns.Zone{Servers: []dns.NameServer{{Name: "ns.local", Addr: addr}}}, nil
			}
			log := &memLog{}
			if err := w.Wait(t.Context(), waitZone, waitName, waitIP, log); err != nil {
				t.Fatalf("wait: %v", err)
			}
			if !strings.Contains(log.text(), tc.log) {
				t.Errorf("log:\n%s", log.text())
			}
		})
	}
}
