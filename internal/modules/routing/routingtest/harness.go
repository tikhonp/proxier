// Package routingtest is the routing module's test harness on sitetest.
package routingtest

import (
	"context"
	"fmt"
	"io"
	"maps"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/sources/sourcestest"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"golang.org/x/crypto/ssh"
)

var Owner = sitetest.Owner

type Harness struct {
	*sitetest.Site
	Mod     *routing.Module
	Login   *sitetest.Login
	Up      *sourcestest.Upstream
	Servers *Servers
	Marks   *change.Recorder

	mu       sync.Mutex
	stopJobs func()
	fakes    map[int64]*routerostest.Router
	jumps    map[int64]*sshxtest.Server
}

type Option func(*options)
type options struct {
	log     io.Writer
	browser discovery.Browser
}

func WithBrowser(b discovery.Browser) Option { return func(o *options) { o.browser = b } }
func LogTo(w io.Writer) Option               { return func(o *options) { o.log = w } }

type RouterOption func(*routerOpts)
type routerOpts struct {
	jump bool
	who  access.Who
}

func ViaJump() RouterOption             { return func(o *routerOpts) { o.jump = true } }
func OwnedBy(w access.Who) RouterOption { return func(o *routerOpts) { o.who = w } }

func New(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	srv, marks, up := &Servers{}, &change.Recorder{}, sourcestest.New(t)
	mod := routing.New(routing.Ports{Hostnames: srv, Catalog: srv, Dialer: srv})
	mod.Endpoints, mod.Marker = up.Endpoints(), marks
	if o.browser != nil {
		mod.Browser, mod.ChromiumPeer = o.browser, "127.0.0.1:9222"
	}
	site := sitetest.New(t, sitetest.Options{Modules: []module.Module{mod}, Log: o.log})
	site.SetNow(time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	mod.Now, mod.Marker, site.App.Jobs.Now = site.Clock, tee{marks, mod.Marker}, site.Clock
	return &Harness{Site: site, Mod: mod, Login: site.SignIn(""), Up: up, Servers: srv, Marks: marks}
}

type tee struct{ a, b change.Marker }

func (t tee) Mark(ctx context.Context, tx *sqlx.Tx, c change.Change) error {
	if err := t.a.Mark(ctx, tx, c); err != nil {
		return err
	}
	return t.b.Mark(ctx, tx, c)
}

func (h *Harness) Advance(d time.Duration) { h.Site.Advance(d); h.App.Jobs.Kick() }
func (h *Harness) Settle()                 { h.T.Helper(); h.App.Jobs.Kick(); h.Site.Drain() }

func (h *Harness) StartJobs() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.stopJobs != nil {
		return
	}
	h.App.Jobs.Poll, h.App.Jobs.SchedulerPoll, h.App.Jobs.Grace = 10*time.Millisecond, time.Hour, 300*time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); _ = h.App.Jobs.Start(ctx) }()
	h.stopJobs = func() { cancel(); <-done }
	h.T.Cleanup(h.StopJobs)
}

func (h *Harness) StopJobs() {
	h.mu.Lock()
	stop := h.stopJobs
	h.stopJobs = nil
	h.mu.Unlock()
	if stop != nil {
		stop()
	}
}

func (h *Harness) Job(id int64) (string, string) {
	h.T.Helper()
	j, err := h.App.Jobs.Job(context.Background(), id)
	sitetest.Must(h.T, err)
	return string(j.State), j.Error
}

func (h *Harness) JobsOf(typ string) []jobs.Job {
	h.T.Helper()
	list, err := h.App.Jobs.List(context.Background(), jobs.Filter{Type: typ, Limit: 1000})
	sitetest.Must(h.T, err)
	slices.Reverse(list)
	return list
}

func (h *Harness) Upstream(sel string) int64 {
	h.T.Helper()
	id, err := h.Mod.Services.Add(context.Background(), sel, "admin")
	sitetest.Must(h.T, err)
	return id
}

