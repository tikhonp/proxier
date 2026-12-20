// Package rscriptstest is the router scripts module's test harness.
package rscriptstest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routerscripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/sources/sourcestest"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const FakeKeyCommands = `/user ssh-keys add user=proxier key="ssh-ed25519 AAAAfake proxier"`

var (
	Owner      = sitetest.Owner
	defaultNow = time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	fakeSubs   = []subscriptions.IssuerSubscription{{ID: 1, Name: "Family", Servers: 3}, {ID: 2, Name: "Me", Servers: 4}}
	fakeLists  = []routing.RegistrarList{{ID: 1, Name: "Main", Default: true}, {ID: 2, Name: "Kids"}}
)

type StubChannel struct{}

func (StubChannel) Name() string                                       { return "stub" }
func (StubChannel) Configured(context.Context) (bool, error)           { return true, nil }
func (StubChannel) Address(auth.Member) string                         { return "addr" }
func (StubChannel) Send(context.Context, string, notify.Message) error { return nil }

func Must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T { t.Helper(); sitetest.Must(t, err); return v }
}
func Check(t *testing.T, ok bool, msg string, a ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(msg, a...)
	}
}
func fakeURL(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "https://proxier.test/s/" + hex.EncodeToString(sum[:8])
}

type (
	Harness struct {
		T       *testing.T
		Site    *sitetest.Site
		App     *platform.App
		Mod     *routerscripts.Module
		Login   *sitetest.Login
		Now     time.Time
		mu      sync.Mutex
		links   *FakeLinks
		routers *FakeRouters
	}
	Option  func(*options)
	options struct {
		noPorts bool
		log     io.Writer
	}
	Modules struct {
		*Harness
		Subs    *subscriptions.Module
		Routing *routing.Module
		Catalog *substest.Catalog
		Up      *sourcestest.Upstream
	}
	FakeLinks struct {
		mu    sync.Mutex
		links []subscriptions.IssuedLink
	}
	FakeRouters struct {
		mu      sync.Mutex
		routers []routing.RegisteredRouter
		Jumps   []routing.JumpHost
		Now     func() time.Time
	}
)

