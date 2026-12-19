package pages_test

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestServicesList(t *testing.T) {
	h := routingtest.New(t)
	sitetest.MustContain(t, h.Login.MustGet("/routing/services"), "A service is a named set of domains from one source", `href="/routing/services/add"`, `href="/routing/services/new"`)

	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nfull:api.anthropic.com\n")
	h.Up.Site("main", "video", "youtube.com", "youtube.com")
	h.Upstream("anthropic")
	h.Upstream("iplist:youtube.com")
	h.Custom("mine", "example.com")
	h.Exec(`UPDATE routing_services SET origin = 'discovery' WHERE id = ?`, h.Custom("discovered", "disc.example.com"))

	body := h.Login.MustGet("/routing/services")
	sitetest.MustContain(t, body, "4 services · 2 custom", ">anthropic<", "v2fly:anthropic", ">v2fly<", "2 + 1", "added 8 Oct", ">ok<",
		">mine<", ">custom<", "saved 8 Oct", ">youtube.com<", "iplist:youtube.com", "1–4 of 4", `aria-pressed="true"`, ">discovered<", "from Discover", `name="source"`, `name="list"`)
	sitetest.MustNotContain(t, body, "+ 0", `title="custom"`)
	mustOrder(t, body, ">anthropic<", ">youtube.com<")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services?state=ok"), `<input type="hidden" name="state" value="ok">`, `data-key="c"`)
	custom := h.Login.MustGet("/routing/services?source=custom")
	sitetest.MustContain(t, custom, ">mine<")
	sitetest.MustNotContain(t, custom, ">anthropic<")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services?source=url"), "No service matches these filters.")

	for i := range 50 {
		h.Custom(fmt.Sprintf("c%02d", i))
	}
	sitetest.MustContain(t, h.Login.MustGet("/routing/services"), "1–50 of 54", `href="/routing/services?page=2"`)
	sitetest.MustContain(t, h.Login.MustGet("/routing/services?page=2"), "51–54 of 54", ">youtube.com<")
}

func TestAddServicePage(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/add"), `placeholder="v2fly:anthropic"`, "a bare name means v2fly:")

	for sel, want := range map[string]string{
		"": "Type a selector.", "foo:bar": "Unknown source &#39;foo&#39;", "iplist:alpha:apple": "iplist has no portal &#39;alpha&#39;",
		"ftp://x/y": "Only http:// and https:// addresses", "https://x/.txt": "Can&#39;t make a tag from this URL",
		"v2fly:nosuchlist": "v2fly has no list &#39;nosuchlist&#39;.", h.Up.URL() + "/files/gone.txt": "/files/gone.txt: HTTP 404",
	} {
		sitetest.MustContain(t, h.Login.MustPost("/routing/services", url.Values{"selector": {sel}}, 422), want)
	}

	h.Login.MustRedirect("/routing/services", url.Values{"selector": {"anthropic"}}, "/routing/services/1?added=1")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1?added=1"), "Added anthropic: 2 names.")

	h.Up.Site("main", "ai", "anthropic", "anthropic.com")
	sitetest.MustContain(t, h.Login.MustPost("/routing/services", url.Values{"selector": {"iplist:anthropic"}}, 200),
		"anthropic already exists", "v2fly:anthropic", "in no list", `action="/routing/services/1/switch"`, `value="iplist:anthropic"`, "Switch anthropic to iplist:anthropic")
	h.Login.MustRedirect("/routing/services/1/switch", url.Values{"selector": {"iplist:anthropic"}}, "")
	if it, _ := h.Mod.Services.Get(bg(), 1, access.All); it.Selector != "iplist:anthropic" {
		t.Errorf("switch: %s", it.Selector)
	}
	sitetest.MustContain(t, h.Login.MustPost("/routing/services/1/switch", url.Values{"selector": {"iplist:claude.ai"}}, 422),
		"A switch keeps the tag: iplist:claude.ai has tag claude.ai, not anthropic.")
}

