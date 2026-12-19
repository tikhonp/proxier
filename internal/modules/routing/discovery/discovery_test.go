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
	id, err := h.Mod.Discovery.Start(bg, st, "admin")
	sitetest.Must(t, err)
	return id
}

func wait(t *testing.T, h *routingtest.Harness, id int64, state string) discovery.Run {
	t.Helper()
	var r discovery.Run
	h.WaitFor("run "+state, func() bool {
		var err error
		r, err = h.Mod.Discovery.Get(bg, id, access.All)
		sitetest.Must(t, err)
		return r.State == state
	})
	return r
}

func refreshCatalog(t *testing.T, h *routingtest.Harness) {
	t.Helper()
	id, err := h.Mod.Catalog.RefreshNow(bg, "admin")
	sitetest.Must(t, err)
	h.Drain()
	if st, e := h.Job(id); st != "succeeded" {
		t.Fatalf("catalog: %s %s", st, e)
	}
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
func hostOf(r discovery.Run, name string) (discovery.Host, bool) {
	if i := slices.IndexFunc(r.Hosts, func(h discovery.Host) bool { return h.Host == name }); i >= 0 {
		return r.Hosts[i], true
	}
	return discovery.Host{}, false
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
		if got, err := discovery.Normalise(c.in); err != nil || got.URL != c.url || got.Host != c.host || got.Registrable != c.reg {
			t.Errorf("Normalise(%q) = %+v %v", c.in, got, err)
		}
	}
	for _, bad := range []string{"", "203.0.113.5", "https://[2001:db8::1]/", "localhost", "not a site", "ftp://example.com", "https://user@example.com/", "com"} {
		if _, err := discovery.Normalise(bad); err == nil {
			t.Errorf("Normalise(%q) accepted", bad)
		}
	}
	for host, want := range map[string]discovery.Class{
		"www.google-analytics.com": discovery.Tracker, "mc.yandex.ru": discovery.Tracker,
		"cdn.jsdelivr.net": discovery.CDN, "d1.cloudfront.net": discovery.CDN,
		"203.0.113.5": discovery.IP, "2001:db8::1": discovery.IP,
		"example.com": discovery.FirstParty, "static.example.com": discovery.FirstParty,
		"example.net": discovery.ThirdParty, "notexample.com": discovery.ThirdParty,
	} {
		if got := discovery.Classify(host, "example.com"); got != want {
			t.Errorf("Classify(%s) = %s, want %s", host, got, want)
		}
	}
	if discovery.Classify("www.cloudflare.com", "cloudflare.com") != discovery.FirstParty {
		t.Error("first-party should win over CDN")
	}

	h, b := newH(t)
	u := "https://example.com/"
	b.Site(u, "", loaded(u, "Example",
		req(u, "example.com"), req("https://static.example.com/a.js", "static.example.com"),
		req("https://www.google-analytics.com/g.js", "www.google-analytics.com"), req("https://cdn.jsdelivr.net/x.js", "cdn.jsdelivr.net"),
		req("https://203.0.113.5/p", "203.0.113.5"), failed("https://api.other.net/x", "api.other.net", "net::ERR_CONNECTION_RESET")))
	r := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "example.com", Via: discovery.ViaDirect}), discovery.Done)
	if g, ok := groupOf(r, "example.com"); !ok || !g.Ticked || g.Class != discovery.FirstParty || len(g.Hosts) != 2 {
		t.Errorf("first-party: %+v", g)
	}
	for _, reg := range []string{"google-analytics.com", "jsdelivr.net", "other.net"} {
		if g, ok := groupOf(r, reg); !ok || g.Ticked {
			t.Errorf("group %s: %+v", reg, g)
		}
	}
	if hst, _ := hostOf(r, "api.other.net"); hst.Class != discovery.ThirdParty || !hst.Ticked() {
		t.Errorf("failed third-party: %+v", hst)
	}
	if len(r.IPs) != 1 || r.IPs[0].Tickable() {
		t.Errorf("IPs: %+v", r.IPs)
	}
}

