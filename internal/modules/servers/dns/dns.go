// Package dns gets a server's hostname pointing at its IP: a Driver writes the
// record at a provider and a Waiter watches resolvers until they see it.
package dns

import (
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

const (
	DefaultNegativeTTL = 30 * time.Minute
	askTimeout         = 3 * time.Second
)

var (
	ErrNotVisible       = errors.New("dns: the record is not visible on every resolver yet")
	ErrNotCovered       = errors.New("dns: the name is in none of the allowed zones")
	ErrNotConfigured    = errors.New("dns: the DNS provider is not configured")
	ErrNotAuthoritative = errors.New("the answer is not authoritative: something on the way answered instead")
	DefaultResolvers    = []Resolver{
		{Name: "Cloudflare", DoH: "https://1.1.1.1/dns-query", UDP: "1.1.1.1:53"},
		{Name: "Google", DoH: "https://8.8.8.8/dns-query", UDP: "8.8.8.8:53"},
	}
)

type (
	Record        struct{ Provider, ZoneID, Zone, Name, Type, Content, RecordID string }
	ConflictError struct{ Name, Content, Comment string }
	Kept          struct{ Reason string }
	Found         struct {
		OK         bool
		Zone, Said string
	}
	Driver interface {
		Ensure(ctx context.Context, name, ip, serverName string, overwrite bool) (Record, error)
		Remove(ctx context.Context, r Record, serverName, ip string) (removed bool, kept Kept, err error)
		Covers(ctx context.Context, name string) (zone string, ok bool, err error)
	}
	Resolver   struct{ Name, DoH, UDP string }
	NameServer struct {
		Name string
		Addr netip.AddrPort
	}
	Zone struct {
		Servers     []NameServer
		NegativeTTL time.Duration
	}
	Log interface {
		Info(format string, args ...any)
		Warn(format string, args ...any)
	}
	Clock interface {
		Now() time.Time
		Sleep(ctx context.Context, d time.Duration) error
	}
	Waiter struct {
		Resolvers                                 []Resolver
		Every, Timeout, AuthEvery, Settle, Margin time.Duration
		HTTP                                      *http.Client
		Clock                                     Clock
		Lookup                                    func(ctx context.Context, r Resolver, name string) (addrs []netip.Addr, transport string, err error)
		FindZone                                  func(ctx context.Context, zone string) (Zone, error)
		Ask                                       func(ctx context.Context, ns NameServer, name string) ([]netip.Addr, error)
	}
	nopLog    struct{}
	realClock struct{}
)

func (nopLog) Info(string, ...any) {}
func (nopLog) Warn(string, ...any) {}
func (realClock) Now() time.Time   { return time.Now() }
func (realClock) Sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (e *ConflictError) Error() string {
	if e.Comment != "" {
		return fmt.Sprintf("dns: %s already points to %s (comment %q)", e.Name, e.Content, e.Comment)
	}
	return fmt.Sprintf("dns: %s already points to %s", e.Name, e.Content)
}

func Comment(serverName string) string { return "proxier:" + serverName }

func ZoneFor(name string, zones []string) (string, bool) {
	name, best := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), "."), ""
	for _, z := range zones {
		z = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(z)), ".")
		if z != "" && (name == z || strings.HasSuffix(name, "."+z)) && len(z) > len(best) {
			best = z
		}
	}
	return best, best != ""
}

func SplitZones(s string) (out []string) {
	for _, z := range strings.Split(s, ",") {
		if z = strings.TrimSpace(z); z != "" {
			out = append(out, z)
		}
	}
	return out
}

func NewWaiter() Waiter {
	return Waiter{
		Resolvers: DefaultResolvers, Every: 10 * time.Second, Timeout: 10 * time.Minute,
		AuthEvery: 2 * time.Second, Settle: 10 * time.Second, Margin: time.Minute,
		HTTP: &http.Client{Timeout: 8 * time.Second},
	}
}

