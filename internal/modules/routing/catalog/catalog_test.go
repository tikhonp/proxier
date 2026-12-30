package catalog_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

func search(t *testing.T, h *routingtest.Harness, q catalog.Query) []catalog.Result {
	t.Helper()
	if q.Scope == (access.Scope{}) {
		q.Scope = access.All
	}
	res, _, err := h.Mod.Catalog.Search(bg, q)
	sitetest.Must(t, err)
	return res
}
func selectors(res []catalog.Result) []string {
	return store.Map(res, func(r catalog.Result) string { return r.Selector + "/" + r.Kind })
}
func fixture(h *routingtest.Harness) {
	h.Up.V2fly("apple", "apple.com\nicloud.com\nfull:www.apple.com @cn\nregexp:^.*\\.apple\\.com\\.cn$\n")
	h.Up.V2fly("apple-cn", "include:apple @cn\napple.cn\n")
	h.Up.V2fly("pineapple", "pineapple.org\n")
	h.Up.V2fly("netflix", "netflix.com\nnflxvideo.net\n")
	h.Up.Site("main", "apple", "apple.com", "apple.com", "icloud.com")
	h.Up.Site("main", "apple", "itunes.com", "itunes.com")
	h.Up.Site("main", "video", "youtube.com", "youtube.com", "ytimg.com")
	h.Up.Site("beta", "apple", "apple-dns.net", "apple-dns.net")
	h.Up.Site("russia", "media", "kinopoisk.ru", "kinopoisk.ru")
}

func TestCatalogRowsAndGenerations(t *testing.T) {
	h := routingtest.New(t)
	fixture(h)
	h.RefreshCatalog()
	sel := func(q string) (out []string) { sitetest.Must(t, h.App.DB.R.Select(&out, q)); return out }
	h.Check(slices.Equal(sel(`SELECT e.source||'|'||e.kind||'|'||e.name||'|'||e.grp||'|'||e.sites||'|'||e.domains FROM routing_catalog_entries e JOIN routing_catalog_sources s ON s.source=e.source AND s.generation=e.generation ORDER BY e.source,e.kind,e.name`), []string{
		"iplist:beta|group|apple||1|1", "iplist:beta|site|apple-dns.net|apple|0|1",
		"iplist:main|group|apple||2|3", "iplist:main|group|video||1|2",
		"iplist:main|site|apple.com|apple|0|2", "iplist:main|site|itunes.com|apple|0|1", "iplist:main|site|youtube.com|video|0|2",
		"iplist:russia|group|media||1|1", "iplist:russia|site|kinopoisk.ru|media|0|1",
		"v2fly|list|apple||0|3", "v2fly|list|apple-cn||0|2", "v2fly|list|netflix||0|2", "v2fly|list|pineapple||0|1",
	}), "entries mismatch")
	h.Check(slices.Equal(sel(`SELECT d.source||'|'||d.name||'|'||d.domain||'|'||d.exact||'|'||d.attrs FROM routing_catalog_domains d JOIN routing_catalog_sources s ON s.source=d.source AND s.generation=d.generation WHERE d.name IN ('apple','apple-cn','apple.com') ORDER BY 1`), []string{
		"iplist:main|apple.com|apple.com|0|", "iplist:main|apple.com|icloud.com|0|",
		"v2fly|apple-cn|apple.cn|0|", "v2fly|apple|apple.com|0|", "v2fly|apple|icloud.com|0|", "v2fly|apple|www.apple.com|1|@cn",
	}), "domains mismatch")
	h.Check(slices.Equal(sel(`SELECT list||'>'||included||'|'||filter FROM routing_catalog_includes`), []string{"apple-cn>apple|@cn"}), "includes mismatch")
	st := routingtest.Must(h.Mod.Catalog.Status(bg))(t)
	h.Check(st[0].Source == "v2fly" && st[0].Entries == 4 && st[1].Source == "iplist:main" && st[1].Entries == 5, "status: %+v", st)

	h.Exec(`INSERT INTO routing_catalog_entries (source, generation, kind, name, domains) VALUES ('v2fly', 2, 'list', 'ghost', 5)`)
	h.Exec(`INSERT INTO routing_catalog_domains (source, generation, name, domain, exact) VALUES ('v2fly', 2, 'ghost', 'ghost.com', 0)`)
	h.Exec(`INSERT INTO routing_catalog_includes (generation, list, included) VALUES (2, 'ghost', 'apple')`)
	h.Check(len(search(t, h, catalog.Query{Q: "ghost"})) == 0 && len(search(t, h, catalog.Query{Q: "netflix"})) == 1, "unfinished gen visibility")
	h.Up.V2fly("apple-tv", "tv.apple.com\n")
	h.Up.Commit("4444444444444444444444444444444444444444")
	h.RefreshCatalog()
	h.Check(len(search(t, h, catalog.Query{Q: "ghost"})) == 0 && len(search(t, h, catalog.Query{Q: "apple-tv"})) == 1 &&
		h.Count(`SELECT count(*) FROM routing_catalog_entries WHERE source = 'v2fly' AND generation <> 2`) == 0 &&
		h.Count(`SELECT count(*) FROM routing_catalog_domains WHERE name = 'ghost'`) == 0 &&
		h.Count(`SELECT count(*) FROM routing_catalog_includes WHERE generation = 2`) == 1, "generation flip/prune failed")
}

