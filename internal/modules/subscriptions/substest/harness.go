// Package substest runs the subscriptions module in tests on an in-memory
// EndpointCatalog (New) or with the real servers module (WithServers).
package substest

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const Tunnel, FakeRotate = "127.0.0.1:41000", "fake.rotate"

var (
	bg           = context.Background()
	Owner        = sitetest.Owner
	HealthySince = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
)

type (
	Harness struct {
		*sitetest.Site
		T       *testing.T
		App     *platform.App
		Mod     *subscriptions.Module
		Login   *sitetest.Login
		Catalog *Catalog
		Rotator *Rotator
		Now     time.Time
		mu      sync.Mutex
		fed     int64
	}
	Rotator struct {
		mu      sync.Mutex
		refused map[int64]error
	}
	Catalog struct {
		mu      sync.Mutex
		servers map[int64]servers.ServerEndpoints
	}
)

func New(t *testing.T, noRot ...bool) *Harness {
	t.Helper()
	cat := NewCatalog()
	cat.Put(Server(1, "nl-1", "🇳🇱", "Netherlands", 1))
	cat.Put(Server(2, "de-1", "🇩🇪", "Germany", 1))
	ports := subscriptions.Ports{Catalog: cat}
	var rot *Rotator
	if len(noRot) == 0 || !noRot[0] {
		rot = &Rotator{refused: map[int64]error{}}
		ports.Rotator = rot
	}
	mod := subscriptions.New(ports)
	site := sitetest.New(t, sitetest.Options{Modules: []module.Module{mod}, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}})
	sitetest.Must(t, site.App.Jobs.Register("fake", jobs.Type{Name: FakeRotate, Queue: jobs.Maintenance, MaxAttempts: 1, Steps: []jobs.Step{{Name: "rotate", Run: func(context.Context, *jobs.Run) error { return nil }}}}))
	h := &Harness{Site: site, T: t, App: site.App, Mod: mod, Catalog: cat, Rotator: rot, Now: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)}
	mod.Now, h.App.PublicLimit.Now = func() time.Time { return h.Now }, func() time.Time { return h.Now }
	h.SetSetting("general", "general.admin_contact", "@example_admin")
	h.Login = site.SignIn("")
	return h
}
func must[T any](t testing.TB) func(T, error) T {
	return func(v T, err error) T { t.Helper(); sitetest.Must(t, err); return v }
}
func CutOffRotates(t testing.TB, app *platform.App, on bool) {
	sitetest.Must(t, app.Settings.Set(bg, "admin", "subscriptions", map[string]string{conf.CutOffRotates: fmt.Sprint(on)}))
}
func Check(t testing.TB, ok bool, format string, args ...any) {
	if !ok {
		t.Helper()
		t.Errorf(format, args...)
	}
}
func MustCheck(t testing.TB, ok bool, format string, args ...any) {
	if !ok {
		t.Helper()
		t.Fatalf(format, args...)
	}
}
func WantFieldErr(t testing.TB, err error, field, key string) {
	var fe db.FieldErrors
	Check(t, errors.As(err, &fe) && ((key == "" && fe[field] != "") || (key != "" && fe[field] == key)), "want field error %s=%q, got %v", field, key, err)
}

func (h *Harness) ok(err error)            { sitetest.Must(h.T, err) }
func (h *Harness) Advance(d time.Duration) { h.Now = h.Now.Add(d) }
func (h *Harness) GetSub(id int64) subs.Subscription {
	return must[subs.Subscription](h.T)(h.Mod.Subs.Get(bg, id, access.All))
}
func (h *Harness) GetLink(id int64) links.Link {
	return must[links.Link](h.T)(h.Mod.Links.Get(bg, id, access.All))
}
func (h *Harness) Token(id int64) string {
	return must[string](h.T)(h.Mod.Links.Token(bg, id, access.All))
}
func (h *Harness) Disable(id int64)    { h.ok(h.Mod.Links.Disable(bg, id, access.All, "admin")) }
func (h *Harness) Enable(id int64)     { h.ok(h.Mod.Links.Enable(bg, id, access.All, "admin")) }
func (h *Harness) DeleteLink(id int64) { h.ok(h.Mod.Links.Delete(bg, id, access.All, "admin")) }
func (h *Harness) SetExpiry(id int64, at time.Time) {
	h.ok(h.Mod.Links.SetExpiry(bg, id, access.All, at, "admin"))
}
func (h *Harness) SetSetting(sec, key, val string) {
	h.ok(h.App.Settings.Set(bg, "admin", sec, map[string]string{key: val}))
}
func (h *Harness) Subscription(name string, s ...int64) int64 {
	return h.SubscriptionOf(Owner, name, s...)
}
func (h *Harness) Link(subID int64, name string) (int64, string) { return h.LinkOf(Owner, subID, name) }

