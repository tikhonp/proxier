package pages_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery/discoverytest"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/testwait"
)

const srBase = "[General]\ndns-server = system\n\n[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\nFINAL,DIRECT\n"

var bg = context.Background

type probe struct {
	t *testing.T
	l *sitetest.Login
}

func pr(t *testing.T, l *sitetest.Login) probe { return probe{t, l} }
func newEnv(t *testing.T, opts ...routingtest.Option) (*routingtest.Harness, probe) {
	t.Helper()
	h := routingtest.New(t, opts...)
	return h, pr(t, h.Login)
}
func (p probe) chk(body string, want ...string) string {
	p.t.Helper()
	has(p.t, body, want...)
	return body
}
func (p probe) get(u string, want ...string) string {
	p.t.Helper()
	return p.chk(p.l.MustGet(u), want...)
}
func (p probe) hx(u string, want ...string) string {
	p.t.Helper()
	return p.chk(p.l.MustGet(u, sitetest.HX), want...)
}
func (p probe) post(u string, f url.Values, status int, want ...string) string {
	p.t.Helper()
	return p.chk(p.l.MustPost(u, f, status), want...)
}
func (p probe) postHX(u string, f url.Values, status int, want ...string) string {
	p.t.Helper()
	return p.chk(p.l.MustPost(u, f, status, sitetest.HX), want...)
}
func (p probe) go_(u string, f url.Values, loc string) string {
	p.t.Helper()
	return p.l.MustRedirect(u, f, loc)
}
func (p probe) goS(h *routingtest.Harness, u string, f url.Values, loc string) string {
	p.t.Helper()
	out := p.l.MustRedirect(u, f, loc)
	h.Settle()
	return out
}
func (p probe) getCode(u string, want int, opts ...http.Header) {
	p.t.Helper()
	code(p.t, p.l.Get(u, opts...), want)
}
func (p probe) postCode(u string, f url.Values, want int) {
	p.t.Helper()
	code(p.t, p.l.Post(u, f), want)
}
func i64s(n int64) string            { return strconv.FormatInt(n, 10) }
func path(p string, id int64) string { return p + "/" + i64s(id) }
func ownGrant() access.Grant         { return access.Grant{}.With(access.Routing, access.LevelOwn) }
func has(t *testing.T, body string, subs ...string) {
	t.Helper()
	sitetest.MustContain(t, body, subs...)
}
func lacks(t *testing.T, body string, subs ...string) {
	t.Helper()
	sitetest.MustNotContain(t, body, subs...)
}
func code(t *testing.T, rec *httptest.ResponseRecorder, w int) {
	t.Helper()
	sitetest.ExpectCode(t, rec, w)
}
func assert(t *testing.T, ok bool, format string, args ...any) {
	t.Helper()
	if !ok {
		t.Errorf(format, args...)
	}
}
func mustID(t *testing.T) func(int64, error) int64 {
	return func(id int64, err error) int64 { t.Helper(); sitetest.Must(t, err); return id }
}
func whoOf(t *testing.T, h *routingtest.Harness, name string) access.Who {
	t.Helper()
	m, err := h.App.Auth.MemberByUsername(bg(), name)
	sitetest.Must(t, err)
	return access.Who{Member: m.ID, Grant: ownGrant()}
}
func vals(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	return v
}
func mustOrder(t *testing.T, body string, subs ...string) {
	t.Helper()
	last := -1
	for _, s := range subs {
		if i := strings.Index(body, s); i < 0 || i < last {
			t.Errorf("%q missing or out of order", s)
		} else {
			last = i
		}
	}
}
func mustUpload(t *testing.T, l *sitetest.Login, p string, fields url.Values, files map[string]sitetest.File, wantCode int, wantLoc string) string {
	t.Helper()
	rec := l.PostMultipart(p, fields, files)
	code(t, rec, wantCode)
	assert(t, wantLoc == "" || rec.Header().Get("Location") == wantLoc, "POST %s Location = %q, want %q", p, rec.Header().Get("Location"), wantLoc)
	return rec.Body.String()
}
func mustNoStore(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	code(t, rec, 200)
	assert(t, rec.Header().Get("Cache-Control") == "no-store", "Cache-Control = %q, want no-store", rec.Header().Get("Cache-Control"))
	return rec.Body.String()
}
func nfNames(from, to int) string {
	var b strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, "nf-%d.com\n", i)
	}
	return b.String()
}
func editForm(op string, rows ...string) url.Values {
	v := vals("name", "mine", "tag", "mine", "description", "", "rows", fmt.Sprint(len(rows)), "op", op)
	for i, r := range rows {
		k, match := fmt.Sprint(i+1), "suffix"
		if strings.HasPrefix(r, "=") {
			r, match = r[1:], "exact"
		}
		v.Set("domain."+k, r)
		v.Set("match."+k, match)
		v.Set("note."+k, "")
	}
	return v
}
func srSetup(t *testing.T) (*routingtest.Harness, probe, int64, string) {
	t.Helper()
	h, p := newEnv(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.List("Main", h.Upstream("anthropic"))
	id := mustID(t)(h.Mod.Shadowrocket.Create(bg(), routingtest.Owner, shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: srBase}, "admin"))
	u, _ := h.Mod.Shadowrocket.URL(bg(), id, access.All)
	return h, p, id, strings.Split(u, "/")[4]
}
func expectOrder(t *testing.T, h *routingtest.Harness, id int64, want string) {
	t.Helper()
	v, err := h.Mod.Lists.View(bg(), id, nil)
	sitetest.Must(t, err)
	tags := make([]string, len(v.Members))
	for i, m := range v.Members {
		tags[i] = m.Service.Tag
	}
	assert(t, strings.Join(tags, ",") == want, "list %d order = %q, want %q", id, strings.Join(tags, ","), want)
}

func TestNoInlineStyleOrScript(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("anthropic", "anthropic.com\nregexp:x\n")
	h.Upstream("anthropic")
	h.Custom("mine", "example.com", "пример.рф")
	f := editForm("preview", "example.com")
	f.Set("paste", "1.2.3.4\nb.com")
	pages := map[string]string{
		"list": p.get("/routing/services"), "add": p.get("/routing/services/add"), "taken": p.post("/routing/services", vals("selector", "anthropic"), 200),
		"new": p.get("/routing/services/new"), "service": p.get("/routing/services/1"), "custom": p.get("/routing/services/2"),
		"editor": p.get("/routing/services/2/edit"), "preview": p.post("/routing/services/2/edit", f, 200), "switch": p.get("/routing/services/1/switch"),
		"diff": p.get("/routing/services/1/snapshots/1"), "remove": p.get("/routing/services/1/remove"), "search": p.get("/routing/search?q=anthropic&selector=v2fly:anthropic"),
		"drawer": "<div>" + p.hx("/routing/search/preview?selector=v2fly:anthropic") + "</div>", "routing": p.get("/settings/routing"),
	}
	h.Up.V2fly("anthropic", "")
	_, err := h.Mod.Refresh.Refresh(bg(), 1, false, "admin")
	sitetest.Must(t, err)
	pages["rejected"] = p.get("/routing/services/1", "was held back")
	for name, body := range pages {
		assert(t, len(body) >= 50, "%s: empty page", name)
		sitetest.AssertNoInline(t, name, body)
	}
}

