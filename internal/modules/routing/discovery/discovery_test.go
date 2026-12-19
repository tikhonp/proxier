package discovery_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery/discoverytest"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

func newH(t *testing.T, opts ...routingtest.Option) (*routingtest.Harness, *discoverytest.Browser) {
	t.Helper()
	b := discoverytest.New()
	h := routingtest.New(t, append([]routingtest.Option{routingtest.WithBrowser(b)}, opts...)...)
	h.StartJobs()
	return h, b
}
func start(t *testing.T, h *routingtest.Harness, st discovery.Start) int64 {
	t.Helper()
	return routingtest.Must(h.Mod.Discovery.Start(bg, st, "admin"))(t)
}
func wait(t *testing.T, h *routingtest.Harness, id int64, state string) (r discovery.Run) {
	t.Helper()
	h.WaitFor("run "+state, func() bool { r = routingtest.Must(h.Mod.Discovery.Get(bg, id, access.All))(t); return r.State == state })
	return r
}
func req(u, host string) discovery.Request {
	return discovery.Request{URL: u, Host: host, Type: "Script", Status: 200}
}
func failed(u, host, why string) discovery.Request {
	return discovery.Request{URL: u, Host: host, Type: "Script", Failed: why}
}
func loaded(u, title string, reqs ...discovery.Request) discovery.Result {
	return discovery.Result{Title: title, Pages: []discovery.Page{{URL: u, Loaded: true, Status: 200, Screenshot: []byte{0xff, 0xd8, 0xff}}}, Requests: reqs}
}
func blocked(u string) discovery.Result {
	return discovery.Result{
		Pages:    []discovery.Page{{URL: u, Error: "net::ERR_CONNECTION_RESET"}},
		Requests: []discovery.Request{failed(u, "www.blocked.example", "net::ERR_CONNECTION_RESET"), failed("https://static.blockedcdn.net/app.js", "static.blockedcdn.net", "net::ERR_CONNECTION_RESET")},
	}
}
func hostOf(r discovery.Run, name string) discovery.Host {
	if i := slices.IndexFunc(r.Hosts, func(h discovery.Host) bool { return h.Host == name }); i >= 0 {
		return r.Hosts[i]
	}
	return discovery.Host{}
}
func groupOf(r discovery.Run, reg string) (discovery.Group, bool) {
	if i := slices.IndexFunc(r.Groups, func(g discovery.Group) bool { return g.Registrable == reg }); i >= 0 {
		return r.Groups[i], true
	}
	return discovery.Group{}, false
}

func TestNormaliseAndClassify(t *testing.T) {
	for _, c := range []struct{ in, url, host, reg string }{
		{"https://www.example.com/some/page?x=1", "https://www.example.com/some/page?x=1", "www.example.com", "example.com"},
		{"  claude.ai ", "https://claude.ai/", "claude.ai", "claude.ai"},
		{"www.claude.ai", "https://www.claude.ai/", "www.claude.ai", "claude.ai"},
		{"me.github.io", "https://me.github.io/", "me.github.io", "me.github.io"},
		{"HTTP://Example.COM:8080/a#frag", "http://example.com:8080/a", "example.com", "example.com"},
		{"кинопоиск.рф", "https://xn--h1aaecngahu.xn--p1ai/", "xn--h1aaecngahu.xn--p1ai", "xn--h1aaecngahu.xn--p1ai"},
	} {
		got, err := discovery.Normalise(c.in)
		routingtest.Check(t, err == nil && got.URL == c.url && got.Host == c.host && got.Registrable == c.reg, "Normalise(%q)=%+v %v", c.in, got, err)
	}
	for _, bad := range []string{"", "203.0.113.5", "https://[2001:db8::1]/", "localhost", "not a site", "ftp://example.com", "https://user@example.com/", "com"} {
		_, err := discovery.Normalise(bad)
		routingtest.Check(t, err != nil, "Normalise(%q) accepted", bad)
	}
	for host, want := range map[string]discovery.Class{
		"www.google-analytics.com": discovery.Tracker, "mc.yandex.ru": discovery.Tracker, "cdn.jsdelivr.net": discovery.CDN, "d1.cloudfront.net": discovery.CDN,
		"203.0.113.5": discovery.IP, "2001:db8::1": discovery.IP, "example.com": discovery.FirstParty, "static.example.com": discovery.FirstParty,
		"example.net": discovery.ThirdParty, "notexample.com": discovery.ThirdParty,
	} {
		routingtest.Check(t, discovery.Classify(host, "example.com") == want, "Classify(%s)", host)
	}
	routingtest.Check(t, discovery.Classify("www.cloudflare.com", "cloudflare.com") == discovery.FirstParty, "first-party over CDN")

	h, b := newH(t)
	u := "https://example.com/"
	b.Site(u, "", loaded(u, "Example",
		req(u, "example.com"), req("https://static.example.com/a.js", "static.example.com"),
		req("https://www.google-analytics.com/g.js", "www.google-analytics.com"), req("https://cdn.jsdelivr.net/x.js", "cdn.jsdelivr.net"),
		req("https://203.0.113.5/p", "203.0.113.5"), failed("https://api.other.net/x", "api.other.net", "net::ERR_CONNECTION_RESET")))
	r := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "example.com", Via: discovery.ViaDirect}), discovery.Done)
	g, ok := groupOf(r, "example.com")
	h.Check(ok && g.Ticked && g.Class == discovery.FirstParty && len(g.Hosts) == 2, "first-party: %+v", g)
	for _, reg := range []string{"google-analytics.com", "jsdelivr.net", "other.net"} {
		g, ok := groupOf(r, reg)
		h.Check(ok && !g.Ticked, "group %s: %+v", reg, g)
	}
	h.Check(hostOf(r, "api.other.net").Class == discovery.ThirdParty && hostOf(r, "api.other.net").Ticked(), "failed third-party")
	h.Check(len(r.IPs) == 1 && !r.IPs[0].Tickable(), "IPs: %+v", r.IPs)
}