func TestRunsAndVisits(t *testing.T) {
	t.Run("suggestions saved early blocked auto server dialer and cap", func(t *testing.T) {
		far := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "far side") }))
		defer far.Close()
		h, b := newH(t)
		h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
		refreshCatalog(t, h)
		release := b.Block()
		id := start(t, h, discovery.Start{Owner: 1, Website: "claude.ai", Via: discovery.ViaDirect})
		if !b.Entered(10 * time.Second) {
			t.Fatal("visit never started")
		}
		if r, err := h.Mod.Discovery.Get(bg, id, access.All); err != nil || r.State != discovery.Running || len(r.Suggestions) != 1 || len(r.Visits) != 0 {
			t.Fatalf("while visiting: %+v %v", r, err)
		}
		// One run at a time: second run stays queued until first releases.
		second := start(t, h, discovery.Start{Owner: 1, Website: "two.example", Via: discovery.ViaDirect})
		time.Sleep(200 * time.Millisecond)
		if r2, _ := h.Mod.Discovery.Get(bg, second, access.All); r2.State != discovery.Queued {
			t.Fatalf("second run %s while first runs", r2.State)
		}
		release()
		wait(t, h, id, discovery.Done)
		wait(t, h, second, discovery.Done)
		if ev := h.Events("routing.discovery_completed"); len(ev) < 1 || events.Int(ev[0].Payload, "suggestions") != 1 {
			t.Errorf("completed: %+v", ev)
		}

		// Blocked direct -> Again via server + Auto picks first healthy server + SOCKS dialer.
		h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
		h.Servers.SetHealth(1, "blocked")
		h.Servers.Put(2, "fi-1")
		h.Servers.Put(3, "de-1")
		b.Probe(far.URL)
		u := "https://www.blocked.example/"
		b.Site(u, "", blocked(u))
		b.Site(u, "de-1", loaded(u, "Blocked", req(u, "www.blocked.example")))
		b.Site(u, "fi-1", loaded(u, "Via fi-1", req(u, "www.blocked.example")))

		r := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "www.blocked.example", Via: discovery.ViaDirect}), discovery.Done)
		if len(r.Visits) != 1 || r.Visits[0].Loaded || r.Visits[0].Failed != 2 {
			t.Fatalf("direct: %+v", r.Visits)
		}
		again, err := h.Mod.Discovery.Again(bg, r.ID, routingtest.Owner, discovery.ViaServer, 2, "admin")
		sitetest.Must(t, err)
		if r2 := wait(t, h, again, discovery.Done); r2.ServerName != "fi-1" || !r2.Visits[0].Loaded || r2.Title != "Via fi-1" {
			t.Fatalf("again: %+v", r2)
		}
		if p := b.Probes(); len(p) != 1 || p[0] != "200 far side" || h.Servers.Open() != 0 {
			t.Errorf("probes=%v open=%d", p, h.Servers.Open())
		}
		r3 := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: u, Via: discovery.ViaAuto}), discovery.Done)
		if len(r3.Visits) != 2 || r3.Visits[1].Path != "de-1" || !r3.Visits[1].Loaded || !slices.Equal(h.Servers.Dialed(), []int64{2, 3}) {
			t.Fatalf("auto: visits=%+v dialed=%v", r3.Visits, h.Servers.Dialed())
		}
		if hst, _ := hostOf(r3, "www.blocked.example"); !slices.Equal(hst.Seen, []string{"direct", "de-1"}) || hst.Requests != 2 || hst.Failed == "" {
			t.Errorf("merged host: %+v", hst)
		}
		b.Site("https://fine.example/", "", loaded("https://fine.example/", "Fine", req("https://fine.example/", "fine.example")))
		if r4 := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "fine.example", Via: discovery.ViaAuto}), discovery.Done); len(r4.Visits) != 1 {
			t.Errorf("clean direct repeated: %+v", r4.Visits)
		}
		for _, st := range []discovery.Start{
			{Website: "example.com", Via: discovery.ViaServer, ServerID: 1},
			{Website: "example.com", Via: discovery.ViaServer, ServerID: 42},
			{Website: "example.com", Via: "elsewhere"},
			{Website: "example.com", Via: discovery.ViaDirect, Depth: 3},
		} {
			if _, err := h.Mod.Discovery.Start(bg, st, "admin"); err == nil {
				t.Errorf("invalid start accepted: %+v", st)
			}
		}

		// Host cap.
		nu := "https://news.example/"
		res := loaded(nu, "News")
		for i := range 450 {
			host := fmt.Sprintf("h%d.news-cdn%d.net", i, i)
			res.Requests = append(res.Requests, req("https://"+host+"/x", host))
		}
		b.Site(nu, "", res)
		if rc := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: nu, Via: discovery.ViaDirect}), discovery.Done); !rc.Capped || len(rc.Hosts) != discovery.MaxHosts || !strings.Contains(h.Login.MustGet(fmt.Sprintf("/routing/discover/%d", rc.ID)), "Stopped at 300 hostnames.") {
			t.Fatalf("cap: %v %d", rc.Capped, len(rc.Hosts))
		}
	})

	t.Run("without chromium and chromium failure", func(t *testing.T) {
		h := routingtest.New(t)
		h.StartJobs()
		h.Up.V2fly("anthropic", "claude.ai\n")
		refreshCatalog(t, h)
		r := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "claude.ai", Via: discovery.ViaDirect}), discovery.Done)
		if len(r.Visits) != 0 || len(r.Suggestions) != 1 || !strings.Contains(h.Login.MustGet(fmt.Sprintf("/routing/discover/%d", r.ID)), "Chromium is not set up") {
			t.Fatalf("without chromium: %+v", r)
		}
		form := h.Login.MustGet("/routing/discover")
		sitetest.MustContain(t, form, "no Chromium container")
		sitetest.MustNotContain(t, form, "PROXIER_")

		h2, b2 := newH(t)
		h2.Up.V2fly("anthropic", "claude.ai\n")
		refreshCatalog(t, h2)
		b2.Fail(discoverytest.ErrUnreachable)
		rf := wait(t, h2, start(t, h2, discovery.Start{Owner: 1, Website: "claude.ai", Via: discovery.ViaDirect}), discovery.Failed)
		if !strings.Contains(rf.Error, "connection refused") || len(rf.Suggestions) != 1 || len(h2.Events("routing.discovery_failed")) != 1 || len(h2.Events("job.failed")) != 0 {
			t.Fatalf("failed run: %+v", rf)
		}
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

	// Create + guard refusal.
	if _, err := h.Mod.Discovery.Create(bg, id, access.All, services.Custom{Owner: 1, Name: "Mine"}, discovery.Pick{Suffix: []string{"proxier.test", "example.org"}}, []int64{1}, "admin"); !errors.As(err, new(*lists.GuardError)) {
		t.Fatalf("guard create: %v", err)
	}
	if _, err := h.Mod.Services.ByTag(bg, "mine", access.All); !errors.Is(err, services.ErrNotFound) || len(h.Events("routing.list_refused_server_hostname")) != 1 {
		t.Error("refused create left state")
	}
	parents := h.List("Parents")
	sid, err := h.Mod.Discovery.Create(bg, id, access.All, services.Custom{Owner: 1, Name: "Example assets"},
		discovery.Pick{Suffix: []string{"example.org"}, Exact: []string{"www.proxier.test", "assets.example.org", "not.in.the.run"}}, []int64{1, parents}, "admin")
	sitetest.Must(t, err)
	if it, _ := h.Mod.Services.Get(bg, sid, access.All); it.Tag != "example-assets" || it.Origin != "discovery" {
		t.Fatalf("service: %+v", it)
	}
	if snap, _ := h.Mod.Services.Accepted(bg, sid); !slices.Equal(snap.Set.Suffix, []string{"example.org"}) || !slices.Equal(snap.Set.Exact, []string{"assets.example.org", "www.proxier.test"}) || len(h.Marks.Changes()) <= before {
		t.Errorf("names: %+v", snap.Set)
	}
	if _, err := h.Mod.Discovery.Create(bg, id, access.All, services.Custom{Owner: 1, Name: "Nothing"}, discovery.Pick{}, nil, "admin"); !errors.Is(err, discovery.ErrNoPicks) {
		t.Errorf("no picks: %v", err)
	}

	// AddTo custom, upstream refused, guard enforced.
	mine := h.Custom("mine", "a.com", "full:cdn.example.org")
	h.List("Main", mine)
	sitetest.Must(t, h.Mod.Discovery.AddTo(bg, id, access.All, mine, discovery.Pick{Suffix: []string{"example.org"}, Exact: []string{"www.proxier.test", "assets.example.org"}}, "admin"))
	if snap, _ := h.Mod.Services.Accepted(bg, mine); !slices.Equal(snap.Set.Suffix, []string{"a.com", "example.org"}) || !slices.Equal(snap.Set.Exact, []string{"assets.example.org", "cdn.example.org", "www.proxier.test"}) {
		t.Errorf("added names: %+v", snap.Set)
	}
	h.Up.V2fly("anthropic", "claude.ai\n")
	if err := h.Mod.Discovery.AddTo(bg, id, access.All, h.Upstream("v2fly:anthropic"), discovery.Pick{Suffix: []string{"example.org"}}, "admin"); !errors.Is(err, discovery.ErrNotCustom) {
		t.Errorf("upstream addTo: %v", err)
	}
	if err := h.Mod.Discovery.AddTo(bg, id, access.All, mine, discovery.Pick{Suffix: []string{"proxier.test"}}, "admin"); !errors.As(err, new(*lists.GuardError)) {
		t.Errorf("addTo guard: %v", err)
	}

	// Ownership + Prune + Screenshot path safety.
	ownScope := func(m int64) access.Scope {
		return access.Who{Member: m, Grant: access.Grant{}.With(access.Routing, access.LevelOwn)}.Scope(access.Routing)
	}
	pick := discovery.Pick{Suffix: []string{"example.org"}}
	if _, err := h.Mod.Discovery.Get(bg, id, ownScope(2)); !errors.Is(err, discovery.ErrNotFound) {
		t.Fatal("other member read run")
	}
	if runs, _ := h.Mod.Discovery.Recent(bg, ownScope(2), 10); len(runs) != 0 {
		t.Fatal("other member listed runs")
	}
	if _, err := h.Mod.Discovery.Create(bg, id, access.Who{Member: 2, Grant: access.PresetViewer.Grant()}.Scope(access.Routing), services.Custom{Name: "V"}, pick, nil, "member:2"); !errors.As(err, new(*access.ForbiddenError)) {
		t.Fatalf("viewer saved: %v", err)
	}
	b.Site("https://new.example/", "", loaded("https://new.example/", "", req("https://new.example/", "new.example")))
	recent := wait(t, h, start(t, h, discovery.Start{Owner: 1, Website: "new.example", Via: discovery.ViaDirect}), discovery.Done)
	dir := filepath.Join(h.App.Cfg.DataDir, "discovery")
	if fi, err := os.Stat(filepath.Join(dir, strconv.FormatInt(id, 10))); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("run dir: %v %v", fi, err)
	}
	h.Exec(`UPDATE routing_discovery_runs SET created_at = ? WHERE id = ?`, db.At(h.Now.Add(-31*24*time.Hour)), id)
	stray := filepath.Join(dir, "999")
	_ = os.MkdirAll(stray, 0o700)
	sitetest.Must(t, h.Mod.Prune(bg, nil))
	if _, err := h.Mod.Discovery.Get(bg, id, access.All); err != discovery.ErrNotFound {
		t.Errorf("old run survived: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, strconv.FormatInt(id, 10))); !os.IsNotExist(err) {
		t.Error("old dir survived")
	}
	if _, err := os.Stat(stray); !os.IsNotExist(err) {
		t.Error("stray dir survived")
	}
	if _, err := h.Mod.Discovery.Screenshot(recent.ID, recent.Visits[0].Screenshots[0]); err != nil {
		t.Errorf("recent shot: %v", err)
	}
	for _, bad := range []string{"../../proxier.db", "1-1.png", ""} {
		if _, err := h.Mod.Discovery.Screenshot(recent.ID, bad); err == nil {
			t.Errorf("bad shot %q served", bad)
		}
	}
}
