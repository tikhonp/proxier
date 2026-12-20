package pages_test

import (
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

var (
	has   = sitetest.MustContain
	lacks = sitetest.MustNotContain
	code  = sitetest.ExpectCode
	must  = sitetest.Must
)

type ss = []string

func i64s(id int64) string { return strconv.FormatInt(id, 10) }
func vals(kv ...string) url.Values {
	v := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		v.Set(kv[i], kv[i+1])
	}
	return v
}
func eq[T comparable](t *testing.T, got, want T, msg string) {
	t.Helper()
	if got != want {
		t.Fatalf("%s: got %v, want %v", msg, got, want)
	}
}
func wantTrue(t *testing.T, ok bool, msg string) {
	t.Helper()
	if !ok {
		t.Fatal(msg)
	}
}
func hl(t *testing.T, body string, wants, bads []string) {
	t.Helper()
	if len(wants) > 0 {
		has(t, body, wants...)
	}
	if len(bads) > 0 {
		lacks(t, body, bads...)
	}
}
func expect(t *testing.T, rec *httptest.ResponseRecorder, wantCode int, wants ...string) string {
	t.Helper()
	code(t, rec, wantCode)
	b := rec.Body.String()
	if len(wants) > 0 {
		has(t, b, wants...)
	}
	return b
}
func expectRedir(t *testing.T, rec *httptest.ResponseRecorder, loc string, cookies int) {
	t.Helper()
	code(t, rec, 303)
	eq(t, rec.Header().Get("Location"), loc, "redirect")
	if cookies >= 0 {
		eq(t, len(rec.Result().Cookies()), cookies, "cookies")
	}
}
func doPost(s *sitetest.Site, path string, form url.Values) *httptest.ResponseRecorder {
	return s.Do(sitetest.Req{Method: "POST", Path: path, Form: form})
}
func doGet(s *sitetest.Site, path string) *httptest.ResponseRecorder {
	return s.Do(sitetest.Req{Path: path})
}
func setting(t *testing.T, s *sitetest.Site, key string) string {
	t.Helper()
	v, err := s.App.Settings.Get(t.Context(), key)
	must(t, err)
	return v
}
func enqDemo(t *testing.T, s *sitetest.Site, by string, subj events.Subject) int64 {
	t.Helper()
	e, err := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{Type: "platform.demo", CreatedBy: by, Delay: time.Hour, Subject: subj})
	must(t, err)
	return e.ID
}
func assertNeedsCSRF(t *testing.T, l *sitetest.Login, form url.Values, paths ...string) {
	t.Helper()
	for _, p := range paths {
		code(t, l.Site.Do(sitetest.Req{Method: http.MethodPost, Path: p, Cookies: []*http.Cookie{l.Cookie}, Form: form}), 403)
	}
}

func TestSignInFlowHeadLockoutAndRealIP(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	login := func(s *sitetest.Site, pw, next string) *httptest.ResponseRecorder {
		return doPost(s, "/login", vals("username", sitetest.Username, "password", pw, "next", next))
	}
	rec := login(s, "nope nope nope", "")
	expect(t, rec, 401, "Wrong username or password.")
	eq(t, len(rec.Result().Cookies()), 0, "wrong pw cookies")
	expectRedir(t, login(s, sitetest.Password, "/settings/security"), "/settings/security", 1)
	expectRedir(t, login(s, sitetest.Password, "https://evil.example/"), "/", -1)
	has(t, s.SignIn("").MustGet("/"), "Dashboard", `class="hdr"`, `class="side pc-side"`, `id="keyline"`, "hx-headers",
		`<span class="bold nowrap">⌃N ⌃P</span><span class="subtle">Move, in search and actions too</span>`)

	for _, tc := range []struct {
		path, loc string
		want      int
	}{{"/login", "", 200}, {"/servers", "/login?next=%2Fservers", 303}} {
		rec := s.Do(sitetest.Req{Method: "HEAD", Path: tc.path})
		code(t, rec, tc.want)
		eq(t, rec.Header().Get("Location"), tc.loc, "HEAD "+tc.path)
	}

	s2 := sitetest.New(t, sitetest.Options{})
	for range 5 {
		login(s2, "wrong wrong wrong", "")
	}
	expect(t, login(s2, sitetest.Password, ""), 429, "Too many attempts. Try again in 15 min.")

	for _, tc := range []struct {
		trusted []netip.Prefix
		want    string
	}{{nil, "203.0.113.9"}, {[]netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}, "10.9.9.9"}} {
		s3 := sitetest.New(t, sitetest.Options{TrustedProxies: tc.trusted})
		code(t, s3.Do(sitetest.Req{Method: "POST", Path: "/login", Addr: "203.0.113.9:555",
			Header: http.Header{"X-Real-IP": {"10.9.9.9"}}, Form: vals("username", "admin", "password", sitetest.Password)}), 303)
		var ip string
		must(t, s3.App.DB.R.GetContext(t.Context(), &ip, `SELECT created_ip FROM sessions`))
		eq(t, ip, tc.want, "session IP")
	}
}

