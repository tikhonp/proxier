package pages_test

import (
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestSearchPage(t *testing.T) {
	h := routingtest.New(t)
	sitetest.MustContain(t, h.Login.MustGet("/routing/search"), "Search the catalog", "The catalog fills every day at 04:30, or now with Refresh catalog.",
		">Refresh catalog<", `action="/routing/catalog/refresh"`, `hx-trigger="input changed delay:300ms`, `name="q"`, "Type part of a name", `name="kind"`, `name="portal"`)

	h.Up.V2fly("apple", "apple.com\nicloud.com\n")
	h.Up.V2fly("pineapple", "pineapple.org\n")
	for i := range 205 {
		h.Up.V2fly(fmt.Sprintf("many-%03d", i), "many.com\n")
	}
	h.Up.Site("main", "apple", "apple.com", "apple.com")
	h.Up.Site("beta", "apple", "icloud.com", "icloud.com")
	loc := h.Login.MustRedirect("/routing/catalog/refresh", url.Values{"q": {"apple"}}, "/routing/search?*")
	sitetest.MustContain(t, loc, "q=apple")
	sitetest.MustContain(t, h.Login.MustGet(loc), "Catalog refresh queued · job #")
	h.StartJobs()
	h.Drain()

	body := h.Login.MustGet("/routing/search?q=apple")
	sitetest.MustContain(t, body, "refreshed 2026-10-08 15:00", "All sources", "v2fly · 2", "iplist · 3", ">v2fly:apple<", "list · 2 domains",
		">iplist:apple<", "group · 1 site · 1 domains", ">iplist:beta:apple<", "beta, added pinned", ">iplist:apple.com<", "site · group apple", ">not a service<",
		`data-row="v2fly:apple"`, `href="/routing/services/add?selector=v2fly%3Aapple"`, ">Add to lists…<", `data-key="a"`, ">Preview<",
		`hx-get="/routing/search/preview?selector=v2fly%3Aapple"`, `data-href="/routing/search?q=apple&amp;selector=v2fly%3Aapple"`)
	sitetest.MustNotContain(t, body, "The catalog fills", "/routing/discover?website=")
	mustOrder(t, body, ">v2fly:apple<", ">iplist:apple<")

	filtered := h.Login.MustGet("/routing/search?q=apple&source=iplist&kind=group")
	sitetest.MustContain(t, filtered, `aria-pressed="true"`, `<option value="group" selected>`, ">iplist:beta:apple<")
	sitetest.MustNotContain(t, filtered, ">v2fly:apple<", ">iplist:apple.com<")

	sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=pine", sitetest.HX), `id="search-results"`, ">v2fly:pineapple<")
	sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=many"), "5 more: type more of the name")
	sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=kinopoisk"), "Nothing in the catalog matches “kinopoisk”.",
		`href="/routing/discover?website=kinopoisk.com"`, "Discover kinopoisk.com…", "opens a browser and lists every domain the site loads")
	sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=kinopoisk.ru"), `href="/routing/discover?website=kinopoisk.ru"`, "Discover kinopoisk.ru…")
	sitetest.MustContain(t, h.Login.MustGet("/routing/discover?website=kinopoisk.com"), `value="kinopoisk.com"`)

	id := h.Upstream("v2fly:pineapple")
	h.List("Main", id)
	sitetest.MustContain(t, h.Login.MustGet("/routing/search?q=pineapple"), ">Main<", fmt.Sprintf(`href="/routing/services/%d"`, id), ">Open service<")
}

func TestPreview(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("openai", "openai.com\nchatgpt.com\nfull:api.openai.com\nregexp:^.*\\.openai\\.com\\.cn$\nkeyword:openai\n")
	sitetest.MustContain(t, h.Login.MustGet("/routing/search/preview?selector=v2fly:openai", sitetest.HX),
		">v2fly:openai<", "fetched just now · not a service yet", "2 suffix", "1 exact", "2 skipped", ">chatgpt.com<", ">api.openai.com<", ">exact<",
		"regexp:^.*\\.openai\\.com\\.cn$", "not supported on RouterOS", "keyword:openai", `href="/routing/services/add?selector=v2fly%3Aopenai"`, "creates the service, tag openai", "data-esc")
	sitetest.MustContain(t, h.Login.MustGet("/routing/search/preview?selector=v2fly:nope", sitetest.HX), "v2fly has no list", `role="alert"`)
	if b := h.Login.MustGet("/routing/search/preview", sitetest.HX); strings.TrimSpace(b) != "" {
		t.Errorf("an empty selector: %q", b)
	}
	rec := h.Login.Get("/routing/search/preview?selector=v2fly:openai")
	sitetest.ExpectCode(t, rec, 303)
	if loc := rec.Header().Get("Location"); loc != "/routing/search?selector=v2fly%3Aopenai" {
		t.Fatalf("no htmx location = %q", loc)
	}
	sitetest.MustContain(t, h.Login.MustGet(rec.Header().Get("Location")), "Search the catalog", `id="preview"`, "2 suffix")

	h.List("Main", h.Upstream("v2fly:openai"))
	sitetest.MustContain(t, h.Login.MustGet("/routing/search/preview?selector=v2fly:openai", sitetest.HX), "service openai · in Main", ">Open service<")
	h.Up.V2fly("weird", "regexp:^x$\n")
	sitetest.MustContain(t, h.Login.MustGet("/routing/search/preview?selector=weird", sitetest.HX), "regexp:^x$", "has no names RouterOS can use")
}
