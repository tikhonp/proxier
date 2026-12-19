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
	"github.com/tikhonp/proxier/internal/modules/subscriptions/fetch"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const (
	Tunnel     = "127.0.0.1:41000"
	FakeRotate = "fake.rotate"
)

var (
	Owner        = sitetest.Owner
	HealthySince = time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
)

type Harness struct {
	T       *testing.T
	Site    *sitetest.Site
	App     *platform.App
	Mod     *subscriptions.Module
	Login   *sitetest.Login
	Catalog *Catalog
	Rotator *Rotator
	Now     time.Time
	mu      sync.Mutex
	fed     int64
}

type Option func(*options)
type options struct{ noRotator bool }

func NoRotator() Option { return func(o *options) { o.noRotator = true } }

func New(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	cat := NewCatalog()
	cat.Put(Server(1, "nl-1", "🇳🇱", "Netherlands", 1))
	cat.Put(Server(2, "de-1", "🇩🇪", "Germany", 1))
	ports := subscriptions.Ports{Catalog: cat}
	var rot *Rotator
	if !o.noRotator {
		rot = &Rotator{}
		ports.Rotator = rot
	}
	mod := subscriptions.New(ports)
	site := sitetest.New(t, sitetest.Options{Modules: []module.Module{mod}, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}})
	sitetest.Must(t, site.App.Jobs.Register("fake", jobs.Type{
		Name: FakeRotate, Queue: jobs.Maintenance, MaxAttempts: 1,
		Steps: []jobs.Step{{Name: "rotate", Run: func(context.Context, *jobs.Run) error { return nil }}},
	}))
	h := &Harness{T: t, Site: site, App: site.App, Mod: mod, Catalog: cat, Rotator: rot, Now: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)}
	mod.Now, h.App.PublicLimit.Now = func() time.Time { return h.Now }, func() time.Time { return h.Now }
	h.SetSetting("general", "general.admin_contact", "@example_admin")
	h.Login = site.SignIn("")
	return h
}

func CutOffRotates(t testing.TB, app *platform.App, on bool) {
	t.Helper()
	sitetest.Must(t, app.Settings.Set(context.Background(), "admin", "subscriptions", map[string]string{conf.CutOffRotates: fmt.Sprint(on)}))
}

func Check(t testing.TB, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Errorf(format, args...)
	}
}

func MustCheck(t testing.TB, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(format, args...)
	}
}

func WantFieldErr(t testing.TB, err error, field, key string) {
	t.Helper()
	var fe store.FieldErrors
	Check(t, errors.As(err, &fe) && ((key == "" && fe[field] != "") || (key != "" && fe[field] == key)), "want field error %s=%q, got %v", field, key, err)
}

func (h *Harness) Advance(d time.Duration)          { h.Now = h.Now.Add(d) }
func (h *Harness) StartJobs()                       { h.Site.StartJobs() }
func (h *Harness) Drain()                           { h.Site.Drain() }
func (h *Harness) Events(typ string) []events.Event { return h.Site.Events(typ) }
func (h *Harness) Exec(q string, args ...any)       { h.Site.Exec(q, args...) }
func (h *Harness) Count(q string, args ...any) int  { return h.Site.Count(q, args...) }