func TestRunsAndVisits(t *testing.T) {
	t.Run("suggestions blocked auto dialer and cap", func(t *testing.T) {
		far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "far side") }))
		defer far.Close()
		h, b := newH(t)
		h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
		h.RefreshCatalog()
		release := b.Block()
		id := start(t, h, discovery.Start{Owner: 1, Website: "claude.ai", Via: discovery.ViaDirect})
		h.Check(b.Entered(10*time.Second), "visit never started")
		r := routingtest.Must(h.Mod.Discovery.Get(bg, id, access.All))(t)
		h.Check(r.State == discovery.Running && len(r.Suggestions) == 1 && len(r.Visits) == 0, "while visiting: %+v", r)
		second := start(t, h, discovery.Start{Owner: 1, Website: "two.example", Via: discovery.ViaDirect})
		time.Sleep(200 * time.Millisecond)
		h.Check(routingtest.Must(h.Mod.Discovery.Get(bg, second, access.All))(t).State == discovery.Queued, "second ran concurrently")
		release()
		wait(t, h, id, discovery.Done)
		wait(t, h, second, discovery.Done)
		ev := h.Events("routing.discovery_completed")
		h.Check(len(ev) >= 1 && events.Int(ev[0].Payload, "suggestions") == 1, "completed: %+v", ev)

		h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
		h.Servers.SetHealth(1, "blocked")
		h.Servers.Put(2, "fi-1")
		h.Servers.Put(3, "de-1")
		b.Probe(far.URL)
		u := "https://www.blocked.example/"
		b.Site(u, "", blocked(u))
		b.Site(u, "de-1", loaded(u, "Blocked", req(u, "www.blocked.example")))
		b.Site(u, "fi-1", loaded(u, "Via fi-1", req(u, "www.blocked.example")))

		r = wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "www.blocked.example", Via: discovery.ViaDirect}), discovery.Done)
		h.Check(len(r.Visits) == 1 && !r.Visits[0].Loaded && r.Visits[0].Failed == 2, "direct: %+v", r.Visits)
		again := routingtest.Must(h.Mod.Discovery.Again(bg, r.ID, routingtest.Owner, discovery.ViaServer, 2, "admin"))(t)
		r2 := wait(t, h, again, discovery.Done)
		h.Check(r2.ServerName == "fi-1" && r2.Visits[0].Loaded && r2.Title == "Via fi-1", "again: %+v", r2)
		h.Check(slices.Equal(b.Probes(), []string{"200 far side"}) && h.Servers.Open() == 0, "probes=%v open=%d", b.Probes(), h.Servers.Open())
		r3 := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: u, Via: discovery.ViaAuto}), discovery.Done)
		h.Check(len(r3.Visits) == 2 && r3.Visits[1].Path == "de-1" && r3.Visits[1].Loaded && slices.Equal(h.Servers.Dialed(), []int64{2, 3}), "auto: %+v %v", r3.Visits, h.Servers.Dialed())
		hst := hostOf(r3, "www.blocked.example")
		h.Check(slices.Equal(hst.Seen, []string{"direct", "de-1"}) && hst.Requests == 2 && hst.Failed != "", "merged host: %+v", hst)
		b.Site("https://fine.example/", "", loaded("https://fine.example/", "Fine", req("https://fine.example/", "fine.example")))
		h.Check(len(wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "fine.example", Via: discovery.ViaAuto}), discovery.Done).Visits) == 1, "clean direct repeated")
		for _, st := range []discovery.Start{
			{Website: "example.com", Via: discovery.ViaServer, ServerID: 1}, {Website: "example.com", Via: discovery.ViaServer, ServerID: 42},
			{Website: "example.com", Via: "elsewhere"}, {Website: "example.com", Via: discovery.ViaDirect, Depth: 3},
		} {
			_, err := h.Mod.Discovery.Start(bg, st, "admin")
			h.Check(err != nil, "invalid start accepted: %+v", st)
		}
		nu := "https://news.example/"
		res := loaded(nu, "News")
		for i := range 450 {
			host := fmt.Sprintf("h%d.news-cdn%d.net", i, i)
			res.Requests = append(res.Requests, req("https://"+host+"/x", host))
		}
		b.Site(nu, "", res)
		rc := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: nu, Via: discovery.ViaDirect}), discovery.Done)
		h.Check(rc.Capped && len(rc.Hosts) == discovery.MaxHosts && strings.Contains(h.Login.MustGet(fmt.Sprintf("/routing/discover/%d", rc.ID)), "Stopped at 300 hostnames."), "cap: %v %d", rc.Capped, len(rc.Hosts))
	})

	t.Run("without chromium and failure", func(t *testing.T) {
		h := routingtest.New(t)
		h.StartJobs()
		h.Up.V2fly("anthropic", "claude.ai\n")
		h.RefreshCatalog()
		r := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "claude.ai", Via: discovery.ViaDirect}), discovery.Done)
		h.Check(len(r.Visits) == 0 && len(r.Suggestions) == 1 && strings.Contains(h.Login.MustGet(fmt.Sprintf("/routing/discover/%d", r.ID)), "Chromium is not set up"), "without chromium")
		form := h.Login.MustGet("/routing/discover")
		sitetest.MustContain(t, form, "no Chromium container")
		sitetest.MustNotContain(t, form, "PROXIER_")

		h2, b2 := newH(t)
		h2.Up.V2fly("anthropic", "claude.ai\n")
		h2.RefreshCatalog()
		b2.Fail(discoverytest.ErrUnreachable)
		rf := wait(t, h2, start(t, h2, discovery.Start{Owner: 1, Website: "claude.ai", Via: discovery.ViaDirect}), discovery.Failed)
		h2.Check(strings.Contains(rf.Error, "connection refused") && len(rf.Suggestions) == 1 && len(h2.Events("routing.discovery_failed")) == 1 && len(h2.Events("job.failed")) == 0, "failed run: %+v", rf)
		sitetest.MustContain(t, h2.Login.MustGet(fmt.Sprintf("/routing/discover/%d", rf.ID)), "The visit failed", "v2fly:anthropic")
	})
}

