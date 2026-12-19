package pages_test

import (
	"context"
	"html"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func genPost() url.Values {
	return url.Values{
		"version": {"1"}, "router_name": {"Dacha"}, "link_mode": {"create"}, "link_sub": {"2"},
		"router_mode": {"new"}, "router_jump": {"jump-host:22"}, "router_port": {"22"}, "router_user": {"proxier"}, "p.lanNet": {"10.40.1"},
	}
}

func dacha(t *testing.T, h *rscriptstest.Harness) int64 {
	t.Helper()
	return h.Generate(h.Script("fresh-router", paramstest.Annotate(paramstest.Annotated(), "image", "@secret")), "Dacha", func(f *generations.Form) {
		f.Values["lanNet"], f.Values["image"], f.Link.SubscriptionID = "10.40.1", "s3cr3t-image", 1
	})
}

func fetchToken(t *testing.T, h *rscriptstest.Harness, gid int64) string {
	t.Helper()
	_, link, ok, err := h.Mod.Generations.Live(ctx, gid)
	if err != nil || !ok {
		t.Fatalf("no live URL: %v", err)
	}
	return strings.TrimPrefix(link, "http://proxier.test/f/")
}

func TestGenerateFormSummaryAndRefusals(t *testing.T) {
	h := rscriptstest.New(t)
	id := h.Script("fresh-router", paramstest.Annotate(paramstest.WithEnd(paramstest.Today()), "subUrl", "@fill subscription-link"))
	h.Routers().Jumps = []routing.JumpHost{{Host: "jump-host", Port: 22, User: "admin", Tailnet: true}}
	old := h.Links().Add("Router — Old", "Family", "disabled")

	page := h.Login.MustGet("/router-scripts/1/generate")
	sitetest.AssertNoInline(t, "form", page)
	sitetest.MustContain(t, html.UnescapeString(page), "v1 · current", `name="router_name"`, "Register for routing",
		"Main · default", "jump-host:22 as admin · tailnet", "Another jump host…", "Subscription link",
		"Family · 3 servers", "Router — Old · Family · disabled", "# interface names",
		"from the link above", "192.168.89.2", `($containerNet . ".2")`, "10.20.1.1 · lanNet + .1", "On generate")

	sum := h.Login.MustPost("/router-scripts/1/generate/summary", genPost(), http.StatusOK)
	sitetest.MustNotContain(t, sum, "<html")
	sitetest.MustContain(t, html.UnescapeString(sum), "Create link Router — Dacha in Me",
		"Register router Dacha, awaiting setup, following Main, at 10.40.1.1 through jump-host",
		"Write fresh-router-Dacha-v1.rsc · 2 lines differ from v1: lanNet, subUrl",
		"Every value is a valid RouterOS literal.", "Proxier hasn't confirmed this jump host's key",
		"The file holds the router's subscription link", `id="cv-vpnGateway"`,
		`id="router-host-field" hx-swap-oob="true"`, `id="pf-subUrl" hx-swap-oob="true"`)

	f := genPost()
	f.Set("link_mode", "existing")
	f.Set("link_id", strconv.FormatInt(old, 10))
	f.Set("router_mode", "existing")
	sitetest.MustContain(t, html.UnescapeString(h.Login.MustPost("/router-scripts/1/generate/summary", f, http.StatusOK)),
		"Use link Router — Old", "The link is disabled", "Router: Choose a router.")
	f.Set("link_mode", "type")
	f.Set("router_mode", "none")
	f.Set("lock.subUrl", "link")
	sitetest.MustContain(t, h.Login.MustPost("/router-scripts/1/generate/summary", f, http.StatusOK), "Not registered for routing", `id="pf-subUrl" hx-swap-oob`)

	plain := h.Script("plain", paramstest.WithEnd(paramstest.Today()))
	sec := h.Script("secret", paramstest.Annotate(paramstest.WithEnd(paramstest.Today()), "subUrl", "@secret"))
	f2 := genPost()
	f2.Set("router_mode", "none")
	ps := html.UnescapeString(h.Login.MustPost("/router-scripts/"+strconv.FormatInt(plain, 10)+"/generate/summary", f2, http.StatusOK))
	sitetest.MustContain(t, ps, "Next: download it, or create a one-time fetch URL.")
	sitetest.MustNotContain(t, ps, "so it is a secret")
	ss := html.UnescapeString(h.Login.MustPost("/router-scripts/"+strconv.FormatInt(sec, 10)+"/generate/summary", f2, http.StatusOK))
	sitetest.MustContain(t, ss, "The file holds secret values, so it is a secret.")
	sitetest.MustNotContain(t, ss, "subscription link, so")

	bad := genPost()
	bad.Set("router_name", "")
	bad.Set("p.lanNet", "10.99.9")
	bad.Set("p.wanIface", "bad\"value")
	sitetest.MustContain(t, html.UnescapeString(h.Login.MustPost("/router-scripts/1/generate", bad, http.StatusUnprocessableEntity)),
		`value="10.99.9"`, "Type the router's name", "Nothing was created")
	h.Login.MustRedirect("/router-scripts/1/generate", genPost(), "/router-scripts/generations/1")

	sitetest.Must(t, h.Mod.Scripts.Archive(ctx, id, true, "admin"))
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/1/generate"), http.StatusConflict)
	sitetest.ExpectCode(t, h.Login.Post("/router-scripts/1/generate", genPost()), http.StatusConflict)
	_, err := h.Mod.Scripts.Create(ctx, scripts.New{Name: "empty", Body: "# PARAMETERS\n:local a \"1\"\n"}, "admin")
	sitetest.Must(t, err)
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/4/generate"), http.StatusConflict)
}

func TestGenerationPageDownloadChangesAndListing(t *testing.T) {
	h := rscriptstest.New(t)
	gid := dacha(t, h)
	res := h.Login.Get("/router-scripts/generations/1")
	sitetest.ExpectCode(t, res, http.StatusOK)
	if res.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("Cache-Control = %q", res.Header().Get("Cache-Control"))
	}
	page := res.Body.String()
	sitetest.AssertNoInline(t, "generation", page)
	sitetest.MustContain(t, html.UnescapeString(page), "generation #1", "<h1>Dacha</h1>", "fresh-router v1 · generated",
		"Download .rsc", `href="/router-scripts/1/generate?from=1"`, `href="/routing/routers/1"`, "awaiting setup · Main",
		`href="/links/1"`, "Router — Dacha", "Family · active", "fresh-router-Dacha-v1.rsc",
		"4 lines differ from v1: lanNet, subUrl, image, proxierKey", "Show all 19", "•••", "· secret", "Proxier's public key", "from the link")
	sitetest.MustNotContain(t, page, "s3cr3t-image", "proxier.test/s/")
	if strings.Index(page, ">lanNet<") > strings.Index(page, "<details") || strings.Count(page, ">wanIface<") != 1 {
		t.Error("changed values should precede details")
	}

	ch := h.Login.MustGet("/router-scripts/generations/1/changes")
	sitetest.AssertNoInline(t, "changes", ch)
	sitetest.MustContain(t, html.UnescapeString(ch), `"10.40.1"`, `:local subUrl "•••"`, `:local image "•••"`, "secret values shown as •••")
	sitetest.MustNotContain(t, ch, "s3cr3t-image", "proxier.test/s/", "files.example.com/subscription")
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/generations/1/changes?view=split"), "split")

	if r := h.Site.Do(sitetest.Req{Path: "/router-scripts/generations/1/download"}); r.Code != http.StatusSeeOther || !strings.HasPrefix(r.Header().Get("Location"), "/login") {
		t.Fatalf("unauth download: %d", r.Code)
	}
	before := len(h.Events(""))
	dl := h.Login.Get("/router-scripts/generations/1/download")
	want, _ := h.Mod.Generations.Body(ctx, gid, access.All)
	if dl.Code != http.StatusOK || dl.Body.String() != string(want) || dl.Header().Get("Content-Disposition") != `attachment; filename="fresh-router-Dacha-v1.rsc"` ||
		dl.Header().Get("Cache-Control") != "no-store" || len(h.Events("")) != before {
		t.Fatalf("download: %d %v", dl.Code, dl.Header())
	}

	h.Generate(1, "Parents", func(f *generations.Form) { f.Router.Mode, f.Link.Mode = generations.RouterNone, generations.LinkType })
	h.Generate(1, "Office", func(f *generations.Form) { f.Router.Mode, f.Link.Mode = generations.RouterNew, generations.LinkType })
	h.Routers().SetState(2, "active", time.Now())

	sp := h.Login.MustGet("/router-scripts/1")
	sitetest.MustContain(t, sp, `href="/router-scripts/generations/1"`, `href="/router-scripts/generations/3"`, "awaiting setup", "not registered", "st-unknown", "st-ok")
	if strings.Index(sp, ">Office<") > strings.Index(sp, ">Dacha<") {
		t.Error("generations not newest first")
	}
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts"), "3 · 1 awaiting setup")
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/1/versions/1"), "Generate from this version", `/router-scripts/1/generate?version=1`)

	lctx := i18n.WithLocalizer(context.Background(), h.App.I18n.Localizer(i18n.EN, nil))
	if hits, err := h.Mod.Search(lctx, rscriptstest.Owner, "DACH", 10); err != nil || len(hits) != 1 || hits[0].Meta != "generation · fresh-router v1" {
		t.Errorf("search generation: %+v %v", hits, err)
	}
	if names, err := h.Mod.NameSubjects(lctx, "generation", []string{"1", "9"}); err != nil || len(names) != 1 || names["1"].Label != "Dacha · fresh-router v1" {
		t.Errorf("NameSubjects generation: %+v %v", names, err)
	}
	sitetest.MustContain(t, h.Login.MustGet("/activity?subject=generation:1"), `href="/router-scripts/generations/1"`)

	h.Routers().SetState(1, "removed", time.Time{})
	h.Links().Delete(1)
	sitetest.MustContain(t, html.UnescapeString(h.Login.MustGet("/router-scripts/generations/1")), "Router — Dacha", "· deleted", "removed")
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/generations/9"), http.StatusNotFound)
}