func TestSearchAndSpelling(t *testing.T) {
	t.Run("search filters and service status", func(t *testing.T) {
		h := routingtest.New(t)
		fixture(h)
		id := h.Upstream("v2fly:apple")
		h.List("Main", id)
		h.List("Parents")
		h.RefreshCatalog()

		res := search(t, h, catalog.Query{Q: "Apple"})
		h.Check(slices.Equal(selectors(res), []string{"v2fly:apple/list", "v2fly:apple-cn/list", "v2fly:pineapple/list", "iplist:apple/group", "iplist:beta:apple/group", "iplist:apple-dns.net/site", "iplist:apple.com/site"}), "results: %v", selectors(res))
		h.Check(res[0].Service != nil && res[0].Service.ID == id && slices.Equal(res[0].Lists, []string{"Main"}) && res[0].Domains == 3 && res[0].Selectable && res[1].Service == nil, "v2fly details")
		h.Check(res[3].Portal == "main" && res[3].Sites == 2 && res[3].Domains == 3 && res[6].Group == "apple" && res[5].Source == "iplist:beta", "iplist details")
		lim, more, _ := h.Mod.Catalog.Search(bg, catalog.Query{Q: "apple", Limit: 2})
		v2, ip, err := h.Mod.Catalog.Matches(bg, catalog.Query{Q: "apple"})
		h.Check(len(lim) == 2 && more == 5 && len(search(t, h, catalog.Query{Q: "  "})) == 0 && err == nil && v2 == 3 && ip == 4, "limit/matches")
		for _, c := range []struct {
			q    catalog.Query
			want []string
		}{
			{catalog.Query{Q: "apple", Source: "iplist"}, []string{"iplist:apple/group", "iplist:beta:apple/group", "iplist:apple-dns.net/site", "iplist:apple.com/site"}},
			{catalog.Query{Q: "apple", Source: "v2fly"}, []string{"v2fly:apple/list", "v2fly:apple-cn/list", "v2fly:pineapple/list"}},
			{catalog.Query{Q: "apple", Kind: "site"}, []string{"iplist:apple-dns.net/site", "iplist:apple.com/site"}},
			{catalog.Query{Q: "apple", Kind: "group", Portal: "beta"}, []string{"iplist:beta:apple/group"}},
			{catalog.Query{Q: "a", Portal: "russia"}, []string{"iplist:media/group"}},
			{catalog.Query{Q: "kinopoisk", Source: "v2fly"}, nil},
		} {
			h.Check(slices.Equal(selectors(search(t, h, c.q)), c.want), "%+v: %v", c.q, selectors(search(t, h, c.q)))
		}
		sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=apple&source=v2fly"), ">Main<", `href="/routing/services/1/lists"`, ">Add to more lists…<", `href="/routing/services/add?selector=v2fly%3Aapple-cn"`, ">not a service<")
	})

	t.Run("spelling and shadowed group", func(t *testing.T) {
		has := map[string]bool{"main/apple": true, "beta/apple": true, "beta/cloudflare.com": true, "russia/cloudflare.com": true}
		for _, c := range []struct{ portal, name, want string }{
			{"main", "apple", "iplist:apple"}, {"beta", "apple", "iplist:beta:apple"}, {"beta", "cloudflare.com", "iplist:cloudflare.com"},
			{"russia", "cloudflare.com", "iplist:russia:cloudflare.com"}, {"russia", "kinopoisk.ru", "iplist:kinopoisk.ru"},
		} {
			routingtest.Check(t, catalog.Spell(c.portal, c.name, func(p, n string) bool { return has[p+"/"+n] }) == c.want, "Spell(%s,%s)", c.portal, c.name)
		}
		h := routingtest.New(t)
		h.Up.Site("main", "apple", "apple.com", "apple.com")
		h.Up.Site("beta", "apple", "icloud.com", "icloud.com")
		h.Up.Site("russia", "music", "music", "music.yandex.ru")
		h.Up.Site("russia", "music", "zvuk.com", "zvuk.com")
		h.RefreshCatalog()
		h.Check(slices.Equal(selectors(search(t, h, catalog.Query{Q: "apple", Kind: "group"})), []string{"iplist:apple/group", "iplist:beta:apple/group"}), "apple groups")
		for _, r := range search(t, h, catalog.Query{Q: "music"}) {
			h.Check((r.Kind == "group" && !r.Selectable && r.Service == nil) || (r.Kind == "site" && r.Selectable && r.Selector == "iplist:music"), "shadowing: %+v", r)
		}
		body := h.Login.MustGet("/routing/search?q=music&kind=group")
		sitetest.MustContain(t, body, "a site of this name is found first")
		sitetest.MustNotContain(t, body, "add?selector=iplist%3Amusic")
	})
}

