package serverstest

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/checkhost/checkhosttest"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy/proxytest"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const (
	CFToken         = "cf-test-token"
	HostnamePattern = "{country}-{number}.hosts.proxier.test"
)

type Harness struct {
	T          *testing.T
	Site       *sitetest.Site
	App        *platform.App
	Mod        *servers.Module
	Login      *sitetest.Login
	VPS        *VPS
	CF         *cloudflaretest.Fake
	Proxy      *proxytest.Server
	CH         *checkhosttest.Fake
	Country    string
	TemplateID int64

	mu                                 sync.Mutex
	dnsVisible, nsDown, stubbed, stall bool
	accepts                            func(endpoint.Endpoint) bool
	refused, blocked                   map[string]bool
	routes                             map[string]string
	byHand                             map[string][]netip.Addr
	extra                              func(m *servers.Module) []module.Module
}

type Option func(*Harness)

func StubProxy() Option { return func(h *Harness) { h.stubbed = true } }
func WithModules(f func(*servers.Module) []module.Module) Option {
	return func(h *Harness) { h.extra = f }
}

func NewHarness(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	mod := servers.New()
	h := &Harness{
		T: t, Mod: mod, dnsVisible: true,
		refused: map[string]bool{}, blocked: map[string]bool{},
		routes: map[string]string{}, byHand: map[string][]netip.Addr{},
	}
	for _, o := range opts {
		o(h)
	}
	mods := []module.Module{mod}
	if h.extra != nil {
		mods = append(mods, h.extra(mod)...)
	}
	site := sitetest.New(t, sitetest.Options{Modules: mods})
	h.Site, h.App = site, site.App
	ctx := context.Background()

	h.CF = cloudflaretest.New(t, CFToken, "proxier.test")
	mod.CloudflareClient = h.CF.ClientFor
	if err := h.App.Settings.Set(ctx, "admin", "cloudflare", map[string]string{"cloudflare.api_token": CFToken, "cloudflare.zones": "proxier.test"}); err != nil {
		t.Fatal(err)
	}
	ref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(ref.Close)
	if err := h.App.Settings.Set(ctx, "admin", "servers", map[string]string{
		"servers.hostname_pattern": HostnamePattern, "servers.ip_country_url": "",
		"servers.reference_domestic": ref.URL + "/dom", "servers.reference_foreign": ref.URL + "/for",
	}); err != nil {
		t.Fatal(err)
	}

	mod.Waiter = dns.Waiter{
		Resolvers: dns.DefaultResolvers, Every: time.Millisecond, Timeout: 3 * time.Second,
		AuthEvery: time.Millisecond, Settle: time.Millisecond,
		Lookup: func(_ context.Context, _ dns.Resolver, name string) ([]netip.Addr, string, error) {
			h.mu.Lock()
			vis := h.dnsVisible
			h.mu.Unlock()
			if !vis {
				return nil, "doh", nil
			}
			return h.resolve(name), "doh", nil
		},
		FindZone: func(context.Context, string) (dns.Zone, error) {
			return dns.Zone{Servers: []dns.NameServer{{Name: "ns.fake", Addr: netip.MustParseAddrPort("127.0.0.1:53")}}}, nil
		},
		Ask: func(_ context.Context, _ dns.NameServer, name string) ([]netip.Addr, error) {
			h.mu.Lock()
			down := h.nsDown
			h.mu.Unlock()
			if down {
				return nil, errors.New("i/o timeout")
			}
			return h.resolve(name), nil
		},
	}

	h.VPS = NewVPS(t)
	h.CH = checkhosttest.New(t)
	mod.Health.CheckHost = h.CH.Client

	p := mod.Provision
	p.SmokeGap = 5 * time.Millisecond
	p.RemoteEnv = func(log *jobs.Logger) remote.Env { return remote.Env{Log: log, Poll: time.Millisecond} }
	if h.stubbed {
		p.ProxyTest = func(_ context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result {
			h.mu.Lock()
			defer h.mu.Unlock()
			if h.stall || h.blocked[h.targetIP(e, o)] {
				return proxy.Result{Class: proxy.Stalled, Error: "no data for 5s after 16 KB received"}
			}
			if h.accepts != nil && !h.accepts(e) {
				return proxy.Result{Class: proxy.HTTPError, Error: "EOF"}
			}
			return proxy.Result{OK: true, FirstByteMS: 1, ThroughputKbps: 1000}
		}
	} else {
		h.Proxy = proxytest.New(t)
		p.ProxyOptions = func(_ context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options {
			h.Proxy.Rotate(e.Credential, e.Params["path"])
			o.URL, o.PinCert = h.Proxy.ObjectURL(), h.Proxy.CertSHA256
			o.Resolve = map[string]string{net.JoinHostPort(e.Host, strconv.Itoa(e.Port)): net.JoinHostPort("127.0.0.1", strconv.Itoa(h.Proxy.Port))}
			o.Stall, o.Timeout = 400*time.Millisecond, 4*time.Second
			return o
		}
		p.ProxyTest = func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result {
			h.mu.Lock()
			ok := h.accepts == nil || h.accepts(e)
			h.mu.Unlock()
			if !ok {
				return proxy.Result{Class: proxy.HTTPError, Error: "EOF"}
			}
			return proxy.Test(ctx, e, o)
		}
	}
	mod.Deploy.RebootPoll, mod.Deploy.RebootTimeout, mod.Deploy.CheckGap = time.Millisecond, 3*time.Second, time.Millisecond
	mod.Retire.ConnectTimeout, mod.Retire.WaitPoll = time.Second, 5*time.Millisecond
	mod.Health.ChangeDelay = time.Millisecond

	h.App.SSH.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		h.mu.Lock()
		refused, route := h.refused[host], h.routes[host]
		h.mu.Unlock()
		if refused {
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}
		if route == "" {
			route = net.JoinHostPort("127.0.0.1", port)
		}
		return (&net.Dialer{}).DialContext(ctx, network, route)
	}
	h.StartJobs()
	h.App.Dispatcher.Poll = func() time.Duration { return 25 * time.Millisecond }
	h.Site.StartDispatcher()

	h.Login, h.Country = site.SignIn(""), "NL"
	tpls, err := mod.Templates.List(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, tp := range tpls {
		if tp.Slug == seed.Slug {
			h.TemplateID = tp.ID
		}
	}
	if h.TemplateID == 0 {
		t.Fatal("the seed template is missing")
	}
	return h
}

// NewActive creates a stubbed harness and provisions one active server.
func NewActive(t *testing.T, opts ...Option) (*Harness, int64) {
	t.Helper()
	h := NewHarness(t, append([]Option{StubProxy()}, opts...)...)
	id := h.Provisioned()
	if s := h.Server(id); s.State != "active" {
		t.Fatalf("server %s not active: %s %s: %s", s.Name, s.State, s.FailedStep, s.FailedError)
	}
	return h, id
}

func (h *Harness) StartJobs()                            { h.Site.StartJobs() }
func (h *Harness) StopJobs()                             { h.Site.StopJobs() }
func (h *Harness) StopDispatcher()                       { h.Site.StopDispatcher() }
func (h *Harness) Drain()                                { h.Site.Drain() }
func (h *Harness) Log(id int64) string                   { return h.Site.JobLog(id) }
func (h *Harness) WaitFor(what string, cond func() bool) { h.Site.WaitFor(what, cond) }
func (h *Harness) Count(query string, args ...any) int   { return h.Site.Count(query, args...) }
func (h *Harness) ProxyAccepts(f func(endpoint.Endpoint) bool) {
	h.mu.Lock()
	h.accepts = f
	h.mu.Unlock()
}
func (h *Harness) StallSmoke(stalls bool)    { h.mu.Lock(); h.stall = stalls; h.mu.Unlock() }
func (h *Harness) NameserversDown(down bool) { h.mu.Lock(); h.nsDown = down; h.mu.Unlock() }
func (h *Harness) HideDNS(hidden bool)       { h.mu.Lock(); h.dnsVisible = !hidden; h.mu.Unlock() }
func (h *Harness) Unreachable(ip string, refused bool) {
	h.mu.Lock()
	h.refused[ip] = refused
	h.mu.Unlock()
}
func (h *Harness) BlockIP(ip string, blocked bool) {
	h.mu.Lock()
	h.blocked[ip] = blocked
	h.mu.Unlock()
}
func (h *Harness) RouteSSH(ip, addr string) { h.mu.Lock(); h.routes[ip] = addr; h.mu.Unlock() }

func (h *Harness) Events(typ string) []events.Event {
	h.T.Helper()
	l := h.Site.Events(typ)
	slices.Reverse(l)
	return l
}

func (h *Harness) SetRecord(name string, ips ...string) {
	a := make([]netip.Addr, len(ips))
	for i, ip := range ips {
		a[i] = netip.MustParseAddr(ip)
	}
	h.mu.Lock()
	h.byHand[name] = a
	h.mu.Unlock()
}

func (h *Harness) resolve(name string) []netip.Addr {
	h.mu.Lock()
	a, ok := h.byHand[name]
	h.mu.Unlock()
	if ok {
		return a
	}
	var out []netip.Addr
	for _, r := range h.CF.Records("proxier.test") {
		if r.Name == name {
			if ip, err := netip.ParseAddr(r.Content); err == nil {
				out = append(out, ip)
			}
		}
	}
	return out
}

func (h *Harness) targetIP(e endpoint.Endpoint, o proxy.Options) string {
	if to, ok := o.Resolve[net.JoinHostPort(e.Host, strconv.Itoa(e.Port))]; ok {
		host, _, _ := net.SplitHostPort(to)
		return host
	}
	for _, r := range h.CF.Records("proxier.test") {
		if r.Name == e.Host {
			return r.Content
		}
	}
	return e.Host
}

func (h *Harness) JobSecrets(jobID int64) map[string]string {
	h.T.Helper()
	var blob []byte
	if err := h.App.DB.R.Get(&blob, `SELECT secrets FROM jobs WHERE id = ?`, jobID); err != nil {
		h.T.Fatal(err)
	}
	out := map[string]string{}
	if len(blob) == 0 {
		return out
	}
	b, err := h.App.Vault.Open(blob, "job:"+strconv.FormatInt(jobID, 10)+":payload")
	if err != nil {
		h.T.Fatal(err)
	}
	if err := json.Unmarshal(b, &out); err != nil {
		h.T.Fatal(err)
	}
	return out
}

func (h *Harness) PublishVersion(change func(files map[string][]byte), makeDefault bool) int {
	h.T.Helper()
	ctx := context.Background()
	d, err := h.Mod.Templates.EditDraft(ctx, h.TemplateID, "admin")
	if err != nil {
		h.T.Fatal(err)
	}
	files := maps.Clone(d.Files)
	change(files)
	rev, err := h.Mod.Templates.SaveDraft(ctx, h.TemplateID, d.Revision, files, "member", "admin")
	if err != nil {
		h.T.Fatal(err)
	}
	v, err := h.Mod.Templates.Publish(ctx, h.TemplateID, rev, "test", true, "admin")
	if err != nil {
		h.T.Fatal(err)
	}
	if makeDefault {
		if err := h.Mod.Templates.MakeDefault(ctx, h.TemplateID, v, "admin"); err != nil {
			h.T.Fatal(err)
		}
	}
	return v
}

// ReplaceFile returns a PublishVersion mutator replacing the first occurrence of from with to in path.
func ReplaceFile(path, from, to string) func(map[string][]byte) {
	return func(files map[string][]byte) {
		if !strings.Contains(string(files[path]), from) {
			panic("template has no " + from + " in " + path)
		}
		files[path] = []byte(strings.Replace(string(files[path]), from, to, 1))
	}
}

func (h *Harness) Form() provision.Form {
	_, port, _ := net.SplitHostPort(h.VPS.Addr)
	n, _ := strconv.Atoi(port)
	return provision.Form{
		IP: "127.0.0.1", SSHPort: n, RootPassword: DefaultRootPassword,
		Country: h.Country, TemplateID: h.TemplateID, Params: map[string]string{},
	}
}

func (h *Harness) Create(f provision.Form) int64 {
	h.T.Helper()
	id, err := h.Mod.Provision.Create(context.Background(), f, "admin")
	if err != nil {
		h.T.Fatalf("create: %v", err)
	}
	return id
}

func (h *Harness) Server(id int64) store.Server {
	h.T.Helper()
	s, err := store.GetServer(context.Background(), h.App.DB.R, id)
	if err != nil {
		h.T.Fatal(err)
	}
	return s
}

func (h *Harness) Job(serverID int64) jobs.Job {
	h.T.Helper()
	j, err := h.App.Jobs.Job(context.Background(), h.Server(serverID).ProvisionJobID.Int64)
	if err != nil {
		h.T.Fatal(err)
	}
	return j
}

func (h *Harness) MustJobState(id int64, want jobs.State) jobs.Job {
	h.T.Helper()
	j, err := h.App.Jobs.Job(context.Background(), id)
	if err != nil {
		h.T.Fatal(err)
	}
	if j.State != want {
		h.T.Fatalf("job #%d (%s): state %s (step %s: %s), want %s\n%s", id, j.Type, j.State, j.ErrorStep, j.Error, want, h.Log(id))
	}
	return j
}

func (h *Harness) Generated(serverID int64) (values, pending map[string]string) {
	h.T.Helper()
	rows, err := store.GeneratedValues(context.Background(), h.App.DB.R, serverID)
	if err != nil {
		h.T.Fatal(err)
	}
	if values, err = sealed.OpenGenerated(h.App.Vault, serverID, rows); err != nil {
		h.T.Fatal(err)
	}
	if pending, err = sealed.OpenPending(h.App.Vault, serverID, rows); err != nil {
		h.T.Fatal(err)
	}
	return values, pending
}

func (h *Harness) PinnedCount(serverID int64) int {
	h.T.Helper()
	hosts, err := h.App.SSH.KnownHosts(context.Background())
	if err != nil {
		h.T.Fatal(err)
	}
	sub, n := store.ServerSubject(serverID).String(), 0
	for _, k := range hosts {
		if k.Subject == sub {
			n++
		}
	}
	return n
}

func (h *Harness) Provisioned() int64 {
	h.T.Helper()
	id := h.Create(h.Form())
	h.Drain()
	return id
}

func (h *Harness) LastJob(typ string) int64 {
	h.T.Helper()
	var id int64
	if err := h.App.DB.R.Get(&id, `SELECT COALESCE(MAX(id), 0) FROM jobs WHERE type = ?`, typ); err != nil {
		h.T.Fatal(err)
	}
	return id
}

func (h *Harness) AddServer(ip string) int64 {
	h.T.Helper()
	h.VPS.Unharden()
	f := h.Form()
	f.IP = ip
	id := h.Create(f)
	h.Drain()
	if s := h.Server(id); s.State != "active" {
		h.T.Fatalf("server %s on %s: %s %s: %s", s.Name, ip, s.State, s.FailedStep, s.FailedError)
	}
	return id
}