func TestRoutingOwnershipAndAccess(t *testing.T) {
	h, admin := newEnv(t)
	anna, boris, vera := pr(t, h.Join("anna", ownGrant(), "")), pr(t, h.Join("boris", ownGrant(), "")), pr(t, h.Join("vera", access.PresetViewer.Grant(), ""))
	annaW, borisW := whoOf(t, h, "anna"), whoOf(t, h, "boris")
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	shared, private := h.Upstream("v2fly:anthropic"), h.CustomOf(annaW, "annasite", "anna.example")
	list, borisList := h.ListOf(annaW, "Anna list", private, shared), h.ListOf(borisW, "Boris list")
	_, router := h.Router("anna-router", list, routingtest.OwnedBy(annaW))
	config := mustID(t)(h.Mod.Shadowrocket.Create(bg(), annaW, shadowrocket.New{Name: "anna-phone", ListID: list, Policy: "PROXY", Base: "[Rule]\n"}, "member:2"))
	run := mustID(t)(h.Mod.Discovery.Start(bg(), discovery.Start{Owner: annaW.Member, Website: "anna.example", Via: discovery.ViaDirect}, "member:2"))
	listP, rtP, cfgP, privP, sharedP, blP := path("/routing/lists", list), path("/routing/routers", router), path("/routing/shadowrocket", config), path("/routing/services", private), path("/routing/services", shared), path("/routing/lists", borisList)

	t.Run("own_member_isolation_404", func(t *testing.T) {
		for _, u := range []string{listP, rtP, cfgP, privP, path("/routing/discover", run), listP + "/edit", rtP + "/edit"} {
			boris.getCode(u, 404)
			anna.getCode(u, 200)
		}
		for _, u := range []string{listP + "/edit", rtP + "/sync", cfgP + "/disable"} {
			boris.postCode(u, vals("name", "mine"), 404)
		}
		for u, hidden := range map[string]string{
			"/routing/lists": ">Anna list<", "/routing/routers": ">anna-router<", "/routing/shadowrocket": ">anna-phone<",
			"/routing/services": ">annasite<", "/routing/discover": "anna.example", "/routing/routers/new": "Anna list", "/routing/shadowrocket/new": "Anna list",
		} {
			lacks(t, boris.get(u), hidden)
		}
		boris.get("/routing/services", ">anthropic<")
		hits, _ := h.Mod.Search(bg(), borisW, "anna", 10)
		assert(t, len(hits) == 0, "boris finds %+v", hits)
	})
	t.Run("private_service_and_tag_collision", func(t *testing.T) {
		boris.postCode(blP+"/services", vals("service", i64s(private)), 404)
		boris.go_(blP+"/services", vals("service", i64s(shared)), "")
		boris.postCode("/routing/routers", vals("name", "boris-router", "list", i64s(list), "host", "10.0.0.1", "user", "proxier"), 422)
		lacks(t, boris.post("/routing/services/custom", vals("name", "My sites", "tag", "annasite"), 422, "Another service has this tag."), ">anna<", "anna.example")
	})
	t.Run("viewer_reads_changes_nothing", func(t *testing.T) {
		changes := func() int {
			return len(h.Events("routing.list_updated")) + len(h.Events("routing.router_paused")) + len(h.Events("routing.shadowrocket_updated"))
		}
		before := changes()
		anna.get(listP, listP+`/add"`, listP+`/edit"`, `href="`+privP+`"`)
		lacks(t, vera.get(listP, "annasite", "owner anna"), listP+`/add"`, listP+`/edit"`, `href="`+privP+`"`)
		anna.get(rtP, rtP+`/sync"`)
		lacks(t, vera.get(rtP), rtP+`/sync"`)
		vera.getCode(privP, 404)
		vera.getCode(listP+"/edit", 403)
		for _, u := range []string{listP + "/edit", rtP + "/sync", rtP + "/pause", cfgP + "/disable", cfgP + "/edit"} {
			vera.postCode(u, vals("name", "x"), 403)
		}
		assert(t, changes() == before, "%d changes recorded", changes()-before)
	})
	t.Run("shared_things_need_manage_all", func(t *testing.T) {
		for _, u := range []string{sharedP + "/remove", sharedP + "/refresh", sharedP + "/switch", blP + "/default", blP + "/refresh", "/routing/import"} {
			boris.postCode(u, vals("selector", "v2fly:anthropic"), 403)
		}
		admin.get(sharedP, sharedP+`/refresh"`, sharedP+`/remove"`)
		lacks(t, boris.get(sharedP), sharedP+`/refresh"`, sharedP+`/remove"`)
		lacks(t, boris.get("/routing/services"), `href="/routing/services/add"`)
		admin.go_(sharedP+"/refresh", nil, "")
	})
	t.Run("connection_test_privacy", func(t *testing.T) {
		conn := routers.Connection{Host: "10.20.9.1", Port: 22, User: "proxier"}
		for _, rid := range []int64{0, router} {
			id := mustID(t)(h.Mod.Routers.StartTest(bg(), rid, annaW, conn, "member:2"))
			_, err := h.Mod.Routers.Test(bg(), id, borisW.Scope(access.Routing))
			assert(t, errors.Is(err, routers.ErrTestNotFound), "boris Test(%d): %v", rid, err)
			u := "/routing/routers/tests/" + i64s(id)
			anna.getCode(u, 200, sitetest.HX)
			boris.getCode(u, 404, sitetest.HX)
			boris.postCode(u+"/confirm", vals("decision", "trust"), 404)
		}
	})
}

func TestRoutingSettingsPage(t *testing.T) {
	h, p := newEnv(t)
	form := func(kv ...string) url.Values {
		f := vals("routing.refresh_at", "04:00", "routing.shrink_min", "20", "routing.shrink_pct", "50", "routing.catalog_at", "04:30", "routing.sync_delay", "5s", "routing.drift_every", "6h0m0s", "routing.drift_repair", "true")
		for i := 0; i+1 < len(kv); i += 2 {
			f.Set(kv[i], kv[i+1])
		}
		return f
	}
	check := func(kv ...string) {
		t.Helper()
		for i := 0; i+1 < len(kv); i += 2 {
			v, _ := h.App.Settings.Get(bg(), kv[i])
			assert(t, v == kv[i+1], "%s = %q, want %q", kv[i], v, kv[i+1])
		}
	}
	body := p.get("/settings/routing", "Upstream refresh", "Catalog", "<legend>Routers</legend>", "How routers sync after a change and how often they are checked for drift.", `href="/settings/routing"`, `name="routing.refresh_at" class="pc-inp" value="04:00"`, `name="routing.shrink_min"`, `name="routing.shrink_pct"`, `name="routing.catalog_at"`, `name="routing.github_token" type="password"`, `name="routing.sync_delay"`, `name="routing.drift_every"`, `name="routing.drift_repair"`, "Daily refresh at", "Hold back a loss over, %")
	mustOrder(t, body, "<legend>Upstream refresh</legend>", "<legend>Routers</legend>")
	lacks(t, body, "clear.routing.github_token")
	p.get("/settings/general", `href="/settings/routing"`)
	p.go_("/settings/routing", form("routing.refresh_at", "03:15", "routing.shrink_pct", "40", "routing.github_token", "ghp_abc", "routing.drift_repair", "false"), "/settings/routing?saved=1")
	check("routing.refresh_at", "03:15", "routing.shrink_pct", "40", "routing.github_token", "ghp_abc", "routing.drift_repair", "false", "routing.catalog_at", "04:30")
	lacks(t, p.get("/settings/routing?saved=1", "Saved.", `value="03:15"`, "clear.routing.github_token", "leave empty to keep"), "ghp_abc")
	p.go_("/settings/routing", form("routing.refresh_at", "03:15", "routing.shrink_pct", "40", "routing.github_token", "", "routing.drift_repair", "false"), "/settings/routing?saved=1")
	check("routing.github_token", "ghp_abc")
	p.go_("/settings/routing", form("routing.refresh_at", "03:15", "routing.shrink_pct", "40", "routing.github_token", "", "routing.drift_repair", "false", "clear.routing.github_token", "1"), "/settings/routing?saved=1")
	check("routing.github_token", "")
	p.post("/settings/routing", form("routing.refresh_at", "25:00", "routing.shrink_pct", "20"), 422, "must be a time of day as HH:MM", `value="25:00"`)
	check("routing.shrink_pct", "40")
}

