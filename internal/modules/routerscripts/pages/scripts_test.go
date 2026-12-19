package pages_test

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var ctx = context.Background()

func create(t *testing.T, h *rscriptstest.Harness, name, body string) int64 {
	t.Helper()
	id, err := h.Mod.Scripts.Create(ctx, scripts.New{Name: name, Body: body}, "admin")
	sitetest.Must(t, err)
	return id
}

func TestScriptsListAndScriptPage(t *testing.T) {
	h := rscriptstest.New(t)
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts"), "A router script is a RouterOS file", `data-action="rs.new"`)

	end := paramstest.WithEnd(paramstest.Today())
	h.Script("fresh-router", end)
	h.Exec(`UPDATE rscripts_scripts SET description = 'bootstrap a MikroTik' WHERE id = 1`)
	h.Exec(`INSERT INTO rscripts_generations (script_id, version, router_name, file_name, created_at, created_by) VALUES (1, 1, 'Dacha', 'x', '2026-10-09T12:00:00.000Z', 'admin')`)

	noDraft := h.Login.MustGet("/router-scripts/1")
	sitetest.AssertNoInline(t, "no draft", noDraft)
	sitetest.MustContain(t, noDraft, `data-action="rs.edit"`, "No draft. Edit makes one from v1, the current version.",
		"current v1 · 1 generation", ">Versions<", "v1", "· current", ">Generations<", ">Actions<", "Edit details", "Archive", "Delete…", ">Activity<", "Published fresh-router v1")
	sitetest.MustNotContain(t, noDraft, `data-code="routeros"`, "Discard draft", "data-code-full")

	h.Login.MustRedirect("/router-scripts/1/edit", nil, "/router-scripts/1#draft")
	draftPage := h.Login.MustGet("/router-scripts/1")
	sitetest.AssertNoInline(t, "draft", draftPage)
	sitetest.MustContain(t, draftPage, `id="draft-body"`, `data-code="routeros"`, `hx-post="/router-scripts/1/draft/parameters"`,
		`hx-trigger="input changed delay:400ms"`, `hx-target="#params-panel"`, `hx-swap="outerHTML"`,
		`name="revision" value="1"`, `id="params-panel"`, `data-code-findings="draft-body"`, "Detected parameters · 18",
		"Publish v2…", "js/editor.bundle.js", `data-code-save`, `form="draft-form"`, "draft based on v1", "Discard draft…",
		"interface names", "vpnGateway", "→ 192.168.89.2", `&#34;10.20.1&#34;`, "Saved the draft of fresh-router",
		`<section class="area rs-area" id="draft"`, `data-code-wrap`, `data-code-full`, ">Full screen<", "In a code editor")
	sitetest.MustNotContain(t, draftPage, `data-action="rs.edit"`)

	create(t, h, "broken", string(paramstest.Replace(paramstest.Annotate(end, "subUrl", "@fil x"), ":local wanIface \"ether1\"\n", ":local wanIface \"ether1\"\n:local lanNet \"1\"\n")))
	sitetest.Must(t, h.Mod.Scripts.Archive(ctx, h.Script("old", []byte("# none\n")), true, "admin"))

	list := h.Login.MustGet("/router-scripts")
	sitetest.AssertNoInline(t, "list", list)
	sitetest.MustContain(t, list, ">fresh-router<", "bootstrap a MikroTik", ">v1<", "9 Oct 2026", "draft · 18 parameters",
		">broken<", "no version yet", "draft · 2 problems", "Show archived (1)", `data-href="/router-scripts/1"`)
	sitetest.MustNotContain(t, list, ">old<")
	arch := h.Login.MustGet("/router-scripts?archived=1")
	sitetest.MustContain(t, arch, ">old<", "no draft")
	sitetest.MustNotContain(t, arch, ">fresh-router<")

	vp := h.Login.MustGet("/router-scripts/2")
	sitetest.MustContain(t, vp, "no version yet · draft", "Publish v1…")
	sitetest.MustNotContain(t, vp, "Discard draft")
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/99"), http.StatusNotFound)
}

