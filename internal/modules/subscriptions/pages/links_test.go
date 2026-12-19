package pages_test

import (
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

func TestLinkListFiltersNewFormAndAlerts(t *testing.T) {
	t.Run("list, filters, and alert chip", func(t *testing.T) {
		h := substest.New(t)
		family, friends := h.Subscription("Family", 1), h.Subscription("Friends", 2)
		_, momToken := h.Link(family, "Mom")
		dad, dadToken := h.Link(family, "Dad")
		alex, _ := h.Link(friends, "Alex")
		gone, _ := h.Link(friends, "Old phone")
		soon, _ := h.Link(friends, "Sam")
		sitetest.Must(t, h.Mod.Links.Disable(t.Context(), dad, access.All, "admin"))
		sitetest.Must(t, h.Mod.Links.SetExpiry(t.Context(), soon, access.All, h.Now.Add(3*24*time.Hour), "admin"))
		sitetest.Must(t, h.Mod.Links.SetExpiry(t.Context(), alex, access.All, h.Now.Add(time.Hour), "admin"))
		sitetest.Must(t, h.Mod.Links.Delete(t.Context(), gone, access.All, "admin"))
		h.Advance(2 * time.Hour)
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+momToken, "", "Streisand/2.3"), 200)

		body := h.Login.MustGet("/links")
		sitetest.MustContain(t, body, "Links", "2 active · 1 expiring this week", "New link", `data-key="n"`,
			"Mom", "Dad", "Alex", "Sam", "just now · Streisand", "never fetched", "expired 7 Oct", "10 Oct, 15:00 · in 2 days",
			"1 deleted link still serves “Link removed”", `href="/links?state=deleted"`)
		sitetest.MustNotContain(t, body, "Old phone", momToken, dadToken)
		sitetest.AssertNoInline(t, "links list", body)
		substest.Check(t, strings.Index(body, ">Mom<") < strings.Index(body, ">Alex<") && strings.Index(body, ">Alex<") < strings.Index(body, ">Dad<"), "wrong sort order")
		fid := strconv.FormatInt(friends, 10)
		for path, want := range map[string]string{
			"/links?state=deleted": "Old phone", "/links?state=disabled": "Dad", "/links?state=expired": "Alex",
			"/links?state=active": "Mom,Sam", "/links?state=all": "Mom,Dad,Alex,Sam,Old phone",
			"/links?subscription=" + fid: "Alex,Sam", "/links?expiring=1": "Sam",
			"/links?name=A&subscription=" + fid: "Alex,Sam", "/links?name=a&state=active&subscription=" + fid: "Sam", "/links?name=zzz": "",
		} {
			b := h.Login.MustGet(path)
			var got []string
			for _, name := range []string{"Mom", "Dad", "Alex", "Sam", "Old phone"} {
				if strings.Contains(b, ">"+name+"<") {
					got = append(got, name)
				}
			}
			substest.Check(t, strings.Join(got, ",") == want, "%s: %s, want %s", path, strings.Join(got, ","), want)
		}
		sitetest.MustContain(t, h.Login.MustGet("/links?name=a&state=active"), `value="a"`, `<option value="active" selected`, `href="/links?expiring=1&amp;name=a&amp;state=active"`, `href="/links" class="pc-chip" data-key="c"`)
		sitetest.MustNotContain(t, h.Login.MustGet("/links?state=deleted"), "still serve")

		shared(t, h, soon, 11)
		body = h.Login.MustGet("/links")
		sitetest.MustContain(t, body, "2 active · 1 expiring this week · 1 with an alert", "With alerts", `href="/links?alerts=1"`)
		substest.Check(t, strings.Count(body, "looks shared") == 1, "expected 1 looks shared marker")
		sitetest.MustContain(t, h.Login.MustGet("/links?alerts=1"), ">Sam<", `aria-pressed="true"`, `name="alerts" value="1"`)
		sitetest.MustNotContain(t, h.Login.MustGet("/links?alerts=1"), ">Mom<")
		sitetest.Must(t, h.Mod.Alerts.SetLimits(t.Context(), soon, access.All, 0, 0, true, "admin"))
		sitetest.MustNotContain(t, h.Login.MustGet("/links"), "looks shared", "with an alert")
	})

	t.Run("new link form", func(t *testing.T) {
		h := substest.New(t)
		sitetest.MustContain(t, h.Login.MustGet("/links/new"), "A link serves a subscription, and there is none yet.", `href="/subscriptions/new"`)
		family := h.Subscription("Family", 1, 2)
		body := h.Login.MustGet("/links/new")
		sitetest.MustContain(t, body, `<option value="1" selected>Family · 2 servers</option>`, `<option value="ru" selected>`, `name="expiry_date"`, "In Europe/Moscow time. A date alone means the end of that day.")
		sitetest.AssertNoInline(t, "new link", body)

		friends := h.Subscription("Friends", 2)
		sitetest.MustContain(t, h.Login.MustGet("/links/new"), "Choose a subscription")
		sitetest.MustNotContain(t, h.Login.MustGet("/links/new"), "selected>Family")
		sitetest.MustContain(t, h.Login.MustGet("/links/new?subscription="+strconv.FormatInt(friends, 10)), `<option value="2" selected>Friends`)
		h.SetSetting("subscriptions", "subscriptions.link_language", "en")
		sitetest.MustContain(t, h.Login.MustGet("/links/new"), `<option value="en" selected>`)
		sitetest.MustContain(t, h.Login.MustPost("/links", url.Values{"name": {""}, "subscription": {"1"}, "language": {"en"}, "expiry": {"never"}}, 422), "Give it a name.")
		sitetest.MustContain(t, h.Login.MustPost("/links", url.Values{"name": {"Mom"}, "subscription": {"1"}, "language": {"en"}, "expiry": {"on"}, "expiry_date": {"2026-10-01"}}, 422), "The expiry must be in the future.", `value="Mom"`)
		list, _ := h.Mod.Links.List(t.Context(), access.All, links.Filter{State: "all"})
		substest.MustCheck(t, len(list) == 0, "%d links created", len(list))
		h.Login.MustRedirect("/links", url.Values{"name": {"Mom"}, "subscription": {strconv.FormatInt(family, 10)}, "language": {"ru"}, "expiry": {"on"}, "expiry_date": {"2026-12-01"}, "note": {"her iPhone"}}, "/links/1?created=1")
		sitetest.MustContain(t, h.Login.MustGet("/links/1?created=1"), "Link created. Share the URL or let them scan the code.", "Family · until 1 Dec 2026 · Russian · created 7 Oct", "her iPhone")
	})
}

