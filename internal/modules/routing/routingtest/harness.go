// Package routingtest is the routing module's test harness on sitetest.
package routingtest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/routerostest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/sources/sourcestest"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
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
	Links   *FakeLinks
	Marks   *change.Recorder

	mu       sync.Mutex
	stopJobs func()
	fakes    map[int64]*routerostest.Router
	jumps    map[int64]*sshxtest.Server
}

type Option func(*options)
type options struct {
	log      io.Writer
	browser  discovery.Browser
	links    subscriptions.LinkIssuer
	linksSet bool
}
type RouterOption func(*routerOpts)
type routerOpts struct {
	jump bool
	who  access.Who
}

func WithBrowser(b discovery.Browser) Option { return func(o *options) { o.browser = b } }
func WithLinks(l subscriptions.LinkIssuer) Option {
	return func(o *options) { o.links, o.linksSet = l, true }
}
func LogTo(w io.Writer) Option          { return func(o *options) { o.log = w } }
func ViaJump() RouterOption             { return func(o *routerOpts) { o.jump = true } }
func OwnedBy(w access.Who) RouterOption { return func(o *routerOpts) { o.who = w } }

func Check(t testing.TB, ok bool, format string, args ...any) {
	if t.Helper(); !ok {
		t.Fatalf(format, args...)
	}
}
func Must[T any](v T, err error) func(testing.TB) T {
	return func(t testing.TB) T { t.Helper(); sitetest.Must(t, err); return v }
}
func Names(prefix string, from, to int) []string {
	out := make([]string, 0, to-from)
	for i := from; i < to; i++ {
		out = append(out, fmt.Sprintf("%s-%d.com", prefix, i))
	}
	return out
}
func Lines(prefix string, from, to int) string {
	return strings.Join(Names(prefix, from, to), "\n") + "\n"
}

func New(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	srv, marks, up := &Servers{}, &change.Recorder{}, sourcestest.New(t)
	var fakeLinks *FakeLinks
	linksPort := o.links
	if !o.linksSet {
		fakeLinks = &FakeLinks{}
		linksPort = fakeLinks
	} else if fl, ok := o.links.(*FakeLinks); ok {
		fakeLinks = fl
	}
	mod := routing.New(routing.Ports{Hostnames: srv, Catalog: srv, Dialer: srv, Links: linksPort})
	mod.Endpoints, mod.Marker = up.Endpoints(), marks
	if o.browser != nil {
		mod.Browser, mod.ChromiumPeer = o.browser, "127.0.0.1:9222"
	}
	site := sitetest.New(t, sitetest.Options{Modules: []module.Module{mod}, Log: o.log})
	site.SetNow(time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC))
	mod.Now, mod.Marker, site.App.Jobs.Now = site.Clock, tee{marks, mod.Marker}, site.Clock
	return &Harness{Site: site, Mod: mod, Login: site.SignIn(""), Up: up, Servers: srv, Links: fakeLinks, Marks: marks}
}

type tee struct{ a, b change.Marker }

func (t tee) Mark(ctx context.Context, tx *sqlx.Tx, c change.Change) error {
	if err := t.a.Mark(ctx, tx, c); err != nil {
		return err
	}
	return t.b.Mark(ctx, tx, c)
}

func (h *Harness) Check(ok bool, format string, args ...any) {
	h.T.Helper()
	Check(h.T, ok, format, args...)
}
func (h *Harness) Advance(d time.Duration) { h.Site.Advance(d); h.App.Jobs.Kick() }
func (h *Harness) Settle()                 { h.T.Helper(); h.App.Jobs.Kick(); h.Drain() }
func (h *Harness) Step(d time.Duration)    { h.T.Helper(); h.Advance(d); h.Settle() }
func (h *Harness) lock(fn func())          { h.mu.Lock(); defer h.mu.Unlock(); fn() }

func (h *Harness) StartJobs() {
	h.lock(func() {
		if h.stopJobs != nil {
			return
		}
		h.App.Jobs.Poll, h.App.Jobs.SchedulerPoll, h.App.Jobs.Grace = 10*time.Millisecond, time.Hour, 300*time.Millisecond
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() { defer close(done); _ = h.App.Jobs.Start(ctx) }()
		h.stopJobs = func() { cancel(); <-done }
		h.T.Cleanup(h.StopJobs)
	})
}

func (h *Harness) StopJobs() {
	var stop func()
	h.lock(func() { stop, h.stopJobs = h.stopJobs, nil })
	if stop != nil {
		stop()
	}
}