func (h *Harness) Shared(id int64, n int) {
	u := []string{"Happ/1.6.1", "v2RayTun/4.0", "HiddifyNext/2.5", "Shadowrocket/2.2"}
	for i := range n {
		h.FetchAt(id, h.Now.Add(-time.Minute), fmt.Sprintf("198.51.%d.7", i), u[i%len(u)])
	}
	sitetest.Must(h.T, h.Mod.Links.ScanAlerts(bg, h.Now, "job:1"))
}
func (h *Harness) SubscriptionOf(w access.Who, name string, serverIDs ...int64) int64 {
	actor := events.MemberActor(w.Member)
	id := must[int64](h.T)(h.Mod.Subs.Create(bg, w.Member, name, "", "", actor))
	for _, sid := range serverIDs {
		sitetest.Must(h.T, h.Mod.Subs.AddServers(bg, id, w.Scope(access.Subscriptions), []int64{sid}, actor))
	}
	return id
}
func (h *Harness) UpdateSub(id int64, change func(*subs.Settings)) bool {
	s := h.GetSub(id)
	st := subs.Settings{Name: s.Name, Title: s.Title, Description: s.Description, DefaultFormat: s.DefaultFormat, ScoreNames: s.ScoreNames, Formats: s.Formats, HideStates: s.Hide.States, UpdateHours: s.UpdateHours, GraceMinutes: int(s.Hide.Grace / time.Minute), HideOn: s.Hide.On, AutoAdd: s.AutoAdd}
	change(&st)
	return must[bool](h.T)(h.Mod.Subs.Update(bg, id, access.All, st, "admin"))
}
func (h *Harness) LinkOf(w access.Who, subID int64, name string) (int64, string) {
	id := must[int64](h.T)(h.Mod.Links.Create(bg, w, links.New{Name: name, SubscriptionID: subID, Lang: "en"}, events.MemberActor(w.Member)))
	return id, h.Token(id)
}
func (h *Harness) EditLink(id int64, change func(*links.Edit)) {
	l := h.GetLink(id)
	e := links.Edit{Name: l.Name, Note: l.Note, Format: l.Format, Lang: l.Lang}
	change(&e)
	sitetest.Must(h.T, h.Mod.Links.Edit(bg, id, access.All, e, "admin"))
}
func (h *Harness) SubMembers(id int64) string {
	ms := must[[]subs.Member](h.T)(h.Mod.Subs.Members(bg, id, access.All))
	out := make([]string, len(ms))
	for i, m := range ms {
		Check(h.T, m.Position == i+1, "%s at %d", m.Name, m.Position)
		out[i] = m.Name
	}
	return strings.Join(out, ",")
}
func (h *Harness) Fetch(method, path, addr, ua string) *httptest.ResponseRecorder {
	hd := http.Header{}
	if ua != "" {
		hd.Set("User-Agent", ua)
	}
	return h.Do(sitetest.Req{Method: strings.ToUpper(method), Path: path, Addr: cmp.Or(addr, "198.51.100.23:5000"), Header: hd})
}
func (h *Harness) FetchAt(linkID int64, at time.Time, ip, ua string) {
	addr := must[netip.Addr](h.T)(netip.ParseAddr(ip))
	sitetest.Must(h.T, db.Exec(bg, h.App.DB.W, `INSERT INTO subs_fetches (link_id, at, ip, network, user_agent, app, format, outcome) VALUES (?, ?, ?, ?, ?, ?, 'uri-plain', 'ok')`, linkID, db.At(at), ip, links.Network(addr), links.TrimUA(ua), links.Detect(ua)))
}

func WithServers(t *testing.T) (*serverstest.Harness, *subscriptions.Module) {
	var sm *subscriptions.Module
	h := serverstest.NewHarness(t, serverstest.StubProxy(), serverstest.WithModules(func(m *servers.Module) []module.Module {
		sm = subscriptions.New(subscriptions.Ports{Catalog: m.EndpointCatalog(), Rotator: m.Rotator()})
		m.SetUsage(sm.Usage())
		return []module.Module{sm}
	}))
	return h, sm
}