func TestParametersPanelDraftRoundTripAndStale(t *testing.T) {
	h := rscriptstest.New(t)
	end := paramstest.WithEnd(paramstest.Today())
	create(t, h, "fresh-router", "x")
	before := h.Count(`SELECT count(*) FROM events`)

	body := string(paramstest.Annotate(paramstest.Replace(paramstest.Annotate(end, "subUrl", "@fill subscription-link"),
		":local wanIface \"ether1\"\n", ":local wanIface \"ether1\"\n:local lanNet \"1\"\n"), "dohIP", "@secret"))
	panel := h.Login.MustPost("/router-scripts/1/draft/parameters", url.Values{"body": {body}}, http.StatusOK, sitetest.HX)
	sitetest.MustNotContain(t, panel, "<html", "8.8.8.8")
	sitetest.MustContain(t, panel, `id="params-panel"`, `data-code-findings="draft-body"`, "Detected parameters · 18",
		">subUrl<", "@fill subscription-link", ">dohIP<", "•••", ">vpnGateway<", `= ($containerNet . &#34;.2&#34;)`,
		"→ 192.168.89.2", "interface names", `data-code-finding`, `data-line="27"`, `data-sev="error"`, "Duplicate parameter lanNet.")
	if h.Count(`SELECT count(*) FROM events`) != before {
		t.Error("panel recorded an event")
	}
	sitetest.MustContain(t, h.Login.MustPost("/router-scripts/1/draft/parameters", url.Values{"body": {"/system identity set name=x\n"}}, http.StatusOK), "No PARAMETERS block")

	h.Script("v", end)
	_, err := h.Mod.Scripts.EditDraft(ctx, 2, "admin")
	sitetest.Must(t, err)
	sitetest.MustContain(t, h.Login.MustPost("/router-scripts/2/draft/parameters", url.Values{"body": {string(paramstest.Replace(end, ":local vethName \"vless\"\n", ""))}}, http.StatusOK),
		"vethName was in v1 and is gone here.")

	tricky := "\n# PARAMETERS\n:local a \"<b> & \\\"c\\\"\"\n# END PARAMETERS\n:put \"</textarea><script>x</script>\"\n"
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts", url.Values{"name": {"tricky"}, "body": {tricky}}, nil), http.StatusSeeOther)
	tp := h.Login.MustGet("/router-scripts/3")
	sitetest.MustNotContain(t, tp, "</textarea><script>")
	shown := sitetest.Textarea(t, tp, "draft-body")
	if shown != tricky {
		t.Fatalf("textarea round trip: %q", shown)
	}
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts/3/draft", url.Values{"revision": {"1"}, "body": {strings.ReplaceAll(shown, "\n", "\r\n")}}, nil), http.StatusSeeOther)
	if d, _ := h.Mod.Scripts.Draft(ctx, 3); d.Body != tricky || d.Revision != 1 {
		t.Fatalf("unchanged round trip: rev=%d", d.Revision)
	}
	if res := h.Login.PostMultipart("/router-scripts/3/draft", url.Values{"revision": {"1"}, "body": {shown + "# more\n"}, "next": {"publish"}}, nil); res.Code != http.StatusSeeOther || res.Header().Get("Location") != "/router-scripts/3/publish" {
		t.Fatalf("next=publish: %d %s", res.Code, res.Header().Get("Location"))
	}

	stale := h.Login.PostMultipart("/router-scripts/3/draft", url.Values{"revision": {"1"}, "body": {"my text\r\n"}}, nil)
	sitetest.ExpectCode(t, stale, http.StatusConflict)
	sb := stale.Body.String()
	sitetest.MustContain(t, sb, "The draft changed since you opened it (another tab saved it).", `data-action="rs.reload"`)
	if sitetest.Textarea(t, sb, "draft-body") != "my text\n" {
		t.Error("stale textarea mismatch")
	}
	for _, act := range []string{"rs.save", "rs.publish"} {
		i := strings.Index(sb, `data-action="`+act+`"`)
		if tag := sb[strings.LastIndex(sb[:i], "<") : i+strings.Index(sb[i:], ">")]; !strings.Contains(tag, "disabled") {
			t.Errorf("%s not disabled: %s", act, tag)
		}
	}
}

