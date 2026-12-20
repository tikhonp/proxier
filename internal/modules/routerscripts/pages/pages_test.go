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
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	ctx   = context.Background()
	check = rscriptstest.Check
)

func hl(t *testing.T) (func(string, ...string), func(string, ...string)) {
	return func(s string, w ...string) { t.Helper(); sitetest.MustContain(t, s, w...) },
		func(s string, b ...string) { t.Helper(); sitetest.MustNotContain(t, s, b...) }
}
func create(t *testing.T, h *rscriptstest.Harness, name, body string) int64 {
	t.Helper()
	return rscriptstest.Must(h.Mod.Scripts.Create(ctx, scripts.New{Name: name, Body: body}, "admin"))(t)
}
func genPost() url.Values {
	return url.Values{
		"version": {"1"}, "router_name": {"Dacha"}, "link_mode": {"create"}, "link_sub": {"2"},
		"router_mode": {"new"}, "router_jump": {"jump-host:22"}, "router_port": {"22"}, "router_user": {"proxier"}, "p.lanNet": {"10.40.1"},
	}
}
func fetchToken(t *testing.T, h *rscriptstest.Harness, gid int64) string {
	t.Helper()
	_, link, ok, err := h.Mod.Generations.Live(ctx, gid)
	check(t, err == nil && ok, "no live URL: %v", err)
	return strings.TrimPrefix(link, "http://proxier.test/f/")
}

