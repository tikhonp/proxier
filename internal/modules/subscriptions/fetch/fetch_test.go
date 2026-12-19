package fetch_test

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const (
	iPhone     = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1"
	android    = "Mozilla/5.0 (Linux; Android 14; Pixel 8) Chrome/129.0.0.0 Mobile Safari/537.36"
	windows    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/129.0.0.0 Safari/537.36"
	htmlAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
)

var bg = context.Background()

func family(t *testing.T) (*substest.Harness, int64, int64, string) {
	t.Helper()
	h := substest.New(t)
	sub := h.Subscription("Family", 1, 2)
	id, token := h.Link(sub, "Mom")
	return h, sub, id, token
}

func lines(body string) []string      { return strings.Split(strings.TrimSuffix(body, "\n"), "\n") }
func fetches(h *substest.Harness) int { return h.Count(`SELECT count(*) FROM subs_fetches`) }

func mustStub(t *testing.T, h *substest.Harness, token, text string) {
	t.Helper()
	rec := h.Fetch("GET", "/s/"+token, "", "")
	sitetest.ExpectCode(t, rec, 200)
	ls := lines(rec.Body.String())
	substest.MustCheck(t, len(ls) == 1 && ls[0] == output.StubURI(text), "stub %q, want %q", rec.Body.String(), output.StubURI(text))
}

func mustServe(t *testing.T, h *substest.Harness, token string, names ...string) []string {
	t.Helper()
	rec := h.Fetch("GET", "/s/"+token, "", "")
	sitetest.ExpectCode(t, rec, 200)
	ls := lines(rec.Body.String())
	substest.MustCheck(t, len(ls) == len(names), "%d lines, want %v: %q", len(ls), names, rec.Body.String())
	for i, n := range names {
		substest.Check(t, strings.HasPrefix(ls[i], "vless://") && strings.HasSuffix(ls[i], "#"+output.Escape(n)), "line %d = %q, want %s", i, ls[i], n)
	}
	return ls
}

func expire(t *testing.T, h *substest.Harness, id int64, date, clock string) {
	t.Helper()
	at, err := links.ParseExpiry("on", date, clock, h.Mod.Links.Zone(bg), h.Now)
	sitetest.Must(t, err)
	sitetest.Must(t, h.Mod.Links.SetExpiry(bg, id, access.All, at, "admin"))
}

func browse(h *substest.Harness, method, path, ua, accept string) *httptest.ResponseRecorder {
	h.T.Helper()
	hd := http.Header{"User-Agent": {ua}}
	if accept != "" {
		hd.Set("Accept", accept)
	}
	return h.Site.Do(sitetest.Req{Method: method, Path: path, Addr: "198.51.100.23:5000", Header: hd})
}

