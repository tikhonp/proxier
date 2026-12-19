package catalog_test

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

func refreshCatalog(t *testing.T, h *routingtest.Harness) {
	t.Helper()
	h.StartJobs()
	id, err := h.Mod.Catalog.RefreshNow(bg, "admin")
	sitetest.Must(t, err)
	h.Drain()
	if st, e := h.Job(id); st != "succeeded" {
		t.Fatalf("catalog job: %s %s", st, e)
	}
}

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
	out := make([]string, len(res))
	for i, r := range res {
		out[i] = r.Selector + "/" + r.Kind
	}
	return out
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

func names(prefix string, from, to int) string {
	var b strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, "%s-%d.com\n", prefix, i)
	}
	return b.String()
}

func TestCatalogRowsAndGenerations(t *testing.T) {
	h := routingtest.New(t)
	fixture(h)
	refreshCatalog(t, h)

	sel := func(q string) []string {
		var out []string
		sitetest.Must(t, h.App.DB.R.Select(&out, q))
		return out
	}
	wantEntries := []string{
		"iplist:beta|group|apple||1|1", "iplist:beta|site|apple-dns.net|apple|0|1",
		"iplist:main|group|apple||2|3", "iplist:main|group|video||1|2",
		"iplist:main|site|apple.com|apple|0|2", "iplist:main|site|itunes.com|apple|0|1", "iplist:main|site|youtube.com|video|0|2",
		"iplist:russia|group|media||1|1", "iplist:russia|site|kinopoisk.ru|media|0|1",
		"v2fly|list|apple||0|3", "v2fly|list|apple-cn||0|2", "v2fly|list|netflix||0|2", "v2fly|list|pineapple||0|1",
	}
	if got := sel(`SELECT e.source||'|'||e.kind||'|'||e.name||'|'||e.grp||'|'||e.sites||'|'||e.domains FROM routing_catalog_entries e JOIN routing_catalog_sources s ON s.source=e.source AND s.generation=e.generation ORDER BY e.source,e.kind,e.name`); !slices.Equal(got, wantEntries) {
		t.Errorf("entries: %v", got)
	}
	if got := sel(`SELECT d.source||'|'||d.name||'|'||d.domain||'|'||d.exact||'|'||d.attrs FROM routing_catalog_domains d JOIN routing_catalog_sources s ON s.source=d.source AND s.generation=d.generation WHERE d.name IN ('apple','apple-cn','apple.com') ORDER BY 1`); !slices.Equal(got, []string{
		"iplist:main|apple.com|apple.com|0|", "iplist:main|apple.com|icloud.com|0|",
		"v2fly|apple-cn|apple.cn|0|", "v2fly|apple|apple.com|0|", "v2fly|apple|icloud.com|0|", "v2fly|apple|www.apple.com|1|@cn",
	}) {
		t.Errorf("domains: %v", got)
	}
	if got := sel(`SELECT list||'>'||included||'|'||filter FROM routing_catalog_includes`); !slices.Equal(got, []string{"apple-cn>apple|@cn"}) {
		t.Errorf("includes: %v", got)
	}
	if st, _ := h.Mod.Catalog.Status(bg); st[0].Source != "v2fly" || st[0].Entries != 4 || st[1].Source != "iplist:main" || st[1].Entries != 5 {
		t.Errorf("status: %+v", st)
	}

	// Unfinished generation 2 hidden from search and pruned on flip.
	h.Exec(`INSERT INTO routing_catalog_entries (source, generation, kind, name, domains) VALUES ('v2fly', 2, 'list', 'ghost', 5)`)
	h.Exec(`INSERT INTO routing_catalog_domains (source, generation, name, domain, exact) VALUES ('v2fly', 2, 'ghost', 'ghost.com', 0)`)
	h.Exec(`INSERT INTO routing_catalog_includes (generation, list, included) VALUES (2, 'ghost', 'apple')`)
	if len(search(t, h, catalog.Query{Q: "ghost"})) != 0 || len(search(t, h, catalog.Query{Q: "netflix"})) != 1 {
		t.Error("unfinished generation visibility wrong")
	}
	h.Up.V2fly("apple-tv", "tv.apple.com\n")
	h.Up.Commit("4444444444444444444444444444444444444444")
	refreshCatalog(t, h)
	if len(search(t, h, catalog.Query{Q: "ghost"})) != 0 || len(search(t, h, catalog.Query{Q: "apple-tv"})) != 1 ||
		h.Count(`SELECT count(*) FROM routing_catalog_entries WHERE source = 'v2fly' AND generation <> 2`) != 0 ||
		h.Count(`SELECT count(*) FROM routing_catalog_domains WHERE name = 'ghost'`) != 0 ||
		h.Count(`SELECT count(*) FROM routing_catalog_includes WHERE generation = 2`) != 1 {
		t.Error("generation flip/prune failed")
	}
}