func (h *Harness) SetSetting(section, key, val string) {
	h.T.Helper()
	sitetest.Must(h.T, h.App.Settings.Set(context.Background(), "admin", section, map[string]string{key: val}))
}
func (h *Harness) Subscription(name string, serverIDs ...int64) int64 {
	h.T.Helper()
	return h.SubscriptionOf(Owner, name, serverIDs...)
}
func (h *Harness) SubscriptionOf(w access.Who, name string, serverIDs ...int64) int64 {
	h.T.Helper()
	ctx, actor := context.Background(), events.MemberActor(w.Member)
	id, err := h.Mod.Subs.Create(ctx, w.Member, name, "", "", actor)
	sitetest.Must(h.T, err)
	for _, sid := range serverIDs {
		sitetest.Must(h.T, h.Mod.Subs.AddServers(ctx, id, w.Scope(access.Subscriptions), []int64{sid}, actor))
	}
	return id
}
func (h *Harness) UpdateSub(id int64, change func(*subs.Settings)) bool {
	h.T.Helper()
	s, err := h.Mod.Subs.Get(context.Background(), id, access.All)
	sitetest.Must(h.T, err)
	st := subs.Settings{
		Name: s.Name, Title: s.Title, Description: s.Description, Formats: s.Formats, DefaultFormat: s.DefaultFormat,
		ScoreNames: s.ScoreNames, UpdateHours: s.UpdateHours, HideOn: s.Hide.On, HideStates: s.Hide.States,
		GraceMinutes: int(s.Hide.Grace / time.Minute), AutoAdd: s.AutoAdd,
	}
	change(&st)
	changed, err := h.Mod.Subs.Update(context.Background(), id, access.All, st, "admin")
	sitetest.Must(h.T, err)
	return changed
}
func (h *Harness) Link(subID int64, name string) (int64, string) {
	h.T.Helper()
	return h.LinkOf(Owner, subID, name)
}
func (h *Harness) LinkOf(w access.Who, subID int64, name string) (int64, string) {
	h.T.Helper()
	ctx := context.Background()
	id, err := h.Mod.Links.Create(ctx, w, links.New{Name: name, SubscriptionID: subID, Lang: "en"}, events.MemberActor(w.Member))
	sitetest.Must(h.T, err)
	token, err := h.Mod.Links.Token(ctx, id, access.All)
	sitetest.Must(h.T, err)
	return id, token
}
func (h *Harness) EditLink(id int64, change func(*links.Edit)) {
	h.T.Helper()
	l, err := h.Mod.Links.Get(context.Background(), id, access.All)
	sitetest.Must(h.T, err)
	e := links.Edit{Name: l.Name, Note: l.Note, Lang: l.Lang, Format: l.Format}
	change(&e)
	sitetest.Must(h.T, h.Mod.Links.Edit(context.Background(), id, access.All, e, "admin"))
}
func (h *Harness) SubMembers(id int64) string {
	h.T.Helper()
	ms, err := h.Mod.Subs.Members(context.Background(), id, access.All)
	sitetest.Must(h.T, err)
	out := make([]string, len(ms))
	for i, m := range ms {
		Check(h.T, m.Position == i+1, "%s at position %d, want %d", m.Name, m.Position, i+1)
		out[i] = m.Name
	}
	return strings.Join(out, ",")
}
func (h *Harness) Fetch(method, path, addr, ua string) *httptest.ResponseRecorder {
	h.T.Helper()
	if addr == "" {
		addr = "198.51.100.23:5000"
	}
	hd := http.Header{}
	if ua != "" {
		hd.Set("User-Agent", ua)
	}
	return h.Site.Do(sitetest.Req{Method: strings.ToUpper(method), Path: path, Addr: addr, Header: hd})
}
func (h *Harness) FetchAt(linkID int64, at time.Time, ip, ua string) {
	h.T.Helper()
	addr, err := netip.ParseAddr(ip)
	sitetest.Must(h.T, err)
	_, err = store.InsertFetch(context.Background(), h.App.DB.W, store.Fetch{
		LinkID: linkID, At: db.At(at), IP: ip, Network: fetch.Network(addr), UserAgent: fetch.TrimUA(ua), App: fetch.Detect(ua), Format: "uri-plain", Outcome: "ok",
	})
	sitetest.Must(h.T, err)
}

func WithServers(t *testing.T) (*serverstest.Harness, *subscriptions.Module) {
	t.Helper()
	var sm *subscriptions.Module
	h := serverstest.NewHarness(t, serverstest.StubProxy(), serverstest.WithModules(func(m *servers.Module) []module.Module {
		sm = subscriptions.New(subscriptions.Ports{Catalog: m.EndpointCatalog(), Rotator: m.Rotator()})
		m.SetUsage(sm.Usage())
		return []module.Module{sm}
	}))
	return h, sm
}