func (w Waiter) defaults() Waiter {
	w.Every, w.Timeout = cmp.Or(w.Every, 10*time.Second), cmp.Or(w.Timeout, 10*time.Minute)
	w.AuthEvery, w.Settle = cmp.Or(w.AuthEvery, 2*time.Second), cmp.Or(w.Settle, 10*time.Second)
	if w.Clock == nil {
		w.Clock = realClock{}
	}
	if w.Lookup == nil {
		w.Lookup = w.lookup
	}
	if w.FindZone == nil {
		w.FindZone = w.findZone
	}
	if w.Ask == nil {
		w.Ask = ask
	}
	return w
}

func (w Waiter) Apex(ctx context.Context, name string) string {
	zone, _, _ := w.defaults().zoneOf(ctx, name)
	return zone
}

func (w Waiter) zoneOf(ctx context.Context, name string) (string, Zone, error) {
	labels, start := strings.Split(strings.TrimSuffix(strings.ToLower(name), "."), "."), 1
	if len(labels) == 2 {
		start = 0
	}
	var errs []string
	for i := start; i <= len(labels)-2; i++ {
		cand := strings.Join(labels[i:], ".")
		z, err := w.FindZone(ctx, cand)
		if ctx.Err() != nil {
			return "", z, ctx.Err()
		}
		if err == nil && len(z.Servers) > 0 {
			return cand, z, nil
		}
		if err != nil {
			errs = append(errs, cand+": "+err.Error())
		}
	}
	if len(errs) == 0 {
		return "", Zone{}, fmt.Errorf("%s has no parent zone", name)
	}
	return "", Zone{}, fmt.Errorf("no nameservers found for %s (%s)", name, strings.Join(errs, "; "))
}

func onlyAddr(addrs []netip.Addr, want netip.Addr) bool {
	return len(addrs) > 0 && !slices.ContainsFunc(addrs, func(a netip.Addr) bool { return a != want })
}

func (w Waiter) Check(ctx context.Context, name, ip string) (Found, error) {
	want, err := netip.ParseAddr(ip)
	if err != nil {
		return Found{}, fmt.Errorf("dns: %q is not an IP address", ip)
	}
	w = w.defaults()
	zone, z, zerr := w.zoneOf(ctx, name)
	if ctx.Err() != nil {
		return Found{}, ctx.Err()
	}
	if zerr == nil {
		f, seen, ok := Found{OK: true, Zone: zone}, map[string]bool{}, true
		var said []string
		for _, ns := range z.Servers {
			addrs, err := w.Ask(ctx, ns, name)
			if err != nil {
				zerr, ok = fmt.Errorf("can't ask %s (%s): %w", ns.Name, ns.Addr.Addr(), err), false
				break
			}
			f.OK = f.OK && onlyAddr(addrs, want)
			if line := fmt.Sprintf("%s answered %s", ns.Name, describe(addrs)); !seen[line] {
				seen[line], said = true, append(said, line)
			}
		}
		if ok {
			f.Said = strings.Join(said, "; ")
			return f, nil
		}
		if ctx.Err() != nil {
			return Found{}, ctx.Err()
		}
	}
	f := Found{OK: true, Zone: zone}
	var said, errs []string
	for _, r := range w.Resolvers {
		addrs, _, err := w.Lookup(ctx, r, name)
		if err != nil {
			errs = append(errs, r.Name+": "+err.Error())
			continue
		}
		f.OK = f.OK && onlyAddr(addrs, want)
		said = append(said, fmt.Sprintf("%s answered %s", r.Name, describe(addrs)))
	}
	if len(said) == 0 {
		return Found{}, fmt.Errorf("%v; %s", zerr, strings.Join(errs, "; "))
	}
	if len(errs) > 0 {
		f.OK = false
		said = append(said, errs...)
	}
	f.Said = strings.Join(said, "; ")
	return f, nil
}

