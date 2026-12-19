package pages_test

import (
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery/discoverytest"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/testwait"
)

func i64s(n int64) string { return strconv.FormatInt(n, 10) }

func TestDiscoverPages(t *testing.T) {
	b := discoverytest.New()
	h := routingtest.New(t, routingtest.WithBrowser(b))
	h.Servers.Put(1, "nl-1")
	h.Servers.Put(2, "de-1")
	h.Servers.SetHealth(2, "blocked")
	h.StartJobs()
	h.Up.V2fly("example", "example.com\n")
	mustID(t)(h.Mod.Catalog.RefreshNow(bg(), "admin"))
	h.Drain()
	ex := h.Custom("ex", "example.com")
	h.List("Main", ex)

	sitetest.MustContain(t, h.Login.MustGet("/routing/discover?website=claude.ai"), `value="claude.ai"`, `name="via" value="direct" checked`, `value="auto"`, ">through nl-1<",
		`value="server:2" disabled`, "blocked: can&#39;t be chosen", "Chromium: connected · HeadlessChrome/131", `name="depth" value="5"`, `data-action="discovery.start"`)
	sitetest.MustContain(t, h.Login.MustPost("/routing/discover", url.Values{"website": {"203.0.113.5"}, "via": {"direct"}, "depth": {"0"}}, 422), "Type a website&#39;s name, like claude.ai.")

	page := "https://www.example.com/"
	b.Site(page, "", discovery.Result{
		Title: "Example Domain",
		Pages: []discovery.Page{{URL: page, Loaded: true, Status: 200, Screenshot: []byte{0xff, 0xd8, 0xff, 0xe0}}},
		Requests: []discovery.Request{
			{URL: page, Host: "www.example.com", Type: "Document", Status: 200},
			{URL: "https://static.example.com/a.js", Host: "static.example.com", Type: "Script", Failed: "net::ERR_CONNECTION_RESET"},
			{URL: "https://www.google-analytics.com/g.js", Host: "www.google-analytics.com", Type: "Script", Status: 200},
			{URL: "https://203.0.113.5/p", Host: "203.0.113.5", Type: "Image", Status: 200},
		},
	})
	release := b.Block()
	defer release()
	run := h.Login.MustRedirect("/routing/discover", url.Values{"website": {"www.example.com"}, "via": {"direct"}, "depth": {"0"}}, "/routing/discover/*")
	if !b.Entered(10 * time.Second) {
		t.Fatal("no visit")
	}
	body := h.Login.MustGet(run)
	sitetest.MustContain(t, body, `hx-trigger="every 2s"`, run+"/status", ">v2fly:example<", "contains example.com as a suffix", "Visiting…", "Discover</a>", "run #", "registrable domain example.com")
	release()
	for deadline := testwait.Deadline(10 * time.Second); strings.Contains(body, "every 2s") && time.Now().Before(deadline); {
		time.Sleep(20 * time.Millisecond)
		body = h.Login.MustGet(run+"/status", sitetest.HX)
	}
	sitetest.MustContain(t, body, `id="run-areas"`, `id="run-state" hx-swap-oob="true"`, "finished")

	body = h.Login.MustGet(run)
	sitetest.MustNotContain(t, body, "every 2s", `name="group" value="google-analytics.com" checked`)
	sitetest.MustContain(t, body, "finished", "Example Domain", run+"/screenshots/1-1.jpg", "loaded · 1 page · 4 requests · 4 hosts", "1 of 4 hosts failed",
		`name="group" value="example.com" checked`, "first-party", "tracker", "net::ERR_CONNECTION_RESET · 1×", "ex in Main",
		"IP literals can&#39;t be routed (domains only): 203.0.113.5 · 1 request", `name="group" value="google-analytics.com"`, `name="host" value="static.example.com"`,
		"Create the service", `value="Example Domain"`, `value="example-domain"`, `name="list" value="1" checked`, `formaction="`+run+`/add"`, `data-key=" "`, "data-enter", "/routing/services/add?selector=v2fly%3Aexample")

	shot := h.Login.Get(run + "/screenshots/1-1.jpg")
	if shot.Code != 200 || shot.Header().Get("Content-Type") != "image/jpeg" || shot.Body.Len() != 4 {
		t.Errorf("screenshot: %d %s len=%d", shot.Code, shot.Header().Get("Content-Type"), shot.Body.Len())
	}
	sitetest.ExpectCode(t, h.Login.Get(run+"/screenshots/..%2F..%2Fproxier.db"), 404)

	sitetest.MustContain(t, h.Login.MustPost(run+"/create", url.Values{"name": {"Example"}, "tag": {"example-site"}, "list": {"1"}}, 422), "Tick at least one domain.")
	h.Login.MustRedirect(run+"/create", url.Values{"name": {"Example"}, "tag": {"example-site"}, "list": {"1"}, "group": {"example.com"}, "host": {"www.google-analytics.com"}}, "/routing/services/*")
	if it, err := h.Mod.Services.ByTag(bg(), "example-site", access.All); err != nil || it.Origin != "discovery" {
		t.Errorf("created: %+v %v", it, err)
	}
	h.Login.MustRedirect(run+"/add", url.Values{"service": {i64s(ex)}, "host": {"static.example.com"}}, "/routing/services/"+i64s(ex)+"?saved=1")

	if loc := h.Login.MustRedirect(run+"/again", url.Values{"via": {"server:1"}}, "/routing/discover/*"); loc == run {
		t.Fatalf("again stayed on %s", loc)
	}
	sitetest.ExpectCode(t, h.Login.Post(run+"/again", url.Values{"via": {"server:2"}}), 422)
	h.Drain()
	sitetest.MustContain(t, h.Login.MustGet("/routing/discover"), "Recent runs", ">www.example.com<", "· nl-1 ·",
		`class="bold cut" title="www.example.com">www.example.com</a>`, `<span class="sm subtle cut run-line" title="run #2 · nl-1 · `)
	sitetest.ExpectCode(t, h.Login.Get("/routing/discover/999"), 404)
}