func TestServicesList(t *testing.T) {
	h, p := newEnv(t)
	p.get("/routing/services", "A service is a named set of domains from one source", `href="/routing/services/add"`, `href="/routing/services/new"`)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nfull:api.anthropic.com\n")
	h.Up.Site("main", "video", "youtube.com", "youtube.com")
	h.Upstream("anthropic")
	h.Upstream("iplist:youtube.com")
	h.Custom("mine", "example.com")
	h.Exec(`UPDATE routing_services SET origin = 'discovery' WHERE id = ?`, h.Custom("discovered", "disc.example.com"))
	body := p.get("/routing/services", "4 services · 2 custom", ">anthropic<", "v2fly:anthropic", ">v2fly<", "2 + 1", "added 8 Oct", ">ok<", ">mine<", ">custom<", "saved 8 Oct", ">youtube.com<", "iplist:youtube.com", "1–4 of 4", `aria-pressed="true"`, ">discovered<", "from Discover", `name="source"`, `name="list"`)
	lacks(t, body, "+ 0", `title="custom"`)
	mustOrder(t, body, ">anthropic<", ">youtube.com<")
	p.get("/routing/services?state=ok", `<input type="hidden" name="state" value="ok">`, `data-key="c"`)
	lacks(t, p.get("/routing/services?source=custom", ">mine<"), ">anthropic<")
	p.get("/routing/services?source=url", "No service matches these filters.")
	for i := range 50 {
		h.Custom(fmt.Sprintf("c%02d", i))
	}
	p.get("/routing/services", "1–50 of 54", `href="/routing/services?page=2"`)
	p.get("/routing/services?page=2", "51–54 of 54", ">youtube.com<")
}

func TestAddServicePage(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.Up.V2fly("broken-inc", "a.com\ninclude:missing-inc\n")
	p.get("/routing/services/add", `placeholder="v2fly:anthropic"`, "a bare name means v2fly:")
	for sel, want := range map[string]string{
		"": "Type a selector.", "foo:bar": "Unknown source &#39;foo&#39;", "iplist:alpha:apple": "iplist has no portal &#39;alpha&#39;",
		"ftp://x/y": "Only http:// and https:// addresses", "https://x/.txt": "Can&#39;t make a tag from this URL",
		"v2fly:nosuchlist": "v2fly has no list &#39;nosuchlist&#39;.", "v2fly:broken-inc": "Couldn&#39;t fetch it: include:missing-inc: HTTP 404",
		h.Up.URL() + "/files/gone.txt": "/files/gone.txt: HTTP 404",
	} {
		p.post("/routing/services", vals("selector", sel), 422, want)
	}
	p.go_("/routing/services", vals("selector", "anthropic"), "/routing/services/1?added=1")
	p.get("/routing/services/1?added=1", "Added anthropic: 2 names.")
	h.Up.Site("main", "ai", "anthropic", "anthropic.com")
	p.post("/routing/services", vals("selector", "iplist:anthropic"), 200, "anthropic already exists", "v2fly:anthropic", "in no list", `action="/routing/services/1/switch"`, `value="iplist:anthropic"`, "Switch anthropic to iplist:anthropic")
	p.go_("/routing/services/1/switch", vals("selector", "iplist:anthropic"), "")
	it, _ := h.Mod.Services.Get(bg(), 1, access.All)
	assert(t, it.Selector == "iplist:anthropic", "switch: %s", it.Selector)
	p.post("/routing/services/1/switch", vals("selector", "iplist:claude.ai"), 422, "A switch keeps the tag: iplist:claude.ai has tag claude.ai, not anthropic.")
}

func TestServicePage(t *testing.T) {
	h, p := newEnv(t)
	var b strings.Builder
	b.WriteString("netflix.com\nfull:api.netflix.com\nfull:www.netflix.com\nregexp:^x$\nkeyword:nflx\n")
	for i := range 60 {
		fmt.Fprintf(&b, "n%02d.nflxvideo.net\n", i)
	}
	h.Up.V2fly("netflix", b.String())
	id := h.Upstream("netflix")
	lacks(t, p.get("/routing/services/1", "<h1>netflix</h1>", "v2fly:netflix · tag netflix · in no list", "63 · 61 suffix, 2 exact · 2 skipped", "api.netflix.com", "under netflix.com", "1–50 of 63", "regexp:^x$", "not supported on RouterOS", "Selector", "Last accepted", `href="/routing/services/1/switch"`, `href="/routing/services/1/remove"`, "Added service netflix (v2fly)", `href="/routing/services/1/snapshots/1"`, ">accepted<"), `href="/routing/services/1/edit"`)
	lacks(t, p.hx("/routing/services/1/domains?q=API", "api.netflix.com"), "n05.nflxvideo.net", "<html")
	p.hx("/routing/services/1/domains?page=2", "51–63 of 63", "www.netflix.com")
	rec := h.Login.Get("/routing/services/1/domains?q=api")
	code(t, rec, 303)
	assert(t, rec.Header().Get("Location") == "/routing/services/1?q=api#domains", "without htmx: %s", rec.Header().Get("Location"))
	p.get("/routing/services/1?q=api", "1–1 of 1")
	h.Up.File("netflix.txt", "netflix.com\nnew.netflix.com\n")
	sitetest.Must(t, h.Mod.Services.Switch(bg(), id, access.All, "netflix="+h.Up.URL()+"/files/netflix.txt", "admin"))
	p.get("/routing/services/1", `href="/routing/services/1/snapshots/2"`, ">superseded<", "+1 −62", "Switched source from v2fly:netflix to netflix=")
	p.get("/routing/services/1/snapshots/2", "Added · 1", "Removed · 62", "api.netflix.com", "n00.nflxvideo.net", "against the snapshot of")
	p.get("/routing/services/1/snapshots/1", "Added · 63", "the first snapshot")
	p.getCode("/routing/services/1/snapshots/99", 404)
	cid := h.Custom("mine", "example.com")
	cp := path("/routing/services", cid)
	p.get(cp, "custom · tag mine · in no list", `href="`+cp+`/edit"`, "Saved domains (+1 −0)")
	h.Exec(`INSERT INTO routing_list_services (list_id, service_id, position, added_at) VALUES (1, ?, 1, '2026-10-08T12:00:00.000Z')`, cid)
	p.get(cp+"/remove", "Take it out of Main first", "disabled")
	p.postCode(cp+"/remove", nil, http.StatusConflict)
	p.get("/routing/services/1/remove", "Its snapshot history goes too. It is in no routing list")
	p.go_("/routing/services/1/remove", nil, "/routing/services")
	p.getCode("/routing/services/1", 404)
}