func (r *Rotator) Refuse(serverID int64, err error) {
	r.mu.Lock()
	r.refused[serverID] = err
	r.mu.Unlock()
}
func (r *Rotator) RotationRequest(_ context.Context, serverID int64, actor string) (jobs.Request, error) {
	r.mu.Lock()
	err := r.refused[serverID]
	r.mu.Unlock()
	if err != nil {
		return jobs.Request{}, err
	}
	return jobs.Request{Type: FakeRotate, Payload: map[string]any{"server_id": serverID}, ResourceKey: "server:" + strconv.FormatInt(serverID, 10), CreatedBy: actor}, nil
}
func (h *Harness) Rotated(jobID, serverID int64) {
	h.Feed(events.Event{Type: "server.credentials_rotated", Actor: events.JobActor(jobID), Subject: events.IntSubject("server", serverID), Payload: map[string]any{"keys": []any{"client_uuid"}}})
}
func (h *Harness) RotationFailed(jobID, serverID int64, msg string) {
	h.Feed(events.Event{Type: "server.redeploy_failed", Actor: events.JobActor(jobID), Subject: events.IntSubject("server", serverID), Payload: map[string]any{"kind": "rotate", "step": "proxy-test", "error": msg, "restored": true}})
}
func (h *Harness) Feed(e events.Event) {
	h.mu.Lock()
	h.fed++
	e.ID, e.Module = 100000+h.fed, "servers"
	h.mu.Unlock()
	sitetest.Must(h.T, h.App.DB.Write(bg, func(tx *sqlx.Tx) error { return h.Mod.Links.CutOffSubscriber().Handle(bg, tx, e) }))
}
func NewCatalog() *Catalog { return &Catalog{servers: map[int64]servers.ServerEndpoints{}} }
func cloneServer(s servers.ServerEndpoints) servers.ServerEndpoints {
	s.Endpoints = slices.Clone(s.Endpoints)
	for i := range s.Endpoints {
		s.Endpoints[i].Params = maps.Clone(s.Endpoints[i].Params)
	}
	return s
}
func (c *Catalog) lock(fn func()) { c.mu.Lock(); defer c.mu.Unlock(); fn() }
func (c *Catalog) Put(s servers.ServerEndpoints) {
	c.lock(func() { c.servers[s.ServerID] = cloneServer(s) })
}
func (c *Catalog) Drop(id int64) { c.lock(func() { delete(c.servers, id) }) }
func (c *Catalog) SetHealth(id int64, health string, since time.Time) {
	c.lock(func() { s := c.servers[id]; s.Health, s.HealthSince = health, since; c.servers[id] = s })
}
func (c *Catalog) SetCredential(id int64, credential string) {
	c.lock(func() {
		s := c.servers[id]
		for i := range s.Endpoints {
			s.Endpoints[i].Credential = credential
		}
		c.servers[id] = s
	})
}
func (c *Catalog) Active(context.Context) (out []servers.ServerEndpoints, _ error) {
	c.lock(func() {
		for _, s := range c.servers {
			out = append(out, cloneServer(s))
		}
	})
	slices.SortFunc(out, func(a, b servers.ServerEndpoints) int { return cmp.Compare(a.ServerID, b.ServerID) })
	return out, nil
}
func (c *Catalog) Server(_ context.Context, id int64) (s servers.ServerEndpoints, ok bool, _ error) {
	c.lock(func() { s, ok = c.servers[id]; s = cloneServer(s) })
	return s, ok, nil
}

func Server(id int64, name, flag, country string, number int) servers.ServerEndpoints {
	host := name + ".hosts.proxier.test"
	return servers.ServerEndpoints{
		ServerID: id, Name: name, Flag: flag, Health: "healthy", HealthSince: HealthySince,
		Endpoints: []endpoint.Endpoint{{
			Key: "main", Type: endpoint.VlessXHTTPTLS, Host: host, Port: 443, Credential: Credential(id),
			Params:      map[string]string{"path": Path(id), "sni": host, "mode": "stream-up", "fp": "chrome", "alpn": "h2"},
			DisplayName: endpoint.DisplayName(flag, country, number, "main", false),
		}},
	}
}
func Credential(id int64) string { return fmt.Sprintf("6f1c2b7e-0d3a-4c8e-9a51-%012x", id) }
func Path(id int64) string       { return fmt.Sprintf("/%016x", uint64(id)*0x9e3779b97f4a7c15) }

var _ servers.Rotator = (*Rotator)(nil)