func isPage(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	substest.MustCheck(t, rec.Code == 200 && rec.Header().Get("Content-Type") == "text/html; charset=utf-8" &&
		rec.Header().Get("Vary") == "Accept, User-Agent" && rec.Header().Get("Cache-Control") == "no-store" &&
		strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'"), "not link page: %d %v", rec.Code, rec.Header())
	for _, k := range []string{"profile-title", "profile-update-interval", "subscription-userinfo", "content-disposition"} {
		substest.Check(t, rec.Header()[k] == nil, "page sent app header %s", k)
	}
	return rec.Body.String()
}

func lastFetch(t *testing.T, h *substest.Harness) (format, app, outcome string) {
	t.Helper()
	sitetest.Must(t, h.App.DB.R.QueryRowContext(bg, `SELECT format, app, outcome FROM subs_fetches ORDER BY id DESC LIMIT 1`).Scan(&format, &app, &outcome))
	return format, app, outcome
}

func TestFetchURIsHeadersAndPathRules(t *testing.T) {
	t.Run("URIs, headers, formats, title", func(t *testing.T) {
		h, sub, _, token := family(t)
		rec := h.Fetch("GET", "/s/"+token, "", "Happ/3.2.1")
		sitetest.ExpectCode(t, rec, 200)
		sitetest.MustContain(t, mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")[0], substest.Credential(1)+"@nl-1.hosts.proxier.test:443")
		hd := rec.Header()
		for k, want := range map[string]string{"Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-store", "X-Robots-Tag": "noindex, nofollow"} {
			substest.Check(t, hd.Get(k) == want, "%s: %q", k, hd.Get(k))
		}
		for k, want := range map[string]string{
			"profile-title": "base64:" + base64.StdEncoding.EncodeToString([]byte("Family")), "profile-update-interval": "12",
			"subscription-userinfo": "upload=0; download=0; total=0; expire=0", "content-disposition": "inline; filename*=UTF-8''Family.txt",
		} {
			substest.Check(t, len(hd[k]) == 1 && hd[k][0] == want, "%s: %q, want %q", k, hd[k], want)
		}
		b64 := h.Fetch("GET", "/s/"+token+"?format=uri-base64", "", "")
		substest.MustCheck(t, b64.Code == 200 && b64.Body.String() == base64.StdEncoding.EncodeToString(rec.Body.Bytes()), "base64: %d", b64.Code)
		f, _, _ := lastFetch(t, h)
		substest.Check(t, f == "uri-base64", "format %q", f)
		h.UpdateSub(sub, func(s *subs.Settings) { s.Title, s.Formats = "Семья", []string{"uri-plain"} })
		got := h.Fetch("GET", "/s/"+token, "", "").Header()["profile-title"]
		substest.Check(t, len(got) == 1 && got[0] == "base64:0KHQtdC80YzRjw==", "title: %q", got)
		before := fetches(h)
		for _, q := range []string{"mihomo", "uri-base64"} {
			sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token+"?format="+q, "", ""), 400)
		}
		substest.Check(t, fetches(h) == before, "bad format logged")
	})

	t.Run("unknown token, trailing slash, case, cookies", func(t *testing.T) {
		h, _, _, token := family(t)
		want := h.Fetch("GET", "/s/nope/extra", "", "")
		sitetest.ExpectCode(t, want, 404)
		for _, p := range []string{"/s/" + strings.Repeat("A", 43), "/s/not%20a%20token!", "/s/short", "/s/", "/s"} {
			rec := h.Fetch("GET", p, "", "")
			substest.Check(t, rec.Code == 404 && rec.Body.String() == want.Body.String() && rec.Header().Get("Content-Type") == want.Header().Get("Content-Type") && rec.Header().Get("Set-Cookie") == "" && rec.Header().Get("Location") == "", "%s: %d", p, rec.Code)
		}
		substest.Check(t, fetches(h) == 0, "404 logged")
		plain := h.Fetch("GET", "/s/"+token, "", "")
		slash := h.Fetch("GET", "/s/"+token+"/", "", "")
		substest.Check(t, slash.Code == 200 && slash.Body.String() == plain.Body.String(), "trailing slash: %d", slash.Code)
		swapped := strings.Map(func(r rune) rune {
			if 'a' <= r && r <= 'z' {
				return r - 32
			}
			if 'A' <= r && r <= 'Z' {
				return r + 32
			}
			return r
		}, token)
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+swapped, "", ""), 404)
		wc := h.Site.Do(sitetest.Req{Path: "/s/" + token, Addr: "198.51.100.23:5000", Cookies: []*http.Cookie{h.Login.Cookie, {Name: "x", Value: "y"}}})
		substest.Check(t, wc.Code == 200 && wc.Body.String() == plain.Body.String() && len(wc.Result().Cookies()) == 0 && wc.Header().Get("Set-Cookie") == "", "cookies affected fetch")
	})
}