func TestSearchAndSpelling(t *testing.T) {
	t.Run("search filters and service status", func(t *testing.T) {
		h := routingtest.New(t)
		fixture(h)
		id := h.Upstream("v2fly:apple")
		h.List("Main", id)
		h.List("Parents")
		refreshCatalog(t, h)

		res := search(t, h, catalog.Query{Q: "Apple"})
		want := []string{"v2fly:apple/list", "v2fly:apple-cn/list", "v2fly:pineapple/list", "iplist:apple/group", "iplist:beta:apple/group", "iplist:apple-dns.net/site", "iplist:apple.com/site"}
		if got := selectors(res); !slices.Equal(got, want) {
			t.Fatalf("results: %v, want %v", got, want)
		}
		if res[0].Service == nil || res[0].Service.ID != id || !slices.Equal(res[0].Lists, []string{"Main"}) || res[0].Domains != 3 || !res[0].Selectable || res[1].Service != nil {
			t.Errorf("v2fly details: %+v %+v", res[0], res[1])
		}
		if res[3].Portal != "main" || res[3].Sites != 2 || res[3].Domains != 3 || res[6].Group != "apple" || res[5].Source != "iplist:beta" {
			t.Errorf("iplist details: %+v %+v %+v", res[3], res[5], res[6])
		}
		if lim, more, _ := h.Mod.Catalog.Search(bg, catalog.Query{Q: "apple", Limit: 2}); len(lim) != 2 || more != 5 || len(search(t, h, catalog.Query{Q: "  "})) != 0 {
			t.Errorf("limit/empty: %d more %d", len(lim), more)
		}
		if v2, ip, err := h.Mod.Catalog.Matches(bg, catalog.Query{Q: "apple"}); err != nil || v2 != 3 || ip != 4 {
			t.Errorf("matches: %d %d %v", v2, ip, err)
		}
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
			if got := selectors(search(t, h, c.q)); !slices.Equal(got, c.want) {
				t.Errorf("%+v: %v, want %v", c.q, got, c.want)
			}
		}
		sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=apple&source=v2fly"), ">Main<", `href="/routing/services/1/lists"`, ">Add to more lists…<", `href="/routing/services/add?selector=v2fly%3Aapple-cn"`, ">not a service<")
	})

	t.Run("spelling and shadowed group", func(t *testing.T) {
		has := map[string]bool{"main/apple": true, "beta/apple": true, "beta/cloudflare.com": true, "russia/cloudflare.com": true}
		for _, c := range []struct{ portal, name, want string }{
			{"main", "apple", "iplist:apple"}, {"beta", "apple", "iplist:beta:apple"}, {"beta", "cloudflare.com", "iplist:cloudflare.com"},
			{"russia", "cloudflare.com", "iplist:russia:cloudflare.com"}, {"russia", "kinopoisk.ru", "iplist:kinopoisk.ru"},
		} {
			if got := catalog.Spell(c.portal, c.name, func(p, n string) bool { return has[p+"/"+n] }); got != c.want {
				t.Errorf("Spell(%s, %s) = %s", c.portal, c.name, got)
			}
		}
		h := routingtest.New(t)
		h.Up.Site("main", "apple", "apple.com", "apple.com")
		h.Up.Site("beta", "apple", "icloud.com", "icloud.com")
		h.Up.Site("russia", "music", "music", "music.yandex.ru")
		h.Up.Site("russia", "music", "zvuk.com", "zvuk.com")
		refreshCatalog(t, h)
		if got := selectors(search(t, h, catalog.Query{Q: "apple", Kind: "group"})); !slices.Equal(got, []string{"iplist:apple/group", "iplist:beta:apple/group"}) {
			t.Errorf("apple groups: %v", got)
		}
		for _, r := range search(t, h, catalog.Query{Q: "music"}) {
			if (r.Kind == "group" && (r.Selectable || r.Service != nil)) || (r.Kind == "site" && (!r.Selectable || r.Selector != "iplist:music")) {
				t.Errorf("shadowing: %+v", r)
			}
		}
		body := h.Login.MustGet("/routing/search?q=music&kind=group")
		sitetest.MustContain(t, body, "a site of this name is found first")
		sitetest.MustNotContain(t, body, "add?selector=iplist%3Amusic")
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
		h.Up.V2fly("netflix", names("nf", 0, 212))
		h.Up.V2fly("netflix-cdn", names("nf", 0, 128))
		h.Up.V2fly("misc", names("nf", 128, 130))
		svc, nf := h.Upstream("v2fly:anthropic"), h.Upstream("v2fly:netflix")
		main := h.List("Main", nf)
		refreshCatalog(t, h)

		got, err := h.Mod.Catalog.Lookup(bg, "www.claude.ai", "claude.ai")
		sitetest.Must(t, err)
		var sels []string
		for _, s := range got {
			sels = append(sels, s.Selector+"/"+s.Match)
		}
		if !slices.Equal(sels, []string{"v2fly:claude-web/exact", "v2fly:anthropic/suffix", "iplist:claude.ai/suffix"}) {
			t.Fatalf("suggestions %v", sels)
		}
		if a := got[1]; a.Service == nil || a.Service.ID != svc || !slices.Equal(a.Via, []string{"ai-not-cn", "category-ai-!cn", "geolocation-!cn"}) {
			t.Errorf("anthropic: %+v", a)
		}
		if g, _ := h.Mod.Catalog.Lookup(bg, "me.github.io", "me.github.io"); len(g) != 1 || g[0].Match != catalog.MatchAbove {
			t.Errorf("above: %+v", g)
		}
		if g, _ := h.Mod.Catalog.Lookup(bg, "example.org", "example.org"); len(g) != 0 {
			t.Errorf("example.org: %+v", g)
		}

		removed := make([]string, 131)
		for i := range removed {
			removed[i] = fmt.Sprintf("nf-%d.com", i)
		}
		if hold, at, err := h.Mod.Catalog.WhereAre(bg, removed, "v2fly:netflix"); err != nil || len(hold) != 2 || hold[0].Selector != "v2fly:netflix-cdn" || hold[0].Names != 128 || at.IsZero() {
			t.Fatalf("holders: %+v %v %v", hold, at, err)
		}
		h.Up.V2fly("netflix", names("nf", 131, 212))
		_, err = h.Mod.Refresh.Refresh(bg, nf, false, "admin")
		sitetest.Must(t, err)
		sitetest.MustContain(t, h.Login.MustGet("/routing/services/"+strconv.FormatInt(nf, 10)),
			"Likely cause: 128 of the 131 removed names are now in v2fly:netflix-cdn (catalog of 8 Oct).",
			`href="/routing/services/add?lists=`+strconv.FormatInt(main, 10)+`&amp;selector=v2fly%3Anetflix-cdn"`)
		w, _, _ := h.Mod.Refresh.Waiting(bg, nf)
		sitetest.MustContain(t, h.Login.MustGet("/routing/services/"+strconv.FormatInt(nf, 10)+"/snapshots/"+strconv.FormatInt(w.ID, 10)), "Likely cause: 128 of the 131")
		h.Up.V2fly("netflix-cdn", names("nf", 0, 60))
		h.Up.Commit("3333333333333333333333333333333333333333")
		refreshCatalog(t, h)
		sitetest.MustNotContain(t, h.Login.MustGet("/routing/services/"+strconv.FormatInt(nf, 10)), "Likely cause")
	})

	t.Run("outages keep previous catalog", func(t *testing.T) {
		h := routingtest.New(t)
		fixture(h)
		sitetest.Must(t, h.App.Settings.Set(bg, "admin", "routing", map[string]string{"routing.github_token": "ghp_secret"}))
		refreshCatalog(t, h)
		if h.Up.Requests("/codeload/") != 1 || h.Up.Auth() != "Bearer ghp_secret" || len(h.Events("routing.catalog_refreshed")) != 1 {
			t.Fatal("first refresh failed")
		}
		h.Advance(24 * time.Hour)
		refreshCatalog(t, h)
		if h.Up.Requests("/codeload/") != 1 || len(h.Events("routing.catalog_refreshed")) != 1 {
			t.Error("unchanged commit downloaded or recorded")
		}

		h.Up.GitHubDown(true)
		for day := 1; day <= 4; day++ {
			h.Advance(24 * time.Hour)
			refreshCatalog(t, h)
			want := 0
			if day >= 3 {
				want = 1
			}
			if len(h.Events("routing.catalog_refresh_failed")) != want {
				t.Errorf("day %d: wrong failure events", day)
			}
		}
		if f := h.Events("routing.catalog_refresh_failed")[0]; f.Payload["source"] != "v2fly" || f.Payload["error"] != "HTTP 502" || f.Payload["since"] != "2026-10-10T12:00:00.000Z" {
			t.Errorf("failed event: %+v", f)
		}
		if res := search(t, h, catalog.Query{Q: "apple", Source: "v2fly"}); len(res) != 3 || res[0].Age != 4*24*time.Hour {
			t.Fatalf("kept: %+v", res)
		}
		h.Advance(-24 * time.Hour)
		sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=apple&source=v2fly"), "catalog 3 days old", "v2fly: failing since")

		h.Up.GitHubDown(false)
		h.Up.Commit("2222222222222222222222222222222222222222")
		h.Up.ExportDown("beta", true)
		h.Up.Site("main", "news", "newsite.com", "newsite.com")
		h.Up.Site("beta", "news", "betanews.com", "betanews.com")
		dl := h.Up.Requests("/codeload/")
		refreshCatalog(t, h)
		if st, _ := h.Mod.Catalog.Status(bg); st[0].Failures != 0 || h.Up.Requests("/codeload/") != dl+1 {
			t.Errorf("v2fly recovery: %+v", st)
		}
		if len(search(t, h, catalog.Query{Q: "newsite"})) != 1 || len(search(t, h, catalog.Query{Q: "apple-dns"})) != 1 || len(search(t, h, catalog.Query{Q: "betanews"})) != 0 {
			t.Error("portal outage behavior wrong")
		}
		ev := h.Events("routing.catalog_refreshed")
		if last := ev[len(ev)-1]; events.Int(last.Payload, "iplist_beta") != -1 || events.Int(last.Payload, "iplist_main") != 7 {
			t.Errorf("catalog_refreshed: %+v", last.Payload)
		}
	})
}