func TestLinkPageFragmentsActionsAndDeleted(t *testing.T) {
	t.Run("detail page, fragments, and spacing", func(t *testing.T) {
		b, err := fs.ReadFile(ui.StaticFS, "css/app.css")
		sitetest.Must(t, err)
		sitetest.MustContain(t, string(b), `.area-body { padding: 12px 16px; }`, `.area-body.stacked { display: flex; flex-direction: column; gap: 12px; min-width: 0; }`,
			`.area-body.stacked > * { margin: 0; }`, `.urlfield { display: flex; flex-wrap: wrap; gap: 12px 8px; align-items: center; }`,
			`.url-btns { display: flex; flex-wrap: wrap; gap: 8px; }`, `.qrslot { display: flex; flex-direction: column; align-items: flex-start; gap: 12px; }`)

		h := substest.New(t)
		id, token := h.Link(h.Subscription("Family", 1, 2), "Alex")
		for i := range 52 {
			h.Advance(time.Minute)
			ua := "v2RayTun/2.1"
			if i == 51 {
				ua = "okhttp/4.12"
			}
			sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token, "[2001:db8:4f2::9]:4000", ua), 200)
		}
		href, full := linkPath(id), "http://proxier.test/s/"+token
		body := h.Login.MustGet(href)
		sitetest.MustContain(t, body, "Alex", "Copy URL", `data-key="y"`, `data-copy="`+full+`"`,
			"http://<wbr>proxier.test/<wbr>s/<wbr>"+strings.Repeat("•", 22), "The token is shown only here, never in notifications, events or logs.",
			"Show QR", "In the app: add subscription → scan QR.", "What the app gets now", "Built on every fetch. Nothing is cached.",
			"vless://••••••••@nl-1.hosts.proxier.test", "profile-title: base64:", "Family", "nl-1, de-1",
			"no expiry", "English", "uri-plain (the subscription&#39;s default)", "just now · Other · 2001:db8:4f2::/48",
			"kept 90 days", "Other: okhttp/4.12", "v2RayTun", "2001:db8:4f2::9", ">older<",
			"Regenerate token…", "Change subscription…", "Set expiry…", "Edit…", "Delete…", "Disable…", "Created link Alex in Family")
		sitetest.MustNotContain(t, body, substest.Credential(1), "<code>"+full)
		sitetest.AssertNoInline(t, "link page", body)

		order := []string{`id="link-url"`, `id="link-qr"`, `aria-label="What the app gets now"`, `aria-label="Link"`, `aria-label="Fetch log"`, `aria-label="Actions"`, `aria-label="Activity"`}
		for i := 1; i < len(order); i++ {
			substest.Check(t, strings.Index(body, order[i-1]) < strings.Index(body, order[i]), "%s after %s", order[i-1], order[i])
		}
		substest.Check(t, strings.Count(body, `class="row fetch"`) == 50, "expected 50 fetch rows")
		older := strings.ReplaceAll(href+"?before="+sitetest.Between(body, href+"?before=", `"`), "&amp;", "&")
		substest.Check(t, strings.Count(h.Login.MustGet(older), `class="row fetch"`) == 2, "expected 2 older rows")
		substest.Check(t, regexp.MustCompile(`<section class="area" aria-label="URL">.*?<div class="area-body stacked"><div id="link-url" class="urlfield"><code>(?:[^<]|<wbr>)+</code><div class="url-btns"><button [^>]*>Reveal</button><button [^>]*>Copy</button></div></div><div id="link-qr" class="qrslot"><button [^>]*>Show QR</button></div><p class="sm subtle">The token is shown only here.*?In the app: add subscription → scan QR\.</p></div>`).MatchString(sitetest.TightHTML(body)), "URL area layout")

		rec := h.Login.Get(href+"/url", sitetest.HX)
		tight := strings.TrimSpace(sitetest.TightHTML(rec.Body.String()))
		substest.Check(t, rec.Code == 200 && rec.Header().Get("Cache-Control") == "no-store" &&
			regexp.MustCompile(`^<div id="link-url" class="urlfield"><code>(?:[^<]|<wbr>)+</code><div class="url-btns"><button [^>]*>Hide</button><button [^>]*>Copy</button></div></div>$`).MatchString(tight) &&
			strings.Contains(tight, "<code>http://<wbr>proxier.test/<wbr>s/<wbr>"+token+"</code>"), "reveal: %d %s", rec.Code, rec.Body.String())
		sitetest.MustNotContain(t, sitetest.TightHTML(h.Login.MustGet(href+"/url?hide=1", sitetest.HX)), "<code>http://<wbr>proxier.test/<wbr>s/<wbr>"+token)
		qr := h.Login.Get(href+"/qr", sitetest.HX)
		substest.Check(t, qr.Code == 200 && qr.Header().Get("Cache-Control") == "no-store" && regexp.MustCompile(`^<div id="link-qr" class="qrslot"><button [^>]*>Hide QR</button><svg class="qr"`).MatchString(strings.TrimSpace(sitetest.TightHTML(qr.Body.String()))), "qr: %d", qr.Code)
		substest.Check(t, regexp.MustCompile(`^<div id="link-qr" class="qrslot"><button [^>]*>Show QR</button></div>$`).MatchString(strings.TrimSpace(sitetest.TightHTML(h.Login.MustGet(href+"/qr?hide=1", sitetest.HX)))), "hide qr mismatch")
		sitetest.ExpectCode(t, h.Login.Get("/links/99"), 404)
	})

	t.Run("actions flow, deleted read-only, and sub area", func(t *testing.T) {
		h := substest.New(t)
		family := h.Subscription("Family", 1, 2)
		h.Subscription("Friends", 2)
		id, token := h.Link(family, "Alex")
		href := linkPath(id)

		sitetest.MustContain(t, h.Login.MustGet(href), "Disable Alex?", "Give Alex a new URL?", "Delete Alex?")
		h.Login.MustRedirect(href+"/disable", nil, href)
		sitetest.MustContain(t, h.Login.MustGet(href), "Enable", "Disabled: it serves “⛔ Link disabled”.")
		h.Login.MustRedirect(href+"/enable", nil, href)
		h.Login.MustRedirect(href+"/regenerate", nil, href+"?regenerated=1")
		fresh, _ := h.Mod.Links.Token(t.Context(), id, access.All)
		substest.MustCheck(t, fresh != token, "token unchanged")
		sitetest.MustContain(t, h.Login.MustGet(href+"?regenerated=1"), "New URL ready: copy it and send it.", `data-copy="http://proxier.test/s/`+fresh+`"`)
		sitetest.MustContain(t, h.Login.MustGet(href+"/subscription"), "Change the subscription of Alex", `<option value="2">Friends`)
		h.Login.MustRedirect(href+"/subscription", url.Values{"subscription": {"2"}}, href)
		sitetest.MustContain(t, h.Login.MustGet(href+"/expiry"), "Expiry of Alex", `value="never" checked`)
		h.Login.MustPost(href+"/expiry", url.Values{"expiry": {"on"}, "expiry_date": {"2026-10-01"}}, 422)
		h.Login.MustRedirect(href+"/expiry", url.Values{"expiry": {"on"}, "expiry_date": {"2026-12-01"}, "expiry_time": {"18:00"}}, href)
		sitetest.MustContain(t, h.Login.MustGet(href+"/expiry"), `value="on" checked`, `value="2026-12-01"`, `value="18:00"`, "Works until 1 Dec 2026, 18:00, Europe/Moscow time.")
		sitetest.MustContain(t, h.Login.MustGet(href), "Friends · until 1 Dec 2026, 18:00 · English")
		sitetest.MustContain(t, h.Login.MustGet(href+"/edit"), "Edit Alex", "The subscription&#39;s default (uri-plain)", `<option value="uri-base64">`)
		sitetest.MustContain(t, h.Login.MustPost(href+"/edit", url.Values{"name": {""}, "language": {"en"}}, 422), "Give it a name.")
		h.Login.MustRedirect(href+"/edit", url.Values{"name": {"Alex — Pixel"}, "language": {"ru"}, "format": {"uri-base64"}, "note": {"new phone"}}, href)
		h.Login.MustRedirect(href+"/delete", nil, "/links")
		for _, typ := range []string{"link.disabled", "link.enabled", "link.token_regenerated", "link.subscription_changed", "link.expiry_changed", "link.changed", "link.deleted"} {
			ev := h.Events(typ)
			substest.Check(t, len(ev) == 1 && ev[0].Actor == events.MemberActor(1) && ev[0].Subject.String() == "link:1", "%s: %+v", typ, ev)
		}
		substest.Check(t, h.Events("link.changed")[0].Payload["fields"] == "name, note, language, format", "fields mismatch")

		h2 := substest.New(t)
		sub, other := h2.Subscription("Family", 1), h2.Subscription("Friends", 2)
		mom, momTok := h2.Link(sub, "Mom")
		dad, _ := h2.Link(sub, "Dad")
		h2.Link(other, "Alex")
		gone, _ := h2.Link(sub, "Old phone")
		sitetest.Must(t, h2.Mod.Links.Disable(t.Context(), dad, access.All, "admin"))
		sitetest.Must(t, h2.Mod.Links.Delete(t.Context(), gone, access.All, "admin"))
		subBody := h2.Login.MustGet(subPath(sub))
		sitetest.MustContain(t, subBody, "Links · 2", `href="/links/1"`, `href="/links/2"`, "disabled", "never fetched", `href="/links/new?subscription=1"`, "2 links")
		sitetest.MustNotContain(t, subBody, ">Alex<", "Old phone", "No links yet.")

		sitetest.Must(t, h2.Mod.Links.Delete(t.Context(), mom, access.All, "admin"))
		sitetest.Must(t, h2.Mod.Links.Delete(t.Context(), dad, access.All, "admin"))
		mh := linkPath(mom)
		delBody := h2.Login.MustGet(mh)
		sitetest.MustContain(t, delBody, "Deleted on 7 Oct 2026. Its URL serves “⛔ Link removed” until 6 Nov 2026.", "deleted", "⛔")
		sitetest.MustNotContain(t, delBody, momTok, "Copy URL", "Disable…", "Regenerate token…", "Delete…", "Show QR", "Change…", "Set…")
		for _, p := range []string{"/disable", "/enable", "/regenerate", "/delete", "/subscription", "/expiry", "/edit"} {
			h2.Login.MustPost(mh+p, url.Values{"subscription": {"1"}, "name": {"x"}, "language": {"en"}}, 409)
		}
		for _, p := range []string{"/url", "/qr", "/edit", "/expiry", "/subscription"} {
			sitetest.ExpectCode(t, h2.Login.Get(mh+p), 409)
		}
		sitetest.Must(t, h2.Mod.Subs.Delete(t.Context(), sub, access.All, "admin"))
		sitetest.MustContain(t, h2.Login.MustGet("/links"), "3 deleted links still serve “Link removed”", `href="/links?state=deleted"`)
		orphan := h2.Login.MustGet(mh)
		sitetest.MustContain(t, orphan, "Deleted on", "Link removed", "uri-plain")
		sitetest.MustNotContain(t, orphan, `class="subtle"> · `)
		h2.Advance(31 * 24 * time.Hour)
		sitetest.MustNotContain(t, h2.Login.MustGet("/links"), "still serve")
	})
}