func (h *Harness) Custom(tag string, names ...string) int64 { return h.CustomOf(Owner, tag, names...) }
func (h *Harness) CustomOf(w access.Who, tag string, names ...string) int64 {
	h.T.Helper()
	ctx, actor := context.Background(), events.MemberActor(w.Member)
	id, err := h.Mod.Services.CreateCustom(ctx, services.Custom{Name: tag, Tag: tag, Owner: w.Member}, actor)
	sitetest.Must(h.T, err)
	if len(names) == 0 {
		return id
	}
	rows := make([]services.DomainRow, len(names))
	for i, n := range names {
		rows[i] = services.DomainRow{Domain: n, Exact: strings.HasPrefix(n, "full:")}
	}
	_, err = h.Mod.Services.SaveCustom(ctx, id, w.Scope(access.Routing), services.Edit{Name: tag, Tag: tag, Rows: rows}, actor)
	sitetest.Must(h.T, err)
	return id
}

func (h *Harness) List(name string, serviceIDs ...int64) int64 {
	return h.ListOf(Owner, name, serviceIDs...)
}
func (h *Harness) ListOf(w access.Who, name string, serviceIDs ...int64) int64 {
	h.T.Helper()
	ctx, actor := context.Background(), events.MemberActor(w.Member)
	var id int64
	sitetest.Must(h.T, h.App.DB.R.Get(&id, `SELECT coalesce(max(id), 0) FROM routing_lists WHERE name = ?`, name))
	if id == 0 {
		var err error
		id, err = h.Mod.Lists.Create(ctx, w.Member, name, "", actor)
		sitetest.Must(h.T, err)
	}
	for _, sid := range serviceIDs {
		sitetest.Must(h.T, h.Mod.Lists.Add(ctx, id, w.Scope(access.Routing), []int64{sid}, actor))
	}
	return id
}

func (h *Harness) Key() ssh.PublicKey {
	h.T.Helper()
	line, _, err := h.App.SSH.PublicKey(context.Background())
	sitetest.Must(h.T, err)
	k, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	sitetest.Must(h.T, err)
	return k
}

func splitAddr(addr string) (string, int) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr, 22
	}
	n, _ := strconv.Atoi(port)
	return host, n
}

func Conn(r *routerostest.Router, jump *sshxtest.Server) routers.Connection {
	host, port := splitAddr(r.Addr)
	c := routers.Connection{Host: host, Port: port, User: routers.DefaultUser}
	if jump != nil {
		c.JumpHost, c.JumpPort = splitAddr(jump.Addr)
		c.JumpUser = "pi"
	}
	return c.Normalize()
}

func (h *Harness) spawnFakes(opts ...RouterOption) (routerOpts, *routerostest.Router, *sshxtest.Server) {
	o := routerOpts{who: Owner}
	for _, opt := range opts {
		opt(&o)
	}
	key := h.Key()
	r := routerostest.New(h.T, key)
	var jump *sshxtest.Server
	if o.jump {
		jump = routerostest.Jump(h.T, key)
	}
	return o, r, jump
}

func (h *Harness) saveFake(id int64, r *routerostest.Router, jump *sshxtest.Server) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.fakes == nil {
		h.fakes, h.jumps = map[int64]*routerostest.Router{}, map[int64]*sshxtest.Server{}
	}
	h.fakes[id] = r
	if jump != nil {
		h.jumps[id] = jump
	}
}

func (h *Harness) Router(name string, listID int64, opts ...RouterOption) (*routerostest.Router, int64) {
	h.T.Helper()
	o, r, jump := h.spawnFakes(opts...)
	ctx := context.Background()
	if listID == 0 {
		l, err := h.Mod.Lists.Default(ctx)
		sitetest.Must(h.T, err)
		listID = l.ID
	}
	c := Conn(r, jump)
	id, err := h.Mod.Routers.Create(ctx, o.who, name, listID, c, 0, events.MemberActor(o.who.Member))
	sitetest.Must(h.T, err)
	sitetest.Must(h.T, h.App.SSH.Pin(ctx, c.Address(), routers.RouterSubject(id), r.Server.HostKey(), "admin"))
	if jump != nil {
		sitetest.Must(h.T, h.App.SSH.Pin(ctx, c.JumpAddress(), routers.JumpSubject(c.JumpAddress()), jump.HostKey(), "admin"))
	}
	now := db.At(h.Clock())
	h.Exec(`UPDATE routing_routers SET connected_at = ?, last_seen_at = ?, version = '7.24.5 (stable)', board = 'RB5009UG+S+' WHERE id = ?`, now, now, id)
	h.saveFake(id, r, jump)
	return r, id
}

