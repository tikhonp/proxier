package pages_test

import (
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

var alertApps = []string{"Happ/1.6.1", "v2RayTun/4.0", "HiddifyNext/2.5", "Shadowrocket/2.2"}

func linkPath(id int64) string { return "/links/" + strconv.FormatInt(id, 10) }
func subPath(id int64) string  { return "/subscriptions/" + strconv.FormatInt(id, 10) }

func formValues(h *substest.Harness, id int64) url.Values {
	s, err := h.Mod.Subs.Get(h.T.Context(), id, access.All)
	sitetest.Must(h.T, err)
	v := url.Values{
		"name": {s.Name}, "title": {s.Title}, "description": {s.Description}, "default_format": {s.DefaultFormat},
		"score_names": {s.ScoreNames}, "update_hours": {strconv.Itoa(s.UpdateHours)},
		"grace": {strconv.Itoa(int(s.Hide.Grace / time.Minute))}, "format": s.Formats, "hide_state": s.Hide.States,
	}
	if s.Hide.On {
		v.Set("hide", "1")
	}
	if s.AutoAdd {
		v.Set("auto_add", "1")
	}
	return v
}

func shared(t *testing.T, h *substest.Harness, id int64, n int) {
	t.Helper()
	for i := range n {
		h.FetchAt(id, h.Now.Add(-time.Minute), fmt.Sprintf("198.51.%d.7", i), alertApps[i%len(alertApps)])
	}
	sitetest.Must(t, h.Mod.Alerts.Scan(t.Context(), h.Now, "job:1"))
}

func TestSubscriptionListAndPage(t *testing.T) {
	h := substest.New(t)
	empty := h.Login.MustGet("/subscriptions")
	sitetest.MustContain(t, empty, "No subscriptions yet", "New subscription", `data-key="n"`)
	sitetest.AssertNoInline(t, "empty subs", empty)

	family := h.Subscription("Family", 1, 2)
	h.UpdateSub(family, func(s *subs.Settings) { s.Title, s.HideOn = "Семья", true })
	h.Subscription("Friends", 1)
	h.Catalog.SetHealth(2, "blocked", h.Now.Add(-time.Hour))
	h.Exec(`INSERT INTO subs_links (subscription_id, name, state, language, created_at) VALUES (?, 'Mom', 'active', 'ru', '2026-10-01T00:00:00.000Z')`, family)

	list := h.Login.MustGet("/subscriptions")
	sitetest.MustContain(t, list, "Family", "shown in apps as “Семья”", "Friends", "nl-1", "de-1", "st-blocked", "· de-1 hidden now",
		"uri-plain (default), uri-base64", "on · 30 min", "off", `data-href="/subscriptions/1"`,
		`<span class="pc-show-s">1 link</span>`, `<span class="pc-show-s">0 links</span>`,
		`<span class="pc-show-s">Formats: </span>uri-plain (default)`, `<span class="pc-show-s">Hide unhealthy: </span>on · 30 min`)
	sitetest.MustNotContain(t, list, "No subscriptions yet")
	sitetest.AssertNoInline(t, "subs list", list)
	h.Catalog.Drop(1)
	sitetest.MustContain(t, h.Login.MustGet("/subscriptions"), "st-gone")

	h2 := substest.New(t)
	h2.Subscription("Family", 1, 2)
	body := h2.Login.MustGet("/subscriptions/1")
	sitetest.MustContain(t, body, "apps show “Family” · 2 servers · 0 links", "Delete…", "Servers · 2",
		"data-sortable", `data-sort-id="1"`, `data-sort-id="2"`, "data-sort-handle", `data-key="J"`, `data-key="K"`, "data-row-only",
		"data-sortable-form", `name="order" value="1,2"`, "Settings", `name="update_hours" value="12"`, "Save settings",
		"Preview", "200 OK", "profile-title: base64:RmFtaWx5", "vless://••••••••@nl-1.hosts.proxier.test:443", "%2F••••••••",
		"Links · 0", "No links yet.", "Activity", "Created subscription Family", "Added nl-1", "Added de-1",
		`data-key="K" data-row-only disabled aria-label="Move nl-1 up"`, `data-key="J" data-row-only disabled aria-label="Move de-1 down"`,
		`disabled title="Every active server is in it already."`)
	sitetest.MustNotContain(t, body, substest.Credential(1), substest.Path(1))
	sitetest.AssertNoInline(t, "sub page", body)

	h2.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
	sitetest.MustContain(t, h2.Login.MustGet("/subscriptions/1"), `href="/subscriptions/1/servers/add"`)
	sitetest.ExpectCode(t, h2.Login.Get("/subscriptions/99"), http.StatusNotFound)
	h2.Subscription("Me")
	sitetest.MustContain(t, h2.Login.MustGet("/subscriptions/2"), "No servers yet. Its links serve “⚠️ No servers yet”.", "#%E2%9A%A0%EF%B8%8F%20No%20servers%20yet")
}

func TestPreviewRevealAndPadding(t *testing.T) {
	b, err := fs.ReadFile(ui.StaticFS, "css/app.css")
	sitetest.Must(t, err)
	sitetest.MustContain(t, string(b),
		`#preview-body .preview-out { margin: 0 16px 4px; white-space: pre-wrap; word-break: break-all; overflow-x: visible; }`,
		`.preview-notes { display: flex; flex-direction: column; gap: 4px; }`, `.foot { padding: 12px 16px;`)

	h := substest.New(t)
	h.Subscription("Family", 1, 2)
	rec := h.Login.Get("/subscriptions/1/preview?format=uri-plain&reveal=1", sitetest.HX)
	substest.MustCheck(t, rec.Code == 200 && rec.Header().Get("Cache-Control") == "no-store", "reveal: %d", rec.Code)
	sitetest.MustContain(t, rec.Body.String(), "vless://"+substest.Credential(1)+"@nl-1", "path=%2F"+strings.TrimPrefix(substest.Path(2), "/"),
		`<pre class="preview-out">`, `id="sub-preview-format"`, `id="sub-preview-toggle"`, `<input type="hidden" name="reveal" value="1">`, `name="hide" value="1"`)
	sitetest.MustNotContain(t, rec.Body.String(), "••••••••", "preview-notes", "masked until")

	hiddenAgain := h.Login.MustGet("/subscriptions/1/preview?format=uri-plain&reveal=1&hide=1", sitetest.HX)
	sitetest.MustContain(t, hiddenAgain, "masked until", `id="sub-preview-format"`, `id="sub-preview-toggle"`, `name="reveal" value="1"`, `data-action="subs.preview.reveal"`)
	sitetest.MustNotContain(t, hiddenAgain, `<input type="hidden" name="reveal" value="1">`)
	sitetest.MustNotContain(t, h.Login.MustGet("/subscriptions/1/preview?format=uri-base64&reveal=1", sitetest.HX), "vless://")
	sitetest.MustContain(t, h.Login.MustGet("/subscriptions/1/preview?format=uri-base64", sitetest.HX), "vless://••••••••@", "Sent base64-encoded")
	sitetest.ExpectCode(t, h.Login.Get("/subscriptions/1/preview?format=mihomo", sitetest.HX), http.StatusBadRequest)
	sitetest.MustNotContain(t, h.Login.MustGet("/subscriptions/1"), substest.Credential(1), substest.Credential(2))

	notes := regexp.MustCompile(`<div class="foot preview-notes">(.*?)</div>`)
	for _, body := range []string{h.Login.MustGet("/subscriptions/1"), h.Login.MustGet("/subscriptions/1/preview?format=uri-plain&reveal=0", sitetest.HX)} {
		m := notes.FindStringSubmatch(body)
		substest.Check(t, m != nil && strings.TrimSpace(m[1]) == "<span>Credentials and paths are masked until you reveal them.</span>", "masked notes: %q", m)
	}
	h.UpdateSub(1, func(s *subs.Settings) { s.HideOn = true })
	h.Catalog.SetHealth(2, "blocked", h.Now.Add(-time.Hour))
	hidden := `<span class="gold">de-1 hidden: blocked for 1 h (more than 30 min)</span>`
	m1 := notes.FindStringSubmatch(h.Login.MustGet("/subscriptions/1/preview?format=uri-plain&reveal=1", sitetest.HX))
	substest.Check(t, m1 != nil && strings.TrimSpace(m1[1]) == hidden, "revealed hidden: %q", m1)
	m2 := notes.FindStringSubmatch(h.Login.MustGet("/subscriptions/1/preview?format=uri-base64&reveal=0", sitetest.HX))
	substest.Check(t, m2 != nil && strings.Contains(m2[1], "<span>Sent base64-encoded; shown decoded.</span>") && strings.Contains(m2[1], "<span>Credentials and paths are masked") && strings.Contains(m2[1], hidden), "base64 notes: %q", m2)
}

func TestServerListSettingsCreateDeleteDashboardAndConf(t *testing.T) {
	t.Run("server list actions", func(t *testing.T) {
		h := substest.New(t)
		h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
		h.Subscription("Family", 1)
		add := h.Login.MustGet("/subscriptions/1/servers/add")
		sitetest.MustContain(t, add, "Add servers to Family", `value="2"`, `value="3"`, "🇩🇪", "🇫🇮")
		sitetest.MustNotContain(t, add, `name="server" value="1"`)
		sitetest.AssertNoInline(t, "add servers", add)
		h.Login.MustRedirect("/subscriptions/1/servers", url.Values{"server": {"3", "2"}}, "/subscriptions/1")
		substest.MustCheck(t, h.SubMembers(1) == "nl-1,de-1,fi-1", "order %s", h.SubMembers(1))
		h.Catalog.Put(substest.Server(4, "at-1", "🇦🇹", "Austria", 1))
		h.Catalog.Put(substest.Server(5, "se-1", "🇸🇪", "Sweden", 1))
		h.Catalog.Drop(5)
		sitetest.MustContain(t, h.Login.MustPost("/subscriptions/1/servers", url.Values{"server": {"4", "5"}}, http.StatusConflict), "a server you ticked is no longer active")
		moved := h.Login.MustPost("/subscriptions/1/servers/3/move", url.Values{"dir": {"up"}}, 200, sitetest.HX)
		substest.MustCheck(t, strings.HasPrefix(moved, `<section class="area" id="servers-area"`) && h.SubMembers(1) == "nl-1,fi-1,de-1", "move: %s", h.SubMembers(1))
		sitetest.MustContain(t, moved, `data-sort-id="3" data-hint="J K move fi-1 down · up" data-href="/servers/3" data-cursor`)
		h.Login.MustRedirect("/subscriptions/1/servers/3/move", url.Values{"dir": {"down"}}, "/subscriptions/1")
		h.Login.MustPost("/subscriptions/1/servers/order", url.Values{"order": {"2,3,1"}}, 200, sitetest.HX)
		substest.MustCheck(t, h.SubMembers(1) == "de-1,fi-1,nl-1", "order: %s", h.SubMembers(1))
		sitetest.MustContain(t, h.Login.MustPost("/subscriptions/1/servers/order", url.Values{"order": {"2,1"}}, 200, sitetest.HX), "The servers changed meanwhile")
		h.Login.MustPost("/subscriptions/1/servers/order", url.Values{"order": {"x"}}, http.StatusConflict)
		h.Login.MustRedirect("/subscriptions/1/servers/3/remove", nil, "/subscriptions/1")
		substest.Check(t, h.SubMembers(1) == "de-1,nl-1", "after remove: %s", h.SubMembers(1))
		h.Login.MustPost("/subscriptions/1/servers/3/remove", nil, http.StatusNotFound)
	})

	t.Run("settings form, score names, create, delete", func(t *testing.T) {
		h := substest.New(t)
		h.Subscription("Family", 1)
		h.Subscription("Friends")
		form := formValues(h, 1)
		form.Set("name", "Friends")
		form.Set("title", "Семья typed")
		form["format"] = []string{"uri-base64"}
		form.Set("update_hours", "0")
		form.Set("grace", "soon")
		form.Set("score_names", "bogus")
		bad := h.Login.MustPost("/subscriptions/1", form, http.StatusUnprocessableEntity)
		sitetest.MustContain(t, bad, "Nothing was saved", "Another subscription has this name.", "Choose another default first",
			"Whole hours, 1 to 168.", "Whole minutes, 0 to 10,080.", "Choose Off, IP reputation, Claude or ChatGPT.",
			`value="Friends"`, `value="Семья typed"`, `name="grace" value="soon"`, `value="uri-base64" checked`)
		sitetest.MustNotContain(t, bad, `value="uri-plain" checked>uri-plain`)
		sitetest.AssertNoInline(t, "bad settings", bad)
		substest.MustCheck(t, len(h.Events("subscription.updated")) == 0, "refused save recorded event")
		form = formValues(h, 1)
		form.Set("title", "Семья")
		form.Set("score_names", "chatgpt")
		h.Login.MustRedirect("/subscriptions/1", form, "/subscriptions/1?saved=1")
		sitetest.MustContain(t, h.Login.MustGet("/subscriptions/1?saved=1"), "Saved.", "apps show “Семья”", `value="chatgpt" selected`)
		s, err := h.Mod.Subs.Get(t.Context(), 1, access.All)
		substest.MustCheck(t, err == nil && s.ScoreNames == "chatgpt", "score_names: %+v %v", s, err)
		ev := h.Events("subscription.updated")
		substest.MustCheck(t, len(ev) == 1 && strings.Contains(ev[0].Payload["changes"].(string), "score in endpoint names"), "events: %+v", ev)
		h.Login.MustRedirect("/subscriptions/1", form, "/subscriptions/1?saved=0")
		sitetest.MustContain(t, h.Login.MustGet("/subscriptions/1?saved=0"), "No changes.")
		substest.Check(t, len(h.Events("subscription.updated")) == 1, "unchanged save recorded")

		h2 := substest.New(t)
		newForm := h2.Login.MustGet("/subscriptions/new")
		sitetest.MustContain(t, newForm, "New subscription", `name="name"`, `name="title"`, `name="description"`)
		sitetest.AssertNoInline(t, "new sub", newForm)
		sitetest.MustContain(t, h2.Login.MustPost("/subscriptions", url.Values{"name": {""}}, http.StatusUnprocessableEntity), "Give it a name.")
		h2.Login.MustRedirect("/subscriptions", url.Values{"name": {"Family"}, "title": {""}, "description": {"for the family"}}, "/subscriptions/1")
		sitetest.Must(t, h2.Mod.Subs.AddServers(t.Context(), 1, access.All, []int64{1, 2}, "admin"))
		h2.Exec(`INSERT INTO subs_links (subscription_id, name, state, language, created_at) VALUES (1, 'Mom', 'active', 'ru', '2026-10-01T00:00:00.000Z')`)
		h2.Exec(`INSERT INTO subs_links (subscription_id, name, state, language, created_at, deleted_at) VALUES (1, 'Dad', 'deleted', 'ru', '2026-09-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z')`)
		del := h2.Login.MustGet("/subscriptions/1/delete")
		sitetest.MustContain(t, del, "Delete Family?", "Links still point to it", "Mom", `class="pc-btn pc-dng" disabled`)
		sitetest.MustNotContain(t, del, "Dad", "Deleted links")
		sitetest.AssertNoInline(t, "delete sub", del)
		sitetest.MustContain(t, h2.Login.MustPost("/subscriptions/1/delete", nil, http.StatusConflict), "Not deleted")
		h2.Exec(`DELETE FROM subs_links WHERE state <> 'deleted'`)
		del = h2.Login.MustGet("/subscriptions/1/delete")
		sitetest.MustContain(t, del, "Family and its order of 2 servers are deleted. No link uses it.")
		sitetest.MustNotContain(t, del, "disabled>Delete")
		h2.Login.MustRedirect("/subscriptions/1/delete", nil, "/subscriptions")
		sitetest.ExpectCode(t, h2.Login.Get("/subscriptions/1"), http.StatusNotFound)
	})

	t.Run("settings section and dashboard", func(t *testing.T) {
		h := substest.New(t)
		get := func(k string) string { v, _ := h.App.Settings.Get(t.Context(), k); return v }
		defaults := func(over map[string]string) url.Values {
			v := url.Values{}
			for _, f := range conf.Section.Fields {
				v.Set(f.Key, f.Default)
			}
			for k, val := range over {
				v.Set(k, val)
			}
			return v
		}
		body := h.Login.MustGet("/settings/subscriptions")
		sitetest.MustContain(t, body, `href="/settings/subscriptions"`, "Language of new links", "https://ipinfo.io/{ip}/country",
			"never the person&#39;s own address", `value="72h0m0s"`, `value="10"`, `value="2160h0m0s"`,
			`<option value="en">English</option>`, `<option value="ru" selected>Russian</option>`)
		sitetest.AssertNoInline(t, "settings", body)
		for val, msg := range map[string]string{"ftp://geo.example.com/{ip}": "must be an http or https URL", "https://geo.example.com/country": "must contain {ip}"} {
			sitetest.MustContain(t, h.Login.MustPost("/settings/subscriptions", defaults(map[string]string{conf.NetworkCountryURL: val, conf.AlertNetworks: "12"}), http.StatusUnprocessableEntity), msg, `value="`+val+`"`)
			substest.Check(t, get(conf.AlertNetworks) == "10", "refused save changed value")
		}
		h.Login.MustRedirect("/settings/subscriptions", defaults(map[string]string{conf.NetworkCountryURL: "", conf.AlertNetworks: "12", conf.LinkLanguage: "en"}), "/settings/subscriptions?saved=1")
		substest.Check(t, get(conf.NetworkCountryURL) == "" && get(conf.AlertNetworks) == "12" && get(conf.LinkLanguage) == "en", "settings not saved")
		sitetest.MustContain(t, h.Login.MustGet("/settings/subscriptions?saved=1"), "Saved")
		evs := h.Events("settings.changed")
		substest.Check(t, evs[len(evs)-1].Subject.String() == "settings:subscriptions", "settings.changed: %+v", evs[len(evs)-1])

		sub := h.Subscription("Friends", 1)
		alex, _ := h.Link(sub, "Alex")
		masha, _ := h.Link(sub, "Masha — Pixel")
		later, _ := h.Link(sub, "Later")
		sitetest.Must(t, h.Mod.Links.SetExpiry(t.Context(), later, access.All, h.Now.Add(30*24*time.Hour), "admin"))
		sitetest.MustNotContain(t, h.Login.MustGet("/"), "Links →")
		sitetest.Must(t, h.Mod.Links.SetExpiry(t.Context(), masha, access.All, h.Now.Add(4*24*time.Hour+time.Hour), "admin"))
		shared(t, h, alex, 13)
		dash := h.Login.MustGet("/")
		sitetest.MustContain(t, dash, "Links →", ">Alex<", "alert", "13 networks, 4 apps in 24 h", ">Masha — Pixel<", "expiring", "in 4 days")
		sitetest.MustNotContain(t, dash, ">Later<")
		substest.Check(t, strings.Index(dash, ">Alex<") < strings.Index(dash, ">Masha — Pixel<"), "alerts before expiring")
		sitetest.AssertNoInline(t, "dashboard", dash)
		sitetest.Must(t, h.Mod.Alerts.SetLimits(t.Context(), alex, access.All, 0, 0, true, "admin"))
		h.Advance(5 * 24 * time.Hour)
		sitetest.MustNotContain(t, h.Login.MustGet("/"), "Links →")
	})
}
