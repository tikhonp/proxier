// Package rscriptstest is the router scripts module's test harness.
package rscriptstest

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routerscripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var Owner = sitetest.Owner

type Harness struct {
	T     *testing.T
	Site  *sitetest.Site
	App   *platform.App
	Mod   *routerscripts.Module
	Login *sitetest.Login
	Now   time.Time

	mu      sync.Mutex
	links   *FakeLinks
	routers *FakeRouters
}

type Option func(*options)
type options struct {
	noPorts bool
	log     io.Writer
}

func LogTo(w io.Writer) Option { return func(o *options) { o.log = w } }
func NoPorts() Option          { return func(o *options) { o.noPorts = true } }

func New(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	h := &Harness{T: t, Now: time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)}
	var ports routerscripts.Ports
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
	ctx := context.Background()
	id, err := h.Mod.Scripts.Create(ctx, scripts.New{Name: name, Body: string(body)}, events.MemberActor(1))
	sitetest.Must(h.T, err)
	_, err = h.Mod.Scripts.Publish(ctx, id, 1, "", true, events.MemberActor(1))
	sitetest.Must(h.T, err)
	return id
}

func (h *Harness) Publish(id int64, body []byte) int {
	h.T.Helper()
	ctx := context.Background()
	d, err := h.Mod.Scripts.EditDraft(ctx, id, events.MemberActor(1))
	sitetest.Must(h.T, err)
	rev, err := h.Mod.Scripts.SaveDraft(ctx, id, d.Revision, string(body), events.MemberActor(1))
	sitetest.Must(h.T, err)
	n, err := h.Mod.Scripts.Publish(ctx, id, rev, "", true, events.MemberActor(1))
	sitetest.Must(h.T, err)
	return n
}

func (h *Harness) Generate(scriptID int64, routerName string, edit func(*generations.Form)) int64 {
	h.T.Helper()
	ctx := context.Background()
	v, err := h.Mod.Generations.Form(ctx, Owner, scriptID, 0, 0)
	sitetest.Must(h.T, err)
	f := v.Form
	f.RouterName = routerName
	if edit != nil {
		edit(&f)
	}
	gid, err := h.Mod.Generations.Generate(ctx, Owner, scriptID, f, events.MemberActor(1))
	sitetest.Must(h.T, err)
	return gid
}