func TestSaveOwnershipAndPrune(t *testing.T) {
	h, b := newH(t)
	h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
	u := "https://proxier.test/"
	b.Site(u, "", loaded(u, "Alex's site",
		req(u, "proxier.test"), req("https://www.proxier.test/a", "www.proxier.test"),
		req("https://assets.example.org/x.css", "assets.example.org"), req("https://cdn.example.org/y.js", "cdn.example.org")))
	id := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "proxier.test", Via: discovery.ViaDirect}), discovery.Done).ID
	before := len(h.Marks.Changes())

	_, err := h.Mod.Discovery.Create(bg, id, access.All, services.Custom{Owner: 1, Name: "Mine"}, discovery.Pick{Suffix: []string{"proxier.test", "example.org"}}, []int64{1}, "admin")
	h.Check(errors.As(err, new(*lists.GuardError)), "guard create: %v", err)
	_, err = h.Mod.Services.ByTag(bg, "mine", access.All)
	h.Check(errors.Is(err, services.ErrNotFound) && len(h.Events("routing.list_refused_server_hostname")) == 1, "refused create left state")
	parents := h.List("Parents")
	sid := routingtest.Must(h.Mod.Discovery.Create(bg, id, access.All, services.Custom{Owner: 1, Name: "Example assets"},
		discovery.Pick{Suffix: []string{"example.org"}, Exact: []string{"www.proxier.test", "assets.example.org", "not.in.the.run"}}, []int64{1, parents}, "admin"))(t)
	it := routingtest.Must(h.Mod.Services.Get(bg, sid, access.All))(t)
	snap := routingtest.Must(h.Mod.Services.Accepted(bg, sid))(t)
	h.Check(it.Tag == "example-assets" && it.Origin == "discovery" && slices.Equal(snap.Set.Suffix, []string{"example.org"}) && slices.Equal(snap.Set.Exact, []string{"assets.example.org", "www.proxier.test"}) && len(h.Marks.Changes()) > before, "created: %+v %+v", it, snap.Set)
	_, err = h.Mod.Discovery.Create(bg, id, access.All, services.Custom{Owner: 1, Name: "Nothing"}, discovery.Pick{}, nil, "admin")
	h.Check(errors.Is(err, discovery.ErrNoPicks), "no picks: %v", err)

	mine := h.Custom("mine", "a.com", "full:cdn.example.org")
	h.List("Main", mine)
	sitetest.Must(t, h.Mod.Discovery.AddTo(bg, id, access.All, mine, discovery.Pick{Suffix: []string{"example.org"}, Exact: []string{"www.proxier.test", "assets.example.org"}}, "admin"))
	snap = routingtest.Must(h.Mod.Services.Accepted(bg, mine))(t)
	h.Check(slices.Equal(snap.Set.Suffix, []string{"a.com", "example.org"}) && slices.Equal(snap.Set.Exact, []string{"assets.example.org", "cdn.example.org", "www.proxier.test"}), "added names: %+v", snap.Set)
	h.Up.V2fly("anthropic", "claude.ai\n")
	h.Check(errors.Is(h.Mod.Discovery.AddTo(bg, id, access.All, h.Upstream("v2fly:anthropic"), discovery.Pick{Suffix: []string{"example.org"}}, "admin"), discovery.ErrNotCustom), "upstream addTo")
	h.Check(errors.As(h.Mod.Discovery.AddTo(bg, id, access.All, mine, discovery.Pick{Suffix: []string{"proxier.test"}}, "admin"), new(*lists.GuardError)), "addTo guard")

	own2 := access.Who{Member: 2, Grant: access.Grant{}.With(access.Routing, access.LevelOwn)}.Scope(access.Routing)
	_, err = h.Mod.Discovery.Get(bg, id, own2)
	h.Check(errors.Is(err, discovery.ErrNotFound) && len(routingtest.Must(h.Mod.Discovery.Recent(bg, own2, 10))(t)) == 0, "other member saw run")
	_, err = h.Mod.Discovery.Create(bg, id, access.Who{Member: 2, Grant: access.PresetViewer.Grant()}.Scope(access.Routing), services.Custom{Name: "V"}, discovery.Pick{Suffix: []string{"example.org"}}, nil, "member:2")
	h.Check(errors.As(err, new(*access.ForbiddenError)), "viewer saved: %v", err)
	b.Site("https://new.example/", "", loaded("https://new.example/", "", req("https://new.example/", "new.example")))
	recent := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "new.example", Via: discovery.ViaDirect}), discovery.Done)
	dir := filepath.Join(h.App.Cfg.DataDir, "discovery")
	fi, err := os.Stat(filepath.Join(dir, strconv.FormatInt(id, 10)))
	h.Check(err == nil && fi.Mode().Perm() == 0o700, "run dir: %v %v", fi, err)
	h.Exec(`UPDATE routing_discovery_runs SET created_at = ? WHERE id = ?`, db.At(h.Now.Add(-31*24*time.Hour)), id)
	stray := filepath.Join(dir, "999")
	_ = os.MkdirAll(stray, 0o700)
	sitetest.Must(t, h.Mod.Prune(bg, nil))
	_, err = h.Mod.Discovery.Get(bg, id, access.All)
	_, errOld := os.Stat(filepath.Join(dir, strconv.FormatInt(id, 10)))
	_, errStray := os.Stat(stray)
	h.Check(err == discovery.ErrNotFound && os.IsNotExist(errOld) && os.IsNotExist(errStray), "prune failed")
	routingtest.Must(h.Mod.Discovery.Screenshot(recent.ID, recent.Visits[0].Screenshots[0]))(t)
	for _, bad := range []string{"../../proxier.db", "1-1.png", ""} {
		_, err := h.Mod.Discovery.Screenshot(recent.ID, bad)
		h.Check(err != nil, "bad shot %q served", bad)
	}
}
