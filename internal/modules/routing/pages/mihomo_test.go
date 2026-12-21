package pages_test

import (
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/mihomo"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const mhYAML = `mode: rule
proxy-providers:
  proxier:
    type: http
    url: "{{proxy_url}}"
rule-providers:
  proxier:
    type: http
    behavior: domain
    format: text
    url: "{{rules_url}}"
rules:
  - DOMAIN,{{proxier_host}},DIRECT
  - RULE-SET,proxier,PROXY
  - MATCH,DIRECT
`

func TestMihomoPages(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.List("Main", h.Upstream("anthropic"))
	subID := h.Links.AddSub(1, "Family", 2)
	link1 := h.Links.Add(1, "mac-link", "Family", "active")
	link2 := h.Links.Add(1, "studio-link", "Family", "active")

	// Empty index & new config page without templates.
	sitetest.AssertNoInline(t, "mihomo index empty", p.get("/routing/mihomo", "<h1>Mihomo</h1>", "No host configs yet.", "No templates yet.", `href="/routing/mihomo/configs/new"`, `href="/routing/mihomo/templates/new"`))
	sitetest.AssertNoInline(t, "mihomo cfg new empty", p.get("/routing/mihomo/configs/new", "Create a shared Mihomo template first."))

	// New template form prefilled with StarterTemplate.
	sitetest.AssertNoInline(t, "mihomo tpl new", p.get("/routing/mihomo/templates/new", "New Mihomo template", `data-code="yaml"`, "js/editor.bundle.js", "{{proxy_url}}, {{rules_url}}, {{rules_yaml_url}}, {{proxier_host}}", "mixed-port: 7890"))

	// Validation error on create.
	has(t, mustUpload(t, h.Login, "/routing/mihomo/templates", vals("name", "macOS", "content", "bad: [yaml"), nil, 422, ""), "must be a valid, non-empty YAML mapping", `value="macOS"`)

	// Create template via form text & second template via file upload.
	mustUpload(t, h.Login, "/routing/mihomo/templates", vals("name", "macOS", "content", mhYAML, "note", "first"), nil, 303, "/routing/mihomo/templates/1?created=1")
	sitetest.AssertNoInline(t, "mihomo tpl view", p.get("/routing/mihomo/templates/1?created=1", "<h1>macOS</h1>", "Template created.", "v1 · used by 0 configs", `>v1`, "current", "first", "No host configs use this template yet.", `href="/routing/mihomo/templates/1/versions/1"`))

	mustUpload(t, h.Login, "/routing/mihomo/templates", vals("name", "Uploaded", "content", "ignored"), map[string]sitetest.File{"content_file": {Name: "tpl.yaml", Data: []byte(mhYAML + "# uploaded\n")}}, 303, "/routing/mihomo/templates/2?created=1")
	vUp, _ := h.Mod.Mihomo.TemplateVersion(bg(), 2, 1)
	assert(t, strings.Contains(vUp.Content, "# uploaded"), "uploaded content: %q", vUp.Content)

	// Edit template: unchanged -> ?unchanged=1; changed -> ?saved=2; version view, diff, restore.
	sitetest.AssertNoInline(t, "mihomo tpl edit", p.get("/routing/mihomo/templates/1/edit", "Edit macOS", `value="macOS"`, `data-code="yaml"`))
	mustUpload(t, h.Login, "/routing/mihomo/templates/1/edit", vals("version", "1", "name", "macOS", "content", mhYAML), nil, 303, "/routing/mihomo/templates/1?unchanged=1")
	p.get("/routing/mihomo/templates/1?unchanged=1", "Nothing changed: no new version.")

	mustUpload(t, h.Login, "/routing/mihomo/templates/1/edit", vals("version", "1", "name", "macOS", "content", mhYAML+"# second\n", "note", "added comment"), nil, 303, "/routing/mihomo/templates/1?saved=2")
	tplV2Page := p.get("/routing/mihomo/templates/1?saved=2", "Saved as v2.", "added comment", `href="/routing/mihomo#templates"`, `href="/routing/mihomo/templates/1/versions/2/diff"`, `action="/routing/mihomo/templates/1/versions/1/restore"`, "Creates a new version with v1&#39;s YAML.")
	lacks(t, tplV2Page, "{version}", `href="/routing/mihomo/templates"`)
	tplV1Page := p.get("/routing/mihomo/templates/1/versions/1", "macOS: v1", "first", `href="/routing/mihomo#templates"`, `action="/routing/mihomo/templates/1/versions/1/restore"`, "Creates a new version with v1&#39;s YAML.")
	lacks(t, tplV1Page, "{version}", `href="/routing/mihomo/templates"`)
	sitetest.AssertNoInline(t, "mihomo tpl v1", tplV1Page)
	sitetest.AssertNoInline(t, "mihomo tpl diff", p.get("/routing/mihomo/templates/1/versions/2/diff", "macOS: v1 → v2", "# second"))
	p.getCode("/routing/mihomo/templates/1/versions/99", 404)
	p.go_("/routing/mihomo/templates/1/versions/1/restore", nil, "/routing/mihomo/templates/1?saved=3")

	// Plain-only subscription & link are excluded from pickers and rejected if forged.
	plainSub := h.Links.AddSubWithFormats(1, "PlainOnlySub", 1, "uri-plain")
	plainLink := h.Links.AddWithFormats(1, "plain-only-link", "PlainOnlySub", "active", "uri-plain")

	// New config form & validation (reserved name "rules", plain-only subscription/link).
	newCfgPage := p.get("/routing/mihomo/configs/new", "New Mihomo config", `href="/routing/mihomo#configs"`, `name="name"`, `data-slug-empty="mac-mini"`, `name="template"`, `name="list"`, `name="link_mode"`, `name="link"`, `name="subscription"`, `name="link_name"`, "mac-link", "Family")
	lacks(t, newCfgPage, "PlainOnlySub", "plain-only-link", `href="/routing/mihomo/configs"`)
	sitetest.AssertNoInline(t, "mihomo cfg new", newCfgPage)
	p.post("/routing/mihomo/configs", vals("name", "rules", "template", "1", "list", "1", "link_mode", mihomo.LinkExisting, "link", i64s(link1)), 422, "reserved for rule-provider URLs")
	p.post("/routing/mihomo/configs", vals("name", "bad-link", "template", "1", "list", "1", "link_mode", mihomo.LinkExisting, "link", i64s(plainLink)), 422, "allow the Mihomo format")
	p.post("/routing/mihomo/configs", vals("name", "bad-sub", "template", "1", "list", "1", "link_mode", mihomo.LinkCreate, "subscription", i64s(plainSub)), 422, "allow the Mihomo format")

	// Create config with existing link -> auto-enables list rules_token.
	p.go_("/routing/mihomo/configs", vals("name", "Mac mini", "template", "1", "list", "1", "link_mode", mihomo.LinkExisting, "link", i64s(link1)), "/routing/mihomo/configs/1?created=1")
	cfgURL, err := h.Mod.Mihomo.ConfigURL(bg(), 1, access.All)
	sitetest.Must(t, err)
	cfgTok := strings.Split(cfgURL, "/")[4]
	rulesTxt, _, rulesOK, _ := h.Mod.Lists.RulesURLs(bg(), 1, access.All)
	assert(t, rulesOK, "creating config did not auto-enable rules_token")
	rulesTok := strings.Split(rulesTxt, "/")[4]
	lnk1, _, _ := h.Mod.Mihomo.LinkInfo(bg(), link1)
	lnk1Tok := strings.Split(lnk1.URL, "/")[4]

	// Create second config via LinkCreate.
	p.go_("/routing/mihomo/configs", vals("name", "Mac Studio", "template", "1", "list", "1", "link_mode", mihomo.LinkCreate, "subscription", i64s(subID), "link_name", "studio-auto"), "/routing/mihomo/configs/2?created=1")
	assert(t, h.Links.Issued() == 1, "expected 1 issued link, got %d", h.Links.Issued())

	// Index lists configs & templates, reflects renamed link names live, and never leaks tokens.
	h.Links.Rename(link1, "mac-link-renamed")
	idx := p.get("/routing/mihomo", "2 host configs", "2 shared templates", ">mac-mini<", ">mac-studio<", "link mac-link-renamed · template v3", "…/r/••••••/mac-mini.yaml", ">macOS<", "2 configs")
	lacks(t, idx, cfgTok, rulesTok, lnk1Tok)
	sitetest.AssertNoInline(t, "mihomo index", idx)
	h.Links.Rename(link1, "mac-link")

	// Config detail page: masked preview does not leak upstream tokens; URL/QR/download work; uses <dl class="kv area-body">.
	const cfg = "/routing/mihomo/configs/1"
	cfgPage := p.get(cfg+"?created=1", "<h1>mac-mini</h1>", "Config created.", "template macOS v3 · routing list Main · never fetched", `href="/routing/mihomo#configs"`, `<dl class="kv area-body">`, "http://<wbr>proxier.test/<wbr>r/<wbr>••••••••••••••••/<wbr>mac-mini.yaml", `hx-get="`+cfg+`/url"`, `hx-get="`+cfg+`/qr"`, `href="`+cfg+`/output"`, "Download mac-mini.yaml", `href="/routing/mihomo/templates/1"`, `href="/routing/lists/1"`, `href="/links/1"`, "Created Mihomo config mac-mini")
	lacks(t, cfgPage, rulesTok, lnk1Tok, `href="/routing/mihomo/configs"`, `<div class="row kv">`)
	sitetest.AssertNoInline(t, "mihomo cfg view", cfgPage)

	has(t, mustNoStore(t, h.Login.Get(cfg+"/url", sitetest.HX)), cfgURL)
	p.get(cfg+"/url?hide=1", "••••")
	has(t, mustNoStore(t, h.Login.Get(cfg+"/qr")), "<svg")
	lacks(t, mustNoStore(t, h.Login.Get(cfg+"/qr?hide=1")), "<svg")

	dl := h.Login.Get(cfg + "/output")
	dlBody := mustNoStore(t, dl)
	assert(t, strings.Contains(dl.Header().Get("Content-Disposition"), `filename="mac-mini.yaml"`) &&
		strings.HasPrefix(dl.Header().Get("Content-Type"), "text/yaml") &&
		strings.Contains(dlBody, lnk1.URL+"?format=mihomo") && strings.Contains(dlBody, rulesTxt),
		"download: ct=%q cd=%q\n%s", dl.Header().Get("Content-Type"), dl.Header().Get("Content-Disposition"), dlBody)

	// Template delete refused while configs use it.
	sitetest.AssertNoInline(t, "mihomo tpl delete held", p.get("/routing/mihomo/templates/1/delete", "2 configs still use macOS", "disabled", ">mac-mini<"))
	p.post("/routing/mihomo/templates/1/delete", nil, http.StatusConflict, "Not deleted: a config still uses this template.")

	// Edit config wiring.
	parents := h.List("Parents")
	sitetest.AssertNoInline(t, "mihomo cfg edit", p.get(cfg+"/edit", "Edit mac-mini", ">Uploaded · v1<", ">Parents<", "studio-link"))
	p.go_(cfg+"/edit", vals("template", "2", "list", i64s(parents), "link", i64s(link2)), cfg)
	p.get(cfg, "template Uploaded v1 · routing list Parents", `href="/routing/lists/`+i64s(parents)+`"`, `href="/links/`+i64s(link2)+`"`)

	// Regenerate token, disable, enable.
	p.go_(cfg+"/token", nil, cfg+"?regenerated=1")
	p.get(cfg+"?regenerated=1", "New URL ready. The old one answers 404 now.")
	p.go_(cfg+"/disable", nil, cfg)
	p.get(cfg, "Disabled: the URL answers 404 until enabled.", `action="`+cfg+`/enable"`)
	p.get("/routing/mihomo", "disabled")
	p.go_(cfg+"/enable", nil, cfg)
	lacks(t, p.get(cfg), "Disabled: the URL answers 404")

	// Link warning banners: format_off, disabled, expired, deleted (+ 409 on /output when restricted/deleted).
	h.Links.SetFormats(link2, "uri-plain")
	p.get(cfg, "no longer allows the Mihomo format")
	p.getCode(cfg+"/output", http.StatusConflict)
	h.Links.SetFormats(link2, "uri-plain,uri-base64,mihomo")

	h.Links.SetState(link2, "disabled")
	p.get(cfg, "Link studio-link is disabled")
	// Russian UI translates link states instead of printing raw "disabled"/"expired".
	sitetest.Must(t, h.App.Auth.SetLanguage(bg(), 1, i18n.RU))
	ruDisabled := p.get(cfg, "выключена")
	lacks(t, ruDisabled, "· disabled", "· expired")
	ruEdit := p.get(cfg+"/edit", "выключена")
	lacks(t, ruEdit, "· disabled", "· active")
	sitetest.Must(t, h.App.Auth.SetLanguage(bg(), 1, i18n.EN))

	h.Links.SetState(link2, "expired")
	p.get(cfg, "Link studio-link is expired")
	h.Links.Delete(link2)
	p.get(cfg, "The linked subscription link was deleted", "deleted")
	p.getCode(cfg+"/output", http.StatusConflict)

	// Editing a config whose current link was deleted keeps the current link selected instead of silently replacing it.
	editGone := p.get(cfg+"/edit", `<option value="" selected>Keep current (studio-link)</option>`)
	sitetest.AssertNoInline(t, "mihomo cfg edit gone link", editGone)
	p.go_(cfg+"/edit", vals("template", "1", "list", i64s(parents), "link", ""), cfg)
	afterGoneEdit, err := h.Mod.Mihomo.GetConfig(bg(), 1, access.All)
	sitetest.Must(t, err)
	assert(t, afterGoneEdit.TemplateID == 1 && afterGoneEdit.LinkID == link2, "editing deleted-link config overwrote link: %+v", afterGoneEdit)

	// Delete configs and then delete template cleanly.
	sitetest.AssertNoInline(t, "mihomo cfg delete", p.get(cfg+"/delete", "Delete mac-mini?"))
	p.go_(cfg+"/delete", nil, "/routing/mihomo")
	p.getCode(cfg, 404)
	p.go_("/routing/mihomo/configs/2/delete", nil, "/routing/mihomo")
	p.get("/routing/mihomo", "No host configs yet.")

	sitetest.AssertNoInline(t, "mihomo tpl delete free", p.get("/routing/mihomo/templates/1/delete", "Delete macOS and all its versions?"))
	p.go_("/routing/mihomo/templates/1/delete", nil, "/routing/mihomo")
	p.getCode("/routing/mihomo/templates/1", 404)
}

func TestListRuleProviderPages(t *testing.T) {
	h, p := newEnv(t)
	h.Up.V2fly("anthropic", "anthropic.com\n")
	h.List("Main", h.Upstream("anthropic"))

	// Off by default; /rules-url returns 404 while off, and POST /rules-token/regenerate does not enable it.
	lacks(t, p.get("/routing/lists/1", "Mihomo rule-provider", "Off. Enable to expose this list&#39;s domains", `action="/routing/lists/1/rules-token/enable"`, "Enable rule-provider"), "/rules-token/regenerate", "/rules-token/disable")
	p.getCode("/routing/lists/1/rules-url", 404)
	p.go_("/routing/lists/1/rules-token/regenerate", nil, "/routing/lists/1")
	_, stillOff, _ := h.Mod.Lists.RulesToken(bg(), 1, access.All)
	assert(t, !stillOff, "regenerate while off unexpectedly enabled rules_token")

	// Enable -> shows masked URL, Reveal, Copy rules.yaml, Regenerate, Turn off.
	p.go_("/routing/lists/1/rules-token/enable", nil, "/routing/lists/1?rules_enabled=1")
	txt1, yaml1, _, _ := h.Mod.Lists.RulesURLs(bg(), 1, access.All)
	tok1 := strings.Split(txt1, "/")[4]
	page := p.get("/routing/lists/1?rules_enabled=1", "Rule-provider enabled.", "http://<wbr>proxier.test/<wbr>r/<wbr>••••••••••••••••/<wbr>rules.txt", `hx-get="/routing/lists/1/rules-url"`, `data-copy="`+yaml1+`"`, "Copy rules.yaml", `action="/routing/lists/1/rules-token/regenerate"`, `action="/routing/lists/1/rules-token/disable"`, "Updated the Mihomo rule-provider URL")
	sitetest.AssertNoInline(t, "list rules enabled", page)
	lacks(t, p.get("/routing/lists"), tok1)

	// Reveal & hide HTMX fragment.
	has(t, mustNoStore(t, h.Login.Get("/routing/lists/1/rules-url", sitetest.HX)), txt1)
	p.get("/routing/lists/1/rules-url?hide=1", "••••")

	// Regenerate.
	p.go_("/routing/lists/1/rules-token/regenerate", nil, "/routing/lists/1?rules_regenerated=1")
	txt2, _, _, _ := h.Mod.Lists.RulesURLs(bg(), 1, access.All)
	assert(t, txt2 != txt1, "token did not change")
	p.get("/routing/lists/1?rules_regenerated=1", "New rule-provider URL ready. The old one answers 404 now.")
	has(t, mustNoStore(t, h.Login.Get("/routing/lists/1/rules-url", sitetest.HX)), txt2)

	// Mihomo config following Main: shows Mihomo target badge, refuses Turn off with ?rules_in_use=1.
	tplID := mustID(t)(h.Mod.Mihomo.CreateTemplate(bg(), routingtest.Owner, "macOS", mhYAML, "", "admin"))
	linkID := h.Links.Add(1, "mac-link", "Family", "active")
	cfgID := mustID(t)(h.Mod.Mihomo.CreateConfig(bg(), routingtest.Owner, mihomo.NewConfig{
		Name: "mac-mini", TemplateID: tplID, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: linkID,
	}, "admin"))
	p.get("/routing/lists/1", "Targets · 1", `href="/routing/mihomo/configs/`+i64s(cfgID)+`"`, ">mac-mini<", "Mihomo · never fetched")
	p.get("/routing/lists", ">mac-mini<", "Mihomo · never fetched")
	p.go_("/routing/lists/1/rules-token/disable", nil, "/routing/lists/1?rules_in_use=1")
	p.get("/routing/lists/1?rules_in_use=1", "Can&#39;t turn off: Mihomo configs still follow this list.")

	// Move config to Parents, then disable on Main succeeds; delete Parents moves config back to Main and re-enables rules_token.
	parents := h.List("Parents")
	p.go_("/routing/mihomo/configs/"+i64s(cfgID)+"/edit", vals("template", i64s(tplID), "list", i64s(parents), "link", i64s(linkID)), "/routing/mihomo/configs/"+i64s(cfgID))
	p.go_("/routing/lists/1/rules-token/disable", nil, "/routing/lists/1?rules_disabled=1")
	p.get("/routing/lists/1?rules_disabled=1", "Rule-provider turned off.", "Enable rule-provider")

	dp := path("/routing/lists", parents) + "/delete"
	p.get(dp, "1 target follows Parents", ">mac-mini<", "Mihomo · never fetched")
	p.go_(dp, vals("move_to", "1"), "/routing/lists")
	_, mainOn, _ := h.Mod.Lists.RulesToken(bg(), 1, access.All)
	assert(t, mainOn, "moving Mihomo config to Main on delete did not enable rules_token")
	p.get("/routing/lists/1", "Targets · 1", ">mac-mini<", "Copy rules.yaml")
}

func TestMihomoPagesAccess(t *testing.T) {
	h, _ := newEnv(t)
	grant := access.Grant{}.With(access.Routing, access.LevelOwn).With(access.Subscriptions, access.LevelOwn)
	anna := pr(t, h.Join("anna", grant, ""))
	boris := pr(t, h.Join("boris", grant, ""))
	vera := pr(t, h.Join("vera", access.PresetViewer.Grant(), ""))
	noSubs := pr(t, h.Join("nosubs", ownGrant(), ""))

	annaW := access.Who{Member: whoOf(t, h, "anna").Member, Grant: grant}
	annaList := h.ListOf(annaW, "Anna list")
	annaLink := h.Links.Add(annaW.Member, "anna-link", "Anna sub", "active")
	tplID := mustID(t)(h.Mod.Mihomo.CreateTemplate(bg(), annaW, "Anna macOS", mhYAML, "", "member:2"))
	_, _, err := h.Mod.Mihomo.SaveTemplate(bg(), tplID, annaW.Scope(access.Routing), "Anna macOS", mhYAML+"# v2\n", "", "member:2")
	sitetest.Must(t, err)
	cfgID := mustID(t)(h.Mod.Mihomo.CreateConfig(bg(), annaW, mihomo.NewConfig{
		Name: "anna-mac", TemplateID: tplID, ListID: annaList, LinkMode: mihomo.LinkExisting, LinkID: annaLink,
	}, "member:2"))

	tplP, cfgP, listP := path("/routing/mihomo/templates", tplID), path("/routing/mihomo/configs", cfgID), path("/routing/lists", annaList)

	// Boris (own) is isolated with 404.
	lacks(t, boris.get("/routing/mihomo"), ">Anna macOS<", ">anna-mac<")
	for _, u := range []string{tplP, tplP + "/edit", tplP + "/versions/1", tplP + "/versions/2/diff", tplP + "/delete", cfgP, cfgP + "/edit", cfgP + "/url", cfgP + "/qr", cfgP + "/output", cfgP + "/delete", listP + "/rules-url"} {
		boris.getCode(u, 404)
	}
	for _, u := range []string{tplP + "/edit", tplP + "/versions/1/restore", tplP + "/delete", cfgP + "/edit", cfgP + "/token", cfgP + "/disable", cfgP + "/enable", cfgP + "/delete", listP + "/rules-token/enable", listP + "/rules-token/regenerate", listP + "/rules-token/disable"} {
		boris.postCode(u, vals("name", "x"), 404)
	}
	anna.getCode(tplP, 200)
	anna.getCode(cfgP, 200)

	// Vera (Viewer) reads everything without mutation controls and gets 403 on edits and ?template= preselects.
	vera.get("/routing/mihomo", ">Anna macOS<", ">anna-mac<")
	lacks(t, vera.get(tplP, "<h1>Anna macOS</h1>", "owner anna"), tplP+`/edit"`, tplP+`/delete"`, `/restore"`, `/configs/new?template=`)
	vera.getCode("/routing/mihomo/configs/new?template="+i64s(tplID), 403)
	boris.getCode("/routing/mihomo/configs/new?template="+i64s(tplID), 404)
	lacks(t, vera.get(tplP+"/versions/1", "Anna macOS: v1"), `/restore"`)
	vera.get(tplP+"/versions/2/diff", "Anna macOS: v1 → v2")
	lacks(t, vera.get(cfgP, "<h1>anna-mac</h1>", "owner anna"), cfgP+`/edit"`, cfgP+`/token"`, cfgP+`/disable"`, cfgP+`/delete"`)
	vera.getCode(cfgP+"/output", 200)
	lacks(t, vera.get(listP, "Mihomo rule-provider", "Copy rules.yaml"), "/rules-token/regenerate", "/rules-token/disable")
	for _, u := range []string{tplP + "/edit", tplP + "/delete", cfgP + "/edit", cfgP + "/delete"} {
		vera.getCode(u, 403)
	}
	for _, u := range []string{tplP + "/edit", tplP + "/versions/1/restore", tplP + "/delete", cfgP + "/edit", cfgP + "/token", cfgP + "/disable", cfgP + "/enable", cfgP + "/delete", listP + "/rules-token/enable", listP + "/rules-token/regenerate", listP + "/rules-token/disable"} {
		vera.postCode(u, vals("name", "x"), 403)
	}

	// Member with routing:own and subscriptions:none sees the warning and gets 422 on config create.
	noSubsW := whoOf(t, h, "nosubs")
	nsTpl := mustID(t)(h.Mod.Mihomo.CreateTemplate(bg(), noSubsW, "NoSubs macOS", mhYAML, "", "member:5"))
	nsList := h.ListOf(noSubsW, "NoSubs list")
	noSubs.get("/routing/mihomo/configs/new", "Your access to Subscriptions doesn&#39;t allow linking or creating links.")
	noSubs.post("/routing/mihomo/configs", vals("name", "ns-mac", "template", i64s(nsTpl), "list", i64s(nsList), "link_mode", mihomo.LinkExisting, "link", "1"), 422, "Your access to Subscriptions doesn&#39;t allow linking or creating links.")

	// Mixed grants: routing:view_all with subscriptions:none (and routing:view_all with subscriptions:own)
	// cannot see live config URL, copy button, download button, or access /url, /qr, /output for another member's link.
	rtViewNoSubs := pr(t, h.Join("rtview", access.Grant{}.With(access.Routing, access.LevelViewAll), ""))
	rtViewOwnSubs := pr(t, h.Join("rtviewown", access.Grant{}.With(access.Routing, access.LevelViewAll).With(access.Subscriptions, access.LevelOwn), ""))
	annaCfgURL, err := h.Mod.Mihomo.ConfigURL(bg(), cfgID, access.All)
	sitetest.Must(t, err)
	annaCfgTok := strings.Split(annaCfgURL, "/")[4]
	for _, viewer := range []probe{rtViewNoSubs, rtViewOwnSubs} {
		body := viewer.get(cfgP, "<h1>anna-mac</h1>", "Rendered config.yaml", "needs access to the linked subscription link in Subscriptions")
		lacks(t, body, annaCfgURL, annaCfgTok, `data-copy=`, cfgP+`/output"`, cfgP+`/url"`, cfgP+`/qr"`, `href="/links/`)
		viewer.getCode(cfgP+"/url", 403)
		viewer.getCode(cfgP+"/qr", 403)
		viewer.getCode(cfgP+"/output", 403)
	}

	// Vera (view_all in both) cannot see Anna's template or link in /configs/new and cannot forge create/edit with them.
	veraW := whoOf(t, h, "vera")
	veraList := h.ListOf(veraW, "Vera list")
	veraTpl := mustID(t)(h.Mod.Mihomo.CreateTemplate(bg(), veraW, "Vera macOS", mhYAML, "", "member:4"))
	veraLink := h.Links.Add(veraW.Member, "vera-link", "Vera sub", "active")
	lacks(t, vera.get("/routing/mihomo/configs/new", "Vera macOS", "vera-link"), "Anna macOS", "anna-link")
	vera.post("/routing/mihomo/configs", vals("name", "vera-forged-link", "template", i64s(veraTpl), "list", i64s(veraList), "link_mode", mihomo.LinkExisting, "link", i64s(annaLink)), 422, "Choose an existing subscription link.")
	vera.post("/routing/mihomo/configs", vals("name", "vera-forged-tpl", "template", i64s(tplID), "list", i64s(veraList), "link_mode", mihomo.LinkExisting, "link", i64s(veraLink)), 422, "Choose a Mihomo template.")

	// Admin (routing:manage_all, subscriptions:own) editing Anna's config keeps Anna's link selected by default,
	// and if Admin creates a config on Anna's template, Anna's template delete page disables Delete even when len(cfgs)==0.
	rtAdminGrant := access.Grant{}.With(access.Routing, access.LevelManageAll).With(access.Subscriptions, access.LevelOwn)
	rtAdmin := pr(t, h.Join("rtadmin", rtAdminGrant, ""))
	rtAdminW := access.Who{Member: whoOf(t, h, "rtadmin").Member, Grant: rtAdminGrant}
	rtAdminLink := h.Links.Add(rtAdminW.Member, "rtadmin-link", "Admin sub", "active")
	rtAdmin.get(cfgP+"/edit", `<option value="" selected>Keep current (anna-link)</option>`, "rtadmin-link")
	rtAdmin.go_(cfgP+"/edit", vals("template", i64s(tplID), "list", i64s(annaList), "link", ""), cfgP)
	cfgAfterAdminEdit, err := h.Mod.Mihomo.GetConfig(bg(), cfgID, access.All)
	sitetest.Must(t, err)
	assert(t, cfgAfterAdminEdit.LinkID == annaLink, "admin edit silently overwrote anna's link: %+v", cfgAfterAdminEdit)

	// Remove Anna's own config, add Admin's config on Anna's template -> Anna sees 0 visible configs on her template page
	// and /delete, yet both report 1 config in use (not "No host configs use this template yet") and disable Delete.
	sitetest.Must(t, h.Mod.Mihomo.DeleteConfig(bg(), cfgID, annaW.Scope(access.Routing), "member:2"))
	_ = mustID(t)(h.Mod.Mihomo.CreateConfig(bg(), rtAdminW, mihomo.NewConfig{
		Name: "admin-on-anna-tpl", TemplateID: tplID, ListID: annaList, LinkMode: mihomo.LinkExisting, LinkID: rtAdminLink,
	}, "member:8"))
	lacks(t, anna.get(tplP, "Configs · 1", "Used by 1 config owned by another member."), "No host configs use this template yet.")
	anna.get(tplP+"/delete", "1 config still uses Anna macOS", "disabled")
	anna.post(tplP+"/delete", nil, http.StatusConflict, "Not deleted: a config still uses this template.")
}