func TestAlertPanelsAndCutOffPages(t *testing.T) {
	t.Run("alerts band, who fetches, limits form", func(t *testing.T) {
		h := substest.New(t)
		id, _ := h.Link(h.Subscription("Friends", 1), "Alex")
		h.Exec(`INSERT INTO subs_network_countries (network, country, looked_up_at) VALUES ('198.51.0.0/24', 'NL', ?)`, h.Now.UTC().Format("2006-01-02T15:04:05.000Z"))
		h.FetchAt(id, h.Now.Add(-3*24*time.Hour), "203.0.113.9", "okhttp/4.12")
		shared(t, h, id, 12)
		href := linkPath(id)

		body := h.Login.MustGet(href)
		sitetest.MustContain(t, body, "Shared-link alert", "looks shared",
			"Fetched from 12 networks and 4 apps in the last 24 h. The limits are more than 10 networks or more than 5 apps.",
			"One person&#39;s devices rarely explain that.", "Regenerate token…", "Disable…", "Raise limits", "Mute alerts",
			`href="`+href+`/alerts"`, `name="action" value="mute"`, "No more alerts for this link.",
			"Alert limits", "defaults · more than 10 networks or 5 apps in 24 h",
			"Who fetches it", "Networks · 12", "Apps · 4", "198.51.0.0/24", "🇳🇱 NL", ">Hiddify<", `href="`+href+`?window=7d"`)
		sitetest.MustNotContain(t, body, "203.0.113.0/24", "Networks · 13")
		sitetest.AssertNoInline(t, "alert panels", body)
		sitetest.MustContain(t, h.Login.MustGet(href+"?window=7d"), "Networks · 13", "Apps · 5", "203.0.113.0/24", "Other: okhttp/4.12", "Fetched from 12 networks and 4 apps in the last 24 h.")
		h.Advance(10 * time.Minute)
		h.FetchAt(id, h.Now, "198.51.50.7", alertApps[0])
		sitetest.MustContain(t, h.Login.MustGet(href), "Fetched from 13 networks and 4 apps in the last 24 h.")

		form := h.Login.MustGet(href + "/alerts")
		sitetest.MustContain(t, form, "Alert limits of Alex", `name="networks"`, `placeholder="10"`, `placeholder="5"`, "Mute alerts for this link")
		sitetest.AssertNoInline(t, "alerts form", form)
		bad := h.Login.MustPost(href+"/alerts", url.Values{"networks": {"abc"}, "apps": {"0"}}, 422)
		substest.MustCheck(t, strings.Count(bad, "A whole number from 1 to 1000") == 2 && len(h.Events("link.changed")) == 0, "bad limits validation")
		h.Login.MustRedirect(href+"/alerts", url.Values{"networks": {"20"}, "apps": {""}}, href)
		l, _ := h.Mod.Links.Get(t.Context(), id, access.All)
		substest.MustCheck(t, l.AlertNetworks == 20 && l.AlertApps == 0 && !l.AlertsMuted && !l.AlertedAt.IsZero(), "saved: %+v", l)
		sitetest.MustContain(t, h.Login.MustGet(href), "Shared-link alert", "this link&#39;s · more than 20 networks or 5 apps in 24 h")
		h.Login.MustRedirect(href+"/alerts", url.Values{"networks": {"20"}, "apps": {""}}, href)
		substest.Check(t, len(h.Events("link.changed")) == 1, "unchanged save recorded")
		h.Login.MustRedirect(href+"/alerts", url.Values{"action": {"mute"}}, href)
		muted := h.Login.MustGet(href)
		sitetest.MustNotContain(t, muted, "Shared-link alert", "looks shared")
		sitetest.MustContain(t, muted, "Who fetches it", "Networks · 13", "Alert limits", "muted")
		sitetest.MustContain(t, h.Login.MustGet(href+"/alerts"), "Alerts are muted for this link", "Unmute")
		h.Login.MustRedirect(href+"/alerts", url.Values{"action": {"unmute"}}, href)
		sitetest.MustContain(t, h.Login.MustGet(href), "Shared-link alert")
		evs := h.Events("link.changed")
		substest.Check(t, len(evs) == 3 && evs[0].Payload["fields"] == "alert limits" && evs[1].Payload["fields"] == "alerts muted" && evs[2].Payload["fields"] == "alerts muted", "events: %+v", evs)
		h.Advance(24 * time.Hour)
		sitetest.MustNotContain(t, h.Login.MustGet(href), "Shared-link alert")
		sitetest.Must(t, h.Mod.Links.Delete(t.Context(), id, access.All, "admin"))
		sitetest.ExpectCode(t, h.Login.Get(href+"/alerts"), http.StatusConflict)
		h.Login.MustPost(href+"/alerts", url.Values{"action": {"mute"}}, http.StatusConflict)
	})

	t.Run("cutoff pages, rotation off, and no rotator", func(t *testing.T) {
		h := substest.New(t)
		substest.CutOffRotates(t, h.App, true)
		h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
		h.Catalog.SetHealth(2, "blocked", substest.HealthySince)
		h.Rotator.Refuse(3, servers.ErrNothingToRotate)
		family := h.Subscription("Family", 1, 2, 3)
		id, _ := h.Link(family, "Alex")
		h.Link(family, "Mom")
		h.Link(h.Subscription("Mine", 2), "Me")
		href := linkPath(id)

		sitetest.MustContain(t, h.Login.MustGet(href), "Cut off…", `href="`+href+`/cutoff"`)
		sitetest.MustNotContain(t, h.Login.MustGet(href), `id="cutoff"`)
		plan := h.Login.MustGet(href + "/cutoff")
		sitetest.MustContain(t, plan, "Cut off Alex", "The link is disabled at once", "Servers it rotates",
			">nl-1<", ">Healthy<", ">de-1<", ">Blocked<", "Skipped", ">fi-1<", "its template has no rotatable values",
			"2 other links in 2 subscriptions get new URIs on their next refresh.", "Apps refresh within their update interval (12 h by default).", `action="`+href+`/cutoff"`)
		sitetest.AssertNoInline(t, "cutoff plan", plan)
		l, _ := h.Mod.Links.Get(t.Context(), id, access.All)
		substest.Check(t, l.State == "active", "plan mutated link")
		h.Login.MustRedirect(href+"/cutoff", url.Values{}, href)
		body := h.Login.MustGet(href)
		sitetest.MustContain(t, body, `id="cutoff"`, `hx-get="`+href+`/cutoff/status"`, `hx-trigger="every 2s"`,
			"Cut-off", ">rotating<", ">waiting<", ">skipped<", "its template has no rotatable values · still has the old credential", "Disabled")
		sitetest.AssertNoInline(t, "cutoff area", body)
		c, _, _ := h.Mod.Links.LatestCutOff(t.Context(), id)
		h.RotationFailed(c.Items[0].JobID, 1, "ssh: connection refused")
		sitetest.MustContain(t, h.Login.MustGet(href+"/cutoff/status"), ">failed<", "ssh: connection refused · still has the old credential", `action="`+href+`/cutoff/1/retry"`, ">Retry<", ">rotating<", `hx-trigger="every 2s"`)
		c, _, _ = h.Mod.Links.LatestCutOff(t.Context(), id)
		h.Rotated(c.Items[1].JobID, 2)
		done := h.Login.MustGet(href + "/cutoff/status")
		sitetest.MustContain(t, done, ">rotated<", ">failed<", "/cutoff/1/retry")
		sitetest.MustNotContain(t, done, "hx-trigger")
		h.Login.MustPost(href+"/cutoff/2/retry", url.Values{}, http.StatusConflict)
		h.Login.MustRedirect(href+"/cutoff/1/retry", url.Values{}, href)
		sitetest.MustContain(t, h.Login.MustGet(href+"/cutoff/status"), `hx-trigger="every 2s"`, ">rotating<")

		alex2, _ := h.Link(family, "Alex 2")
		shared(t, h, alex2, 11)
		sitetest.MustContain(t, h.Login.MustGet(linkPath(alex2)), "Cut off Alex 2…", "Disables the link and rotates nl-1, de-1, so copied URIs stop working too.")
		sitetest.Must(t, h.Mod.Links.Delete(t.Context(), alex2, access.All, "admin"))
		sitetest.ExpectCode(t, h.Login.Get(linkPath(alex2)+"/cutoff"), http.StatusConflict)
		h.Login.MustPost(linkPath(alex2)+"/cutoff", url.Values{}, http.StatusConflict)
		only, _ := h.Link(h.Subscription("Only fi", 3), "Solo")
		sitetest.MustContain(t, h.Login.MustGet(linkPath(only)+"/cutoff"), "Nothing to rotate: Cut off only disables the link.")

		hOff := substest.New(t)
		offID, _ := hOff.Link(hOff.Subscription("Family", 1, 2), "Alex")
		sitetest.MustContain(t, hOff.Login.MustGet(linkPath(offID)), "Servers keep their credentials: rotation on cut-off is off in Settings.")
		offPlan := hOff.Login.MustGet(linkPath(offID) + "/cutoff")
		sitetest.MustContain(t, offPlan, "a copied URI keeps working", "Nothing to rotate", "rotation on cut-off is off")
		sitetest.MustNotContain(t, offPlan, "Apps refresh within their update interval")
		sitetest.MustContain(t, hOff.Login.MustGet("/settings/subscriptions"), "Rotate servers on cut-off")

		hNo := substest.New(t, substest.NoRotator())
		noID, _ := hNo.Link(hNo.Subscription("Family", 1), "Alex")
		shared(t, hNo, noID, 11)
		sitetest.MustContain(t, hNo.Login.MustGet(linkPath(noID)), "Shared-link alert")
		sitetest.MustNotContain(t, hNo.Login.MustGet(linkPath(noID)), "Cut off", "/cutoff")
		sitetest.ExpectCode(t, hNo.Login.Get(linkPath(noID)+"/cutoff"), http.StatusNotFound)
	})
}