func (w Waiter) Wait(ctx context.Context, zone, name, ip string, log Log) error {
	if log == nil {
		log = nopLog{}
	}
	want, err := netip.ParseAddr(ip)
	if err != nil {
		return fmt.Errorf("dns: %q is not an IP address", ip)
	}
	w = w.defaults()
	deadline := w.Clock.Now().Add(w.Timeout)
	negTTL, err := w.waitAuthoritative(ctx, zone, name, want, deadline, log)
	if err != nil {
		return err
	}
	var expired time.Time
	if negTTL > 0 {
		expired = w.Clock.Now().Add(negTTL + w.Margin)
	}
	extended, last, lastVia, empty := false, map[string]string{}, map[string]string{}, map[string]bool{}
	for {
		ok := true
		for _, r := range w.Resolvers {
			addrs, transport, err := w.Lookup(ctx, r, name)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var said string
			empty[r.Name] = false
			if err != nil {
				said, ok = "failed: "+err.Error(), false
			} else if slices.Contains(addrs, want) {
				said = "answered " + want.String()
			} else {
				said, empty[r.Name], ok = "answered "+describe(addrs), len(addrs) == 0, false
			}
			if last[r.Name] != said || lastVia[r.Name] != transport {
				last[r.Name], lastVia[r.Name] = said, transport
				log.Info("%s (%s) %s", r.Name, transport, said)
			}
		}
		if ok {
			return nil
		}
		now := w.Clock.Now()
		if !now.Before(deadline) {
			var stale []string
			for _, r := range w.Resolvers {
				if empty[r.Name] {
					stale = append(stale, r.Name)
				} else if last[r.Name] != "answered "+want.String() {
					stale = nil
					break
				}
			}
			if extended || len(stale) == 0 || !now.Before(expired) {
				parts := make([]string, 0, len(w.Resolvers))
				for _, r := range w.Resolvers {
					said := cmp.Or(last[r.Name], "gave no answer")
					if empty[r.Name] && negTTL > 0 {
						said += fmt.Sprintf(" (probably a cached negative answer: the zone lets resolvers keep one for %s)", human(negTTL))
					}
					parts = append(parts, r.Name+" "+said)
				}
				return fmt.Errorf("%w: %s", ErrNotVisible, strings.Join(parts, "; "))
			}
			extended, deadline = true, expired
			verb := "answer"
			if len(stale) == 1 {
				verb = "answers"
			}
			log.Warn("%s still %s nothing after %s: probably a negative answer cached before the record existed, which the zone lets resolvers keep for %s; waiting up to %s more",
				strings.Join(stale, " and "), verb, human(w.Timeout), human(negTTL), human(expired.Sub(now)))
		}
		if err := w.Clock.Sleep(ctx, min(w.Every, deadline.Sub(now))); err != nil {
			return err
		}
	}
}

func (w Waiter) waitAuthoritative(ctx context.Context, zone, name string, want netip.Addr, deadline time.Time, log Log) (time.Duration, error) {
	settle := func(why string) (time.Duration, error) {
		log.Warn("%s; asking the public resolvers in %s instead", why, human(w.Settle))
		return DefaultNegativeTTL, w.Clock.Sleep(ctx, w.Settle)
	}
	if zone == "" {
		return settle("The name's zone is not known, so its nameservers can't be asked")
	}
	z, err := w.FindZone(ctx, zone)
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}
	if err == nil && len(z.Servers) == 0 {
		err = errors.New("it has no nameservers")
	}
	if err != nil {
		return settle(fmt.Sprintf("Can't find %s's nameservers: %v", zone, err))
	}
	var names []string
	for _, ns := range z.Servers {
		if !slices.Contains(names, ns.Name) {
			names = append(names, ns.Name)
		}
	}
	last := map[string]string{}
	for {
		ok, said := true, map[string]string{}
		for _, ns := range z.Servers {
			addrs, err := w.Ask(ctx, ns, name)
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			if err != nil {
				_, err := settle(fmt.Sprintf("Can't ask %s (%s) about %s: %v", ns.Name, ns.Addr.Addr(), name, err))
				return z.NegativeTTL, err
			}
			if !slices.Contains(addrs, want) {
				ok = false
				if said[ns.Name] == "" {
					said[ns.Name] = fmt.Sprintf("%s (%s) answered %s", ns.Name, ns.Addr.Addr(), describe(addrs))
				}
			}
		}
		if ok {
			log.Info("%s's nameservers (%s) answer %s", zone, strings.Join(names, ", "), want)
			return z.NegativeTTL, nil
		}
		var parts []string
		for _, n := range names {
			if said[n] != "" {
				if last[n] != said[n] {
					log.Info("%s", said[n])
				}
				parts = append(parts, said[n])
			}
			last[n] = said[n]
		}
		now := w.Clock.Now()
		if !now.Before(deadline) {
			return 0, fmt.Errorf("%w: %s's own nameservers don't serve it: %s", ErrNotVisible, zone, strings.Join(parts, "; "))
		}
		if err := w.Clock.Sleep(ctx, min(w.AuthEvery, deadline.Sub(now))); err != nil {
			return 0, err
		}
	}
}