func TestEditor(t *testing.T) {
	h, p := newEnv(t)
	id := h.Custom("mine", "example.com")
	ep := path("/routing/services", id) + "/edit"
	p.get(ep, "Domains · 1", `value="example.com"`, "Paste many", "Save 1 domain", `name="rows" value="1"`)
	f := editForm("preview", "example.com")
	f.Set("paste", "https://www.kinopoisk.ru/film/1\n*.hd.kinopoisk.ru\nfull:api.ott.kinopoisk.ru\nkinopoisk.ru\nКинопоиск.рф\n93.158.134.11\napi.example.com\nexample.com")
	lacks(t, p.post(ep, f, 200, "+6 added · 1 merged · 1 refused", "merged: example.com was there twice", "punycode: кинопоиск.рф → xn--h1aaecngahu.xn--p1ai", "refused: 93.158.134.11 is an IP address", "Add 6 to the table", "Domains · 1", `name="rows" value="1"`, "https://www.kinopoisk.ru/film/1"), "goes under")
	f.Set("op", "add")
	body := p.postHX(ep, f, 200, "Domains · 7", `name="rows" value="7"`, `value="kinopoisk.ru"`, `value="www.kinopoisk.ru"`, `value="api.ott.kinopoisk.ru"`, `value="api.example.com"`, `value="xn--h1aaecngahu.xn--p1ai"`, "кинопоиск.рф")
	lacks(t, body, "<html", "https://www.kinopoisk.ru/film/1")
	assert(t, strings.Count(body, `<span class="mark" aria-hidden="true">+</span>`) == 6, "want 6 new rows")
	rows, _ := h.Mod.Services.CustomRows(bg(), id)
	assert(t, len(rows) == 1, "Add to the table saved")
	lacks(t, p.post(ep, editForm("remove-2", "example.com", "one.org", "two.org"), 200, "Domains · 2", `value="two.org"`), `value="one.org"`)
	f = editForm("save", "example.com", "1.2.3.4", "fine.org")
	p.post(ep, f, 422, "Nothing was saved", "is an IP address; services hold domains only", `value="1.2.3.4"`, `value="fine.org"`)
	p.postHX(ep, f, 200, "is an IP address")
	rows, _ = h.Mod.Services.CustomRows(bg(), id)
	assert(t, len(rows) == 1, "a refused save wrote")
	f = editForm("save", "example.com", "=other.org", "other.org")
	f.Set("note.3", "the other one")
	loc := p.go_(ep, f, fmt.Sprintf("/routing/services/%d?saved=1&merged=1", id))
	rows, _ = h.Mod.Services.CustomRows(bg(), id)
	assert(t, len(rows) == 2 && rows[1] == (services.DomainRow{Domain: "other.org", Note: "the other one"}), "saved: %+v", rows)
	p.get(loc, "Saved mine: 2 names. 1 row was merged into another.", "the other one")
	p.getCode("/routing/services/999/edit", 404)
}

func TestStatesOnListPages(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("a", "a.com\n")
	h.Up.V2fly("b", "b.com\n")
	h.Up.V2fly("netflix", nfNames(0, 212))
	a, b, nf := h.Upstream("v2fly:a"), h.Upstream("v2fly:b"), h.Upstream("v2fly:netflix")
	main := h.List("Main", a, b, nf, h.Custom("mine", "mine.com"))
	h.Up.V2fly("netflix", nfNames(129, 212))
	h.Up.Fail("/v2fly/data/b", http.StatusBadGateway)
	for _, id := range []int64{a, b, nf} {
		_, err := h.Mod.Refresh.Refresh(bg(), id, false, "admin")
		sitetest.Must(t, err)
	}
	body := p.get("/routing/services", "4 services · 1 custom · refreshed daily at 04:00 · 1 snapshot waiting · 1 failing", ">waiting<", ">failing<", ">ok<", "ok · 2", "waiting · 1", "failing · 1", `href="/routing/services?state=waiting"`, `data-key="r"`, `name="from" value="list"`)
	assert(t, strings.Count(body, `data-key="r"`) == 3, "want 3 refresh buttons")
	lacks(t, p.get("/routing/services?state=waiting", ">netflix<", `href="/routing/services"`), ">mine<", `"/routing/services/1"`)
	p.go_(path("/routing/services", a)+"/refresh", vals("from", "list"), "/routing/services?refreshed=a")
	p.get("/routing/services?refreshed=a", "Refresh of a queued.")
	lh := path("/routing/lists", main)
	p.get(lh, "Rejected snapshot · v2fly:netflix: a refresh lost 60 % of its domains (212 → 83). Targets keep the old 212 until you decide.", "Refresh failing · v2fly:b: 1 failure in a row, HTTP 502", fmt.Sprintf(`href="/routing/services/%d"`, nf), ">waiting<", ">failing<", ">Refresh all<", `action="`+lh+`/refresh"`)
	queued := h.Count(`SELECT count(*) FROM jobs WHERE type = 'routing.refresh'`)
	p.go_(lh+"/refresh", vals(), lh+"?refreshing=3")
	assert(t, h.Count(`SELECT count(*) FROM jobs WHERE type = 'routing.refresh'`)-queued == 2, "Refresh all queued wrong count")
	var keys []string
	_ = h.App.DB.R.Select(&keys, `SELECT resource_key FROM jobs WHERE type = 'routing.refresh' ORDER BY resource_key`)
	assert(t, strings.Join(keys, ",") == fmt.Sprintf("service:%d,service:%d,service:%d", a, b, nf), "jobs: %v", keys)
	p.get(lh+"?refreshing=3", "Refreshing 3 services.")
}

func TestCustomServiceNameAndTag(t *testing.T) {
	h, p := newEnv(t)
	p.get("/routing/services/new", `placeholder="" data-slug-of="svc-name"`)
	p.post("/routing/services/custom", vals("name", "My Test Service", "tag", "a b"), 422, `placeholder="my-test-service" data-slug-of="svc-name"`)
	id := mustID(t)(h.Mod.Services.CreateCustom(bg(), services.Custom{Owner: 1, Name: "My Test Service", Tag: "mytest"}, "admin"))
	p.get(path("/routing/services", id), "<h1>My Test Service</h1>", `<p class="sm subtle">Tag <span class="text">mytest</span></p>`)
	lacks(t, p.get(path("/routing/services", h.Custom("mine")), "<h1>mine</h1>"), `<span class="text">mine</span></p>`)
}