func TestFetchLifecycleHidingAndLimits(t *testing.T) {
	t.Run("disable, expiry, tombstone, empty", func(t *testing.T) {
		h, sub, id, token := family(t)
		sitetest.Must(t, h.Mod.Links.Disable(bg, id, access.All, "admin"))
		mustStub(t, h, token, "⛔ Link disabled · @example_admin")
		h.SetSetting("general", "general.admin_contact", "")
		mustStub(t, h, token, "⛔ Link disabled")
		h.SetSetting("general", "general.admin_contact", "@example_admin")
		sitetest.Must(t, h.Mod.Links.Enable(bg, id, access.All, "admin"))
		mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
		var outcomes []string
		sitetest.Must(t, h.App.DB.R.SelectContext(bg, &outcomes, `SELECT outcome FROM subs_fetches ORDER BY id`))
		substest.Check(t, strings.Join(outcomes, ",") == "stub-disabled,stub-disabled,ok", "outcomes %v", outcomes)

		msk, _ := time.LoadLocation("Europe/Moscow")
		expire(t, h, id, "2026-12-01", "")
		h.Now = time.Date(2026, 12, 1, 23, 59, 59, 0, msk)
		ui := h.Fetch("GET", "/s/"+token, "", "").Header()["subscription-userinfo"]
		substest.Check(t, len(ui) == 1 && ui[0] == "upload=0; download=0; total=0; expire=1796158799", "userinfo %q", ui)
		h.Now = time.Date(2026, 12, 2, 0, 0, 0, 0, msk)
		mustStub(t, h, token, "⏳ Expired on 1 Dec 2026 · @example_admin")
		h.EditLink(id, func(e *links.Edit) { e.Lang = "ru" })
		mustStub(t, h, token, "⏳ Истекла 1 дек 2026 · @example_admin")
		sitetest.Must(t, h.Mod.Links.Disable(bg, id, access.All, "admin"))
		mustStub(t, h, token, "⛔ Ссылка отключена · @example_admin")
		sitetest.Must(t, h.Mod.Links.Enable(bg, id, access.All, "admin"))
		expire(t, h, id, "2026-12-30", "")
		mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")

		h.EditLink(id, func(e *links.Edit) { e.Lang = "en" })
		sitetest.Must(t, h.Mod.Links.Delete(bg, id, access.All, "admin"))
		sitetest.Must(t, h.Mod.Subs.Delete(bg, sub, access.All, "admin"))
		h.Advance(10 * 24 * time.Hour)
		mustStub(t, h, token, "⛔ Link removed")
		for _, format := range output.Names() {
			sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token+"?format="+format, "", ""), 200)
		}
		sitetest.MustContain(t, isPage(t, browse(h, "GET", "/s/"+token, windows, htmlAccept)), "Link removed")
		h.Login.MustGet("/links/" + strconv.FormatInt(id, 10))
		h.Advance(21 * 24 * time.Hour)
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token, "", ""), 404)
		sitetest.MustNotContain(t, h.Login.MustGet("/links"), ">Mom<")

		_, emptyTok := h.Link(h.Subscription("Empty"), "EmptyLink")
		mustStub(t, h, emptyTok, "⚠️ No servers yet")
		_, _, o := lastFetch(t, h)
		substest.Check(t, o == output.StubEmpty, "empty outcome %q", o)
	})

	t.Run("hiding, all unhealthy, order, rotation", func(t *testing.T) {
		h, sub, _, token := family(t)
		h.UpdateSub(sub, func(s *subs.Settings) { s.HideOn, s.HideStates, s.GraceMinutes = true, []string{"blocked", "down"}, 30 })
		h.Catalog.SetHealth(2, "blocked", h.Now.Add(-10*time.Minute))
		mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
		h.Advance(21 * time.Minute)
		mustServe(t, h, token, "🇳🇱 Netherlands 1")
		substest.MustCheck(t, len(h.Events("subscription.all_unhealthy")) == 0, "unexpected all_unhealthy")
		h.Catalog.SetHealth(1, "down", h.Now.Add(-2*time.Hour))
		mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
		ev := h.Events("subscription.all_unhealthy")
		substest.MustCheck(t, len(ev) == 1 && ev[0].Payload["servers"] == "nl-1, de-1" && ev[0].Payload["count"] == float64(2) && ev[0].Actor == "system" && ev[0].Subject.String() == "subscription:1", "all_unhealthy: %+v", ev)
		h.Advance(30 * time.Minute)
		mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
		substest.Check(t, len(h.Events("subscription.all_unhealthy")) == 1, "repeated within 1h")
		h.Advance(31 * time.Minute)
		mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
		substest.Check(t, len(h.Events("subscription.all_unhealthy")) == 2, "did not re-fire after 1h")
		h.Catalog.SetHealth(1, "healthy", h.Now)
		h.Catalog.SetHealth(2, "healthy", h.Now)
		sitetest.Must(t, h.Mod.Subs.Move(bg, sub, access.All, 2, false, "admin"))
		old := mustServe(t, h, token, "🇩🇪 Germany 1", "🇳🇱 Netherlands 1")
		const fresh = "0b7d2e61-5f4c-4a8e-9d3b-2c1e0f9a8b7c"
		h.Catalog.SetCredential(1, fresh)
		now := mustServe(t, h, token, "🇩🇪 Germany 1", "🇳🇱 Netherlands 1")
		substest.Check(t, strings.HasPrefix(now[1], "vless://"+fresh+"@") && !strings.Contains(now[1], substest.Credential(1)) && now[0] == old[0], "rotation: %v", now)
	})

	t.Run("rate limit, HEAD, X-Real-IP, UA trim, last fetch", func(t *testing.T) {
		h, _, id, token := family(t)
		get, head := h.Fetch("GET", "/s/"+token, "", ""), h.Fetch("HEAD", "/s/"+token, "", "")
		substest.MustCheck(t, head.Code == 200 && head.Body.Len() == 0 && fetches(h) == 1, "HEAD: %d len=%d", head.Code, head.Body.Len())
		for k, v := range get.Header() {
			substest.Check(t, k == "Content-Length" || k == "Date" || k == "X-Request-Id" || strings.Join(head.Header()[k], "|") == strings.Join(v, "|"), "HEAD %s mismatch", k)
		}
		hd := http.Header{"X-Real-Ip": {"203.0.113.9"}}
		sitetest.ExpectCode(t, h.Site.Do(sitetest.Req{Path: "/s/" + token, Addr: substest.Tunnel, Header: hd}), 200)
		sitetest.ExpectCode(t, h.Site.Do(sitetest.Req{Path: "/s/" + token, Addr: "198.51.100.7:6000", Header: hd}), 200)
		var ips []struct{ IP, Network string }
		sitetest.Must(t, h.App.DB.R.SelectContext(bg, &ips, `SELECT ip, network FROM subs_fetches WHERE id > 1 ORDER BY id`))
		substest.Check(t, len(ips) == 2 && ips[0].IP == "203.0.113.9" && ips[0].Network == "203.0.113.0/24" && ips[1].IP == "198.51.100.7" && ips[1].Network == "198.51.100.0/24", "IPs: %+v", ips)
		longUA := "Happ/1.0 " + strings.Repeat("ж", 1020)
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token, "", longUA), 200)
		var row struct {
			UA  string `db:"user_agent"`
			App string `db:"app"`
		}
		sitetest.Must(t, h.App.DB.R.GetContext(bg, &row, `SELECT user_agent, app FROM subs_fetches ORDER BY id DESC LIMIT 1`))
		substest.Check(t, utf8.RuneCountInString(row.UA) == 256 && strings.HasPrefix(longUA, row.UA) && row.App == "Happ", "trimmed UA: len=%d app=%q", utf8.RuneCountInString(row.UA), row.App)
		h.Advance(time.Minute)
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token, "[2001:db8:4f2:1::7]:5000", "v2RayTun/2.1 (iOS)"), 200)
		l, _ := h.Mod.Links.Get(bg, id, access.All)
		substest.Check(t, l.LastFetchAt.Equal(h.Now) && l.LastFetchApp == "v2RayTun" && l.LastFetchNetwork == "2001:db8:4f2::/48", "last fetch: %+v", l)
		for range 60 {
			sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token, "198.51.100.99:5000", ""), 200)
		}
		h.Advance(20 * time.Second)
		rec := h.Fetch("GET", "/s/"+token, "198.51.100.99:5000", "")
		substest.MustCheck(t, rec.Code == 429 && rec.Header().Get("Retry-After") == "40", "61st: %d %q", rec.Code, rec.Header().Get("Retry-After"))
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token, "203.0.113.50:5000", ""), 200)
		h.Advance(41 * time.Second)
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+token, "198.51.100.99:5000", ""), 200)
	})
}