func TestServicePage(t *testing.T) {
	h := routingtest.New(t)
	var b strings.Builder
	b.WriteString("netflix.com\nfull:api.netflix.com\nfull:www.netflix.com\nregexp:^x$\nkeyword:nflx\n")
	for i := range 60 {
		fmt.Fprintf(&b, "n%02d.nflxvideo.net\n", i)
	}
	h.Up.V2fly("netflix", b.String())
	id := h.Upstream("netflix")
	body := h.Login.MustGet("/routing/services/1")
	sitetest.MustContain(t, body, "<h1>netflix</h1>", "v2fly:netflix · tag netflix · in no list", "63 · 61 suffix, 2 exact · 2 skipped",
		"api.netflix.com", "under netflix.com", "1–50 of 63", "regexp:^x$", "not supported on RouterOS",
		"Selector", "Last accepted", `href="/routing/services/1/switch"`, `href="/routing/services/1/remove"`,
		"Added service netflix (v2fly)", `href="/routing/services/1/snapshots/1"`, ">accepted<")
	sitetest.MustNotContain(t, body, `href="/routing/services/1/edit"`)

	frag := h.Login.MustGet("/routing/services/1/domains?q=API", sitetest.HX)
	sitetest.MustContain(t, frag, "api.netflix.com")
	sitetest.MustNotContain(t, frag, "n05.nflxvideo.net", "<html")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1/domains?page=2", sitetest.HX), "51–63 of 63", "www.netflix.com")
	rec := h.Login.Get("/routing/services/1/domains?q=api")
	sitetest.ExpectCode(t, rec, 303)
	if loc := rec.Header().Get("Location"); loc != "/routing/services/1?q=api#domains" {
		t.Errorf("without htmx: %s", loc)
	}
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1?q=api"), "1–1 of 1")

	h.Up.File("netflix.txt", "netflix.com\nnew.netflix.com\n")
	sitetest.Must(t, h.Mod.Services.Switch(bg(), id, access.All, "netflix="+h.Up.URL()+"/files/netflix.txt", "admin"))
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1"), `href="/routing/services/1/snapshots/2"`, ">superseded<", "+1 −62", "Switched source from v2fly:netflix to netflix=")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1/snapshots/2"), "Added · 1", "Removed · 62", "api.netflix.com", "n00.nflxvideo.net", "against the snapshot of")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1/snapshots/1"), "Added · 63", "the first snapshot")
	sitetest.ExpectCode(t, h.Login.Get("/routing/services/1/snapshots/99"), 404)

	cid := h.Custom("mine", "example.com")
	cpath := path("/routing/services", cid)
	sitetest.MustContain(t, h.Login.MustGet(cpath), "custom · tag mine · in no list", `href="`+cpath+`/edit"`, "Saved domains (+1 −0)")
	h.Exec(`INSERT INTO routing_list_services (list_id, service_id, position, added_at) VALUES (1, ?, 1, '2026-10-08T12:00:00.000Z')`, cid)
	sitetest.MustContain(t, h.Login.MustGet(cpath+"/remove"), "Take it out of Main first", "disabled")
	sitetest.ExpectCode(t, h.Login.Post(cpath+"/remove", nil), http.StatusConflict)
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1/remove"), "Its snapshot history goes too. It is in no routing list")
	h.Login.MustRedirect("/routing/services/1/remove", nil, "/routing/services")
	sitetest.ExpectCode(t, h.Login.Get("/routing/services/1"), 404)
}