func TestFetchURLAfterImportAndHistory(t *testing.T) {
	h := rscriptstest.New(t)
	gid := dacha(t, h)
	after := func() string { return h.Login.MustGet("/router-scripts/generations/1/after") }

	p := h.Login.MustGet("/router-scripts/generations/1")
	sitetest.MustContain(t, html.UnescapeString(p), "No fetch URL. One works once, for 1 hour.", "Create fetch URL",
		"The script lets Proxier's user log in with Proxier's key (proxierKey).",
		"awaiting setup · Proxier tries Dacha every 10 min until 16 Oct.", `hx-trigger="every 10s"`, "No fetch URLs yet.")
	sitetest.MustNotContain(t, p, "/f/", "hx-swap-oob")

	h.Login.MustRedirect("/router-scripts/generations/1/fetch-url", url.Values{}, "/router-scripts/generations/1#fetch-url")
	tok := fetchToken(t, h, gid)
	h.Advance(2 * time.Minute)
	p = h.Login.MustGet("/router-scripts/generations/1")
	sitetest.AssertNoInline(t, "fetch area", p)
	sitetest.MustContain(t, html.UnescapeString(p), "expires at 16:00 · in 58 min",
		`/tool fetch url="http://proxier.test/f/••••••••" dst-path=fresh-router.rsc`, "/import fresh-router.rsc",
		`data-copy="http://proxier.test/f/`+tok+`"`, "Copy both lines", `data-key="y"`, "New fetch URL…")

	reveal := h.Login.MustGet("/router-scripts/generations/1/fetch-url/reveal")
	sitetest.MustNotContain(t, reveal, "<html")
	sitetest.MustContain(t, html.UnescapeString(reveal), "<code>http://<wbr>proxier.test/<wbr>f/<wbr>"+tok+"</code>", "Hide", "fetch-url/reveal?hide=1")
	urlFieldRe := regexp.MustCompile(`<div [^>]*class="urlfield">\s*<code[^>]*>(?:[^<]|<wbr>)+</code>\s*<div class="url-btns"><button [^>]*>(Reveal|Hide)</button>\s*<button [^>]*>Copy</button></div>\s*</div>`)
	for name, body := range map[string]string{"masked": p, "revealed": reveal} {
		if !urlFieldRe.MatchString(body) {
			t.Errorf("%s: URL buttons not grouped in .url-btns", name)
		}
	}

	h.Routers().Update(1, func(r *routing.RegisteredRouter) { r.Jump = "jump-host:22" })
	sitetest.MustContain(t, after(), "waiting", ", through jump-host.", `id="fetch-url-state"`, `hx-swap-oob="true"`)
	h.Login.MustRedirect("/router-scripts/generations/1/fetch-url", url.Values{}, "/router-scripts/generations/1#fetch-url")
	h.Advance(61 * time.Minute)
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/generations/1"), "expired · create a new one", "Create fetch URL")
	_, err := h.Mod.Generations.Expire(ctx, "job:1")
	sitetest.Must(t, err)
	h.Login.MustRedirect("/router-scripts/generations/1/fetch-url", url.Values{}, "/router-scripts/generations/1#fetch-url")
	sitetest.ExpectCode(t, h.Site.Do(sitetest.Req{Path: "/f/" + fetchToken(t, h, gid), Header: http.Header{"User-Agent": {"Mikrotik/7.24.5 Fetch"}}, Addr: "198.51.100.4:51000"}), http.StatusOK)
	sitetest.MustContain(t, after(), "fetched at 16:03 from 198.51.100.4 · Mikrotik/7.24.5 Fetch", "used at 16:03", `hx-trigger="every 10s"`)

	h.Advance(8 * 24 * time.Hour)
	never := after()
	sitetest.MustContain(t, never, "never connected · open the router and run Test connection", `href="/routing/routers/1"`)
	sitetest.MustNotContain(t, never, "hx-trigger")

	conn := h.Now.Add(-time.Hour)
	h.Routers().Update(1, func(r *routing.RegisteredRouter) { r.State, r.ConnectedAt = "active", conn })
	sitetest.MustContain(t, after(), "connected at 15:03 · first sync queued", `hx-trigger="every 10s"`)
	h.Routers().Update(1, func(r *routing.RegisteredRouter) { r.LastResult, r.LastError = "failed", "connect: refused" })
	sitetest.MustContain(t, after(), "first sync failed: connect: refused")
	h.Routers().Update(1, func(r *routing.RegisteredRouter) {
		r.LastResult, r.LastError, r.LastSyncAt = "synced", "", conn.Add(time.Minute)
	})
	synced := after()
	sitetest.MustContain(t, synced, "connected at 15:03 · synced at 15:04")
	sitetest.MustNotContain(t, synced, "hx-trigger")
	h.Routers().SetState(1, "removed", time.Time{})
	sitetest.MustContain(t, after(), "removed from Routing")

	hist := h.Login.MustGet("/router-scripts/generations/1")
	sitetest.MustContain(t, hist, "replaced by a newer one", "expired unused", "used 2026-10-09 16:03 from 198.51.100.4 · Mikrotik/7.24.5 Fetch")
	if strings.Count(hist, `class="row gen-hist"`) != 3 {
		t.Errorf("history rows = %d, want 3", strings.Count(hist, `class="row gen-hist"`))
	}

	plainID := h.Script("plain", paramstest.WithEnd(paramstest.Today()))
	h.Generate(plainID, "Office", func(f *generations.Form) { f.Link.Mode = generations.LinkType })
	sitetest.MustContain(t, html.UnescapeString(h.Login.MustGet("/router-scripts/generations/2/after")), "Add Proxier's key to the router", rscriptstest.FakeKeyCommands)
	h.Generate(plainID, "Nobody", func(f *generations.Form) { f.Link.Mode, f.Router.Mode = generations.LinkType, generations.RouterNone })
	sitetest.MustContain(t, html.UnescapeString(h.Login.MustGet("/router-scripts/generations/3/after")), "Not needed: the router isn't registered for routing.", "not registered for routing")
}