func (h *Harness) Job(id int64) (string, string) {
	h.T.Helper()
	j := Must(h.App.Jobs.Job(context.Background(), id))(h.T)
	return string(j.State), j.Error
}

// CancelDownload waits for the stalled request and checks that cancellation
// closes it before the HTTP timeout.
func (h *Harness) CancelDownload(id int64, path string) {
	h.T.Helper()
	h.WaitFor("request to "+path, func() bool { return h.Up.Waiting(path) })
	sitetest.Must(h.T, h.App.Jobs.Cancel(context.Background(), id, "admin"))
	dbtest.WaitFor(h.T, 2*time.Second, "client to disconnect from "+path, func() bool { return !h.Up.Waiting(path) })
	h.Drain()
	st, err := h.Job(id)
	h.Check(st == "cancelled", "job %d: %s %s", id, st, err)
}

func (h *Harness) JobsOf(typ string) []jobs.Job {
	h.T.Helper()
	list := Must(h.App.Jobs.List(context.Background(), jobs.Filter{Type: typ, Limit: 1000}))(h.T)
	slices.Reverse(list)
	return list
}

func (h *Harness) RefreshCatalog() {
	h.T.Helper()
	h.StartJobs()
	id := Must(h.Mod.Catalog.RefreshNow(context.Background(), "admin"))(h.T)
	h.Drain()
	st, e := h.Job(id)
	h.Check(st == "succeeded", "catalog job: %s %s", st, e)
}

func (h *Harness) RunSched(name string) int64 {
	h.T.Helper()
	h.StartJobs()
	id := h.RunSchedule(name)
	h.Settle()
	return id
}

func (h *Harness) SyncNow(id int64) int64 {
	h.T.Helper()
	h.StartJobs()
	job := Must(h.Mod.Routers.SyncNow(context.Background(), id, access.All, "admin"))(h.T)
	h.Settle()
	return job
}

func (h *Harness) Notifies(e events.Event) bool {
	h.T.Helper()
	typ, ok := h.App.Events.Lookup(e.Type)
	h.Check(ok, "no type %s", e.Type)
	return typ.Notify && (typ.NotifyIf == nil || typ.NotifyIf(e.Payload))
}

func (h *Harness) Upstream(sel string) int64 {
	h.T.Helper()
	return Must(h.Mod.Services.Add(context.Background(), sel, "admin"))(h.T)
}
func (h *Harness) Custom(tag string, names ...string) int64 { return h.CustomOf(Owner, tag, names...) }
func (h *Harness) CustomOf(w access.Who, tag string, names ...string) int64 {
	h.T.Helper()
	ctx, actor := context.Background(), events.MemberActor(w.Member)
	id := Must(h.Mod.Services.CreateCustom(ctx, services.Custom{Name: tag, Tag: tag, Owner: w.Member}, actor))(h.T)
	if len(names) > 0 {
		rows := store.Map(names, func(n string) services.DomainRow {
			return services.DomainRow{Domain: n, Exact: strings.HasPrefix(n, "full:")}
		})
		Must(h.Mod.Services.SaveCustom(ctx, id, w.Scope(access.Routing), services.Edit{Name: tag, Tag: tag, Rows: rows}, actor))(h.T)
	}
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
		id = Must(h.Mod.Lists.Create(ctx, w.Member, name, "", actor))(h.T)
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
	h.lock(func() {
		if h.fakes == nil {
			h.fakes, h.jumps = map[int64]*routerostest.Router{}, map[int64]*sshxtest.Server{}
		}
		h.fakes[id] = r
		if jump != nil {
			h.jumps[id] = jump
		}
	})
}

func (h *Harness) Router(name string, listID int64, opts ...RouterOption) (*routerostest.Router, int64) {
	h.T.Helper()
	o, r, jump := h.spawnFakes(opts...)
	ctx := context.Background()
	if listID == 0 {
		listID = Must(h.Mod.Lists.Default(ctx))(h.T).ID
	}
	c := Conn(r, jump)
	id := Must(h.Mod.Routers.Create(ctx, o.who, name, listID, c, 0, events.MemberActor(o.who.Member)))(h.T)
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
	reg := Must(h.Mod.Routers.Register(context.Background(), o.who, routers.Registration{Name: name, Conn: Conn(r, jump)}, "script"))(h.T)
	h.saveFake(reg.ID, r, nil)
	return r, jump, reg.ID
}