func TestLanguageHeaderCSPAndSearch(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	getLogin := func(al string) string {
		return s.Do(sitetest.Req{Path: "/login", Header: http.Header{"Accept-Language": {al}}}).Body.String()
	}
	has(t, getLogin("ru-RU,ru;q=0.9"), "Вход")
	has(t, getLogin("en-US"), "Sign in")
	must(t, s.App.Auth.SetLanguage(t.Context(), 1, "ru"))
	has(t, getLogin("de"), "Sign in")
	must(t, s.App.Settings.Set(t.Context(), events.ActorCLI, "general", map[string]string{"general.language": "ru"}))
	has(t, getLogin("de"), "Вход")
	has(t, getLogin("en-US"), "Sign in")
	has(t, s.SignIn("").MustGet("/", http.Header{"Accept-Language": {"en"}}), "Настройки")

	s = sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	s.SignIn("198.51.100.4:1")
	for _, p := range []string{"/", "/settings/general", "/settings/security", "/jobs", "/activity"} {
		page := l.MustGet(p)
		hl(t, page, ss{`data-action="auth.sign_out"`}, ss{`data-action="me.language`, "/me/language", ">Русский</button>"})
		if p == "/" || p == "/settings/general" || p == "/jobs" {
			hl(t, sitetest.Between(page, `<header class="hdr">`, "</header>"),
				ss{`<div class="hdr-cell hdr-admin"><span class="admin-name" title="admin">admin</span></div>`,
					`<form method="post" action="/logout" class="hdr-out">`, `name="_csrf" value="` + l.CSRF + `"`,
					`<button type="submit" class="hdr-out-btn pc-seg" data-action="auth.sign_out" data-key="" title="Sign out"><svg`,
					`</svg><span class="sr">Sign out</span></button>`, `<a href="/settings" class="pc-btn hidden" data-action="nav.settings" data-key="">Settings</a>`},
				ss{"data-menu-toggle", "admin-pop", "aria-haspopup", "▾", "data-dialog-open"})
			has(t, page, `href="/settings" data-goto=","`)
		}
	}
	for name, body := range map[string]string{
		"/": l.MustGet("/"), "/settings/general": l.MustGet("/settings/general"), "/settings/security": l.MustGet("/settings/security"),
		"/404": l.Get("/nope").Body.String(), "/search": l.MustGet("/search?q="), "/login": doGet(s, "/login?ended=idle&next=/settings").Body.String(),
	} {
		wantTrue(t, len(body) >= 50, name+": empty page")
		sitetest.AssertNoInline(t, name, body)
	}
	wantTrue(t, l.Post("/me/language", vals("lang", "ru")).Code != 303, "old /me/language redirected")
	has(t, l.MustGet("/settings/general"), `action="/settings/general/language"`, `<option value="en" selected>English</option>`, `<option value="ru">Русский</option>`)
	l.MustRedirect("/settings/general/language", vals("lang", "ru", "next", "/settings/security"), "/settings/general?language=saved")
	has(t, l.MustGet("/settings/general?language=saved"), "Ваш язык", `<option value="ru" selected>Русский</option>`, "Сохранено.")
	a, _ := s.App.Auth.Member(t.Context(), 1)
	eq(t, string(a.Language), "ru", "admin language")
	l.MustPost("/settings/general/language", vals("lang", "fr"), 400)

	has(t, l.MustGet("/search?q="+url.QueryEscape("безоп")), "Безопасность")
	_ = s.App.Auth.SetLanguage(t.Context(), 1, "en")
	hl(t, l.MustGet("/search?q=sec"), ss{`href="/settings/security"`, "Security"}, ss{"General"})
	has(t, l.MustGet("/search?q="), `href="/"`, `href="/settings/general"`)

	assertNeedsCSRF(t, l, nil, "/logout")
	l.MustRedirect("/logout", nil, "/login")
	rec := l.Get("/")
	code(t, rec, 303)
	wantTrue(t, strings.HasPrefix(rec.Header().Get("Location"), "/login"), "session outlived Sign out")
}