func TestIplistExportValidation(t *testing.T) {
	const noDomains = "iplist export: no valid domains"

	t.Run("invalid export followed by the last valid revision", func(t *testing.T) {
		h := routingtest.New(t)
		fixture(h)
		h.RefreshCatalog()

		h.Up.Fail("/iplist/beta/", http.StatusOK) // The response body is just "OK".
		h.Up.Site("russia", "news", "news.example", "malformed", "news.example")
		h.Advance(24 * time.Hour)
		h.RefreshCatalog()
		beta := routingtest.Must(h.Mod.Catalog.Status(bg))(t)[2]
		rows := search(t, h, catalog.Query{Q: "apple-dns.net"})
		h.Check(beta.Failures == 1 && beta.LastError == noDomains && beta.FailingSince.Equal(h.Clock()), "beta failure: %+v", beta)
		h.Check(len(rows) == 1 && rows[0].Age == 24*time.Hour, "previous results: %+v", rows)
		rows = search(t, h, catalog.Query{Q: "news.example"})
		h.Check(len(rows) == 1 && rows[0].Domains == 1 && rows[0].Age == 0, "next portal: %+v", rows)
		ev := h.Events("routing.catalog_refreshed")
		h.Check(len(ev) == 2 && events.Int(ev[1].Payload, "iplist_beta") == -1, "refresh events: %+v", ev)

		h.Up.Fail("/iplist/beta/", 0)
		h.Advance(24 * time.Hour)
		h.RefreshCatalog()
		beta = routingtest.Must(h.Mod.Catalog.Status(bg))(t)[2]
		h.Check(beta.Failures == 0 && beta.LastError == "" && beta.FailingSince.IsZero() && beta.RefreshedAt.Equal(h.Clock()), "beta recovery: %+v", beta)
		h.Check(len(h.Events("routing.catalog_refreshed")) == 2, "unchanged export was rewritten")
	})

	t.Run("an empty export matches a stored empty generation", func(t *testing.T) {
		h := routingtest.New(t)
		fixture(h)
		h.Up.Site("beta", "apple", "apple-dns.net")
		last := h.Clock()
		h.Exec(`UPDATE routing_catalog_sources SET generation = 1, revision = ?, refreshed_at = ? WHERE source = 'iplist:beta'`,
			fmt.Sprintf("%x", sha256.Sum256(nil)), db.At(last))
		h.Advance(24 * time.Hour)
		h.RefreshCatalog()
		beta := routingtest.Must(h.Mod.Catalog.Status(bg))(t)[2]
		h.Check(beta.Failures == 1 && beta.LastError == noDomains && beta.RefreshedAt.Equal(last), "empty revision: %+v", beta)
	})
}