func (h *Harness) Registered(name string, opts ...RouterOption) (*routerostest.Router, *sshxtest.Server, int64) {
	h.T.Helper()
	o, r, jump := h.spawnFakes(opts...)
	reg, err := h.Mod.Routers.Register(context.Background(), o.who, routers.Registration{Name: name, Conn: Conn(r, jump)}, "script")
	sitetest.Must(h.T, err)
	h.saveFake(reg.ID, r, nil)
	return r, jump, reg.ID
}

func (h *Harness) RouterFake(id int64) *routerostest.Router {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fakes[id]
}
func (h *Harness) JumpFake(id int64) *sshxtest.Server {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.jumps[id]
}

// ---- Real servers harness & in-memory Servers stub --------------------------

func WithServers(t *testing.T) (*serverstest.Harness, *routing.Module) {
	t.Helper()
	var rt *routing.Module
	up := sourcestest.New(t)
	h := serverstest.NewHarness(t, serverstest.StubProxy(), serverstest.WithModules(func(m *servers.Module) []module.Module {
		subs := subscriptions.New(subscriptions.Ports{Catalog: m.EndpointCatalog(), Rotator: m.Rotator()})
		m.SetUsage(subs.Usage())
		rt = routing.New(routing.Ports{Hostnames: m.ServerHostnames(), Catalog: m.EndpointCatalog(), Dialer: m.ProxyDialer()})
		rt.Endpoints = up.Endpoints()
		m.SetRouting(rt.Guard())
		return []module.Module{subs, rt}
	}))
	return h, rt
}

type Servers struct {
	mu     sync.Mutex
	list   map[int64]fakeServer
	dialed []int64
	open   int
}
type fakeServer struct {
	name, health string
	hostnames    []string
	ip           netip.Addr
}

func (f fakeServer) healthWord() string {
	if f.health == "" {
		return "healthy"
	}
	return f.health
}

func (s *Servers) Put(id int64, name string, hostnames ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.list == nil {
		s.list = map[int64]fakeServer{}
	}
	s.list[id] = fakeServer{name: name, hostnames: hostnames, ip: netip.AddrFrom4([4]byte{203, 0, 113, byte(id)})}
}
func (s *Servers) SetHealth(id int64, health string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.list[id]
	f.health = health
	s.list[id] = f
}
func (s *Servers) Dialed() []int64 { s.mu.Lock(); defer s.mu.Unlock(); return slices.Clone(s.dialed) }
func (s *Servers) Open() int       { s.mu.Lock(); defer s.mu.Unlock(); return s.open }
func (s *Servers) Remove(id int64) { s.mu.Lock(); defer s.mu.Unlock(); delete(s.list, id) }

func (s *Servers) Dial(_ context.Context, id int64) (servers.DialFunc, io.Closer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.list[id]; !ok {
		return nil, nil, fmt.Errorf("routingtest: no server %d", id)
	}
	s.dialed = append(s.dialed, id)
	s.open++
	var d net.Dialer
	return d.DialContext, closer{s}, nil
}

type closer struct{ s *Servers }

func (c closer) Close() error { c.s.mu.Lock(); c.s.open--; c.s.mu.Unlock(); return nil }

func (s *Servers) Servers(context.Context) ([]servers.ServerHostname, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []servers.ServerHostname
	for _, id := range slices.Sorted(maps.Keys(s.list)) {
		f := s.list[id]
		out = append(out, servers.ServerHostname{ServerID: id, Name: f.name, Hostnames: slices.Clone(f.hostnames), IP: f.ip.String()})
	}
	return out, nil
}
func (s *Servers) Active(context.Context) ([]servers.ServerEndpoints, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []servers.ServerEndpoints
	for _, id := range slices.Sorted(maps.Keys(s.list)) {
		out = append(out, servers.ServerEndpoints{ServerID: id, Name: s.list[id].name, Health: s.list[id].healthWord()})
	}
	return out, nil
}
func (s *Servers) Server(_ context.Context, id int64) (servers.ServerEndpoints, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.list[id]
	return servers.ServerEndpoints{ServerID: id, Name: f.name, Health: f.healthWord()}, ok, nil
}

var (
	_ servers.ServerHostnames = (*Servers)(nil)
	_ servers.EndpointCatalog = (*Servers)(nil)
	_ servers.ProxyDialer     = (*Servers)(nil)
)
