package dns

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Resolver is a public resolver to ask.
type Resolver struct {
	Name string // "Cloudflare", "Google"
	DoH  string // "https://1.1.1.1/dns-query"
	UDP  string // "1.1.1.1:53": the fallback
}

// DefaultResolvers are the two Proxier waits for, queried over IP-addressed DoH.
var DefaultResolvers = []Resolver{
	{Name: "Cloudflare", DoH: "https://1.1.1.1/dns-query", UDP: "1.1.1.1:53"},
	{Name: "Google", DoH: "https://8.8.8.8/dns-query", UDP: "8.8.8.8:53"},
}

// Log is where the wait reports; the job's logger satisfies it.
type Log interface {
	Info(format string, args ...any)
	Warn(format string, args ...any)
}

type nopLog struct{}

func (nopLog) Info(string, ...any) {}
func (nopLog) Warn(string, ...any) {}

// Clock is the time a wait runs on; tests pass a fake one.
type Clock interface {
	Now() time.Time
	Sleep(ctx context.Context, d time.Duration) error
}

type realClock struct{}

func (realClock) Now() time.Time { return time.Now() }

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

// DefaultNegativeTTL stands in when a zone's SOA cannot be read (Cloudflare's 1800s).
const DefaultNegativeTTL = 30 * time.Minute

// Waiter waits until the zone's nameservers serve a name's IP, then until every
// public resolver answers it, extending past Timeout when a negative answer may
// still be cached.
type Waiter struct {
	Resolvers []Resolver
	Every     time.Duration
	Timeout   time.Duration
	AuthEvery time.Duration
	Settle    time.Duration
	Margin    time.Duration
	HTTP      *http.Client
	Clock     Clock

	// Test hooks:
	Lookup   func(ctx context.Context, r Resolver, name string) (addrs []netip.Addr, transport string, err error)
	FindZone func(ctx context.Context, zone string) (Zone, error)
	Ask      func(ctx context.Context, ns NameServer, name string) ([]netip.Addr, error)
}

// NewWaiter is the production waiter.
func NewWaiter() Waiter {
	return Waiter{Resolvers: DefaultResolvers, Every: 10 * time.Second, Timeout: 10 * time.Minute,
		AuthEvery: 2 * time.Second, Settle: 10 * time.Second, Margin: time.Minute,
		HTTP: &http.Client{Timeout: 8 * time.Second}}
}

func (w Waiter) defaults() Waiter {
	w.Every = cmp.Or(w.Every, 10*time.Second)
	w.Timeout = cmp.Or(w.Timeout, 10*time.Minute)
	w.AuthEvery = cmp.Or(w.AuthEvery, 2*time.Second)
	w.Settle = cmp.Or(w.Settle, 10*time.Second)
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

// Wait returns nil when every resolver answers name (in zone) with ip,
// ErrNotVisible once it gives up, or ctx.Err() when cancelled.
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
	extended := false

	last, lastVia, empty := map[string]string{}, map[string]string{}, map[string]bool{}
	for {
		ok := true
		for _, r := range w.Resolvers {
			addrs, transport, err := w.Lookup(ctx, r, name)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			var said string
			empty[r.Name] = false
			switch {
			case err != nil:
				said, ok = "failed: "+err.Error(), false
			case slices.Contains(addrs, want):
				said = "answered " + want.String()
			default:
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
			stale := w.staleNegative(last, empty, want)
			if extended || len(stale) == 0 || !now.Before(expired) {
				return w.notVisible(last, empty, negTTL)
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

func (w Waiter) staleNegative(last map[string]string, empty map[string]bool, want netip.Addr) []string {
	var names []string
	for _, r := range w.Resolvers {
		switch {
		case empty[r.Name]:
			names = append(names, r.Name)
		case last[r.Name] != "answered "+want.String():
			return nil
		}
	}
	return names
}

func (w Waiter) notVisible(last map[string]string, empty map[string]bool, negTTL time.Duration) error {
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
		ok := true
		said := map[string]string{}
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

func (w Waiter) lookup(ctx context.Context, r Resolver, name string) ([]netip.Addr, string, error) {
	ans, err := w.dohQuery(ctx, r, name, dnsmessage.TypeA)
	if err == nil {
		return aRecords(ans), "doh", nil
	}
	if ctx.Err() != nil || r.UDP == "" {
		if ctx.Err() != nil {
			return nil, "doh", ctx.Err()
		}
		return nil, "doh", err
	}
	addrs, uerr := udp(ctx, r, name)
	if uerr != nil {
		return nil, "udp", fmt.Errorf("DoH: %v; UDP: %v", err, uerr)
	}
	return addrs, "udp", nil
}

func (w Waiter) dohQuery(ctx context.Context, r Resolver, name string, t dnsmessage.Type) (dnsmessage.Message, error) {
	var ans dnsmessage.Message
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
	client := cmp.Or(w.HTTP, http.DefaultClient)
	resp, err := client.Do(req)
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
	return dnsmessage.Message{
		Header:    dnsmessage.Header{RecursionDesired: recursive},
		Questions: []dnsmessage.Question{{Name: n, Type: t, Class: dnsmessage.ClassINET}},
	}, nil
}

func aRecords(m dnsmessage.Message) []netip.Addr {
	var out []netip.Addr
	for _, rr := range m.Answers {
		if a, ok := rr.Body.(*dnsmessage.AResource); ok {
			out = append(out, netip.AddrFrom4(a.A))
		}
	}
	return out
}

func udp(ctx context.Context, r Resolver, name string) ([]netip.Addr, error) {
	res := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "udp", r.UDP)
	}}
	addrs, err := res.LookupNetIP(ctx, "ip4", name)
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr.IsNotFound {
		return nil, nil
	}
	return addrs, err
}