func TestRefreshAndRejectionOnServicePage(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("netflix", nfNames(0, 212))
	id := h.Upstream("v2fly:netflix")
	h.List("Main", id)
	h.List("Parents", id)
	href := path("/routing/services", id)
	lacks(t, p.get(href, ">Refresh now<", `action="`+href+`/refresh"`, `data-key="r"`, `id="source-area"`, "Not refreshed yet", ">ok<"), `hx-trigger="every 2s"`)
	loc := p.go_(href+"/refresh", vals(), href+"?refresh=*")
	p.get(loc, "Refresh queued · job #", `hx-get="`+href+`/source?polling=1"`, `hx-trigger="every 2s"`)
	src := h.Login.Get(href+"/source?polling=1", sitetest.HX)
	has(t, src.Body.String(), `hx-trigger="every 2s"`)
	assert(t, src.Header().Get("HX-Refresh") == "", "stopped polling while queued")
	h.Up.V2fly("netflix", nfNames(131, 214))
	h.StartJobs()
	h.Drain()
	src = h.Login.Get(href+"/source?polling=1", sitetest.HX)
	lacks(t, src.Body.String(), "hx-trigger")
	has(t, src.Body.String(), "Last check 2026-10-08 15:00 · fetched ok")
	assert(t, src.Header().Get("HX-Refresh") == "true", "HX-Refresh = %q", src.Header().Get("HX-Refresh"))
	lacks(t, p.get(href, "Today’s snapshot was held back", "It has 83 domains instead of 212: a 61 % drop, above the 50 % safety limit.", "Removed · 131", "Added · 2", "nf-0.com", "nf-212.com", "… 111 more", "Keep 212, dismiss this one", ">Accept anyway…<", "Accept 83 names for netflix?", "Targets of Main and Parents lose 131 names on their next sync.", "Routers keep the 212 domains until you decide.", ">waiting<", "/snapshots/"), "Refresh queued")
	w, _, _ := h.Mod.Refresh.Waiting(bg(), id)
	snap := fmt.Sprintf("%s/snapshots/%d", href, w.ID)
	p.go_(snap+"/dismiss", vals(), href+"?dismissed=1")
	lacks(t, p.get(href+"?dismissed=1", "Dismissed. The next refresh checks again", ">ok<"), "was held back")
	p.go_(snap+"/accept", vals(), href+"?gone=1")
	h.Up.V2fly("netflix", nfNames(131, 215))
	_, err := h.Mod.Refresh.Refresh(bg(), id, false, "admin")
	sitetest.Must(t, err)
	w, _, _ = h.Mod.Refresh.Waiting(bg(), id)
	p.go_(fmt.Sprintf("%s/snapshots/%d/accept", href, w.ID), vals(), href+"?accepted=1")
	p.get(href+"?accepted=1", "netflix now has 84 domains: accepted anyway.")
	acc, _ := h.Mod.Services.Accepted(bg(), id)
	assert(t, acc.Count() == 84 && acc.ForcedBy == events.MemberActor(1), "accepted: %d %q", acc.Count(), acc.ForcedBy)
	h.Up.Fail("/v2fly/data/netflix", http.StatusNotFound)
	_, _ = h.Mod.Refresh.Refresh(bg(), id, false, "admin")
	p.get(href, "Failing · 1 failure in a row · v2fly has no list", ">failing<")
	c := path("/routing/services", h.Custom("mine", "example.com"))
	lacks(t, p.get(c), ">Refresh now<")
	p.postCode(c+"/refresh", vals(), 404)
}

func TestSearchPage(t *testing.T) {
	h, p := newEnv(t)
	p.get("/routing/search", "Search the catalog", "The catalog fills every day at 04:30, or now with Refresh catalog.", ">Refresh catalog<", `action="/routing/catalog/refresh"`, `hx-trigger="input changed delay:300ms`, `name="q"`, "Type part of a name", `name="kind"`, `name="portal"`)
	h.Up.V2fly("apple", "apple.com\nicloud.com\n")
	h.Up.V2fly("pineapple", "pineapple.org\n")
	for i := range 205 {
		h.Up.V2fly(fmt.Sprintf("many-%03d", i), "many.com\n")
	}
	h.Up.Site("main", "apple", "apple.com", "apple.com")
	h.Up.Site("beta", "apple", "icloud.com", "icloud.com")
	loc := p.go_("/routing/catalog/refresh", vals("q", "apple"), "/routing/search?*")
	has(t, loc, "q=apple")
	p.get(loc, "Catalog refresh queued · job #")
	h.StartJobs()
	h.Drain()
	body := p.get("/routing/search?q=apple", "refreshed 2026-10-08 15:00", "All sources", "v2fly · 2", "iplist · 3", ">v2fly:apple<", "list · 2 domains", ">iplist:apple<", "group · 1 site · 1 domains", ">iplist:beta:apple<", "beta, added pinned", ">iplist:apple.com<", "site · group apple", ">not a service<", `data-row="v2fly:apple"`, `href="/routing/services/add?selector=v2fly%3Aapple"`, ">Add to lists…<", `data-key="a"`, ">Preview<", `hx-get="/routing/search/preview?selector=v2fly%3Aapple"`, `data-href="/routing/search?q=apple&amp;selector=v2fly%3Aapple"`)
	lacks(t, body, "The catalog fills", "/routing/discover?website=")
	mustOrder(t, body, ">v2fly:apple<", ">iplist:apple<")
	lacks(t, p.get("/routing/search?q=apple&source=iplist&kind=group", `aria-pressed="true"`, `<option value="group" selected>`, ">iplist:beta:apple<"), ">v2fly:apple<", ">iplist:apple.com<")
	p.hx("/routing/search?q=pine", `id="search-results"`, ">v2fly:pineapple<")
	p.get("/routing/search?q=many", "5 more: type more of the name")
	p.get("/routing/search?q=kinopoisk", "Nothing in the catalog matches “kinopoisk”.", `href="/routing/discover?website=kinopoisk.com"`, "Discover kinopoisk.com…", "opens a browser and lists every domain the site loads")
	p.get("/routing/search?q=kinopoisk.ru", `href="/routing/discover?website=kinopoisk.ru"`, "Discover kinopoisk.ru…")
	p.get("/routing/discover?website=kinopoisk.com", `value="kinopoisk.com"`)
	id := h.Upstream("v2fly:pineapple")
	h.List("Main", id)
	p.get("/routing/search?q=pineapple", ">Main<", fmt.Sprintf(`href="/routing/services/%d"`, id), ">Open service<")
}

func TestPreview(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\nfull:api.openai.com\nregexp:^.*\\.openai\\.com\\.cn$\nkeyword:openai\n")
	p.hx("/routing/search/preview?selector=v2fly:openai", ">v2fly:openai<", "fetched just now · not a service yet", "2 suffix", "1 exact", "2 skipped", ">chatgpt.com<", ">api.openai.com<", ">exact<", "regexp:^.*\\.openai\\.com\\.cn$", "not supported on RouterOS", "keyword:openai", `href="/routing/services/add?selector=v2fly%3Aopenai"`, "creates the service, tag openai", "data-esc")
	p.hx("/routing/search/preview?selector=v2fly:nope", "v2fly has no list", `role="alert"`)
	assert(t, strings.TrimSpace(p.hx("/routing/search/preview")) == "", "empty selector")
	rec := h.Login.Get("/routing/search/preview?selector=v2fly:openai")
	code(t, rec, 303)
	assert(t, rec.Header().Get("Location") == "/routing/search?selector=v2fly%3Aopenai", "no htmx loc = %q", rec.Header().Get("Location"))
	p.get(rec.Header().Get("Location"), "Search the catalog", `id="preview"`, "2 suffix")
	h.List("Main", h.Upstream("v2fly:openai"))
	p.hx("/routing/search/preview?selector=v2fly:openai", "service openai · in Main", ">Open service<")
	h.Up.V2fly("weird", "regexp:^x$\n")
	p.hx("/routing/search/preview?selector=weird", "regexp:^x$", "has no names RouterOS can use")
}