func LogTo(w io.Writer) Option { return func(o *options) { o.log = w } }
func NoPorts() Option          { return func(o *options) { o.noPorts = true } }
func New(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	h, ports := &Harness{T: t, Now: defaultNow}, routerscripts.Ports{}
	if !o.noPorts {
		h.links, h.routers = &FakeLinks{}, &FakeRouters{Now: h.clock}
		ports = routerscripts.Ports{Links: h.links, Routers: h.routers}
	}
	mod := routerscripts.New(ports)
	site := sitetest.New(t, sitetest.Options{Modules: []module.Module{mod}, Log: o.log})
	h.Site, h.App, h.Mod, mod.Now, h.Login = site, site.App, mod, h.clock, site.SignIn("")
	return h
}
func (h *Harness) clock() time.Time               { h.mu.Lock(); defer h.mu.Unlock(); return h.Now }
func (h *Harness) Links() *FakeLinks              { return h.links }
func (h *Harness) Routers() *FakeRouters          { return h.routers }
func (h *Harness) Advance(d time.Duration)        { h.mu.Lock(); h.Now = h.Now.Add(d); h.mu.Unlock() }
func (h *Harness) Events(t string) []events.Event { return h.Site.Events(t) }
func (h *Harness) Exec(q string, a ...any)        { h.Site.Exec(q, a...) }
func (h *Harness) Count(q string, a ...any) int   { return h.Site.Count(q, a...) }
func (h *Harness) Script(name string, body []byte) int64 {
	h.T.Helper()
	ctx, a := context.Background(), events.MemberActor(1)
	id := Must(h.Mod.Scripts.Create(ctx, scripts.New{Name: name, Body: string(body)}, a))(h.T)
	Must(h.Mod.Scripts.Publish(ctx, id, 1, "", true, a))(h.T)
	return id
}
func (h *Harness) Publish(id int64, body []byte) int {
	h.T.Helper()
	ctx, a := context.Background(), events.MemberActor(1)
	d := Must(h.Mod.Scripts.EditDraft(ctx, id, a))(h.T)
	return Must(h.Mod.Scripts.Publish(ctx, id, Must(h.Mod.Scripts.SaveDraft(ctx, id, d.Revision, string(body), a))(h.T), "", true, a))(h.T)
}
func (h *Harness) Generate(scriptID int64, routerName string, edit func(*generations.Form)) int64 {
	h.T.Helper()
	f := Must(h.Mod.Generations.Form(context.Background(), Owner, scriptID, 0, 0))(h.T).Form
	f.RouterName = routerName
	if edit != nil {
		edit(&f)
	}
	return Must(h.Mod.Generations.Generate(context.Background(), Owner, scriptID, f, events.MemberActor(1)))(h.T)
}
func WithModules(t *testing.T) *Modules {
	t.Helper()
	h, cat, srv, up := &Harness{T: t, Now: defaultNow}, substest.NewCatalog(), &routingtest.Servers{}, sourcestest.New(t)
	cat.Put(substest.Server(1, "nl-1", "🇳🇱", "Netherlands", 1))
	cat.Put(substest.Server(2, "de-1", "🇩🇪", "Germany", 1))
	subs, rt := subscriptions.New(subscriptions.Ports{Catalog: cat}), routing.New(routing.Ports{Hostnames: srv, Catalog: srv, Dialer: srv})
	rt.Endpoints = up.Endpoints()
	mod := routerscripts.New(routerscripts.Ports{Links: subs.LinkIssuer(), Routers: rt.RouterRegistrar()})
	site := sitetest.New(t, sitetest.Options{Modules: []module.Module{subs, rt, mod}})
	h.Site, h.App, h.Mod, h.Login = site, site.App, mod, site.SignIn("")
	subs.Now, rt.Now, mod.Now, h.App.Jobs.Now = h.clock, h.clock, h.clock, h.clock
	return &Modules{Harness: h, Subs: subs, Routing: rt, Catalog: cat, Up: up}
}
func (m *Modules) Subscription(name string) int64 { return m.SubscriptionOf(1, name) }
func (m *Modules) StartJobs()                     { m.Site.StartJobs() }
func (m *Modules) Drain()                         { m.App.Jobs.Kick(); m.Site.Drain() }
func (m *Modules) RunSchedule(name string) int64  { return m.Site.RunSchedule(name) }
func (m *Modules) SubscriptionOf(member int64, name string) int64 {
	m.T.Helper()
	id := Must(m.Subs.Subs.Create(context.Background(), member, name, "", "", "admin"))(m.T)
	sitetest.Must(m.T, m.Subs.Subs.AddServers(context.Background(), id, access.All, []int64{1}, "admin"))
	return id
}
func (m *Modules) Link(name string, sub int64) int64 {
	m.T.Helper()
	return Must(m.Subs.Links.Create(context.Background(), substest.Owner, links.New{Name: name, SubscriptionID: sub, Lang: "en"}, "admin"))(m.T)
}