func human(d time.Duration) string {
	switch {
	case d >= time.Minute && d%time.Minute == 0:
		return fmt.Sprintf("%d min", d/time.Minute)
	case d >= time.Second && d%time.Second == 0:
		return fmt.Sprintf("%d s", d/time.Second)
	case d >= time.Minute:
		return d.Round(time.Second).String()
	}
	return d.String()
}

func describe(addrs []netip.Addr) string {
	if len(addrs) == 0 {
		return "nothing"
	}
	s := make([]string, len(addrs))
	for i, a := range addrs {
		s[i] = a.String()
	}
	slices.Sort(s)
	return strings.Join(s, ", ")
}

// --- DoH, UDP, and authoritative port-53 queries

func (w Waiter) lookup(ctx context.Context, r Resolver, name string) ([]netip.Addr, string, error) {
	ans, err := w.dohQuery(ctx, r, name, dnsmessage.TypeA)
	if err == nil {
		return aRecords(ans), "doh", nil
	}
	if ctx.Err() != nil || r.UDP == "" {
		return nil, "doh", cmp.Or(ctx.Err(), err)
	}
	res := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "udp", r.UDP)
	}}
	addrs, uerr := res.LookupNetIP(ctx, "ip4", name)
	var dnsErr *net.DNSError
	if errors.As(uerr, &dnsErr) && dnsErr.IsNotFound {
		return nil, "udp", nil
	}
	if uerr != nil {
		return nil, "udp", fmt.Errorf("DoH: %v; UDP: %v", err, uerr)
	}
	return addrs, "udp", nil
}

func (w Waiter) dohQuery(ctx context.Context, r Resolver, name string, t dnsmessage.Type) (ans dnsmessage.Message, err error) {
	msg, err := question(name, t, true)
	if err != nil {
		return ans, err
	}
	wire, err := msg.Pack()
	if err != nil {
		return ans, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.DoH+"?dns="+base64.RawURLEncoding.EncodeToString(wire), nil)
	if err != nil {
		return ans, err
	}
	req.Header.Set("Accept", "application/dns-message")
	resp, err := cmp.Or(w.HTTP, http.DefaultClient).Do(req)
	if err != nil {
		return ans, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return ans, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return ans, err
	}
	if err := ans.Unpack(body); err != nil {
		return ans, fmt.Errorf("unreadable DNS answer: %w", err)
	}
	if ans.RCode != dnsmessage.RCodeSuccess && ans.RCode != dnsmessage.RCodeNameError {
		return ans, fmt.Errorf("DNS %s", ans.RCode)
	}
	return ans, nil
}

func question(name string, t dnsmessage.Type, recursive bool) (dnsmessage.Message, error) {
	n, err := dnsmessage.NewName(strings.TrimSuffix(name, ".") + ".")
	if err != nil {
		return dnsmessage.Message{}, err
	}
	return dnsmessage.Message{Header: dnsmessage.Header{RecursionDesired: recursive}, Questions: []dnsmessage.Question{{Name: n, Type: t, Class: dnsmessage.ClassINET}}}, nil
}

func aRecords(m dnsmessage.Message) (out []netip.Addr) {
	for _, rr := range m.Answers {
		if a, ok := rr.Body.(*dnsmessage.AResource); ok {
			out = append(out, netip.AddrFrom4(a.A))
		}
	}
	return out
}