func TestDiscoverPages(t *testing.T) {
	b := discoverytest.New()
	h, p := newEnv(t, routingtest.WithBrowser(b))
	h.Servers.Put(1, "nl-1")
	h.Servers.Put(2, "de-1")
	h.Servers.SetHealth(2, "blocked")
	h.StartJobs()
	h.Up.V2fly("example", "example.com\n")
	mustID(t)(h.Mod.Catalog.RefreshNow(bg(), "admin"))
	h.Drain()
	ex := h.Custom("ex", "example.com")
	h.List("Main", ex)
	p.get("/routing/discover?website=claude.ai", `value="claude.ai"`, `name="via" value="direct" checked`, `value="auto"`, ">through nl-1<", `value="server:2" disabled`, "blocked: can&#39;t be chosen", "Chromium: connected · HeadlessChrome/131", `name="depth" value="5"`, `data-action="discovery.start"`)
	p.post("/routing/discover", vals("website", "203.0.113.5", "via", "direct", "depth", "0"), 422, "Type a website&#39;s name, like claude.ai.")
	page := "https://www.example.com/"
	b.Site(page, "", discovery.Result{
		Title: "Example Domain", Pages: []discovery.Page{{URL: page, Loaded: true, Status: 200, Screenshot: []byte{0xff, 0xd8, 0xff, 0xe0}}},
		Requests: []discovery.Request{
			{URL: page, Host: "www.example.com", Type: "Document", Status: 200},
			{URL: "https://static.example.com/a.js", Host: "static.example.com", Type: "Script", Failed: "net::ERR_CONNECTION_RESET"},
			{URL: "https://www.google-analytics.com/g.js", Host: "www.google-analytics.com", Type: "Script", Status: 200},
			{URL: "https://203.0.113.5/p", Host: "203.0.113.5", Type: "Image", Status: 200},
		},
	})
	release := b.Block()
	defer release()
	run := p.go_("/routing/discover", vals("website", "www.example.com", "via", "direct", "depth", "0"), "/routing/discover/*")
	if !b.Entered(10 * time.Second) {
		t.Fatal("no visit")
	}
	body := p.get(run, `hx-trigger="every 2s"`, run+"/status", ">v2fly:example<", "contains example.com as a suffix", "Visiting…", "Discover</a>", "run #", "registrable domain example.com")
	release()
	for deadline := testwait.Deadline(10 * time.Second); strings.Contains(body, "every 2s") && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		body = p.hx(run + "/status")
	}
	has(t, body, `id="run-areas"`, `id="run-state" hx-swap-oob="true"`, "finished")
	lacks(t, p.get(run, "finished", "Example Domain", run+"/screenshots/1-1.jpg", "loaded · 1 page · 4 requests · 4 hosts", "1 of 4 hosts failed", `name="group" value="example.com" checked`, "first-party", "tracker", "net::ERR_CONNECTION_RESET · 1×", "ex in Main", "IP literals can&#39;t be routed (domains only): 203.0.113.5 · 1 request", `name="group" value="google-analytics.com"`, `name="host" value="static.example.com"`, "Create the service", `value="Example Domain"`, `value="example-domain"`, `name="list" value="1" checked`, `formaction="`+run+`/add"`, `data-key=" "`, "data-enter", "/routing/services/add?selector=v2fly%3Aexample"), "every 2s", `name="group" value="google-analytics.com" checked`)
	shot := h.Login.Get(run + "/screenshots/1-1.jpg")
	assert(t, shot.Code == 200 && shot.Header().Get("Content-Type") == "image/jpeg" && shot.Body.Len() == 4, "screenshot: %d %s len=%d", shot.Code, shot.Header().Get("Content-Type"), shot.Body.Len())
	p.getCode(run+"/screenshots/..%2F..%2Fproxier.db", 404)
	p.post(run+"/create", vals("name", "Example", "tag", "example-site", "list", "1"), 422, "Tick at least one domain.")
	p.go_(run+"/create", vals("name", "Example", "tag", "example-site", "list", "1", "group", "example.com", "host", "www.google-analytics.com"), "/routing/services/*")
	it, err := h.Mod.Services.ByTag(bg(), "example-site", access.All)
	assert(t, err == nil && it.Origin == "discovery", "created: %+v %v", it, err)
	p.go_(run+"/add", vals("service", i64s(ex), "host", "static.example.com"), "/routing/services/"+i64s(ex)+"?saved=1")
	assert(t, p.go_(run+"/again", vals("via", "server:1"), "/routing/discover/*") != run, "again stayed on %s", run)
	p.postCode(run+"/again", vals("via", "server:2"), 422)
	h.Drain()
	p.get("/routing/discover", "Recent runs", ">www.example.com<", "· nl-1 ·", `class="bold cut" title="www.example.com">www.example.com</a>`, `<span class="sm subtle cut run-line" title="run #2 · nl-1 · `)
	p.getCode("/routing/discover/999", 404)
}

func TestDiscoverVisitSummaries(t *testing.T) {
	b := discoverytest.New()
	h, p := newEnv(t, routingtest.WithBrowser(b))
	h.Servers.Put(1, "fi-9")
	h.StartJobs()
	const page = "https://example.com/"
	b.Site(page, "", discovery.Result{
		Pages:    []discovery.Page{{URL: page, Error: "net::ERR_TIMED_OUT"}},
		Requests: []discovery.Request{{URL: page, Failed: "net::ERR_TIMED_OUT"}},
	})
	b.Site(page, "fi-9", discovery.Result{
		Pages:    []discovery.Page{{URL: page, Loaded: true}},
		Requests: []discovery.Request{{URL: page, Status: 200}},
	})
	run := p.goS(h, "/routing/discover", vals("website", page, "via", "auto", "depth", "0"), "/routing/discover/*")
	for _, body := range []string{p.get(run), p.hx(run + "/status")} {
		has(t, body,
			`finished</span></span><span class="subtle"> `,
			`direct, from home</span></span><span class="subtle"> the page never loaded: net::ERR_TIMED_OUT`,
			"1 host failed · repeated through fi-9",
			`through fi-9</span></span><span class="subtle"> loaded · 1 page · 1 request · 1 host`)
	}

	// A browser error before the first request leaves no failed hosts to count.
	run = p.goS(h, "/routing/discover", vals("website", "empty.example", "via", "auto", "depth", "0"), "/routing/discover/*")
	p.get(run, ">repeated through fi-9<")
	sitetest.Must(t, h.App.Auth.SetLanguage(t.Context(), 1, "ru"))
	p.hx(run+"/status", `напрямую, из дома</span></span><span class="subtle"> страница`, ">повторено через fi-9<")
}

func TestListPages(t *testing.T) {
	h, p := newEnv(t)
	h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	anthropic, mine := h.Upstream("anthropic"), h.Custom("mine", "claude.ai", "example.com")
	main := h.List("Main", anthropic, mine)
	h.List("Parents")
	h.Exec(`UPDATE routing_snapshots SET suffix = 'anthropic.com' || char(10) || 'claude.ai' || char(10) || 'proxier.test', suffix_count = 3 WHERE service_id = ? AND status = 'accepted'`, anthropic)
	p.get("/routing/lists", "Routing lists", "A list is an ordered set of services.", `href="/routing/lists/new"`, `data-key="n"`, ">Main<", "default for new targets", ">Parents<", `href="/routing/lists/1"`, "▲ 1 warning", ">none<", "2 lists", ">List<", ">Services<", ">Domains<", ">Targets<", ">Warnings<", fmt.Sprintf(`data-href="/routing/lists/%d" data-page-keys="e x"`, main))
	lacks(t, p.get(path("/routing/lists", main), "<h1>Main</h1>", "2 services · 3 domains · default for new targets", `href="/routing/lists/1/add"`, "Services, in order", "a domain belongs to the first service that has it", "data-sortable", fmt.Sprintf(`data-sort-id="%d"`, anthropic), fmt.Sprintf(`data-sort-id="%d"`, mine), "data-sort-handle", `data-key="J"`, `data-key="K"`, "data-row-only", "data-sortable-form", fmt.Sprintf(`name="order" value="%d,%d"`, anthropic, mine), "v2fly:anthropic", "Targets · 0", "No routers, Shadowrocket configs or Mihomo configs follow Main yet.", "Warnings · 1", "v2fly:anthropic has proxier.test, which covers nl-1.hosts.proxier.test (nl-1): left out of what targets get.", "Actions", "Rename…", "Delete…", "The default list can&#39;t be deleted.", "Activity", "Added anthropic", "Added mine", `data-action="lists.delete" data-key="x">`, `data-action="lists.rename" data-key="e">`, fmt.Sprintf(`data-action="lists.remove.%d" data-key="x" data-row-only data-dialog-open=`, anthropic), `2 <span class="subtle">/ 3</span>`, `1 <span class="subtle">/ 2</span>`), `action="/routing/lists/1/default"`)
	p.get("/routing/lists/2", "No services yet. Targets following Parents get nothing from Proxier.", `action="/routing/lists/2/default"`)
	p.get("/routing/lists/new", "New routing list", `name="name"`, `name="description"`)
	p.post("/routing/lists", vals("name", "Main"), 422, "Another list has this name.")
	p.go_("/routing/lists", vals("name", "Office", "description", "the office router"), "/routing/lists/3")
	p.get("/routing/lists/3/edit", "Rename Office", `value="Office"`, "the office router")
	p.go_("/routing/lists/3/edit", vals("name", "Work", "description", ""), "")
	p.go_("/routing/lists/3/default", nil, "")
	p.get("/routing/lists/3", "<h1>Work</h1>", "default for new targets", "Made Work the default")
	p.getCode("/routing/lists/99", 404)
	p.get("/activity?subject=routing_list:3", `href="/routing/lists/3"`)
}

