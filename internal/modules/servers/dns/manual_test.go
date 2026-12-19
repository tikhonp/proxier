package dns_test

import (
	"context"
	"errors"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/dns"
)

type manualWorld struct {
	records map[string][]netip.Addr
	nsDown  bool
	asked   []string
}

func (m *manualWorld) waiter() dns.Waiter {
	return dns.Waiter{
		Resolvers: []dns.Resolver{{Name: "Cloudflare"}, {Name: "Google"}},
		FindZone: func(_ context.Context, zone string) (dns.Zone, error) {
			m.asked = append(m.asked, "NS "+zone)
			if zone != "example.org" {
				return dns.Zone{}, errors.New("no NS records")
			}
			return dns.Zone{Servers: []dns.NameServer{
				{Name: "ns1", Addr: netip.MustParseAddrPort("192.0.2.1:53")},
				{Name: "ns2", Addr: netip.MustParseAddrPort("192.0.2.2:53")},
			}}, nil
		},
		Ask: func(_ context.Context, ns dns.NameServer, name string) ([]netip.Addr, error) {
			m.asked = append(m.asked, ns.Name+" "+name)
			if m.nsDown {
				return nil, errors.New("i/o timeout")
			}
			return m.records[name], nil
		},
		Lookup: func(_ context.Context, r dns.Resolver, name string) ([]netip.Addr, string, error) {
			m.asked = append(m.asked, r.Name+" "+name)
			return m.records[name], "doh", nil
		},
	}
}

func addrs(s ...string) []netip.Addr {
	out := make([]netip.Addr, len(s))
	for i, a := range s {
		out[i] = netip.MustParseAddr(a)
	}
	return out
}

func TestManualCheckAndApex(t *testing.T) {
	ctx := context.Background()
	const ip = "203.0.113.10"
	for _, c := range []struct {
		name    string
		records []netip.Addr
		ok      bool
		said    string
	}{
		{"in place", addrs(ip), true, "ns1 answered 203.0.113.10; ns2 answered 203.0.113.10"},
		{"missing", nil, false, "ns1 answered nothing"},
		{"elsewhere", addrs("198.51.100.1"), false, "answered 198.51.100.1"},
		{"two addresses", addrs(ip, "198.51.100.1"), false, "answered 198.51.100.1, 203.0.113.10"},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &manualWorld{records: map[string][]netip.Addr{"a.b.example.org": c.records}}
			f, err := m.waiter().Check(ctx, "a.b.example.org", ip)
			wantAsked := []string{"NS b.example.org", "NS example.org", "ns1 a.b.example.org", "ns2 a.b.example.org"}
			if err != nil || f.OK != c.ok || f.Zone != "example.org" || !strings.Contains(f.Said, c.said) || !slices.Equal(m.asked, wantAsked) {
				t.Fatalf("got %+v err=%v asked=%q", f, err, m.asked)
			}
		})
	}

	// Apex itself.
	m := &manualWorld{records: map[string][]netip.Addr{"example.org": addrs(ip)}}
	if f, err := m.waiter().Check(ctx, "example.org", ip); err != nil || !f.OK || f.Zone != "example.org" {
		t.Fatalf("apex check: %+v %v", f, err)
	}

	// Fallback to public resolvers when nameservers are down or zone is unknown.
	m = &manualWorld{nsDown: true, records: map[string][]netip.Addr{"vpn.example.org": addrs(ip)}}
	if f, err := m.waiter().Check(ctx, "vpn.example.org", ip); err != nil || !f.OK || !strings.Contains(f.Said, "Google answered "+ip) {
		t.Fatalf("ns down: %+v %v", f, err)
	}
	m = &manualWorld{records: map[string][]netip.Addr{"vpn.other.net": addrs("198.51.100.1")}}
	if f, err := m.waiter().Check(ctx, "vpn.other.net", ip); err != nil || f.OK || f.Zone != "" || !strings.Contains(f.Said, "Cloudflare answered 198.51.100.1") {
		t.Fatalf("no zone: %+v %v", f, err)
	}

	// Apex never asks about the leaf name itself.
	m = &manualWorld{}
	if z := m.waiter().Apex(ctx, "vpn.example.org"); z != "example.org" || slices.Contains(m.asked, "NS vpn.example.org") {
		t.Fatalf("apex %q asked %q", z, m.asked)
	}
	if z := m.waiter().Apex(ctx, "vpn.other.net"); z != "" {
		t.Fatalf("unknown apex %q", z)
	}
}