func TestDashboardNotificationHealthAndAreas(t *testing.T) {
	s, l, _ := telegramSite(t)
	hl(t, l.MustGet("/"), ss{"Notifications are not configured", "/settings/integrations/telegram"}, ss{"Failed notifications", "Telegram failing"})
	saveToken(t, l)
	hl(t, l.MustGet("/"), ss{"Your notifications have nowhere to go"}, ss{"not configured"})
	setChat(t, l, "5", "")
	lacks(t, l.MustGet("/"), "nowhere to go")

	anna := s.Join("anna", access.PresetOperator.Grant(), "198.51.100.2:1")
	s.Exec(`INSERT INTO notifications (event_id, channel, member_id, lang, message, state, attempts, last_error, created_at)
		VALUES (7, 'telegram', 1, 'en', '{"emoji":"🔴","title":"nl-2 is down","body":"","url":"","button":""}', 'failed', 4, 'telegram: 502 Bad Gateway', ?)`, db.Now())
	has(t, l.MustGet("/"), "Failed notifications", "nl-2 is down", "telegram: 502 Bad Gateway", "/notifications/1/retry", "Telegram failing", `id="failed-notifications"`)
	lacks(t, anna.MustGet("/"), "Failed notifications", "Telegram failing")
	anna.MustRedirect("/notifications/1/retry", nil, "/")
	eq(t, s.Count(`SELECT count(*) FROM notifications WHERE id = 1 AND state = 'failed'`), 1, "anna retried other's notification")
	s.Exec(`UPDATE notifications SET created_at = ?`, db.At(time.Now().Add(-8*24*time.Hour)))
	lacks(t, l.MustGet("/"), "Failed notifications")

	page := sitetest.New(t, sitetest.Options{Modules: []module.Module{areaModule{}}}).SignIn("").MustGet("/")
	i1, i2 := strings.Index(page, "First area"), strings.Index(page, "Second area")
	wantTrue(t, i1 >= 0 && i2 > i1, "areas order")
	hl(t, page, ss{"first body", "second body"}, ss{"Nothing needs attention."})
	sitetest.New(t, sitetest.Options{Modules: []module.Module{areaModule{fail: true}}}).SignIn("").MustGet("/")
}

type areaModule struct{ fail bool }

func (areaModule) Name() string      { return "areas" }
func (areaModule) Migrations() fs.FS { return nil }
func (m areaModule) Dashboard(context.Context, access.Who) ([]ui.DashboardArea, error) {
	if m.fail {
		return nil, errors.New("the query failed")
	}
	return []ui.DashboardArea{
		{Area: access.Servers, Order: 20, Title: "Second area", Body: templ.Raw("<p>second body</p>")},
		{Area: access.Routing, Order: 10, Title: "First area", Body: templ.Raw("<p>first body</p>")},
	}, nil
}
