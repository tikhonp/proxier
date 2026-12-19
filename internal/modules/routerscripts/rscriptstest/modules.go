package rscriptstest

import (
	"context"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routerscripts"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/sources/sourcestest"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

type Modules struct {
	*Harness
	Subs    *subscriptions.Module
	Routing *routing.Module
	Catalog *substest.Catalog
	Up      *sourcestest.Upstream
}

func WithModules(t *testing.T) *Modules {
	t.Helper()
	h := &Harness{T: t, Now: time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)}
	cat := substest.NewCatalog()
	cat.Put(substest.Server(1, "nl-1", "🇳🇱", "Netherlands", 1))
	cat.Put(substest.Server(2, "de-1", "🇩🇪", "Germany", 1))
	subs := subscriptions.New(subscriptions.Ports{Catalog: cat})
	srv := &routingtest.Servers{}
	rt := routing.New(routing.Ports{Hostnames: srv, Catalog: srv, Dialer: srv})
	up := sourcestest.New(t)
	rt.Endpoints = up.Endpoints()
	mod := routerscripts.New(routerscripts.Ports{Links: subs.LinkIssuer(), Routers: rt.RouterRegistrar()})
	site := sitetest.New(t, sitetest.Options{Modules: []module.Module{subs, rt, mod}})
	h.Site, h.App, h.Mod, h.Login = site, site.App, mod, site.SignIn("")
	subs.Now, rt.Now, mod.Now, h.App.Jobs.Now = h.clock, h.clock, h.clock, h.clock
	return &Modules{Harness: h, Subs: subs, Routing: rt, Catalog: cat, Up: up}
}

func (m *Modules) Subscription(name string) int64 { return m.SubscriptionOf(1, name) }

func (m *Modules) SubscriptionOf(member int64, name string) int64 {
	m.T.Helper()
	ctx := context.Background()
	id, err := m.Subs.Subs.Create(ctx, member, name, "", "", "admin")
	sitetest.Must(m.T, err)
	sitetest.Must(m.T, m.Subs.Subs.AddServers(ctx, id, access.All, []int64{1}, "admin"))
	return id
}

func (m *Modules) Link(name string, sub int64) int64 {
	m.T.Helper()
	id, err := m.Subs.Links.Create(context.Background(), substest.Owner, links.New{Name: name, SubscriptionID: sub, Lang: "en"}, "admin")
	sitetest.Must(m.T, err)
	return id
}

func (m *Modules) StartJobs()                    { m.Site.StartJobs() }
func (m *Modules) Drain()                        { m.App.Jobs.Kick(); m.Site.Drain() }
func (m *Modules) RunSchedule(name string) int64 { return m.Site.RunSchedule(name) }