type Rotator struct {
	mu      sync.Mutex
	refused map[int64]error
}

func (r *Rotator) Refuse(serverID int64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refused == nil {
		r.refused = map[int64]error{}
	}
	r.refused[serverID] = err
}
func (r *Rotator) RotationRequest(_ context.Context, serverID int64, actor string) (jobs.Request, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.refused[serverID]; err != nil {
		return jobs.Request{}, err
	}
	return jobs.Request{Type: FakeRotate, Payload: map[string]any{"server_id": serverID}, ResourceKey: "server:" + strconv.FormatInt(serverID, 10), CreatedBy: actor}, nil
}

func (h *Harness) Rotated(jobID, serverID int64) {
	h.T.Helper()
	h.feed(events.Event{Type: "server.credentials_rotated", Payload: map[string]any{"keys": []any{"client_uuid"}}}, jobID, serverID)
}
func (h *Harness) RotationFailed(jobID, serverID int64, msg string) {
	h.T.Helper()
	h.feed(events.Event{Type: "server.redeploy_failed", Payload: map[string]any{"kind": "rotate", "step": "proxy-test", "error": msg, "restored": true}}, jobID, serverID)
}
func (h *Harness) Feed(e events.Event) {
	h.T.Helper()
	h.mu.Lock()
	h.fed++
	e.ID, e.Module = 100000+h.fed, "servers"
	h.mu.Unlock()
	sub := h.Mod.Links.CutOffSubscriber()
	sitetest.Must(h.T, h.App.DB.Write(context.Background(), func(tx *sqlx.Tx) error { return sub.Handle(context.Background(), tx, e) }))
}
func (h *Harness) feed(e events.Event, jobID, serverID int64) {
	h.T.Helper()
	e.Actor, e.Subject = events.JobActor(jobID), events.IntSubject("server", serverID)
	h.Feed(e)
}

type Catalog struct {
	mu      sync.Mutex
	servers map[int64]servers.ServerEndpoints
}

func NewCatalog() *Catalog { return &Catalog{servers: map[int64]servers.ServerEndpoints{}} }

func cloneServer(s servers.ServerEndpoints) servers.ServerEndpoints {
	s.Endpoints = slices.Clone(s.Endpoints)
	for i := range s.Endpoints {
		s.Endpoints[i].Params = maps.Clone(s.Endpoints[i].Params)
	}
	return s
}

func (c *Catalog) Put(s servers.ServerEndpoints) {
	c.mu.Lock()
	c.servers[s.ServerID] = cloneServer(s)
	c.mu.Unlock()
}
func (c *Catalog) Drop(id int64) { c.mu.Lock(); delete(c.servers, id); c.mu.Unlock() }
func (c *Catalog) SetHealth(id int64, health string, since time.Time) {
	c.mu.Lock()
	s := c.servers[id]
	s.Health, s.HealthSince = health, since
	c.servers[id] = s
	c.mu.Unlock()
}
func (c *Catalog) SetCredential(id int64, credential string) {
	c.mu.Lock()
	s := c.servers[id]
	for i := range s.Endpoints {
		s.Endpoints[i].Credential = credential
	}
	c.servers[id] = s
	c.mu.Unlock()
}
func (c *Catalog) Active(context.Context) ([]servers.ServerEndpoints, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]servers.ServerEndpoints, 0, len(c.servers))
	for _, s := range c.servers {
		out = append(out, cloneServer(s))
	}
	slices.SortFunc(out, func(a, b servers.ServerEndpoints) int { return cmp.Compare(a.ServerID, b.ServerID) })
	return out, nil
}
func (c *Catalog) Server(_ context.Context, id int64) (servers.ServerEndpoints, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	s, ok := c.servers[id]
	if !ok {
		return servers.ServerEndpoints{}, false, nil
	}
	return cloneServer(s), true, nil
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