func (h *Harness) RouterFake(id int64) (r *routerostest.Router) {
	h.lock(func() { r = h.fakes[id] })
	return
}
func (h *Harness) JumpFake(id int64) (j *sshxtest.Server) { h.lock(func() { j = h.jumps[id] }); return }

func WithServers(t *testing.T) (*serverstest.Harness, *routing.Module) {
	t.Helper()
	var rt *routing.Module
	up := sourcestest.New(t)
	h := serverstest.NewHarness(t, serverstest.StubProxy(), serverstest.WithModules(func(m *servers.Module) []module.Module {
		subs := subscriptions.New(subscriptions.Ports{Catalog: m.EndpointCatalog(), Rotator: m.Rotator()})
		m.SetUsage(subs.Usage())
		rt = routing.New(routing.Ports{Hostnames: m.ServerHostnames(), Catalog: m.EndpointCatalog(), Dialer: m.ProxyDialer(), Links: subs.LinkIssuer()})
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

func (s *Servers) lock(fn func()) { s.mu.Lock(); defer s.mu.Unlock(); fn() }
func (s *Servers) Put(id int64, name string, hostnames ...string) {
	s.lock(func() {
		if s.list == nil {
			s.list = map[int64]fakeServer{}
		}
		s.list[id] = fakeServer{name: name, hostnames: hostnames, ip: netip.AddrFrom4([4]byte{203, 0, 113, byte(id)})}
	})
}
func (s *Servers) SetHealth(id int64, health string) {
	s.lock(func() { f := s.list[id]; f.health = health; s.list[id] = f })
}
func (s *Servers) Dialed() (out []int64) { s.lock(func() { out = slices.Clone(s.dialed) }); return }
func (s *Servers) Open() (n int)         { s.lock(func() { n = s.open }); return }
func (s *Servers) Remove(id int64)       { s.lock(func() { delete(s.list, id) }) }

func (s *Servers) Dial(_ context.Context, id int64) (fn servers.DialFunc, c io.Closer, err error) {
	s.lock(func() {
		if _, ok := s.list[id]; !ok {
			err = fmt.Errorf("routingtest: no server %d", id)
			return
		}
		s.dialed, s.open = append(s.dialed, id), s.open+1
		fn, c = (&net.Dialer{}).DialContext, closer{s}
	})
	return fn, c, err
}

type closer struct{ s *Servers }

func (c closer) Close() error { c.s.lock(func() { c.s.open-- }); return nil }

func (s *Servers) Servers(context.Context) (out []servers.ServerHostname, _ error) {
	s.lock(func() {
		for _, id := range slices.Sorted(maps.Keys(s.list)) {
			f := s.list[id]
			out = append(out, servers.ServerHostname{ServerID: id, Name: f.name, Hostnames: slices.Clone(f.hostnames), IP: f.ip.String()})
		}
	})
	return out, nil
}
func (s *Servers) Active(context.Context) (out []servers.ServerEndpoints, _ error) {
	s.lock(func() {
		for _, id := range slices.Sorted(maps.Keys(s.list)) {
			out = append(out, servers.ServerEndpoints{ServerID: id, Name: s.list[id].name, Health: cmp.Or(s.list[id].health, "healthy")})
		}
	})
	return out, nil
}
func (s *Servers) Server(_ context.Context, id int64) (ep servers.ServerEndpoints, ok bool, _ error) {
	s.lock(func() {
		f, exists := s.list[id]
		ep, ok = servers.ServerEndpoints{ServerID: id, Name: f.name, Health: cmp.Or(f.health, "healthy")}, exists
	})
	return ep, ok, nil
}

var (
	_ servers.ServerHostnames  = (*Servers)(nil)
	_ servers.EndpointCatalog  = (*Servers)(nil)
	_ servers.ProxyDialer      = (*Servers)(nil)
	_ subscriptions.LinkIssuer = (*FakeLinks)(nil)
)

// FakeLinks is an in-memory subscriptions.LinkIssuer for routing unit and page tests.
type FakeLinks struct {
	mu     sync.Mutex
	subs   []fakeSub
	links  []fakeLink
	issued int
	seq    int
}
type fakeSub struct {
	id, owner int64
	name      string
	servers   int
	formats   string
}
type fakeLink struct {
	owner int64
	link  subscriptions.IssuedLink
}

func (f *FakeLinks) nextURL(name string) string {
	f.seq++
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s#%d", name, f.seq)))
	return "http://proxier.test/s/" + hex.EncodeToString(sum[:16])
}

const defaultFakeFormats = "uri-plain,uri-base64,mihomo"

func (f *FakeLinks) AddSub(owner int64, name string, servers int) int64 {
	return f.AddSubWithFormats(owner, name, servers, defaultFakeFormats)
}
func (f *FakeLinks) AddSubWithFormats(owner int64, name string, servers int, formats string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	id := int64(len(f.subs) + 1)
	f.subs = append(f.subs, fakeSub{id: id, owner: owner, name: name, servers: servers, formats: formats})
	return id
}
func (f *FakeLinks) addLink(owner int64, name, sub, state, formats string) subscriptions.IssuedLink {
	l := subscriptions.IssuedLink{ID: int64(len(f.links) + 1), Name: name, Subscription: sub, State: state, URL: f.nextURL(name), Formats: formats}
	f.links = append(f.links, fakeLink{owner: owner, link: l})
	return l
}
func (f *FakeLinks) Add(owner int64, name, sub, state string) int64 {
	return f.AddWithFormats(owner, name, sub, state, defaultFakeFormats)
}
func (f *FakeLinks) AddWithFormats(owner int64, name, sub, state, formats string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.addLink(owner, name, sub, cmp.Or(state, "active"), formats).ID
}
func (f *FakeLinks) SetFormats(id int64, formats string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l fakeLink) bool { return l.link.ID == id }); i >= 0 {
		f.links[i].link.Formats = formats
	}
}
func (f *FakeLinks) Rename(id int64, name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l fakeLink) bool { return l.link.ID == id }); i >= 0 {
		f.links[i].link.Name = name
	}
}
func (f *FakeLinks) SetState(id int64, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l fakeLink) bool { return l.link.ID == id }); i >= 0 {
		f.links[i].link.State = state
	}
}
func (f *FakeLinks) Delete(id int64) { f.SetState(id, "deleted") }
func (f *FakeLinks) Regenerate(id int64) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l fakeLink) bool { return l.link.ID == id }); i >= 0 {
		f.links[i].link.URL = f.nextURL(f.links[i].link.Name)
		return f.links[i].link.URL
	}
	return ""
}
func (f *FakeLinks) Issued() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.issued
}
func (f *FakeLinks) Subscriptions(_ context.Context, scope access.Scope) (out []subscriptions.IssuerSubscription, _ error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range f.subs {
		if scope.Reads(s.owner) {
			out = append(out, subscriptions.IssuerSubscription{ID: s.id, Name: s.name, Servers: s.servers, Formats: s.formats})
		}
	}
	slices.SortFunc(out, func(a, b subscriptions.IssuerSubscription) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}
func (f *FakeLinks) Links(_ context.Context, scope access.Scope) (out []subscriptions.IssuedLink, _ error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, entry := range f.links {
		if entry.link.State != "deleted" && scope.Reads(entry.owner) {
			l := entry.link
			l.URL = ""
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b subscriptions.IssuedLink) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.ID, b.ID))
	})
	return out, nil
}
func (f *FakeLinks) Link(_ context.Context, id int64, scope access.Scope) (subscriptions.IssuedLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l fakeLink) bool { return l.link.ID == id }); i >= 0 && scope.Reads(f.links[i].owner) {
		l := f.links[i].link
		if l.State == "deleted" {
			l.URL = ""
		}
		return l, nil
	}
	return subscriptions.IssuedLink{}, subscriptions.ErrLinkNotFound
}
func (f *FakeLinks) Issue(_ context.Context, _ *sqlx.Tx, w access.Who, name string, subID int64, _ string) (subscriptions.IssuedLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name, fe, subName := strings.TrimSpace(name), subscriptions.FieldErrors{}, ""
	if n := utf8.RuneCountInString(name); n < 1 || n > 60 {
		fe["name"] = "links.err.name"
	} else if slices.ContainsFunc(f.links, func(l fakeLink) bool { return l.link.Name == name && l.link.State != "deleted" }) {
		fe["name"] = "links.err.name_taken"
	}
	subScope := w.Scope(access.Subscriptions).Writable()
	subFormats := defaultFakeFormats
	if i := slices.IndexFunc(f.subs, func(s fakeSub) bool { return s.id == subID && subScope.Reads(s.owner) }); i >= 0 {
		subName, subFormats = f.subs[i].name, f.subs[i].formats
	} else {
		fe["subscription"] = "links.err.subscription"
	}
	if len(fe) > 0 {
		return subscriptions.IssuedLink{}, fe
	}
	f.issued++
	return f.addLink(w.Member, name, subName, "active", subFormats), nil
}