func TestCancelCatalogRefreshDuringDownload(t *testing.T) {
	t.Run("v2fly commit", func(t *testing.T) {
		h := routingtest.New(t)
		const path = "/github/repos/v2fly/domain-list-community/commits/master"
		h.Up.Hang(path, true)
		h.StartJobs()
		id := routingtest.Must(h.Mod.Catalog.RefreshNow(bg, "admin"))(t)
		h.CancelDownload(id, path)

		h.Check(h.Up.Requests("/codeload/") == 0 && h.Up.Requests("/iplist/") == 0, "continued after cancellation")
		st := routingtest.Must(h.Mod.Catalog.Status(bg))(t)
		h.Check(st[0].Failures == 0 && len(h.Events("routing.catalog_refreshed")) == 0, "v2fly: %+v", st[0])
	})

	t.Run("iplist export", func(t *testing.T) {
		h := routingtest.New(t)
		fixture(h)
		h.RefreshCatalog()
		h.Up.ExportDown("beta", true)
		h.RefreshCatalog()
		h.Up.ExportDown("beta", false)
		before := routingtest.Must(h.Mod.Catalog.Status(bg))(t)[2]
		h.Check(before.Source == "iplist:beta" && before.Failures == 1, "beta: %+v", before)

		h.Up.Site("main", "news", "news.example.org", "news.example.org")
		const path = "/iplist/beta/"
		h.Up.Hang(path, true)
		id := routingtest.Must(h.Mod.Catalog.RefreshNow(bg, "admin"))(t)
		h.CancelDownload(id, path)

		after := routingtest.Must(h.Mod.Catalog.Status(bg))(t)[2]
		h.Check(after == before, "beta changed from %+v to %+v", before, after)
		h.Check(len(search(t, h, catalog.Query{Q: "news.example.org"})) == 1, "lost the main portal update")
		h.Check(len(search(t, h, catalog.Query{Q: "apple-dns.net"})) == 1, "lost the previous beta catalog")
		h.Check(h.Up.Requests("/iplist/russia/") == 2 && len(h.Events("routing.catalog_refreshed")) == 2, "continued after cancellation")
	})
}