func TestScriptsListPagePanelPublishVersionDiffAndCRUD(t *testing.T) {
	h, end, today := rscriptstest.New(t), paramstest.WithEnd(paramstest.Today()), paramstest.Today()
	has, lacks := hl(t)
	has(h.Login.MustGet("/router-scripts"), "A router script is a RouterOS file", `data-action="rs.new"`)
	h.Script("fresh-router", end)
	h.Exec(`UPDATE rscripts_scripts SET description = 'bootstrap a MikroTik' WHERE id = 1`)
	h.Exec(`INSERT INTO rscripts_generations (script_id, version, router_name, file_name, created_at, created_by) VALUES (1, 1, 'Dacha', 'x', '2026-10-09T12:00:00.000Z', 'admin')`)
	noDraft := h.Login.MustGet("/router-scripts/1")
	sitetest.AssertNoInline(t, "no draft", noDraft)
	has(noDraft, `data-action="rs.edit"`, "No draft. Edit makes one from v1, the current version.",
		"current v1 · 1 generation", ">Versions<", "v1", "· current", ">Generations<", ">Actions<", "Edit details", "Archive", "Delete…", ">Activity<", "Published fresh-router v1")
	lacks(noDraft, `data-code="routeros"`, "Discard draft", "data-code-full")
	h.Login.MustRedirect("/router-scripts/1/edit", nil, "/router-scripts/1#draft")
	draftPage := h.Login.MustGet("/router-scripts/1")
	sitetest.AssertNoInline(t, "draft", draftPage)
	has(draftPage, `id="draft-body"`, `data-code="routeros"`, `hx-post="/router-scripts/1/draft/parameters"`, `hx-trigger="input changed delay:400ms"`, `hx-target="#params-panel"`, `hx-swap="outerHTML"`,
		`name="revision" value="1"`, `id="params-panel"`, `data-code-findings="draft-body"`, "Detected parameters · 18", "Publish v2…", "js/editor.bundle.js", `data-code-save`, `form="draft-form"`,
		"draft based on v1", "Discard draft…", "interface names", "vpnGateway", "→ 192.168.89.2", `&#34;10.20.1&#34;`, "Saved the draft of fresh-router", `<section class="area rs-area" id="draft"`, `data-code-wrap`, `data-code-full`, ">Full screen<", "In a code editor")
	lacks(draftPage, `data-action="rs.edit"`)
	create(t, h, "broken", string(paramstest.Replace(paramstest.Annotate(end, "subUrl", "@fil x"), ":local wanIface \"ether1\"\n", ":local wanIface \"ether1\"\n:local lanNet \"1\"\n")))
	sitetest.Must(t, h.Mod.Scripts.Archive(ctx, h.Script("old", []byte("# none\n")), true, "admin"))
	list := h.Login.MustGet("/router-scripts")
	sitetest.AssertNoInline(t, "list", list)
	has(list, ">fresh-router<", "bootstrap a MikroTik", ">v1<", "9 Oct 2026", "draft · 18 parameters", ">broken<", "no version yet", "draft · 2 problems", "Show archived (1)", `data-href="/router-scripts/1"`)
	lacks(list, ">old<")
	arch, vp := h.Login.MustGet("/router-scripts?archived=1"), h.Login.MustGet("/router-scripts/2")
	has(arch, ">old<", "no draft")
	lacks(arch, ">fresh-router<")
	has(vp, "no version yet · draft", "Publish v1…")
	lacks(vp, "Discard draft")
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/99"), 404)
	before := h.Count(`SELECT count(*) FROM events`)
	panelBody := string(paramstest.Annotate(paramstest.Replace(paramstest.Annotate(end, "subUrl", "@fill subscription-link"),
		":local wanIface \"ether1\"\n", ":local wanIface \"ether1\"\n:local lanNet \"1\"\n"), "dohIP", "@secret"))
	panel := h.Login.MustPost("/router-scripts/2/draft/parameters", url.Values{"body": {panelBody}}, 200, sitetest.HX)
	lacks(panel, "<html", "8.8.8.8")
	has(panel, `id="params-panel"`, `data-code-findings="draft-body"`, "Detected parameters · 18", ">subUrl<", "@fill subscription-link", ">dohIP<", "•••", ">vpnGateway<", `= ($containerNet . &#34;.2&#34;)`,
		"→ 192.168.89.2", "interface names", `data-code-finding`, `data-line="27"`, `data-sev="error"`, "Duplicate parameter lanNet.")
	check(t, h.Count(`SELECT count(*) FROM events`) == before, "panel event")
	has(h.Login.MustPost("/router-scripts/2/draft/parameters", url.Values{"body": {"/system identity set name=x\n"}}, 200), "No PARAMETERS block")
	has(h.Login.MustPost("/router-scripts/1/draft/parameters", url.Values{"body": {string(paramstest.Replace(end, ":local vethName \"vless\"\n", ""))}}, 200), "vethName was in v1 and is gone here.")
	tricky := "\n# PARAMETERS\n:local a \"<b> & \\\"c\\\"\"\n# END PARAMETERS\n:put \"</textarea><script>x</script>\"\n"
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts", url.Values{"name": {"tricky"}, "body": {tricky}}, nil), 303)
	tp := h.Login.MustGet("/router-scripts/4")
	lacks(tp, "</textarea><script>")
	shown := sitetest.Textarea(t, tp, "draft-body")
	check(t, shown == tricky, "textarea round trip")
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts/4/draft", url.Values{"revision": {"1"}, "body": {strings.ReplaceAll(shown, "\n", "\r\n")}}, nil), 303)
	d, _ := h.Mod.Scripts.Draft(ctx, 4)
	res := h.Login.PostMultipart("/router-scripts/4/draft", url.Values{"revision": {"1"}, "body": {shown + "# more\n"}, "next": {"publish"}}, nil)
	check(t, d.Body == tricky && d.Revision == 1 && res.Code == 303 && res.Header().Get("Location") == "/router-scripts/4/publish", "draft save/next")
	stale := h.Login.PostMultipart("/router-scripts/4/draft", url.Values{"revision": {"1"}, "body": {"my text\r\n"}}, nil)
	sitetest.ExpectCode(t, stale, 409)
	sb := stale.Body.String()
	has(sb, "The draft changed since you opened it (another tab saved it).", `data-action="rs.reload"`)
	check(t, sitetest.Textarea(t, sb, "draft-body") == "my text\n", "stale textarea")
	for _, act := range []string{"rs.save", "rs.publish"} {
		i := strings.Index(sb, `data-action="`+act+`"`)
		check(t, strings.Contains(sb[strings.LastIndex(sb[:i], "<"):i+strings.Index(sb[i:], ">")], "disabled"), "%s disabled", act)
	}
	h2 := rscriptstest.New(t)
	create(t, h2, "fresh-router", string(today))
	pp := h2.Login.MustGet("/router-scripts/1/publish")
	sitetest.AssertNoInline(t, "publish", pp)
	has(pp, "Publish v1", "1 warning", "line 66", "the last values read are minVer, ver, v", `name="notes"`, `name="confirm"`, "The slug fresh-router is fixed from now on.", `name="revision" value="1"`)
	has(h2.Login.MustPost("/router-scripts/1/publish", url.Values{"revision": {"1"}, "notes": {"first"}}, 422), "Tick the box to publish with the warnings.")
	create(t, h2, "broken", string(paramstest.Annotate(end, "subUrl", "@fil subscription-link")))
	bp := h2.Login.MustGet("/router-scripts/2/publish")
	has(bp, "1 error", "Unknown annotation @fil.")
	lacks(bp, `name="confirm"`)
	h2.Login.MustPost("/router-scripts/2/publish", url.Values{"revision": {"1"}, "confirm": {"1"}}, 422)
	h2.Login.MustPost("/router-scripts/1/publish", url.Values{"revision": {"7"}, "confirm": {"1"}}, 409)
	h2.Login.MustRedirect("/router-scripts/1/publish", url.Values{"revision": {"1"}, "confirm": {"1"}, "notes": {"first"}}, "/router-scripts/1?published=1")
	has(h2.Login.MustGet("/router-scripts/1?published=1"), "Published v1.", "first")
	h2.Publish(1, paramstest.Replace(end, `"10.20.1"`, `"10.40.1"`))
	vp1 := h2.Login.MustGet("/router-scripts/1/versions/1")
	sitetest.AssertNoInline(t, "version", vp1)
	has(vp1, `class="c1"`, `id="body-L66"`, `class="cl-note warning"`, "Detected parameters · 19", "Make current")
	check(t, strings.Index(vp1, `cl-note warning`) >= strings.Index(vp1, `id="body-L66"`) && strings.Index(vp1, `cl-note warning`) <= strings.Index(vp1, `id="body-L67"`), "warning L66")
	diff := h2.Login.MustGet("/router-scripts/1/diff?from=1&to=2")
	sitetest.AssertNoInline(t, "diff", diff)
	has(diff, "10.40.1", "# END PARAMETERS", `class="diff"`)
	has(h2.Login.MustGet("/router-scripts/1/diff?from=1&to=2&view=split"), `class="diff split"`)
	has(h2.Login.MustGet("/router-scripts/1/diff?from=2&to=2"), "The two are the same.")
	has(h2.Login.MustGet("/router-scripts/1/diff"), "fresh-router: v1 → v2")
	rscriptstest.Must(h2.Mod.Scripts.EditDraft(ctx, 1, "admin"))(t)
	has(h2.Login.MustGet("/router-scripts/1/diff"), "fresh-router: v2 → draft")
	sitetest.ExpectCode(t, h2.Login.Get("/router-scripts/1/diff?from=9&to=2"), 404)
	dl := h2.Login.Get("/router-scripts/1/versions/1/download")
	check(t, dl.Code == 200 && dl.Body.String() == string(today) && dl.Header().Get("Content-Disposition") == `attachment; filename="fresh-router-v1.rsc"` && dl.Header().Get("Cache-Control") == "no-store" && dl.Header().Get("Content-Type") == "text/plain; charset=utf-8", "download")
	sitetest.ExpectCode(t, h2.Login.Get("/router-scripts/1/versions/3/download"), 404)
	h2.Login.MustRedirect("/router-scripts/1/versions/1/current", nil, "/router-scripts/1?current=1")
	has(h2.Login.MustGet("/router-scripts/1?current=1"), "v1 is current: new generations use it.")
	sitetest.AssertNoInline(t, "new", h2.Login.MustGet("/router-scripts/new"))
	sitetest.ExpectCode(t, h2.Login.PostMultipart("/router-scripts", url.Values{"name": {"up.rsc"}, "body": {"ignored"}}, map[string]sitetest.File{"file": {Name: "up.rsc", Data: today}}), 303)
	check(t, rscriptstest.Must(h2.Mod.Scripts.Get(ctx, 3))(t).Slug == "up", "uploaded slug")
	bad := h2.Login.PostMultipart("/router-scripts", url.Values{"name": {"up.rsc"}, "body": {""}}, nil)
	sitetest.ExpectCode(t, bad, 422)
	has(bad.Body.String(), "Another script has this name.", "The script is empty.")
	h2.Login.MustRedirect("/router-scripts/3/details", url.Values{"name": {"up2"}, "slug": {""}, "description": {"d"}}, "/router-scripts/3")
	sc3 := rscriptstest.Must(h2.Mod.Scripts.Get(ctx, 3))(t)
	check(t, sc3.Name == "up2" && sc3.Slug == "up2" && sc3.Description == "d", "details")
	sitetest.AssertNoInline(t, "delete", h2.Login.MustGet("/router-scripts/1/delete"))
	h2.Login.MustPost("/router-scripts/1/delete", url.Values{"name": {"wrong"}}, 422)
	h2.Exec(`INSERT INTO rscripts_generations (script_id, version, router_name, file_name, created_at, created_by) VALUES (1, 1, 'Dacha', 'x', '2026-10-09T12:00:00.000Z', 'admin')`)
	has(h2.Login.MustGet("/router-scripts/1/delete"), "1 generation was made from fresh-router; archive it instead.", `data-action="rs.archive_instead"`)
	h2.Login.MustPost("/router-scripts/1/delete", url.Values{"name": {"fresh-router"}}, 409)
	h2.Exec(`DELETE FROM rscripts_generations`)
	h2.Login.MustRedirect("/router-scripts/1/delete", url.Values{"slug": {"fresh-router"}}, "/router-scripts")
	sitetest.ExpectCode(t, h2.Login.Get("/router-scripts/1"), 404)
}