func (*FakeLinks) Subscriptions(context.Context, access.Scope) ([]subscriptions.IssuerSubscription, error) {
	return slices.Clone(fakeSubs), nil
}
func (f *FakeLinks) add(name, sub, state string) subscriptions.IssuedLink {
	l := subscriptions.IssuedLink{ID: int64(len(f.links) + 1), Name: name, Subscription: sub, State: state, URL: fakeURL(name)}
	f.links = append(f.links, l)
	return l
}
func (f *FakeLinks) Add(name, sub, state string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.add(name, sub, state).ID
}
func (f *FakeLinks) Delete(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l subscriptions.IssuedLink) bool { return l.ID == id }); i >= 0 {
		f.links[i].State = "deleted"
	}
}
func (f *FakeLinks) Links(context.Context, access.Scope) (out []subscriptions.IssuedLink, _ error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range f.links {
		if l.State != "deleted" {
			l.URL = ""
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b subscriptions.IssuedLink) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}
func (f *FakeLinks) Link(_ context.Context, id int64, _ access.Scope) (subscriptions.IssuedLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l subscriptions.IssuedLink) bool { return l.ID == id }); i >= 0 {
		l := f.links[i]
		if l.State == "deleted" {
			l.URL = ""
		}
		return l, nil
	}
	return subscriptions.IssuedLink{}, subscriptions.ErrLinkNotFound
}
func (f *FakeLinks) Issue(_ context.Context, _ *sqlx.Tx, _ access.Who, name string, subID int64, _ string) (subscriptions.IssuedLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name, fe, sub := strings.TrimSpace(name), subscriptions.FieldErrors{}, ""
	if slices.ContainsFunc(f.links, func(l subscriptions.IssuedLink) bool { return l.Name == name && l.State != "deleted" }) {
		fe["name"] = "links.err.name_taken"
	}
	if i := slices.IndexFunc(fakeSubs, func(s subscriptions.IssuerSubscription) bool { return s.ID == subID }); i >= 0 {
		sub = fakeSubs[i].Name
	} else {
		fe["subscription"] = "links.err.subscription"
	}
	if len(fe) > 0 {
		return subscriptions.IssuedLink{}, fe
	}
	return f.add(name, sub, "active"), nil
}

func (*FakeRouters) Lists(context.Context, access.Scope) ([]routing.RegistrarList, error) {
	return slices.Clone(fakeLists), nil
}
func (f *FakeRouters) JumpHosts(context.Context, access.Scope) ([]routing.JumpHost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Jumps), nil
}
func (f *FakeRouters) Routers(context.Context, access.Scope) (out []routing.RegisteredRouter, _ error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.routers {
		if r.State != "removing" && r.State != "removed" {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b routing.RegisteredRouter) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}
func (f *FakeRouters) Router(_ context.Context, id int64, _ access.Scope) (routing.RegisteredRouter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.routers, func(r routing.RegisteredRouter) bool { return r.ID == id && r.State != "removed" }); i >= 0 {
		return f.routers[i], nil
	}
	return routing.RegisteredRouter{}, routing.ErrRouterNotFound
}
func (f *FakeRouters) Register(_ context.Context, _ *sqlx.Tx, _ access.Who, r routing.RouterRegistration, _ string) (routing.RegisteredRouter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fe, name, list := routing.FieldErrors{}, strings.TrimSpace(r.Name), ""
	if slices.ContainsFunc(f.routers, func(x routing.RegisteredRouter) bool { return x.Name == name && x.State != "removed" }) {
		fe["name"] = "routers.err.name_taken"
	}
	if r.Host == "" || strings.ContainsAny(r.Host, "/: ") {
		fe["host"] = "routers.err.host"
	}
	if i := slices.IndexFunc(fakeLists, func(l routing.RegistrarList) bool { return l.ID == r.ListID || r.ListID == 0 && l.Default }); i >= 0 {
		list = fakeLists[i].Name
	} else {
		fe["list"] = "routers.err.list"
	}
	if len(fe) > 0 {
		return routing.RegisteredRouter{}, fe
	}
	port := 22
	if r.Port > 0 {
		port = r.Port
	}
	rt := routing.RegisteredRouter{
		ID: int64(len(f.routers) + 1), Name: name, List: list, State: "awaiting", AwaitingUntil: f.Now().Add(7 * 24 * time.Hour),
		Host: r.Host + ":" + strconv.Itoa(port), AddressList: routing.DefaultAddressList, Forwarder: routing.DefaultForwarder, KeyCommands: FakeKeyCommands,
	}
	if r.JumpHost != "" {
		rt.Jump = r.JumpHost + ":" + strconv.Itoa(r.JumpPort)
	}
	f.routers = append(f.routers, rt)
	return rt, nil
}
func (f *FakeRouters) Update(id int64, fn func(*routing.RegisteredRouter)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.routers, func(r routing.RegisteredRouter) bool { return r.ID == id }); i >= 0 {
		fn(&f.routers[i])
	}
}
func (f *FakeRouters) SetState(id int64, state string, connected time.Time) {
	f.Update(id, func(r *routing.RegisteredRouter) { r.State, r.ConnectedAt = state, connected })
}