func TestPublishVersionDiffNewDetailsAndDeletePages(t *testing.T) {
	h := rscriptstest.New(t)
	today := paramstest.Today()
	create(t, h, "fresh-router", string(today))

	pp := h.Login.MustGet("/router-scripts/1/publish")
	sitetest.AssertNoInline(t, "publish", pp)
	sitetest.MustContain(t, pp, "Publish v1", "1 warning", "line 66", "the last values read are minVer, ver, v",
		`name="notes"`, `name="confirm"`, "The slug fresh-router is fixed from now on.", `name="revision" value="1"`)
	sitetest.MustContain(t, h.Login.MustPost("/router-scripts/1/publish", url.Values{"revision": {"1"}, "notes": {"first"}}, http.StatusUnprocessableEntity),
		"Tick the box to publish with the warnings.")
	create(t, h, "broken", string(paramstest.Annotate(paramstest.WithEnd(today), "subUrl", "@fil subscription-link")))
	bp := h.Login.MustGet("/router-scripts/2/publish")
	sitetest.MustContain(t, bp, "1 error", "Unknown annotation @fil.")
	sitetest.MustNotContain(t, bp, `name="confirm"`)
	h.Login.MustPost("/router-scripts/2/publish", url.Values{"revision": {"1"}, "confirm": {"1"}}, http.StatusUnprocessableEntity)
	h.Login.MustPost("/router-scripts/1/publish", url.Values{"revision": {"7"}, "confirm": {"1"}}, http.StatusConflict)
	h.Login.MustRedirect("/router-scripts/1/publish", url.Values{"revision": {"1"}, "confirm": {"1"}, "notes": {"first"}}, "/router-scripts/1?published=1")
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/1?published=1"), "Published v1.", "first")

	h.Publish(1, paramstest.Replace(paramstest.WithEnd(today), `"10.20.1"`, `"10.40.1"`))
	vp := h.Login.MustGet("/router-scripts/1/versions/1")
	sitetest.AssertNoInline(t, "version", vp)
	sitetest.MustContain(t, vp, `class="c1"`, `id="body-L66"`, `class="cl-note warning"`, "Detected parameters · 19", "Make current")
	if i66, inote := strings.Index(vp, `id="body-L66"`), strings.Index(vp, `cl-note warning`); inote < i66 || inote > strings.Index(vp, `id="body-L67"`) {
		t.Error("warning mark not under line 66")
	}
	diff := h.Login.MustGet("/router-scripts/1/diff?from=1&to=2")
	sitetest.AssertNoInline(t, "diff", diff)
	sitetest.MustContain(t, diff, "10.40.1", "# END PARAMETERS", `class="diff"`)
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/1/diff?from=1&to=2&view=split"), `class="diff split"`)
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/1/diff?from=2&to=2"), "The two are the same.")
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/1/diff"), "fresh-router: v1 → v2")
	_, err := h.Mod.Scripts.EditDraft(ctx, 1, "admin")
	sitetest.Must(t, err)
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/1/diff"), "fresh-router: v2 → draft")
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/1/diff?from=9&to=2"), http.StatusNotFound)

	dl := h.Login.Get("/router-scripts/1/versions/1/download")
	if dl.Code != http.StatusOK || dl.Body.String() != string(today) || dl.Header().Get("Content-Disposition") != `attachment; filename="fresh-router-v1.rsc"` ||
		dl.Header().Get("Cache-Control") != "no-store" || dl.Header().Get("Content-Type") != "text/plain; charset=utf-8" {
		t.Fatalf("download: %d %v", dl.Code, dl.Header())
	}
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/1/versions/3/download"), http.StatusNotFound)
	h.Login.MustRedirect("/router-scripts/1/versions/1/current", nil, "/router-scripts/1?current=1")
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/1?current=1"), "v1 is current: new generations use it.")

	sitetest.AssertNoInline(t, "new", h.Login.MustGet("/router-scripts/new"))
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts", url.Values{"name": {"up.rsc"}, "body": {"ignored"}}, map[string]sitetest.File{"file": {Name: "up.rsc", Data: today}}), http.StatusSeeOther)
	if s, _ := h.Mod.Scripts.Get(ctx, 3); s.Slug != "up" {
		t.Errorf("uploaded slug: %q", s.Slug)
	}
	bad := h.Login.PostMultipart("/router-scripts", url.Values{"name": {"up.rsc"}, "body": {""}}, nil)
	sitetest.ExpectCode(t, bad, http.StatusUnprocessableEntity)
	sitetest.MustContain(t, bad.Body.String(), "Another script has this name.", "The script is empty.")

	h.Login.MustRedirect("/router-scripts/3/details", url.Values{"name": {"up2"}, "slug": {""}, "description": {"d"}}, "/router-scripts/3")
	if s, _ := h.Mod.Scripts.Get(ctx, 3); s.Name != "up2" || s.Slug != "up2" || s.Description != "d" {
		t.Errorf("details: %+v", s)
	}

	sitetest.AssertNoInline(t, "delete", h.Login.MustGet("/router-scripts/1/delete"))
	h.Login.MustPost("/router-scripts/1/delete", url.Values{"slug": {"wrong"}}, http.StatusUnprocessableEntity)
	h.Exec(`INSERT INTO rscripts_generations (script_id, version, router_name, file_name, created_at, created_by) VALUES (1, 1, 'Dacha', 'x', '2026-10-09T12:00:00.000Z', 'admin')`)
	sitetest.MustContain(t, h.Login.MustGet("/router-scripts/1/delete"), "1 generation was made from fresh-router; archive it instead.", `data-action="rs.archive_instead"`)
	h.Login.MustPost("/router-scripts/1/delete", url.Values{"slug": {"fresh-router"}}, http.StatusConflict)
	h.Exec(`DELETE FROM rscripts_generations`)
	h.Login.MustRedirect("/router-scripts/1/delete", url.Values{"slug": {"fresh-router"}}, "/router-scripts")
	sitetest.ExpectCode(t, h.Login.Get("/router-scripts/1"), http.StatusNotFound)
}