func TestGenerateFormGenerationPageAndFetchFlow(t *testing.T) {
	h := rscriptstest.New(t)
	has, lacks := hl(t)
	id := h.Script("fresh-router", paramstest.Annotate(paramstest.WithEnd(paramstest.Today()), "subUrl", "@fill subscription-link"))
	h.Routers().Jumps = []routing.JumpHost{{Host: "jump-host", Port: 22, User: "admin", Tailnet: true}}
	old := h.Links().Add("Router — Old", "Family", "disabled")
	page := h.Login.MustGet("/router-scripts/1/generate")
	sitetest.AssertNoInline(t, "form", page)
	has(html.UnescapeString(page), "v1 · current", `name="router_name"`, "Register for routing", "Main · default", "jump-host:22 as admin · tailnet", "Another jump host…",
		"Subscription link", "Family · 3 servers", "Router — Old · Family · disabled", "# interface names", "from the link above", "192.168.89.2", `($containerNet . ".2")`, "10.20.1.1 · lanNet + .1", "On generate")
	sum := h.Login.MustPost("/router-scripts/1/generate/summary", genPost(), 200)
	lacks(sum, "<html")
	has(html.UnescapeString(sum), "Create link Router — Dacha in Me", "Register router Dacha, awaiting setup, following Main, at 10.40.1.1 through jump-host",
		"Write fresh-router-Dacha-v1.rsc · 2 lines differ from v1: lanNet, subUrl", "Every value is a valid RouterOS literal.", "Proxier hasn't confirmed this jump host's key",
		"The file holds the router's subscription link", `id="cv-vpnGateway"`, `id="router-host-field" hx-swap-oob="true"`, `id="pf-subUrl" hx-swap-oob="true"`)
	f := genPost()
	f.Set("link_mode", "existing")
	f.Set("link_id", strconv.FormatInt(old, 10))
	f.Set("router_mode", "existing")
	has(html.UnescapeString(h.Login.MustPost("/router-scripts/1/generate/summary", f, 200)), "Use link Router — Old", "The link is disabled", "Router: Choose a router.")
	f.Set("link_mode", "type")
	f.Set("router_mode", "none")
	f.Set("lock.subUrl", "link")
	has(h.Login.MustPost("/router-scripts/1/generate/summary", f, 200), "Not registered for routing", `id="pf-subUrl" hx-swap-oob`)
	plain, sec := h.Script("plain", paramstest.WithEnd(paramstest.Today())), h.Script("secret", paramstest.Annotate(paramstest.WithEnd(paramstest.Today()), "subUrl", "@secret"))
	f2 := genPost()
	f2.Set("router_mode", "none")
	ps, ss := html.UnescapeString(h.Login.MustPost("/router-scripts/"+strconv.FormatInt(plain, 10)+"/generate/summary", f2, 200)), html.UnescapeString(h.Login.MustPost("/router-scripts/"+strconv.FormatInt(sec, 10)+"/generate/summary", f2, 200))
	has(ps, "Next: download it, or create a one-time fetch URL.")
	lacks(ps, "so it is a secret")
	has(ss, "The file holds secret values, so it is a secret.")
	lacks(ss, "subscription link, so")
	bad := genPost()
	bad.Set("router_name", "")
	bad.Set("p.lanNet", "10.99.9")
	bad.Set("p.wanIface", "bad\"value")
	has(html.UnescapeString(h.Login.MustPost("/router-scripts/1/generate", bad, 422)), `value="10.99.9"`, "Type the router's name", "Nothing was created")
	h.Login.MustRedirect("/router-scripts/1/generate", genPost(), "/router-scripts/generations/1")
	sitetest.Must(t, h.Mod.Scripts.Archive(ctx, id, true, "admin"))
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/1/generate"), 409)
	sitetest.ExpectCode(t, h.Login.Post("/router-scripts/1/generate", genPost()), 409)
	create(t, h, "empty", "# PARAMETERS\n:local a \"1\"\n")
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/4/generate"), 409)
	h2 := rscriptstest.New(t)
	gid := h2.Generate(h2.Script("fresh-router", paramstest.Annotate(paramstest.Annotated(), "image", "@secret")), "Dacha", func(f *generations.Form) {
		f.Values["lanNet"], f.Values["image"], f.Link.SubscriptionID = "10.40.1", "s3cr3t-image", 1
	})
	res := h2.Login.Get("/router-scripts/generations/1")
	check(t, res.Code == 200 && res.Header().Get("Cache-Control") == "no-store", "gen page")
	gp := res.Body.String()
	sitetest.AssertNoInline(t, "generation", gp)
	has(html.UnescapeString(gp), "generation #1", "<h1>Dacha</h1>", "fresh-router v1 · generated", "Download .rsc", `href="/router-scripts/1/generate?from=1"`, `href="/routing/routers/1"`,
		"awaiting setup · Main", `href="/links/1"`, "Router — Dacha", "Family · active", "fresh-router-Dacha-v1.rsc", "4 lines differ from v1: lanNet, subUrl, image, proxierKey", "Show all 19",
		"•••", "· secret", "Proxier's public key", "from the link", "No fetch URL. One works once, for 1 hour.", "Create fetch URL", "The script lets Proxier's user log in with Proxier's key (proxierKey).",
		"awaiting setup · Proxier tries Dacha every 10 min until 16 Oct.", `hx-trigger="every 10s"`, "No fetch URLs yet.")
	lacks(gp, "s3cr3t-image", "proxier.test/s/", "/f/", "hx-swap-oob")
	check(t, strings.Index(gp, ">lanNet<") <= strings.Index(gp, "<details") && strings.Count(gp, ">wanIface<") == 1, "changed before details")
	chRec := h2.Login.Get("/router-scripts/generations/1/changes")
	check(t, chRec.Code == 200 && chRec.Header().Get("Cache-Control") == "no-store", "changes headers")
	ch := chRec.Body.String()
	sitetest.AssertNoInline(t, "changes", ch)
	has(html.UnescapeString(ch), `"10.40.1"`, `:local subUrl "•••"`, `:local image "•••"`, "secret values shown as •••")
	lacks(ch, "s3cr3t-image", "proxier.test/s/", "files.example.com/subscription")
	has(h2.Login.MustGet("/router-scripts/generations/1/changes?view=split"), "split")
	unauth, before, dl := h2.Site.Do(sitetest.Req{Path: "/router-scripts/generations/1/download"}), len(h2.Events("")), h2.Login.Get("/router-scripts/generations/1/download")
	check(t, unauth.Code == 303 && strings.HasPrefix(unauth.Header().Get("Location"), "/login") && dl.Code == 200 &&
		dl.Body.String() == string(rscriptstest.Must(h2.Mod.Generations.Body(ctx, gid, access.All))(t)) &&
		dl.Header().Get("Content-Disposition") == `attachment; filename="fresh-router-Dacha-v1.rsc"` && dl.Header().Get("Cache-Control") == "no-store" && len(h2.Events("")) == before, "download")
	after := func() string {
		r := h2.Login.Get("/router-scripts/generations/1/after")
		check(t, r.Code == 200 && r.Header().Get("Cache-Control") == "no-store" && !strings.Contains(r.Body.String(), "<html"), "after headers")
		return r.Body.String()
	}
	newFetch := func() {
		h2.Login.MustRedirect("/router-scripts/generations/1/fetch-url", url.Values{}, "/router-scripts/generations/1#fetch-url")
	}
	newFetch()
	tok := fetchToken(t, h2, gid)
	h2.Advance(2 * time.Minute)
	p := h2.Login.MustGet("/router-scripts/generations/1")
	sitetest.AssertNoInline(t, "fetch area", p)
	has(html.UnescapeString(p), "expires at 16:00 · in 58 min", `/tool fetch url="http://proxier.test/f/••••••••" dst-path=fresh-router.rsc`, "/import fresh-router.rsc",
		`data-copy="http://proxier.test/f/`+tok+`"`, "Copy both lines", `data-key="y"`, "New fetch URL…")
	reveal := h2.Login.MustGet("/router-scripts/generations/1/fetch-url/reveal")
	lacks(reveal, "<html")
	has(html.UnescapeString(reveal), "<code>http://<wbr>proxier.test/<wbr>f/<wbr>"+tok+"</code>", "Hide", "fetch-url/reveal?hide=1")
	urlFieldRe := regexp.MustCompile(`<div [^>]*class="urlfield">\s*<code[^>]*>(?:[^<]|<wbr>)+</code>\s*<div class="url-btns"><button [^>]*>(Reveal|Hide)</button>\s*<button [^>]*>Copy</button></div>\s*</div>`)
	check(t, urlFieldRe.MatchString(p) && urlFieldRe.MatchString(reveal), "url-btns")
	h2.Routers().Update(1, func(r *routing.RegisteredRouter) { r.Jump = "jump-host:22" })
	has(after(), "waiting", ", through jump-host.", `id="fetch-url-state"`, `hx-swap-oob="true"`)
	newFetch()
	h2.Advance(61 * time.Minute)
	has(h2.Login.MustGet("/router-scripts/generations/1"), "expired · create a new one", "Create fetch URL")
	rscriptstest.Must(h2.Mod.Generations.Expire(ctx, "job:1"))(t)
	newFetch()
	sitetest.ExpectCode(t, h2.Site.Do(sitetest.Req{Path: "/f/" + fetchToken(t, h2, gid), Header: http.Header{"User-Agent": {"Mikrotik/7.24.5 Fetch"}}, Addr: "198.51.100.4:51000"}), 200)
	has(after(), "fetched at 16:03 from 198.51.100.4 · Mikrotik/7.24.5 Fetch", "used at 16:03", `hx-trigger="every 10s"`)
	h2.Advance(8 * 24 * time.Hour)
	never := after()
	has(never, "never connected · open the router and run Test connection", `href="/routing/routers/1"`)
	lacks(never, "hx-trigger")
	conn := h2.Now.Add(-time.Hour)
	h2.Routers().Update(1, func(r *routing.RegisteredRouter) { r.State, r.ConnectedAt = "active", conn })
	has(after(), "connected at 15:03 · first sync queued", `hx-trigger="every 10s"`)
	h2.Routers().Update(1, func(r *routing.RegisteredRouter) { r.LastResult, r.LastError = "failed", "connect: refused" })
	has(after(), "first sync failed: connect: refused")
	h2.Routers().Update(1, func(r *routing.RegisteredRouter) {
		r.LastResult, r.LastError, r.LastSyncAt = "synced", "", conn.Add(time.Minute)
	})
	synced := after()
	has(synced, "connected at 15:03 · synced at 15:04")
	lacks(synced, "hx-trigger")
	hist := h2.Login.MustGet("/router-scripts/generations/1")
	has(hist, "replaced by a newer one", "expired unused", "used 2026-10-09 16:03 from 198.51.100.4 · Mikrotik/7.24.5 Fetch")
	check(t, strings.Count(hist, `class="row gen-hist"`) == 3, "history rows")
	h2.Generate(1, "Parents", func(f *generations.Form) { f.Router.Mode, f.Link.Mode = generations.RouterNone, generations.LinkType })
	h2.Generate(1, "Office", func(f *generations.Form) { f.Router.Mode, f.Link.Mode = generations.RouterNew, generations.LinkType })
	sp := h2.Login.MustGet("/router-scripts/1")
	has(sp, `href="/router-scripts/generations/1"`, `href="/router-scripts/generations/3"`, "awaiting setup", "not registered", "st-unknown", "st-ok")
	check(t, strings.Index(sp, ">Office<") < strings.Index(sp, ">Dacha<"), "newest first")
	has(h2.Login.MustGet("/router-scripts"), "3 · 1 awaiting setup")
	has(h2.Login.MustGet("/router-scripts/1/versions/1"), "Generate from this version", `/router-scripts/1/generate?version=1`)
	lctx := i18n.WithLocalizer(ctx, h2.App.I18n.Localizer(i18n.EN, nil))
	hits, names := rscriptstest.Must(h2.Mod.Search(lctx, rscriptstest.Owner, "DACH", 10))(t), rscriptstest.Must(h2.Mod.NameSubjects(lctx, "generation", []string{"1", "9"}))(t)
	check(t, len(hits) == 1 && hits[0].Meta == "generation · fresh-router v1" && len(names) == 1 && names["1"].Label == "Dacha · fresh-router v1", "search/name")
	has(h2.Login.MustGet("/activity?subject=generation:1"), `href="/router-scripts/generations/1"`)
	h2.Routers().SetState(1, "removed", time.Time{})
	h2.Links().Delete(1)
	has(html.UnescapeString(h2.Login.MustGet("/router-scripts/generations/1")), "Router — Dacha", "· deleted", "removed")
	has(after(), "removed from Routing")
	sitetest.ExpectCode(t, h2.Login.Get("/router-scripts/generations/9"), 404)
	plainID := h2.Script("plain", paramstest.WithEnd(paramstest.Today()))
	h2.Generate(plainID, "Office2", func(f *generations.Form) { f.Link.Mode = generations.LinkType })
	has(html.UnescapeString(h2.Login.MustGet("/router-scripts/generations/4/after")), "Add Proxier's key to the router", rscriptstest.FakeKeyCommands)
	h2.Routers().Update(3, func(r *routing.RegisteredRouter) { r.KeyCommands = "" })
	noKey := html.UnescapeString(h2.Login.MustGet("/router-scripts/generations/4/after"))
	lacks(noKey, "Add Proxier's key to the router")
	has(noKey, "Not needed: the router isn't registered for routing.")
	h2.Generate(plainID, "Nobody", func(f *generations.Form) { f.Link.Mode, f.Router.Mode = generations.LinkType, generations.RouterNone })
	has(html.UnescapeString(h2.Login.MustGet("/router-scripts/generations/5/after")), "Not needed: the router isn't registered for routing.", "not registered for routing")
}