func TestLookupLikelyCauseAndOutages(t *testing.T) {
	t.Run("lookup and likely cause", func(t *testing.T) {
		h := routingtest.New(t)
		h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nfull:api.claude.ai\n")
		h.Up.V2fly("claude-web", "full:www.claude.ai\n")
		h.Up.V2fly("category-ai-!cn", "include:anthropic\ninclude:claude-web\n")
		h.Up.V2fly("geolocation-!cn", "include:category-ai-!cn\n")
		h.Up.V2fly("category-ads", "include:anthropic @ads\n")
		h.Up.V2fly("ai-not-cn", "include:anthropic @-cn\n")
		h.Up.V2fly("github", "github.io\nfull:pages.github.io\n")
		h.Up.Site("main", "ai", "claude.ai", "claude.ai", "anthropic.com")
		h.Up.V2fly("netflix", routingtest.Lines("nf", 0, 212))
		h.Up.V2fly("netflix-cdn", routingtest.Lines("nf", 0, 128))
		h.Up.V2fly("misc", routingtest.Lines("nf", 128, 130))
		svc, nf := h.Upstream("v2fly:anthropic"), h.Upstream("v2fly:netflix")
		main := h.List("Main", nf)
		h.RefreshCatalog()

		got := routingtest.Must(h.Mod.Catalog.Lookup(bg, "www.claude.ai", "claude.ai"))(t)
		sels := store.Map(got, func(s catalog.Suggestion) string { return s.Selector + "/" + s.Match })
		h.Check(slices.Equal(sels, []string{"v2fly:claude-web/exact", "v2fly:anthropic/suffix", "iplist:claude.ai/suffix"}), "suggestions %v", sels)
		h.Check(got[1].Service != nil && got[1].Service.ID == svc && slices.Equal(got[1].Via, []string{"ai-not-cn", "category-ai-!cn", "geolocation-!cn"}), "anthropic: %+v", got[1])
		gAbove := routingtest.Must(h.Mod.Catalog.Lookup(bg, "me.github.io", "me.github.io"))(t)
		h.Check(len(gAbove) == 1 && gAbove[0].Match == catalog.MatchAbove && len(routingtest.Must(h.Mod.Catalog.Lookup(bg, "example.org", "example.org"))(t)) == 0, "above/none")

		hold, at, err := h.Mod.Catalog.WhereAre(bg, routingtest.Names("nf", 0, 131), "v2fly:netflix")
		h.Check(err == nil && len(hold) == 2 && hold[0].Selector == "v2fly:netflix-cdn" && hold[0].Names == 128 && !at.IsZero(), "holders: %+v %v %v", hold, at, err)
		h.Up.V2fly("netflix", routingtest.Lines("nf", 131, 212))
		routingtest.Must(h.Mod.Refresh.Refresh(bg, nf, false, "admin"))(t)
		sitetest.MustContain(t, h.Login.MustGet("/routing/services/"+strconv.FormatInt(nf, 10)),
			"Likely cause: 128 of the 131 removed names are now in v2fly:netflix-cdn (catalog of 8 Oct).",
			`href="/routing/services/add?lists=`+strconv.FormatInt(main, 10)+`&amp;selector=v2fly%3Anetflix-cdn"`)
		w, _, _ := h.Mod.Refresh.Waiting(bg, nf)
		sitetest.MustContain(t, h.Login.MustGet("/routing/services/"+strconv.FormatInt(nf, 10)+"/snapshots/"+strconv.FormatInt(w.ID, 10)), "Likely cause: 128 of the 131")
		h.Up.V2fly("netflix-cdn", routingtest.Lines("nf", 0, 60))
		h.Up.Commit("3333333333333333333333333333333333333333")
		h.RefreshCatalog()
		sitetest.MustNotContain(t, h.Login.MustGet("/routing/services/"+strconv.FormatInt(nf, 10)), "Likely cause")
	})

	t.Run("outages keep previous catalog", func(t *testing.T) {
		h := routingtest.New(t)
		fixture(h)
		sitetest.Must(t, h.App.Settings.Set(bg, "admin", "routing", map[string]string{"routing.github_token": "ghp_secret"}))
		h.RefreshCatalog()
		h.Check(h.Up.Requests("/codeload/") == 1 && h.Up.Auth() == "Bearer ghp_secret" && len(h.Events("routing.catalog_refreshed")) == 1, "first refresh")
		h.Advance(24 * time.Hour)
		h.RefreshCatalog()
		h.Check(h.Up.Requests("/codeload/") == 1 && len(h.Events("routing.catalog_refreshed")) == 1, "unchanged commit")

		h.Up.GitHubDown(true)
		for day := 1; day <= 4; day++ {
			h.Advance(24 * time.Hour)
			h.RefreshCatalog()
			h.Check(len(h.Events("routing.catalog_refresh_failed")) == store.Pick(day >= 3, 1, 0), "day %d failure events", day)
		}
		f := h.Events("routing.catalog_refresh_failed")[0]
		h.Check(f.Payload["source"] == "v2fly" && f.Payload["error"] == "HTTP 502" && f.Payload["since"] == "2026-10-10T12:00:00.000Z", "failed event: %+v", f)
		res := search(t, h, catalog.Query{Q: "apple", Source: "v2fly"})
		h.Check(len(res) == 3 && res[0].Age == 4*24*time.Hour, "kept: %+v", res)
		h.Advance(-24 * time.Hour)
		sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=apple&source=v2fly"), "catalog 3 days old", "v2fly: failing since")

		h.Up.GitHubDown(false)
		h.Up.Commit("2222222222222222222222222222222222222222")
		h.Up.ExportDown("beta", true)
		h.Up.Site("main", "news", "newsite.com", "newsite.com")
		h.Up.Site("beta", "news", "betanews.com", "betanews.com")
		dl := h.Up.Requests("/codeload/")
		h.RefreshCatalog()
		st := routingtest.Must(h.Mod.Catalog.Status(bg))(t)
		h.Check(st[0].Failures == 0 && h.Up.Requests("/codeload/") == dl+1, "v2fly recovery")
		h.Check(len(search(t, h, catalog.Query{Q: "newsite"})) == 1 && len(search(t, h, catalog.Query{Q: "apple-dns"})) == 1 && len(search(t, h, catalog.Query{Q: "betanews"})) == 0, "portal outage")
		ev := h.Events("routing.catalog_refreshed")
		last := ev[len(ev)-1]
		h.Check(events.Int(last.Payload, "iplist_beta") == -1 && events.Int(last.Payload, "iplist_main") == 7, "catalog_refreshed: %+v", last.Payload)
	})
}