func TestBrowserPageNegotiationAndStubs(t *testing.T) {
	h, sub, id, token := family(t)
	h.UpdateSub(sub, func(s *subs.Settings) { s.Title = "Семья мама" })
	u := h.Mod.Links.URL(token)

	body := isPage(t, browse(h, "GET", "/s/"+token, iPhone, htmlAccept))
	sitetest.MustContain(t, body, `<html lang="en">`, "<h1>Семья мама</h1>", "Recommended", "Copy link", `class="qr"`,
		`href="shadowrocket://add/sub://`, `href="hiddify://import/`+u+`"`, `data-lp-copy="`+u+`"`, "Questions? Write to @example_admin.", "/js/linkpage.js")
	sitetest.MustNotContain(t, body, "htmx.min.js", "proxier.js", "vless://")
	sitetest.AssertNoInline(t, "linkpage", body)
	f, app, o := lastFetch(t, h)
	substest.Check(t, f == "page" && app == "Browser" && o == output.OK, "recorded %s %s %s", f, app, o)
	for ua, want := range map[string]string{iPhone: "ios", android: "android", windows: "windows", "Mozilla/5.0": "ios"} {
		sitetest.MustContain(t, isPage(t, browse(h, "GET", "/s/"+token, ua, htmlAccept)), `data-open="`+want+`"`, `class="lp-tab lp-on" data-lp-tab="`+want+`"`)
	}
	before := fetches(h)
	substest.Check(t, isPage(t, browse(h, "HEAD", "/s/"+token, iPhone, htmlAccept)) == "" && fetches(h) == before, "HEAD recorded or non-empty")
	h.EditLink(id, func(e *links.Edit) { e.Lang = "ru" })
	sitetest.MustContain(t, isPage(t, browse(h, "GET", "/s/"+token, android, htmlAccept)), `<html lang="ru">`, "Добавить в Happ", "Есть вопросы? Пишите @example_admin.")

	readAloud := android + " (compatible; Google-Read-Aloud; +https://support.google.com/webmasters/answer/1061943)"
	for _, c := range []struct {
		path, ua, accept string
		wantPage         bool
		wantApp          string
	}{
		{"/s/" + token, "Happ/1.0", htmlAccept, false, ""}, {"/s/" + token, "v2rayNG/1.8.5", htmlAccept, false, ""},
		{"/s/" + token, iPhone, "*/*", false, ""}, {"/s/" + token, iPhone, "", false, ""},
		{"/s/" + token + "?format=uri-plain", iPhone, htmlAccept, false, ""}, {"/s/" + token + "?format=uri-plain", readAloud, "*/*", false, ""},
		{"/s/" + token, readAloud, "*/*", true, "Link preview"}, {"/s/" + token, readAloud, "", true, "Link preview"},
		{"/s/" + token, "TelegramBot (like TwitterBot)", "*/*", true, "Link preview"}, {"/s/" + token, "TelegramBot (like TwitterBot)", "", true, "Link preview"},
	} {
		rec := browse(h, "GET", c.path, c.ua, c.accept)
		if c.wantPage {
			sitetest.MustNotContain(t, isPage(t, rec), "vless://")
			f, app, _ := lastFetch(t, h)
			substest.Check(t, f == "page" && app == c.wantApp, "%s: %s %s", c.ua, f, app)
		} else {
			substest.Check(t, rec.Code == 200 && rec.Header().Get("Content-Type") == "text/plain; charset=utf-8" && strings.HasPrefix(rec.Body.String(), "vless://") && rec.Header()["profile-title"] != nil, "%s %s: expected URI list", c.ua, c.accept)
		}
	}
	bad := "/s/" + strings.Repeat("A", 43)
	w404, g404 := h.Fetch("GET", bad, "", ""), browse(h, "GET", bad, iPhone, htmlAccept)
	substest.Check(t, g404.Code == 404 && g404.Body.String() == w404.Body.String() && g404.Header().Get("Content-Type") == w404.Header().Get("Content-Type"), "browser 404 mismatch")

	for _, c := range []struct {
		name, want, outcome string
		set                 func(*substest.Harness, int64)
	}{
		{"disabled", "⛔ Link disabled", output.StubDisabled, func(h *substest.Harness, id int64) {
			sitetest.Must(t, h.Mod.Links.Disable(bg, id, access.All, "admin"))
		}},
		{"expired RU", "⏳ Истекла 1 дек 2026", output.StubExpired, func(h *substest.Harness, id int64) {
			h.EditLink(id, func(e *links.Edit) { e.Lang = "ru" })
			expire(t, h, id, "2026-12-01", "")
			h.Now = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
		}},
		{"deleted", "⛔ Link removed", output.StubDeleted, func(h *substest.Harness, id int64) { sitetest.Must(t, h.Mod.Links.Delete(bg, id, access.All, "admin")) }},
	} {
		t.Run(c.name, func(t *testing.T) {
			h2, _, id2, tok2 := family(t)
			c.set(h2, id2)
			b := isPage(t, browse(h2, "GET", "/s/"+tok2, iPhone, htmlAccept))
			sitetest.MustContain(t, b, "<h1>"+c.want+"</h1>", "@example_admin")
			sitetest.MustNotContain(t, b, tok2, "://add", "://import", "install-", "data-lp-copy", `class="qr"`, "lp-tab")
			f, _, o := lastFetch(t, h2)
			substest.Check(t, f == "page" && o == c.outcome, "recorded %s %s", f, o)
		})
	}
	_, emptyTok := h.Link(h.Subscription("Empty"), "EmptyPage")
	sitetest.MustContain(t, isPage(t, browse(h, "GET", "/s/"+emptyTok, iPhone, htmlAccept)), "No servers here yet", `href="shadowrocket://add/sub://`, `data-lp-copy="`)
	f, _, o = lastFetch(t, h)
	substest.Check(t, f == "page" && o == output.StubEmpty, "empty page: %s %s", f, o)
}