func TestMihomoHandOff(t *testing.T) {
	h, p := newEnv(t)
	const base = "/routing/mihomo/templates/1"
	const form = base + "/agent"
	const edit = base + "/edit"
	const original = mhYAML + "secret: private-value\n"
	mustID(t)(h.Mod.Mihomo.CreateTemplate(bg(), routingtest.Owner, "Shared", original, "", "admin"))
	mustID(t)(h.Mod.Mihomo.CreateTemplate(bg(), routingtest.Owner, "Other", mhYAML, "", "admin"))
	anna, viewer := pr(t, h.Join("anna", ownGrant(), "")), pr(t, h.Join("viewer", access.PresetViewer.Grant(), ""))
	anna.getCode(form, 404)
	anna.postCode(form, vals("problem", "x", "agent", "codex"), 404)
	anna.getCode(base+"/version", 404)
	viewer.getCode(base+"/version", 403)
	viewer.getCode(form, 403)
	viewer.postCode(form, vals("problem", "x", "agent", "codex"), 403)
	lacks(t, viewer.get(base), "Hand off to an agent")
	lacks(t, p.get("/routing/mihomo/templates/new"), "Hand off to an agent")
	for _, path := range []string{base, edit} {
		p.get(path, "Hand off to an agent…", `href="`+form+`"`)
	}
	view := p.get(form, "Hand off the Mihomo template to an agent", "Every config using this template", `value="120" checked`)
	sitetest.AssertNoInline(t, "Mihomo hand-off", view)
	fid := formIDR.FindStringSubmatch(view)[1]
	p.post(form, vals("form_id", fid, "problem", " ", "agent", "codex"), 422, "Say what the agent should do")
	data := vals("form_id", formIDR.FindStringSubmatch(p.get(form))[1], "problem", "Fix DNS", "agent", "codex", "for", "30")
	result := mustNoStore(t, h.Login.Post(form, data))
	has(t, result, "You are Codex.", "pxa_••••••••••••", "Copy prompt", "revoke access on the template page")
	lacks(t, result, "private-value")
	token := regexp.MustCompile(`pxa_[A-Za-z0-9_-]{43}`).FindString(result)
	assert(t, token != "", "no token in prompt")
	p.post(form, data, 200, "Already copied")
	sess, err := h.Mod.Mihomo.Agent.Current(bg(), 1)
	sitetest.Must(t, err)
	revoke := "/agent/" + i64s(sess.ID) + "/revoke"
	p.postCode("/routing/mihomo/templates/2"+revoke, nil, 404)
	anna.postCode(base+revoke, nil, 404)
	viewer.postCode(base+revoke, nil, 403)
	p.get(base, "Handed to Codex", "Fix DNS", base+revoke)
	lacks(t, viewer.get(base), "/revoke")
	p.get(edit, "Handed to Codex", `id="ed-revision" name="version" value="1"`, `hx-get="`+base+`/version"`)
	p.hx(base+"/version?version=1", `id="ed-poll"`)
	header := http.Header{"Authorization": {"Bearer " + token}}
	path := mihomo.AgentPrefix + "/template"
	get := h.Do(sitetest.Req{Path: path, Header: header})
	code(t, get, 200)
	header.Set("If-Match", get.Header().Get("ETag"))
	code(t, h.Do(sitetest.Req{Method: "PUT", Path: path, Header: header, ContentType: "text/plain", Body: []byte(get.Body.String() + "# saved by agent\n")}), 200)
	p.hx(base+"/version?version=1", "data-ed-stale")
	for range 2 {
		p.post(edit, vals("version", "1", "name", "Shared", "content", mhYAML+"# local change"), 409, "The template changed", "# local change", "data-code-save disabled", `id="ed-revision" name="version" value="1"`)
	}
	p.go_(base+revoke, nil, base+"?revoked=1")
	lacks(t, p.get(base+"?revoked=1", "access was revoked", "saved by an agent"), "Handed to")
	code(t, h.Do(sitetest.Req{Path: path, Header: header}), 401)
}