func TestAgentHandOffBandRevokeAndPoll(t *testing.T) {
	h := rscriptstest.New(t)
	has, lacks := hl(t)
	id := h.Script("fresh-router", paramstest.Annotate(paramstest.Annotated(), "lanNet", "@secret"))
	rscriptstest.Must(h.Mod.Scripts.EditDraft(ctx, id, "admin"))(t)
	base := "/router-scripts/" + strconv.FormatInt(id, 10)
	page, fb := h.Login.MustGet(base), h.Login.MustGet(base+"/agent")
	has(page, `href="`+base+`/agent"`, "Hand off to an agent…")
	lacks(page, `id="ed-poll"`)
	sitetest.AssertNoInline(t, "hand-off form", fb)
	has(html.UnescapeString(fb), "draft based on v1", "Diff against the base version", "lanNet, subUrl", "MASKED-BY-PROXIER", `name="form_id"`)
	fid := sitetest.Between(fb, `name="form_id" value="`, `"`)
	has(h.Login.MustPost(base+"/agent", url.Values{"problem": {"  "}, "agent": {"codex"}, "for": {"30"}, "form_id": {fid + "x"}}, 422), "Say what the agent should do")
	post := url.Values{"problem": {"the container does not start\nsecond line"}, "agent": {"codex"}, "for": {"30"}, "diff": {"1"}, "form_id": {fid}}
	rec := h.Login.Post(base+"/agent", post)
	check(t, rec.Code == 200 && rec.Header().Get("Cache-Control") == "no-store", "open")
	sitetest.AssertNoInline(t, "hand-off result", rec.Body.String())
	res := html.UnescapeString(rec.Body.String())
	tok := sitetest.Between(html.UnescapeString(sitetest.Between(rec.Body.String(), `data-copy="`, `"`)), "Bearer ", "`")
	check(t, strings.HasPrefix(tok, "pxa_") && len(tok) >= 40, "token")
	shown := sitetest.Between(res, `<pre class="agent-prompt" tabindex="0">`, "</pre>")
	lacks(shown, tok)
	has(shown, "pxa_••••", "You are Codex")
	has(sitetest.Between(res, `<div class="alert gold" role="status">`, "</div>"), "until the access expires <time datetime=", "</time>. To end it sooner, revoke access on the script page.")
	sess, again := rscriptstest.Must(h.Mod.Agent.Current(ctx, id))(t), h.Login.MustPost(base+"/agent", post, 200)
	check(t, sess.Agent == "codex" && sess.ExpiresAt.Sub(sess.OpenedAt.Time).Minutes() == 30 && strings.Contains(sess.Context, `"diff":true`) &&
		len(h.Events("routerscript.agent_session_opened")) == 1 && rscriptstest.Must(h.Mod.Agent.Current(ctx, id))(t).ID == sess.ID, "session/repost")
	has(again, "Already copied")
	lacks(again, "pxa_")
	revoke, withBand := base+"/agent/"+strconv.FormatInt(sess.ID, 10)+"/revoke", h.Login.MustGet(base)
	sitetest.AssertNoInline(t, "script page with session", withBand)
	has(html.UnescapeString(withBand), "Handed to Codex", "the container does not start", "0 saves · expires ",
		"/activity?module=routerscripts&actor=agent:"+strconv.FormatInt(sess.ID, 10), revoke, `id="ed-poll"`, `hx-include="#ed-revision"`, `id="ed-revision"`)
	lacks(withBand, "second line")
	d, poll := rscriptstest.Must(h.Mod.Scripts.Draft(ctx, id))(t), func(rev int) string { return h.Login.MustGet(base + "/draft/revision?revision=" + strconv.Itoa(rev)) }
	has(poll(d.Revision), `hx-get="`+base+`/draft/revision"`)
	lacks(poll(d.Revision), "data-ed-stale")
	rscriptstest.Must(h.Mod.Scripts.SaveDraft(ctx, id, d.Revision, d.Body+"\n# by the agent\n", events.AgentActor(sess.ID)))(t)
	stale := poll(d.Revision)
	has(stale, "data-ed-stale", "an agent or another tab saved it")
	lacks(stale, "hx-get")
	other := h.Script("other", paramstest.WithEnd(paramstest.Today()))
	sitetest.ExpectCode(t, h.Login.Post("/router-scripts/"+strconv.FormatInt(other, 10)+"/agent/"+strconv.FormatInt(sess.ID, 10)+"/revoke", nil), 404)
	h.Login.MustRedirect(revoke, nil, base+"?revoked=1#draft")
	h.Login.MustRedirect(revoke, nil, base+"?revoked=1#draft")
	after := h.Login.MustGet(base + "?revoked=1")
	has(after, "The agent&#39;s access was revoked.")
	lacks(after, "Handed to", `id="ed-poll"`)
	d, ev := rscriptstest.Must(h.Mod.Scripts.Draft(ctx, id))(t), h.Events("routerscript.agent_session_closed")
	check(t, strings.TrimSpace(poll(d.Revision)) == "" && len(ev) == 1 && ev[0].Payload["reason"] == "revoked", "post-revoke")
	sitetest.Must(t, h.Mod.Scripts.DiscardDraft(ctx, id, "admin"))
	lacks(h.Login.MustGet(base), base+"/agent")
	r := h.Login.Get(base + "/agent")
	check(t, r.Code == 303 && r.Header().Get("Location") == base, "GET without draft")
	h.Login.MustRedirect(base+"/agent", url.Values{"problem": {"x"}, "agent": {"codex"}}, base)
}