func editForm(op string, rows ...string) url.Values {
	v := url.Values{"name": {"mine"}, "tag": {"mine"}, "description": {""}, "rows": {fmt.Sprint(len(rows))}, "op": {op}}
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

func TestEditor(t *testing.T) {
	h := routingtest.New(t)
	id := h.Custom("mine", "example.com")
	ep := path("/routing/services", id) + "/edit"
	sitetest.MustContain(t, h.Login.MustGet(ep), "Domains · 1", `value="example.com"`, "Paste many", "Save 1 domain", `name="rows" value="1"`)

	f := editForm("preview", "example.com")
	f.Set("paste", "https://www.kinopoisk.ru/film/1\n*.hd.kinopoisk.ru\nfull:api.ott.kinopoisk.ru\nkinopoisk.ru\nКинопоиск.рф\n93.158.134.11\napi.example.com\nexample.com")
	body := h.Login.MustPost(ep, f, 200)
	sitetest.MustContain(t, body, "+6 added · 1 merged · 1 refused", "merged: example.com was there twice", "punycode: кинопоиск.рф → xn--h1aaecngahu.xn--p1ai",
		"refused: 93.158.134.11 is an IP address", "Add 6 to the table", "Domains · 1", `name="rows" value="1"`, "https://www.kinopoisk.ru/film/1")
	sitetest.MustNotContain(t, body, "goes under")

	f.Set("op", "add")
	body = h.Login.MustPost(ep, f, 200, sitetest.HX)
	sitetest.MustContain(t, body, "Domains · 7", `name="rows" value="7"`, `value="kinopoisk.ru"`, `value="www.kinopoisk.ru"`, `value="api.ott.kinopoisk.ru"`, `value="api.example.com"`, `value="xn--h1aaecngahu.xn--p1ai"`, "кинопоиск.рф")
	sitetest.MustNotContain(t, body, "<html", "https://www.kinopoisk.ru/film/1")
	if n := strings.Count(body, `<span class="mark" aria-hidden="true">+</span>`); n != 6 {
		t.Errorf("%d new rows, want 6", n)
	}
	if rows, _ := h.Mod.Services.CustomRows(bg(), id); len(rows) != 1 {
		t.Error("Add to the table saved")
	}

	body = h.Login.MustPost(ep, editForm("remove-2", "example.com", "one.org", "two.org"), 200)
	sitetest.MustContain(t, body, "Domains · 2", `value="two.org"`)
	sitetest.MustNotContain(t, body, `value="one.org"`)

	f = editForm("save", "example.com", "1.2.3.4", "fine.org")
	sitetest.MustContain(t, h.Login.MustPost(ep, f, 422), "Nothing was saved", "is an IP address; services hold domains only", `value="1.2.3.4"`, `value="fine.org"`)
	sitetest.MustContain(t, h.Login.MustPost(ep, f, 200, sitetest.HX), "is an IP address")
	if rows, _ := h.Mod.Services.CustomRows(bg(), id); len(rows) != 1 {
		t.Error("a refused save wrote")
	}

	f = editForm("save", "example.com", "=other.org", "other.org")
	f.Set("note.3", "the other one")
	loc := h.Login.MustRedirect(ep, f, fmt.Sprintf("/routing/services/%d?saved=1&merged=1", id))
	if rows, _ := h.Mod.Services.CustomRows(bg(), id); len(rows) != 2 || rows[1] != (services.DomainRow{Domain: "other.org", Note: "the other one"}) {
		t.Errorf("saved: %+v", rows)
	}
	sitetest.MustContain(t, h.Login.MustGet(loc), "Saved mine: 2 names. 1 row was merged into another.", "the other one")
	sitetest.ExpectCode(t, h.Login.Get("/routing/services/999/edit"), 404)
}

func TestNoInlineStyleOrScript(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("anthropic", "anthropic.com\nregexp:x\n")
	h.Upstream("anthropic")
	h.Custom("mine", "example.com", "пример.рф")
	f := editForm("preview", "example.com")
	f.Set("paste", "1.2.3.4\nb.com")
	pages := map[string]string{
		"list": h.Login.MustGet("/routing/services"), "add": h.Login.MustGet("/routing/services/add"),
		"taken": h.Login.MustPost("/routing/services", url.Values{"selector": {"anthropic"}}, 200), "new": h.Login.MustGet("/routing/services/new"),
		"service": h.Login.MustGet("/routing/services/1"), "custom": h.Login.MustGet("/routing/services/2"),
		"editor": h.Login.MustGet("/routing/services/2/edit"), "preview": h.Login.MustPost("/routing/services/2/edit", f, 200),
		"switch": h.Login.MustGet("/routing/services/1/switch"), "diff": h.Login.MustGet("/routing/services/1/snapshots/1"),
		"remove": h.Login.MustGet("/routing/services/1/remove"), "search": h.Login.MustGet("/routing/search?q=anthropic&selector=v2fly:anthropic"),
		"drawer":  "<div>" + h.Login.MustGet("/routing/search/preview?selector=v2fly:anthropic", sitetest.HX) + "</div>",
		"routing": h.Login.MustGet("/settings/routing"),
	}
	h.Up.V2fly("anthropic", "")
	_, err := h.Mod.Refresh.Refresh(bg(), 1, false, "admin")
	sitetest.Must(t, err)
	pages["rejected"] = h.Login.MustGet("/routing/services/1")
	sitetest.MustContain(t, pages["rejected"], "was held back")
	for name, body := range pages {
		if len(body) < 50 {
			t.Errorf("%s: empty page", name)
		}
		sitetest.AssertNoInline(t, name, body)
	}
}

func TestStatesOnListPages(t *testing.T) {
	h := routingtest.New(t)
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

	body := h.Login.MustGet("/routing/services")
	sitetest.MustContain(t, body, "4 services · 1 custom · refreshed daily at 04:00 · 1 snapshot waiting · 1 failing",
		">waiting<", ">failing<", ">ok<", "ok · 2", "waiting · 1", "failing · 1", `href="/routing/services?state=waiting"`, `data-key="r"`, `name="from" value="list"`)
	if n := strings.Count(body, `data-key="r"`); n != 3 {
		t.Errorf("%d refresh buttons, want 3", n)
	}
	w := h.Login.MustGet("/routing/services?state=waiting")
	sitetest.MustContain(t, w, ">netflix<", `href="/routing/services"`)
	sitetest.MustNotContain(t, w, ">mine<", `"/routing/services/1"`)

	h.Login.MustRedirect(path("/routing/services", a)+"/refresh", url.Values{"from": {"list"}}, "/routing/services?refreshed=a")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services?refreshed=a"), "Refresh of a queued.")

	lh := path("/routing/lists", main)
	sitetest.MustContain(t, h.Login.MustGet(lh),
		"Rejected snapshot · v2fly:netflix: a refresh lost 60 % of its domains (212 → 83). Targets keep the old 212 until you decide.",
		"Refresh failing · v2fly:b: 1 failure in a row, HTTP 502", fmt.Sprintf(`href="/routing/services/%d"`, nf), ">waiting<", ">failing<", ">Refresh all<", `action="`+lh+`/refresh"`)
	queued := h.Count(`SELECT count(*) FROM jobs WHERE type = 'routing.refresh'`)
	h.Login.MustRedirect(lh+"/refresh", url.Values{}, lh+"?refreshing=3")
	if n := h.Count(`SELECT count(*) FROM jobs WHERE type = 'routing.refresh'`); n-queued != 2 {
		t.Errorf("Refresh all queued %d new jobs", n-queued)
	}
	var keys []string
	_ = h.App.DB.R.Select(&keys, `SELECT resource_key FROM jobs WHERE type = 'routing.refresh' ORDER BY resource_key`)
	if strings.Join(keys, ",") != fmt.Sprintf("service:%d,service:%d,service:%d", a, b, nf) {
		t.Errorf("jobs: %v", keys)
	}
	sitetest.MustContain(t, h.Login.MustGet(lh+"?refreshing=3"), "Refreshing 3 services.")
}

func TestCustomServiceNameAndTag(t *testing.T) {
	h := routingtest.New(t)
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/new"), `placeholder="" data-slug-of="svc-name"`)
	sitetest.MustContain(t, h.Login.MustPost("/routing/services/custom", url.Values{"name": {"My Test Service"}, "tag": {"a b"}}, 422), `placeholder="my-test-service" data-slug-of="svc-name"`)
	id := mustID(t)(h.Mod.Services.CreateCustom(bg(), services.Custom{Owner: 1, Name: "My Test Service", Tag: "mytest"}, "admin"))
	sitetest.MustContain(t, h.Login.MustGet(path("/routing/services", id)), "<h1>My Test Service</h1>", `<p class="sm subtle">Tag <span class="text">mytest</span></p>`)
	body := h.Login.MustGet(path("/routing/services", h.Custom("mine")))
	sitetest.MustContain(t, body, "<h1>mine</h1>")
	sitetest.MustNotContain(t, body, `<span class="text">mine</span></p>`)
}