func TestListActions(t *testing.T) {
	h, p := newEnv(t)
	a, b, c := h.Custom("a", "a.com"), h.Custom("b", "b.com"), h.Custom("c", "c.com")
	h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
	bad := h.Custom("bad", "proxier.test")
	move := func(id int64, dir string, want ...string) string {
		return p.postHX(fmt.Sprintf("/routing/lists/1/services/%d/move", id), vals("dir", dir), 200, want...)
	}
	p.get("/routing/lists/1/add", "Add services to Main", `name="service"`, ">a<", ">b<", ">c<", ">bad<", "Or add a new one", `name="lists" value="1"`)
	lacks(t, p.get("/routing/lists/1/add?q=ba", ">bad<"), `title="a">a<`, `title="c">c<`)
	p.go_("/routing/lists/1/services", vals("service", i64s(c), "service", i64s(a), "service", i64s(b)), "/routing/lists/1?added=3")
	expectOrder(t, h, 1, "a,b,c")
	p.get("/routing/lists/1?added=3", "Added 3 services.")
	p.post("/routing/lists/1/services", vals("service", i64s(bad)), 422, "Adding proxier.test would cover nl-1.hosts.proxier.test, the hostname of nl-1. It wasn&#39;t saved.", fmt.Sprintf(`value="%d" checked`, bad))
	move(c, "up", `id="members-area"`, fmt.Sprintf(`data-sort-id="%d" data-hint="J K move c down · up" data-href="/routing/services/%d" data-cursor`, c, c))
	expectOrder(t, h, 1, "a,c,b")
	p.go_(fmt.Sprintf("/routing/lists/1/services/%d/move", c), vals("dir", "down"), "")
	p.postHX("/routing/lists/1/services/order", vals("order", fmt.Sprintf("%d,%d,%d", c, b, a)), 200)
	expectOrder(t, h, 1, "c,b,a")
	p.postHX("/routing/lists/1/services/order", vals("order", fmt.Sprintf("%d,%d", a, b)), 200, "The services changed meanwhile")
	expectOrder(t, h, 1, "c,b,a")
	p.postCode("/routing/lists/1/services/order", vals("order", "x"), http.StatusConflict)
	p.go_(fmt.Sprintf("/routing/lists/1/services/%d/remove", b), nil, "")
	expectOrder(t, h, 1, "c,a")
	p.postHX(fmt.Sprintf("/routing/lists/1/services/%d/remove", b), vals(), 200, "The services changed meanwhile")
	h.List("Parents")
	p.get(path("/routing/services", b)+"/lists", "Add b to lists", ">Main<", ">Parents<", "in no list")
	p.go_(path("/routing/services", b)+"/lists", vals("list", "2"), "")
	expectOrder(t, h, 2, "b")
	p.postCode(path("/routing/services", bad)+"/lists", vals("list", "2"), 422)
}

func TestUndoReorder(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("youtube", "youtube.com\ngooglevideo.com\nytimg.com\n")
	h.Up.V2fly("google", "google.com\ngooglevideo.com\nytimg.com\n")
	yt, g := h.Upstream("youtube"), h.Upstream("google")
	h.List("Main", g, yt)
	h.Exec(`INSERT INTO routing_routers (name, list_id, state, host, ssh_user, created_by, created_at) VALUES ('Home', 1, 'active', '192.168.88.1', 'proxier', 'admin', '2026-10-08T12:00:00.000Z')`)
	updated := func() int { return len(h.Events("routing.list_updated")) }
	n := updated()
	move := func(id int64, dir string, want ...string) string {
		return p.postHX(fmt.Sprintf("/routing/lists/1/services/%d/move", id), vals("dir", dir), 200, want...)
	}
	move(yt, "up", "Moved youtube above google", "2 domains change owner (googlevideo.com, ytimg.com).", "Home re-sync.", `data-key="u"`, ">Undo", fmt.Sprintf(`name="order" value="%d,%d"`, g, yt), fmt.Sprintf(`name="expect" value="%d,%d"`, yt, g))
	expectOrder(t, h, 1, "youtube,google")
	assert(t, updated() == n+1, "events = %d, want %d", updated(), n+1)
	undoForm := vals("order", fmt.Sprintf("%d,%d", g, yt), "expect", fmt.Sprintf("%d,%d", yt, g))
	p.postHX("/routing/lists/1/services/order", undoForm, 200, "Moved google above youtube", "2 domains change owner", ">Undo")
	expectOrder(t, h, 1, "google,youtube")
	assert(t, updated() == n+2, "events = %d, want %d", updated(), n+2)
	move(g, "down")
	move(g, "up")
	lacks(t, p.postHX("/routing/lists/1/services/order", undoForm, 200, "The services changed meanwhile"), ">Undo")
	a := h.Custom("a", "a.com")
	h.List("Main", a)
	move(a, "up", "Moved a above youtube", "No domain changes owner.")
}

func TestDeleteListPage(t *testing.T) {
	h, p := newEnv(t)
	lacks(t, p.get("/routing/lists/1/delete", "Delete Main", "The default list can&#39;t be deleted. Make another list the default first."), `action="/routing/lists/1/delete"`)
	p.postCode("/routing/lists/1/delete", nil, http.StatusConflict)
	mine := h.Custom("mine", "example.com")
	parents := h.List("Parents", mine)
	h.Exec(`INSERT INTO routing_routers (name, list_id, state, host, ssh_user, created_by, created_at) VALUES ('Home', ?, 'active', '192.168.88.1', 'proxier', 'admin', '2026-10-08T12:00:00.000Z')`, parents)
	dp := path("/routing/lists", parents) + "/delete"
	p.get(dp, "1 target follows Parents. Move it to another list in the same step.", ">Home<", `name="move_to"`, `<option value="1" selected>Main</option>`, "Move and delete Parents")
	p.postCode(dp, nil, http.StatusConflict)
	p.go_(dp, vals("move_to", "1"), "/routing/lists")
	p.get("/routing/lists/1", "Targets · 1", ">Home<")
	other := h.List("Other", mine)
	dp = path("/routing/lists", other) + "/delete"
	p.get(dp, "Delete Other? Its 1 service stays; only the list goes.", "Delete Other")
	p.go_(dp, nil, "")
	p.getCode(path("/routing/lists", other), 404)
}

