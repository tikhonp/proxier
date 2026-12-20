package pages_test

import (
	"io/fs"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

var (
	ownSubs                        = access.Grant{}.With(access.Subscriptions, access.LevelOwn)
	chk, mchk, must, has, no, code = substest.Check, substest.MustCheck, sitetest.Must, sitetest.MustContain, sitetest.MustNotContain, sitetest.ExpectCode
	linkPath                       = func(id int64) string { return "/links/" + strconv.FormatInt(id, 10) }
	subPath                        = func(id int64) string { return "/subscriptions/" + strconv.FormatInt(id, 10) }
)

func vals(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i < len(kv); i += 2 {
		v.Add(kv[i], kv[i+1])
	}
	return v
}
func checkPage(t *testing.T, l *sitetest.Login, p string, want, bad []string) string {
	b := l.MustGet(p)
	has(t, b, want...)
	no(t, b, bad...)
	sitetest.AssertNoInline(t, p, b)
	return b
}
func formValues(h *substest.Harness, id int64, over ...string) url.Values {
	s := h.GetSub(id)
	v := url.Values{
		"name": {s.Name}, "title": {s.Title}, "description": {s.Description}, "default_format": {s.DefaultFormat}, "score_names": {s.ScoreNames},
		"update_hours": {strconv.Itoa(s.UpdateHours)}, "grace": {strconv.Itoa(int(s.Hide.Grace / time.Minute))}, "format": s.Formats, "hide_state": s.Hide.States,
	}
	if s.Hide.On {
		v.Set("hide", "1")
	}
	if s.AutoAdd {
		v.Set("auto_add", "1")
	}
	for i := 0; i < len(over); i += 2 {
		v.Set(over[i], over[i+1])
	}
	return v
}

func TestSubscriptionListPagePreviewAndSettings(t *testing.T) {
	css, err := fs.ReadFile(ui.StaticFS, "css/app.css")
	must(t, err)
	has(t, string(css), `#preview-body .preview-out { margin: 0 16px 4px; white-space: pre-wrap; word-break: break-all; overflow-x: visible; }`,
		`.preview-notes { display: flex; flex-direction: column; gap: 4px; }`, `.foot { padding: 12px 16px;`, `.area-body { padding: 12px 16px; }`,
		`.area-body.stacked { display: flex; flex-direction: column; gap: 12px; min-width: 0; }`, `.urlfield { display: flex; flex-wrap: wrap; gap: 12px 8px; align-items: center; }`, `.qrslot { display: flex; flex-direction: column; align-items: flex-start; gap: 12px; }`)
	chk(t, regexp.MustCompile(`\.area-body\.stacked > \*[^{]*\{ margin: 0; \}`).Match(css) && regexp.MustCompile(`\.url-btns[^{]*\{ display: flex; flex-wrap: wrap; gap: 8px; \}`).Match(css), "CSS")

	h := substest.New(t)
	g, p, r := h.Login.MustGet, h.Login.MustPost, h.Login.MustRedirect
	checkPage(t, h.Login, "/subscriptions", []string{"No subscriptions yet", "New subscription", `data-key="n"`}, nil)
	checkPage(t, h.Login, "/subscriptions/new", []string{"New subscription", `name="name"`, `name="title"`, `name="description"`}, nil)
	has(t, p("/subscriptions", vals("name", ""), 422), "Give it a name.")
	r("/subscriptions", vals("name", "Family", "title", "", "description", "for the family"), "/subscriptions/1")
	for _, sid := range []int64{1, 2} {
		must(t, h.Mod.Subs.AddServers(t.Context(), 1, access.All, []int64{sid}, "admin"))
	}
	subHTML := checkPage(t, h.Login, "/subscriptions/1", []string{
		"apps show “Family” · 2 servers · 0 links", "Delete…", "Servers · 2", "data-sortable", `data-sort-id="1"`, `data-sort-id="2"`, "data-sort-handle",
		`data-key="J"`, `data-key="K"`, "data-row-only", "data-sortable-form", `name="order" value="1,2"`, "Settings", `name="update_hours" value="12"`, "Save settings",
		"Preview", "200 OK", "profile-title: base64:RmFtaWx5", "vless://••••••••@nl-1.hosts.proxier.test:443", "%2F••••••••", "Links · 0", "No links yet.",
		`value="mihomo" checked`, `name="default_format" value="mihomo"`,
		"Activity", "Created subscription Family", "Added nl-1", "Added de-1", `data-key="K" data-row-only disabled aria-label="Move nl-1 up"`,
		`data-key="J" data-row-only disabled aria-label="Move de-1 down"`, `disabled title="Every active server is in it already."`,
	}, []string{substest.Credential(1), substest.Credential(2), substest.Path(1)})
	rec := h.Login.Get("/subscriptions/1/preview?format=uri-plain&reveal=1", sitetest.HX)
	mchk(t, rec.Code == 200 && rec.Header().Get("Cache-Control") == "no-store", "reveal")
	has(t, rec.Body.String(), "vless://"+substest.Credential(1)+"@nl-1", "path=%2F"+strings.TrimPrefix(substest.Path(2), "/"), `<pre class="preview-out">`, `id="sub-preview-format"`, `id="sub-preview-toggle"`, `<input type="hidden" name="reveal" value="1">`, `name="hide" value="1"`)
	no(t, rec.Body.String(), "••••••••", "preview-notes", "masked until")
	hiddenAgain := g("/subscriptions/1/preview?format=uri-plain&reveal=1&hide=1", sitetest.HX)
	has(t, hiddenAgain, "masked until", `id="sub-preview-format"`, `id="sub-preview-toggle"`, `name="reveal" value="1"`, `data-action="subs.preview.reveal"`)
	no(t, hiddenAgain, `<input type="hidden" name="reveal" value="1">`)
	no(t, g("/subscriptions/1/preview?format=uri-base64&reveal=1", sitetest.HX), "vless://")
	has(t, g("/subscriptions/1/preview?format=uri-base64", sitetest.HX), "vless://••••••••@", "Sent base64-encoded")
	mihomoMasked := g("/subscriptions/1/preview?format=mihomo", sitetest.HX)
	has(t, mihomoMasked, "content-type: text/yaml; charset=utf-8", "filename*=UTF-8&#39;&#39;Family.yaml", "proxies:", "type: vless", "uuid: ••••••••", "path: /••••••••", "network: xhttp", `<option value="mihomo" selected>mihomo</option>`, "Credentials and paths are masked until you reveal them.")
	no(t, mihomoMasked, substest.Credential(1), substest.Credential(2), substest.Path(1), "Sent base64-encoded")
	mihomoRev := h.Login.Get("/subscriptions/1/preview?format=mihomo&reveal=1", sitetest.HX)
	mchk(t, mihomoRev.Code == 200 && mihomoRev.Header().Get("Cache-Control") == "no-store", "mihomo reveal")
	has(t, mihomoRev.Body.String(), "content-type: text/yaml; charset=utf-8", "filename*=UTF-8&#39;&#39;Family.yaml", "proxies:", "uuid: "+substest.Credential(1), "path: "+substest.Path(2), `<input type="hidden" name="reveal" value="1">`)
	no(t, mihomoRev.Body.String(), "••••••••", "preview-notes", "masked until")
	code(t, h.Login.Get("/subscriptions/1/preview?format=sing-box", sitetest.HX), 400)
	code(t, h.Login.Get("/subscriptions/99"), 404)
	notes := regexp.MustCompile(`<div class="foot preview-notes">(.*?)</div>`)
	for _, body := range []string{subHTML, g("/subscriptions/1/preview?format=uri-plain&reveal=0", sitetest.HX)} {
		m := notes.FindStringSubmatch(body)
		chk(t, m != nil && strings.TrimSpace(m[1]) == "<span>Credentials and paths are masked until you reveal them.</span>", "masked notes")
	}
	h.UpdateSub(1, func(s *subs.Settings) { s.Title, s.HideOn = "Семья", true })
	h.Subscription("Friends", 1)
	h.Catalog.SetHealth(2, "blocked", h.Now.Add(-time.Hour))
	hidden := `<span class="gold">de-1 hidden: blocked for 1 h (more than 30 min)</span>`
	m1, m2 := notes.FindStringSubmatch(g("/subscriptions/1/preview?format=uri-plain&reveal=1", sitetest.HX)), notes.FindStringSubmatch(g("/subscriptions/1/preview?format=uri-base64&reveal=0", sitetest.HX))
	chk(t, m1 != nil && strings.TrimSpace(m1[1]) == hidden && m2 != nil && strings.Contains(m2[1], "<span>Sent base64-encoded; shown decoded.</span>") && strings.Contains(m2[1], "<span>Credentials and paths are masked") && strings.Contains(m2[1], hidden), "notes")
	h.Exec(`INSERT INTO subs_links (subscription_id, name, state, language, created_at, deleted_at) VALUES (1, 'Mom', 'active', 'ru', '2026-10-01T00:00:00.000Z', NULL), (1, 'Dad', 'deleted', 'ru', '2026-09-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z')`)
	checkPage(t, h.Login, "/subscriptions", []string{
		"Family", "shown in apps as “Семья”", "Friends", "nl-1", "de-1", "st-blocked", "· de-1 hidden now",
		"uri-plain (default), uri-base64, mihomo", "on · 30 min", "off", `data-href="/subscriptions/1"`, `<span class="pc-show-s">1 link</span>`, `<span class="pc-show-s">0 links</span>`,
		`<span class="pc-show-s">Formats: </span>uri-plain (default)`, `<span class="pc-show-s">Hide unhealthy: </span>on · 30 min`,
	}, []string{"No subscriptions yet"})
	checkPage(t, h.Login, "/subscriptions/1/delete", []string{"Delete Family?", "Links still point to it", "Mom", `class="pc-btn pc-dng" disabled`}, []string{"Dad", "Deleted links"})
	has(t, p("/subscriptions/1/delete", nil, 409), "Not deleted")
	h.Exec(`DELETE FROM subs_links WHERE state <> 'deleted'`)
	checkPage(t, h.Login, "/subscriptions/1/delete", []string{"Family and its order of 2 servers are deleted. No link uses it."}, []string{"disabled>Delete"})
	r("/subscriptions/1/delete", nil, "/subscriptions")
	code(t, h.Login.Get("/subscriptions/1"), 404)
	h.Subscription("Me")
	has(t, g("/subscriptions/3"), "No servers yet. Its links serve “⚠️ No servers yet”.", "#%E2%9A%A0%EF%B8%8F%20No%20servers%20yet")
	h.Catalog.Drop(1)
	has(t, g("/subscriptions"), "st-gone")
	h.Catalog.Put(substest.Server(1, "nl-1", "🇳🇱", "Netherlands", 1))
	h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
	h.Catalog.SetHealth(2, "healthy", substest.HealthySince)
	ops := h.Subscription("Ops", 1)
	op := subPath(ops)
	has(t, g(op), `href="`+op+`/servers/add"`)
	checkPage(t, h.Login, op+"/servers/add", []string{"Add servers to Ops", `value="2"`, `value="3"`, "🇩🇪", "🇫🇮"}, []string{`name="server" value="1"`})
	r(op+"/servers", url.Values{"server": {"3", "2"}}, op)
	mchk(t, h.SubMembers(ops) == "nl-1,de-1,fi-1", "order")
	h.Catalog.Put(substest.Server(4, "at-1", "🇦🇹", "Austria", 1))
	h.Catalog.Put(substest.Server(5, "se-1", "🇸🇪", "Sweden", 1))
	h.Catalog.Drop(5)
	has(t, p(op+"/servers", url.Values{"server": {"4", "5"}}, 409), "a server you ticked is no longer active")
	moved := p(op+"/servers/3/move", vals("dir", "up"), 200, sitetest.HX)
	mchk(t, strings.HasPrefix(moved, `<section class="area" id="servers-area"`) && h.SubMembers(ops) == "nl-1,fi-1,de-1", "move")
	has(t, moved, `data-sort-id="3" data-hint="J K move fi-1 down · up" data-href="/servers/3" data-cursor`)
	r(op+"/servers/3/move", vals("dir", "down"), op)
	p(op+"/servers/order", vals("order", "2,3,1"), 200, sitetest.HX)
	mchk(t, h.SubMembers(ops) == "de-1,fi-1,nl-1", "order")
	has(t, p(op+"/servers/order", vals("order", "2,1"), 200, sitetest.HX), "The servers changed meanwhile")
	p(op+"/servers/order", vals("order", "x"), 409)
	r(op+"/servers/3/remove", nil, op)
	chk(t, h.SubMembers(ops) == "de-1,nl-1", "remove")
	p(op+"/servers/3/remove", nil, 404)
	beforeUpd := len(h.Events("subscription.updated"))
	form := formValues(h, ops, "name", "Friends", "title", "Семья typed", "update_hours", "0", "grace", "soon", "score_names", "bogus")
	form["format"] = []string{"uri-base64"}
	bad := p(op, form, 422)
	has(t, bad, "Nothing was saved", "Another subscription has this name.", "Choose another default first", "Whole hours, 1 to 168.", "Whole minutes, 0 to 10,080.", "Choose Off, IP reputation, Claude or ChatGPT.", `value="Friends"`, `value="Семья typed"`, `name="grace" value="soon"`, `value="uri-base64" checked`)
	no(t, bad, `value="uri-plain" checked>uri-plain`)
	sitetest.AssertNoInline(t, "bad settings", bad)
	mchk(t, len(h.Events("subscription.updated")) == beforeUpd, "refused")
	form = formValues(h, ops, "title", "Семья", "score_names", "chatgpt")
	r(op, form, op+"?saved=1")
	has(t, g(op+"?saved=1"), "Saved.", "apps show “Семья”", `value="chatgpt" selected`)
	ev := h.Events("subscription.updated")
	mchk(t, h.GetSub(ops).ScoreNames == "chatgpt" && len(ev) == beforeUpd+1 && strings.Contains(ev[beforeUpd].Payload["changes"].(string), "score in endpoint names"), "score")
	r(op, form, op+"?saved=0")
	has(t, g(op+"?saved=0"), "No changes.")
	chk(t, len(h.Events("subscription.updated")) == beforeUpd+1, "unchanged")
	mihomoForm := formValues(h, ops, "default_format", "mihomo")
	mihomoForm["format"] = []string{"uri-plain", "mihomo"}
	r(op, mihomoForm, op+"?saved=1")
	has(t, g(op+"?saved=1"), "content-type: text/yaml; charset=utf-8", "proxies:", `value="mihomo" checked`, `name="default_format" value="mihomo" checked`)
	chk(t, h.GetSub(ops).DefaultFormat == "mihomo" && slices.Equal(h.GetSub(ops).Formats, []string{"uri-plain", "mihomo"}), "saved mihomo")
	noMihomo := formValues(h, ops, "default_format", "uri-plain")
	noMihomo["format"] = []string{"uri-plain"}
	r(op, noMihomo, op+"?saved=1")
	code(t, h.Login.Get(op+"/preview?format=mihomo", sitetest.HX), 400)
	getS := func(k string) string { v, _ := h.App.Settings.Get(t.Context(), k); return v }
	defaults := func(over ...string) url.Values {
		v := vals(over...)
		for _, f := range conf.Section.Fields {
			if !v.Has(f.Key) {
				v.Set(f.Key, f.Default)
			}
		}
		return v
	}
	checkPage(t, h.Login, "/settings/subscriptions", []string{`href="/settings/subscriptions"`, "Language of new links", "https://ipinfo.io/{ip}/country", "never the person&#39;s own address", `value="72h0m0s"`, `value="10"`, `value="2160h0m0s"`, `<option value="en">English</option>`, `<option value="ru" selected>Russian</option>`}, nil)
	for val, msg := range map[string]string{"ftp://geo.example.com/{ip}": "must be an http or https URL", "https://geo.example.com/country": "must contain {ip}"} {
		has(t, p("/settings/subscriptions", defaults(conf.NetworkCountryURL, val, conf.AlertNetworks, "12"), 422), msg, `value="`+val+`"`)
		chk(t, getS(conf.AlertNetworks) == "10", "refused")
	}
	r("/settings/subscriptions", defaults(conf.NetworkCountryURL, "", conf.AlertNetworks, "12", conf.LinkLanguage, "en"), "/settings/subscriptions?saved=1")
	evs := h.Events("settings.changed")
	chk(t, getS(conf.NetworkCountryURL) == "" && getS(conf.AlertNetworks) == "12" && getS(conf.LinkLanguage) == "en" && evs[len(evs)-1].Subject.String() == "settings:subscriptions", "settings")
	has(t, g("/settings/subscriptions?saved=1"), "Saved")
	alex, _ := h.Link(2, "Alex")
	masha, _ := h.Link(2, "Masha — Pixel")
	later, _ := h.Link(2, "Later")
	h.SetExpiry(later, h.Now.Add(30*24*time.Hour))
	no(t, g("/"), "Links →")
	h.SetExpiry(masha, h.Now.Add(4*24*time.Hour+time.Hour))
	h.Shared(alex, 13)
	dash := checkPage(t, h.Login, "/", []string{"Links →", ">Alex<", "alert", "13 networks, 4 apps in 24 h", ">Masha — Pixel<", "expiring", "in 4 days"}, []string{">Later<"})
	chk(t, strings.Index(dash, ">Alex<") < strings.Index(dash, ">Masha — Pixel<"), "order")
	must(t, h.Mod.Links.SetAlertLimits(t.Context(), alex, access.All, 0, 0, true, "admin"))
	h.Advance(5 * 24 * time.Hour)
	no(t, g("/"), "Links →")
}

func TestLinkListFiltersNewFormAndDetail(t *testing.T) {
	h := substest.New(t)
	family, friends := h.Subscription("Family", 1), h.Subscription("Friends", 2)
	_, momToken := h.Link(family, "Mom")
	dad, dadToken := h.Link(family, "Dad")
	alex, _ := h.Link(friends, "Alex")
	gone, _ := h.Link(friends, "Old phone")
	soon, _ := h.Link(friends, "Sam")
	h.Disable(dad)
	h.SetExpiry(soon, h.Now.Add(3*24*time.Hour))
	h.SetExpiry(alex, h.Now.Add(time.Hour))
	h.DeleteLink(gone)
	h.Advance(2 * time.Hour)
	code(t, h.Fetch("GET", "/s/"+momToken, "", "Streisand/2.3"), 200)
	body := checkPage(t, h.Login, "/links", []string{"Links", "2 active · 1 expiring this week", "New link", `data-key="n"`, "Mom", "Dad", "Alex", "Sam", "just now · Streisand", "never fetched", "expired 7 Oct", "10 Oct, 15:00 · in 2 days", "1 deleted link still serves “Link removed”", `href="/links?state=deleted"`}, []string{"Old phone", momToken, dadToken})
	chk(t, strings.Index(body, ">Mom<") < strings.Index(body, ">Alex<") && strings.Index(body, ">Alex<") < strings.Index(body, ">Dad<"), "sort")
	fid := strconv.FormatInt(friends, 10)
	for path, want := range map[string]string{
		"/links?state=deleted": "Old phone", "/links?state=disabled": "Dad", "/links?state=expired": "Alex", "/links?state=active": "Mom,Sam",
		"/links?state=all": "Mom,Dad,Alex,Sam,Old phone", "/links?subscription=" + fid: "Alex,Sam", "/links?expiring=1": "Sam",
		"/links?name=A&subscription=" + fid: "Alex,Sam", "/links?name=a&state=active&subscription=" + fid: "Sam", "/links?name=zzz": "",
	} {
		b := h.Login.MustGet(path)
		got := slices.DeleteFunc([]string{"Mom", "Dad", "Alex", "Sam", "Old phone"}, func(n string) bool { return !strings.Contains(b, ">"+n+"<") })
		chk(t, strings.Join(got, ",") == want, "%s", path)
	}
	has(t, h.Login.MustGet("/links?name=a&state=active"), `value="a"`, `<option value="active" selected`, `href="/links?expiring=1&amp;name=a&amp;state=active"`, `href="/links" class="pc-chip" data-key="c"`)
	no(t, h.Login.MustGet("/links?state=deleted"), "still serve")
	h.Shared(soon, 11)
	body = h.Login.MustGet("/links")
	has(t, body, "2 active · 1 expiring this week · 1 with an alert", "With alerts", `href="/links?alerts=1"`)
	chk(t, strings.Count(body, "looks shared") == 1, "looks shared")
	checkPage(t, h.Login, "/links?alerts=1", []string{">Sam<", `aria-pressed="true"`, `name="alerts" value="1"`}, []string{">Mom<"})
	must(t, h.Mod.Links.SetAlertLimits(t.Context(), soon, access.All, 0, 0, true, "admin"))
	no(t, h.Login.MustGet("/links"), "looks shared", "with an alert")
	h.Shared(dad, 11)
	h.DeleteLink(dad)
	no(t, h.Login.MustGet("/links"), "with an alert")
	checkPage(t, h.Login, "/links?state=deleted&alerts=1", []string{">Dad<", "looks shared"}, []string{">Old phone<"})

	h2 := substest.New(t)
	g2, p2, r2 := h2.Login.MustGet, h2.Login.MustPost, h2.Login.MustRedirect
	has(t, g2("/links/new"), "A link serves a subscription, and there is none yet.", `href="/subscriptions/new"`)
	fam2 := h2.Subscription("Family", 1, 2)
	checkPage(t, h2.Login, "/links/new", []string{`<option value="1" selected>Family · 2 servers</option>`, `<option value="ru" selected>`, `name="expiry_date"`, "In Europe/Moscow time. A date alone means the end of that day."}, nil)
	fr2 := h2.Subscription("Friends", 2)
	checkPage(t, h2.Login, "/links/new", []string{"Choose a subscription"}, []string{"selected>Family"})
	has(t, g2("/links/new?subscription="+strconv.FormatInt(fr2, 10)), `<option value="2" selected>Friends`)
	h2.SetSetting("subscriptions", "subscriptions.link_language", "en")
	has(t, g2("/links/new"), `<option value="en" selected>`)
	has(t, p2("/links", vals("name", "", "subscription", "1", "language", "en", "expiry", "never"), 422), "Give it a name.")
	has(t, p2("/links", vals("name", "Mom", "subscription", strconv.FormatInt(fr2, 10), "language", "en", "expiry", "on", "expiry_date", "2026-10-01"), 422), "The expiry must be in the future.", `value="Mom"`, `<option value="`+strconv.FormatInt(fr2, 10)+`" selected>Friends`)
	list, _ := h2.Mod.Links.List(t.Context(), access.All, links.Filter{State: "all"})
	mchk(t, len(list) == 0, "created")
	r2("/links", vals("name", "Mom", "subscription", strconv.FormatInt(fam2, 10), "language", "ru", "expiry", "on", "expiry_date", "2026-12-01", "note", "her iPhone"), "/links/1?created=1")
	has(t, g2("/links/1?created=1"), "Link created. Share the URL or let them scan the code.", "Family · until 1 Dec 2026 · Russian · created 7 Oct", "her iPhone")

	id, token := h2.Link(fam2, "Alex")
	for i := range 52 {
		h2.Advance(time.Minute)
		code(t, h2.Fetch("GET", "/s/"+token, "[2001:db8:4f2::9]:4000", map[bool]string{false: "v2RayTun/2.1", true: "okhttp/4.12"}[i == 51]), 200)
	}
	href, full := linkPath(id), "http://proxier.test/s/"+token
	body = checkPage(t, h2.Login, href, []string{
		"Alex", "Copy URL", `data-key="y"`, `data-copy="` + full + `"`, "http://<wbr>proxier.test/<wbr>s/<wbr>" + strings.Repeat("•", 22),
		"The token is shown only here, never in notifications, events or logs.", "Show QR", "In the app: add subscription → scan QR.",
		"What the app gets now", "Built on every fetch. Nothing is cached.", "vless://••••••••@nl-1.hosts.proxier.test", "profile-title: base64:",
		"Family", "nl-1, de-1", "no expiry", "English", "uri-plain (the subscription&#39;s default)", "just now · Other · 2001:db8:4f2::/48",
		"kept 90 days", "Other: okhttp/4.12", "v2RayTun", "2001:db8:4f2::9", ">older<", "Regenerate token…", "Change subscription…",
		"Set expiry…", "Edit…", "Delete…", "Disable…", "Created link Alex in Family", "Disable Alex?", "Give Alex a new URL?", "Delete Alex?",
	}, []string{substest.Credential(1), "<code>" + full})
	order := []string{`id="link-url"`, `id="link-qr"`, `aria-label="What the app gets now"`, `aria-label="Link"`, `aria-label="Fetch log"`, `aria-label="Actions"`, `aria-label="Activity"`}
	for i := 1; i < len(order); i++ {
		chk(t, strings.Index(body, order[i-1]) < strings.Index(body, order[i]), "order %d", i)
	}
	older := strings.ReplaceAll(href+"?before="+sitetest.Between(body, href+"?before=", `"`), "&amp;", "&")
	rec, qr := h2.Login.Get(href+"/url", sitetest.HX), h2.Login.Get(href+"/qr", sitetest.HX)
	tight := strings.TrimSpace(sitetest.TightHTML(rec.Body.String()))
	chk(t, strings.Count(body, `class="row fetch"`) == 50 && strings.Count(g2(older), `class="row fetch"`) == 2 &&
		regexp.MustCompile(`<section class="area" aria-label="URL">.*?<div class="area-body stacked"><div id="link-url" class="urlfield"><code class="masked">(?:[^<]|<wbr>)+</code><div class="url-btns"><button [^>]*>Reveal</button><button [^>]*>Copy</button></div></div><div id="link-qr" class="qrslot"><button [^>]*>Show QR</button></div><p class="sm subtle">The token is shown only here.*?In the app: add subscription → scan QR\.</p></div>`).MatchString(sitetest.TightHTML(body)) &&
		rec.Code == 200 && rec.Header().Get("Cache-Control") == "no-store" &&
		regexp.MustCompile(`^<div id="link-url" class="urlfield"><code>(?:[^<]|<wbr>)+</code><div class="url-btns"><button [^>]*>Hide</button><button [^>]*>Copy</button></div></div>$`).MatchString(tight) &&
		strings.Contains(tight, "<code>http://<wbr>proxier.test/<wbr>s/<wbr>"+token+"</code>") && qr.Code == 200 && qr.Header().Get("Cache-Control") == "no-store" &&
		regexp.MustCompile(`^<div id="link-qr" class="qrslot"><button [^>]*>Hide QR</button><svg class="qr"`).MatchString(strings.TrimSpace(sitetest.TightHTML(qr.Body.String()))) &&
		regexp.MustCompile(`^<div id="link-qr" class="qrslot"><button [^>]*>Show QR</button></div>$`).MatchString(strings.TrimSpace(sitetest.TightHTML(g2(href+"/qr?hide=1", sitetest.HX)))), "paging/fragments")
	no(t, sitetest.TightHTML(g2(href+"/url?hide=1", sitetest.HX)), "<code>http://<wbr>proxier.test/<wbr>s/<wbr>"+token)
	code(t, h2.Login.Get("/links/99"), 404)

	r2(href+"/disable", nil, href)
	has(t, g2(href), "Enable", "Disabled: it serves “⛔ Link disabled”.")
	r2(href+"/enable", nil, href)
	r2(href+"/regenerate", nil, href+"?regenerated=1")
	fresh := h2.Token(id)
	mchk(t, fresh != token, "regen")
	has(t, g2(href+"?regenerated=1"), "New URL ready: copy it and send it.", `data-copy="http://proxier.test/s/`+fresh+`"`)
	has(t, g2(href+"/subscription"), "Change the subscription of Alex", `<option value="2">Friends`)
	r2(href+"/subscription", vals("subscription", "2"), href)
	has(t, g2(href+"/expiry"), "Expiry of Alex", `value="never" checked`)
	p2(href+"/expiry", vals("expiry", "on", "expiry_date", "2026-10-01"), 422)
	r2(href+"/expiry", vals("expiry", "on", "expiry_date", "2026-12-01", "expiry_time", "18:00"), href)
	has(t, g2(href+"/expiry"), `value="on" checked`, `value="2026-12-01"`, `value="18:00"`, "Works until 1 Dec 2026, 18:00, Europe/Moscow time.")
	has(t, g2(href), "Friends · until 1 Dec 2026, 18:00 · English")
	has(t, g2(href+"/edit"), "Edit Alex", "The subscription&#39;s default (uri-plain)", `<option value="uri-base64">`, `<option value="mihomo">`)
	has(t, p2(href+"/edit", vals("name", "", "language", "en"), 422), "Give it a name.")
	r2(href+"/edit", vals("name", "Alex — Pixel", "language", "ru", "format", "mihomo", "note", "new phone"), href)
	checkPage(t, h2.Login, href, []string{"<dd>mihomo</dd>", "content-type: text/yaml; charset=utf-8", "filename*=UTF-8&#39;&#39;Friends.yaml", "proxies:", "uuid: ••••••••", "path: /••••••••"}, []string{substest.Credential(2)})
	r2(href+"/edit", vals("name", "Alex — Pixel", "language", "ru", "format", "uri-base64", "note", "new phone"), href)
	r2(href+"/delete", nil, "/links")
	for _, typ := range []string{"link.disabled", "link.enabled", "link.token_regenerated", "link.subscription_changed", "link.expiry_changed", "link.deleted"} {
		ev := h2.Events(typ)
		chk(t, len(ev) == 1 && ev[0].Actor == events.MemberActor(1) && ev[0].Subject.String() == "link:"+strconv.FormatInt(id, 10), "%s", typ)
	}
	chk(t, len(h2.Events("link.changed")) == 2 && h2.Events("link.changed")[0].Payload["fields"] == "name, note, language, format" && h2.Events("link.changed")[1].Payload["fields"] == "format", "fields")

	mom, momTok := h2.Link(fam2, "Mom2")
	dad2, _ := h2.Link(fam2, "Dad2")
	h2.Link(fr2, "FrLink")
	gone2, _ := h2.Link(fam2, "Old2")
	h2.DeleteLink(1)
	h2.Disable(dad2)
	h2.DeleteLink(gone2)
	checkPage(t, h2.Login, subPath(fam2), []string{"Links · 2", `href="` + linkPath(mom) + `"`, `href="` + linkPath(dad2) + `"`, "disabled", "never fetched", `href="/links/new?subscription=1"`, "2 links"}, []string{">FrLink<", "Old2", "No links yet."})
	h2.DeleteLink(mom)
	h2.DeleteLink(dad2)
	mh := linkPath(mom)
	checkPage(t, h2.Login, mh, []string{"Deleted on 7 Oct 2026. Its URL serves “⛔ Link removed” until 6 Nov 2026.", "deleted", "⛔"}, []string{momTok, "Copy URL", "Disable…", "Regenerate token…", "Delete…", "Show QR", "Change…", "Set…"})
	for _, p := range []string{"/disable", "/enable", "/regenerate", "/delete", "/subscription", "/expiry", "/edit"} {
		p2(mh+p, vals("subscription", "1", "name", "x", "language", "en"), 409)
	}
	for _, p := range []string{"/url", "/qr", "/edit", "/expiry", "/subscription"} {
		code(t, h2.Login.Get(mh+p), 409)
	}
	must(t, h2.Mod.Subs.Delete(t.Context(), fam2, access.All, "admin"))
	has(t, g2("/links"), "5 deleted links still serve “Link removed”", `href="/links?state=deleted"`)
	checkPage(t, h2.Login, mh, []string{"Deleted on", "Link removed", "uri-plain"}, []string{`class="subtle"> · `})
	h2.Advance(31 * 24 * time.Hour)
	no(t, g2("/links"), "still serve")
}
func TestAlertPanelsCutOffAndOwnership(t *testing.T) {
	h := substest.New(t)
	g1, r1 := h.Login.MustGet, h.Login.MustRedirect
	id, _ := h.Link(h.Subscription("Friends", 1), "Alex")
	h.Exec(`INSERT INTO subs_network_countries (network, country, looked_up_at) VALUES ('198.51.0.0/24', 'NL', ?)`, h.Now.UTC().Format("2006-10-02T15:04:05.000Z"))
	h.FetchAt(id, h.Now.Add(-3*24*time.Hour), "203.0.113.9", "okhttp/4.12")
	h.Shared(id, 12)
	href := linkPath(id)
	checkPage(t, h.Login, href, []string{
		"Shared-link alert", "looks shared", "Fetched from 12 networks and 4 apps in the last 24 h. The limits are more than 10 networks or more than 5 apps.",
		"One person&#39;s devices rarely explain that.", "Regenerate token…", "Disable…", "Raise limits", "Mute alerts",
		`href="` + href + `/alerts"`, `name="action" value="mute"`, "No more alerts for this link.",
		"Alert limits", "defaults · more than 10 networks or 5 apps in 24 h", "Who fetches it", "Networks · 12", "Apps · 4", "198.51.0.0/24", "🇳🇱 NL", ">Hiddify<", `href="` + href + `?window=7d"`,
	}, []string{"203.0.113.0/24", "Networks · 13"})
	has(t, g1(href+"?window=7d"), "Networks · 13", "Apps · 5", "203.0.113.0/24", "Other: okhttp/4.12", "Fetched from 12 networks and 4 apps in the last 24 h.")
	h.Advance(10 * time.Minute)
	h.FetchAt(id, h.Now, "198.51.50.7", "Happ/1.6.1")
	has(t, g1(href), "Fetched from 13 networks and 4 apps in the last 24 h.")
	checkPage(t, h.Login, href+"/alerts", []string{"Alert limits of Alex", `name="networks"`, `placeholder="10"`, `placeholder="5"`, "Mute alerts for this link"}, nil)
	bad := h.Login.MustPost(href+"/alerts", vals("networks", "abc", "apps", "0"), 422)
	mchk(t, strings.Count(bad, "A whole number from 1 to 1000") == 2 && len(h.Events("link.changed")) == 0, "bad limits")
	r1(href+"/alerts", vals("networks", "20", "apps", ""), href)
	l := h.GetLink(id)
	mchk(t, l.AlertNetworks == 20 && l.AlertApps == 0 && !l.AlertsMuted && !l.AlertedAt.IsZero(), "saved")
	has(t, g1(href), "Shared-link alert", "this link&#39;s · more than 20 networks or 5 apps in 24 h")
	r1(href+"/alerts", vals("networks", "20", "apps", ""), href)
	chk(t, len(h.Events("link.changed")) == 1, "unchanged")
	r1(href+"/alerts", vals("action", "mute"), href)
	checkPage(t, h.Login, href, []string{"Who fetches it", "Networks · 13", "Alert limits", "muted"}, []string{"Shared-link alert", "looks shared"})
	has(t, g1(href+"/alerts"), "Alerts are muted for this link", "Unmute")
	r1(href+"/alerts", vals("action", "unmute"), href)
	has(t, g1(href), "Shared-link alert")
	evs := h.Events("link.changed")
	chk(t, len(evs) == 3 && evs[0].Payload["fields"] == "alert limits" && evs[1].Payload["fields"] == "alerts muted" && evs[2].Payload["fields"] == "alerts muted", "events")
	h.Advance(24 * time.Hour)
	no(t, g1(href), "Shared-link alert")
	h.DeleteLink(id)
	code(t, h.Login.Get(href+"/alerts"), 409)
	h.Login.MustPost(href+"/alerts", vals("action", "mute"), 409)
	substest.CutOffRotates(t, h.App, true)
	h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
	h.Catalog.SetHealth(2, "blocked", substest.HealthySince)
	h.Rotator.Refuse(3, servers.ErrNothingToRotate)
	family := h.Subscription("Family", 1, 2, 3)
	cid, _ := h.Link(family, "CutAlex")
	h.Link(family, "Mom")
	h.Link(h.Subscription("Mine", 2), "Me")
	chref := linkPath(cid)
	checkPage(t, h.Login, chref, []string{"Cut off…", `href="` + chref + `/cutoff"`}, []string{`id="cutoff"`})
	checkPage(t, h.Login, chref+"/cutoff", []string{"Cut off CutAlex", "The link is disabled at once", "Servers it rotates", ">nl-1<", ">Healthy<", ">de-1<", ">Blocked<", "Skipped", ">fi-1<", "its template has no rotatable values", "2 other links in 2 subscriptions get new URIs on their next refresh.", "Apps refresh within their update interval (12 h by default).", `action="` + chref + `/cutoff"`}, nil)
	chk(t, h.GetLink(cid).State == "active", "plan mutated")
	r1(chref+"/cutoff", url.Values{}, chref)
	checkPage(t, h.Login, chref, []string{`id="cutoff"`, `hx-get="` + chref + `/cutoff/status"`, `hx-trigger="every 2s"`, "Cut-off", ">rotating<", ">waiting<", ">skipped<", "its template has no rotatable values · still has the old credential", "Disabled"}, nil)
	c, _, _ := h.Mod.Links.LatestCutOff(t.Context(), cid)
	h.RotationFailed(c.Items[0].JobID, 1, "ssh: connection refused")
	has(t, g1(chref+"/cutoff/status"), ">failed<", "ssh: connection refused · still has the old credential", `action="`+chref+`/cutoff/1/retry"`, ">Retry<", ">rotating<", `hx-trigger="every 2s"`)
	c, _, _ = h.Mod.Links.LatestCutOff(t.Context(), cid)
	h.Rotated(c.Items[1].JobID, 2)
	checkPage(t, h.Login, chref+"/cutoff/status", []string{">rotated<", ">failed<", "/cutoff/1/retry"}, []string{"hx-trigger"})
	h.Login.MustPost(chref+"/cutoff/2/retry", url.Values{}, 409)
	r1(chref+"/cutoff/1/retry", url.Values{}, chref)
	has(t, g1(chref+"/cutoff/status"), `hx-trigger="every 2s"`, ">rotating<")
	alex2, _ := h.Link(family, "Alex 2")
	h.Shared(alex2, 11)
	has(t, g1(linkPath(alex2)), "Cut off Alex 2…", "Disables the link and rotates nl-1, de-1, so copied URIs stop working too.")
	h.DeleteLink(alex2)
	code(t, h.Login.Get(linkPath(alex2)+"/cutoff"), 409)
	h.Login.MustPost(linkPath(alex2)+"/cutoff", url.Values{}, 409)
	only, _ := h.Link(h.Subscription("Only fi", 3), "Solo")
	has(t, g1(linkPath(only)+"/cutoff"), "Nothing to rotate: Cut off only disables the link.")
	substest.CutOffRotates(t, h.App, false)
	offID, _ := h.Link(family, "Off")
	has(t, g1(linkPath(offID)), "Servers keep their credentials: rotation on cut-off is off in Settings.")
	checkPage(t, h.Login, linkPath(offID)+"/cutoff", []string{"a copied URI keeps working", "Nothing to rotate", "rotation on cut-off is off"}, []string{"Apps refresh within their update interval"})
	has(t, g1("/settings/subscriptions"), "Rotate servers on cut-off")
	hNo := substest.New(t, true)
	noID, _ := hNo.Link(hNo.Subscription("Family", 1), "Alex")
	hNo.Shared(noID, 11)
	checkPage(t, hNo.Login, linkPath(noID), []string{"Shared-link alert"}, []string{"Cut off", "/cutoff"})
	code(t, hNo.Login.Get(linkPath(noID)+"/cutoff"), 404)
	anna, bob := h.Join("anna", ownSubs, ""), h.Join("bob", ownSubs, "")
	annaW, bobW := access.Who{Member: anna.Member, Grant: ownSubs}, access.Who{Member: bob.Member, Grant: ownSubs}
	annaSub, bobSub := h.SubscriptionOf(annaW, "Anna home", 1), h.SubscriptionOf(bobW, "Bob home", 2)
	annaLink, annaTok := h.LinkOf(annaW, annaSub, "Anna phone")
	bobLink, _ := h.LinkOf(bobW, bobSub, "Bob phone")
	checkPage(t, anna, "/subscriptions", []string{">Anna home<"}, []string{"Bob home"})
	checkPage(t, anna, "/links", []string{">Anna phone<"}, []string{"Bob phone"})
	checkPage(t, anna, "/links/new", []string{">Anna home ·"}, []string{"Bob home"})
	for _, p := range []string{linkPath(bobLink), linkPath(bobLink) + "/edit", linkPath(bobLink) + "/url", subPath(bobSub), subPath(bobSub) + "/delete"} {
		code(t, anna.Get(p), 404)
	}
	anna.MustPost(linkPath(bobLink)+"/disable", nil, 404)
	code(t, bob.Get(linkPath(annaLink)), 404)
	hits, err := h.Mod.Search(t.Context(), annaW, "home", 10)
	beforeCre := len(h.Events("link.created"))
	anna.Post("/links", vals("name", "Sneaky", "subscription", strconv.FormatInt(bobSub, 10), "expiry_mode", "never", "language", "en"))
	owner := func(s events.Subject) int64 {
		id, ok, err := h.Mod.Owner(t.Context(), s)
		mchk(t, err == nil && ok, "owner")
		return id
	}
	ls, ss := events.IntSubject("link", annaLink), events.IntSubject("subscription", annaSub)
	_, hasSrv, _ := h.Mod.Owner(t.Context(), events.IntSubject("server", 1))
	mchk(t, h.GetLink(bobLink).State == "active" && err == nil && len(hits) == 1 && hits[0].Label == "Anna home" && len(h.Events("link.created")) == beforeCre && owner(ls) == anna.Member && owner(ss) == anna.Member && !hasSrv, "own/owner")
	_, err = h.App.Auth.RemoveMember(t.Context(), 1, anna.Member)
	must(t, err)
	removed := h.Events("member.removed")
	handover := h.Mod.Subscribers()[1]
	mchk(t, handover.Name == "subscriptions.handover", "handover")
	for range 2 {
		must(t, h.App.DB.Write(t.Context(), func(tx *sqlx.Tx) error { return handover.Handle(t.Context(), tx, removed[0]) }))
	}
	ev := h.Events("subscription.handed_over")
	sub1, _ := h.Mod.Subs.Get(t.Context(), annaSub, access.Owner(1))
	lnk1, _ := h.Mod.Links.Get(t.Context(), annaLink, access.Owner(1))
	rec := h.Fetch("GET", "/s/"+annaTok, "", "Happ/1.0")
	chk(t, len(ev) == 1 && ev[0].Payload["from"] == "anna" && ev[0].Payload["to"] == sitetest.Username && events.Int(ev[0].Payload, "subscriptions") == 1 && events.Int(ev[0].Payload, "links") == 1 && ev[0].Subject.String() == "member:2" && sub1.OwnerID == 1 && lnk1.OwnerID == 1 && owner(ss) == 1 && owner(ls) == 1 && rec.Code == 200 && strings.Contains(rec.Body.String(), "vless://"), "handover")
	has(t, g1("/activity"), `class="text">anna</a>  to `+sitetest.Username)
	viewer := h.Join("vera", access.PresetViewer.Grant(), "")
	subV := h.Subscription("ViewSub", 1)
	linkV, _ := h.Link(subV, "ViewLink")
	controls := []string{`data-action="links.disable"`, `data-action="links.delete"`, `data-action="links.edit"`, `data-action="links.change"`, `data-action="links.expiry"`, `href="` + linkPath(linkV) + `/alerts"`}
	checkPage(t, viewer, linkPath(linkV), []string{"owner " + sitetest.Username}, controls)
	has(t, g1(linkPath(linkV)), controls...)
	no(t, viewer.MustGet(subPath(subV)), `action="`+subPath(subV)+`"`)
	beforeForb := len(h.Events("link.disabled")) + len(h.Events("link.deleted")) + len(h.Events("subscription.deleted"))
	for _, p := range []string{linkPath(linkV) + "/disable", linkPath(linkV) + "/delete", subPath(subV) + "/delete"} {
		viewer.MustPost(p, nil, 403)
	}
	for _, p := range []string{linkPath(linkV) + "/edit", linkPath(linkV) + "/alerts", subPath(subV) + "/delete"} {
		code(t, viewer.Get(p), 403)
	}
	chk(t, len(h.Events("link.disabled"))+len(h.Events("link.deleted"))+len(h.Events("subscription.deleted")) == beforeForb, "forbidden")
	w := access.Who{Member: viewer.Member, Grant: access.PresetViewer.Grant()}
	own, _ := h.LinkOf(w, h.SubscriptionOf(w, "Vera", 1), "Vera phone")
	viewer.MustRedirect(linkPath(own)+"/disable", nil, linkPath(own))
	g := access.Grant{}.With(access.Subscriptions, access.LevelManageAll).With(access.Servers, access.LevelView)
	m := h.Join("max", g, "")
	mw := access.Who{Member: m.Member, Grant: g}
	ml, _ := h.LinkOf(mw, h.SubscriptionOf(mw, "Max", 1), "Max phone")
	no(t, m.MustGet(linkPath(ml)), `data-action="cutoff.action"`)
	has(t, g1(linkPath(ml)), `data-action="cutoff.action"`)
	beforeCut := len(h.Events("link.cut_off"))
	code(t, m.Get(linkPath(ml)+"/cutoff"), 403)
	m.MustPost(linkPath(ml)+"/cutoff", nil, 403)
	chk(t, len(h.Events("link.cut_off")) == beforeCut, "cutoff")
	m.MustRedirect(linkPath(ml)+"/disable", nil, linkPath(ml))
}