func (w Waiter) findZone(ctx context.Context, zone string) (z Zone, err error) {
	var hosts, errs []string
	var via Resolver
	for _, r := range w.Resolvers {
		ans, err := w.dohQuery(ctx, r, zone, dnsmessage.TypeNS)
		if err != nil {
			errs = append(errs, r.Name+": "+err.Error())
			continue
		}
		for _, rr := range ans.Answers {
			if ns, ok := rr.Body.(*dnsmessage.NSResource); ok {
				hosts = append(hosts, strings.TrimSuffix(strings.ToLower(ns.NS.String()), "."))
			}
		}
		if len(hosts) > 0 {
			via = r
			break
		}
		errs = append(errs, r.Name+": no NS records")
	}
	if len(hosts) == 0 {
		return z, errors.New(strings.Join(errs, "; "))
	}
	slices.Sort(hosts)
	for _, h := range hosts {
		addrs, _, err := w.lookup(ctx, via, h)
		if err != nil {
			return z, fmt.Errorf("%s: %w", h, err)
		}
		for _, a := range addrs {
			z.Servers = append(z.Servers, NameServer{Name: h, Addr: netip.AddrPortFrom(a, 53)})
		}
	}
	if len(z.Servers) == 0 {
		return z, fmt.Errorf("%s has no IPv4 address", strings.Join(hosts, ", "))
	}
	z.NegativeTTL = DefaultNegativeTTL
	if ans, err := askAuthoritative(ctx, z.Servers[0], zone, dnsmessage.TypeSOA); err == nil {
		for _, rr := range ans.Answers {
			if soa, ok := rr.Body.(*dnsmessage.SOAResource); ok {
				z.NegativeTTL = time.Duration(min(soa.MinTTL, rr.Header.TTL)) * time.Second
				break
			}
		}
	}
	return z, nil
}

func ask(ctx context.Context, ns NameServer, name string) ([]netip.Addr, error) {
	ans, err := askAuthoritative(ctx, ns, name, dnsmessage.TypeA)
	if err != nil {
		return nil, err
	}
	return aRecords(ans), nil
}

func askAuthoritative(ctx context.Context, ns NameServer, name string, t dnsmessage.Type) (dnsmessage.Message, error) {
	q, err := question(name, t, false)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	q.ID = uint16(rand.Uint32())
	wire, err := q.Pack()
	if err != nil {
		return dnsmessage.Message{}, err
	}
	ans, uerr := exchangeOver(ctx, "udp", ns.Addr, wire, q.ID)
	if uerr != nil || ans.Truncated {
		if ctx.Err() != nil {
			return ans, ctx.Err()
		}
		var terr error
		if ans, terr = exchangeOver(ctx, "tcp", ns.Addr, wire, q.ID); terr != nil {
			if uerr == nil {
				return ans, fmt.Errorf("TCP: %w", terr)
			}
			return ans, fmt.Errorf("UDP: %v; TCP: %w", uerr, terr)
		}
	}
	if !ans.Authoritative {
		return ans, ErrNotAuthoritative
	}
	if ans.RCode != dnsmessage.RCodeSuccess && ans.RCode != dnsmessage.RCodeNameError {
		return ans, fmt.Errorf("DNS %s", ans.RCode)
	}
	return ans, nil
}

func exchangeOver(ctx context.Context, network string, server netip.AddrPort, wire []byte, id uint16) (ans dnsmessage.Message, err error) {
	c, err := (&net.Dialer{Timeout: askTimeout}).DialContext(ctx, network, server.String())
	if err != nil {
		return ans, err
	}
	defer func() { _ = c.Close() }()
	defer context.AfterFunc(ctx, func() { _ = c.Close() })()
	_ = c.SetDeadline(time.Now().Add(askTimeout))
	if network == "tcp" {
		wire = append(binary.BigEndian.AppendUint16(make([]byte, 0, 2+len(wire)), uint16(len(wire))), wire...) //nolint:gosec // question << 64 KiB
	}
	if _, err := c.Write(wire); err != nil {
		return ans, err
	}
	for {
		var body []byte
		if network == "tcp" {
			var n [2]byte
			if _, err := io.ReadFull(c, n[:]); err != nil {
				return ans, err
			}
			body = make([]byte, binary.BigEndian.Uint16(n[:]))
			if _, err := io.ReadFull(c, body); err != nil {
				return ans, err
			}
		} else {
			buf := make([]byte, 4096)
			n, err := c.Read(buf)
			if err != nil {
				return ans, err
			}
			body = buf[:n]
		}
		if ans.Unpack(body) == nil && ans.ID == id && ans.Response {
			return ans, nil
		}
		if network == "tcp" {
			return ans, errors.New("unreadable DNS answer")
		}
	}
}