func TestOwnershipOnServicePages(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.Up.V2fly("openai", "openai.com\nfull:chatgpt.com\n")
	h.List("Parents")
	p.get("/routing/services/add", "Add to routing lists", `name="lists" value="1" checked`, `name="lists" value="2">`)
	p.go_("/routing/services", vals("selector", "anthropic", "lists", "1"), "/routing/services/1?added=1")
	expectOrder(t, h, 1, "anthropic")
	p.go_("/routing/services", vals("selector", "openai", "lists", "2", "from_list", "1"), "/routing/lists/2?added=1")
	mine := h.Custom("mine", "claude.ai", "full:console.anthropic.com", "full:anthropic.com", "example.com", "full:api.openai.com", "openai.com")
	h.List("Main", mine)
	h.List("Parents", mine)
	mp := path("/routing/services", mine)
	p.get(mp, "in Main and Parents", "Main #2 · Parents #2", "Not installed in Main: 2 names", "Not installed in Parents: 1 name", "owned by anthropic (first in Main)", "anthropic has it as a suffix", `href="`+mp+`/lists"`, "Add to lists…")
	ebody := p.get(mp+"/edit", "Saving changes what the targets of Main and Parents get.")
	for dom, want := range map[string]string{
		"claude.ai": "cover-hint: not installed in Main: anthropic has it", "anthropic.com": "cover-hint: not installed in Main: anthropic has it",
		"openai.com": "cover-hint: not installed in Parents: openai has it", "console.anthropic.com": "subtle: installed; also covered by anthropic in Main",
		"api.openai.com": "subtle: installed; also covered by openai in Parents", "example.com": "",
	} {
		cell, got := sitetest.Between(ebody, `value="`+dom+`"`, `<span class="inline-fields"`), ""
		if span := sitetest.Between(cell, `<span class="sm wrap `, "</span>"); span != "" {
			cls, text, _ := strings.Cut(span, `">`)
			got = cls + ": " + text
		}
		assert(t, got == want, "%s: hint %q, want %q", dom, got, want)
	}
	h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
	p.post(mp+"/edit", editForm("save", "example.com", "proxier.test"), 422, "Adding proxier.test would cover nl-1.hosts.proxier.test, the hostname of nl-1.", `value="proxier.test"`)
	p.get(mp+"/remove", `href="/routing/lists/1"`, `href="/routing/lists/2"`)
	p.get("/routing/services", "Main, Parents", "in Main", "in Parents", "Not in any list · 0")
	h.Custom("free")
	lacks(t, p.get("/routing/services?list=none", ">free<", "Not in any list · 1"), ">mine<")
	lacks(t, p.get("/routing/services?list=2", ">openai<"), ">anthropic<")
}

func TestListEventsInActivity(t *testing.T) {
	h := routingtest.New(t)
	yt := h.Custom("youtube", "youtube.com")
	id := mustID(t)(h.Mod.Lists.Create(bg(), 1, "Spare", "", "admin"))
	sitetest.Must(t, h.Mod.Lists.Add(bg(), id, access.All, []int64{yt}, "admin"))
	sitetest.Must(t, h.Mod.Lists.Remove(bg(), id, access.All, yt, "admin"))
	_, err := h.Mod.Lists.Edit(bg(), id, access.All, "Spare", "for trips", "admin")
	sitetest.Must(t, err)
	sitetest.Must(t, h.Mod.Lists.MakeDefault(bg(), id, access.All, "admin"))
	body := strings.Join(strings.Fields(h.Login.MustGet("/activity?module=routing")), " ")
	link := fmt.Sprintf(`<a href="/routing/lists/%d" class="text">Spare</a>`, id)
	has(t, body, "Created routing list "+link+" </span>", "Added youtube to routing list "+link+" </span>", "Took youtube out of routing list "+link+" </span>", "Changed the description of routing list "+link+" </span>", "Made routing list "+link+" the default</span>")
	lacks(t, body, "Changed routing list", "Spare "+link, link+" "+link)
}

func TestListPagesSayThingsOnce(t *testing.T) {
	h, p := newEnv(t)
	h.Custom("mine", "example.com")
	body := strings.Join(strings.Fields(p.get("/routing/lists/1/add")), " ")
	row := regexp.MustCompile(`<label class="row pick">.*?</label>`).FindString(body)
	assert(t, row != "" && strings.Count(row, ">custom<") == 1 && strings.Contains(row, ">1 domain<"), "the custom row: %s", row)
	has(t, body, `placeholder="Tag or selector"`)
	p.get("/routing/lists", `<span class="pc-hide-s">0</span><span class="pc-show-s">0 services</span>`, `<span class="pc-show-s">0 domains</span>`)
}

func TestImportPages(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.Up.V2fly("youtube", "youtube.com\n")
	list := h.Up.File("mtvpn-main.txt", "v2fly:youtube\nx=ftp://example.com/a\n")
	text := "services:\n  - anthropic\nservice_lists:\n  - " + list + "\nshadowrocket_base: " + h.Up.File("base.conf", srBase) + "\nshadowrocket_password: hunter2\n"
	p.get("/routing/lists", `href="/routing/import"`, "Import from mtvpn…")
	sitetest.AssertNoInline(t, "paste", p.get("/routing/import", "Import from mtvpn", "Moves your mtvpn.yaml setup in once.", "1 · Paste", "2 · Preview", "3 · Result", `name="text"`, `name="file"`, `aria-current="step"`))
	has(t, mustUpload(t, h.Login, "/routing/import", vals("text", "services\n"), nil, 422, ""), "Line 1 is not &#39;key: value&#39;.")
	mustUpload(t, h.Login, "/routing/import", vals(), map[string]sitetest.File{"file": {Name: "mtvpn.yaml", Data: []byte(text)}}, 303, "/routing/import/1")
	body := p.get("/routing/import/1", "3 selectors · 2 new · 0 already exist, reused · 1 can&#39;t be read", "ignored keys: shadowrocket_password · never stored", "v2fly:anthropic", "tag anthropic", "mtvpn-main.txt", "can&#39;t be read", `name="include" value="0" checked`, `name="list"`, "shadowrocket_base found · 6 lines, has a [Rule] section", `name="config_create" value="1" checked`, `value="iphone"`, "Import 2 services and 1 config", "Main&#39;s targets re-sync after the import.")
	lacks(t, body, "hunter2")
	sitetest.AssertNoInline(t, "preview", body)
	form := vals("include", "0", "include", "1", "list", "1", "config_create", "1", "config_name", "iphone", "config_list", "1")
	p.go_("/routing/import/1", form, "")
	p.get("/routing/import/1", "Importing…", `hx-get="/routing/import/1/status"`, `hx-trigger="every 2s"`, "Resolve and create services")
	rec := h.Login.Get("/routing/import/1/status", sitetest.HX)
	assert(t, rec.Code == 200 && rec.Header().Get("Hx-Refresh") == "", "running status: %d %v", rec.Code, rec.Header())
	h.StartJobs()
	h.Drain()
	assert(t, h.Login.Get("/routing/import/1/status", sitetest.HX).Header().Get("Hx-Refresh") == "true", "poll doesn't reload after end")
	p.get("/routing/import/1", "Created 2 · reused 0 · converted 0 · skipped 0", `href="/routing/services/1"`, "anthropic", "youtube", "Created iphone.", `href="/routing/shadowrocket/1"`, "Point Shadowrocket at the new URL:", "Add your routers")
	p.go_("/routing/import/1", form, "")
	p.get("/routing/lists/1", "Targets · 1", ">iphone<", "never fetched")
	p.getCode("/routing/import/99", 404)
}
