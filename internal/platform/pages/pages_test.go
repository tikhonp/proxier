package pages_test

import (
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestSignInFlow(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	login := func(pw, next string) (int, string, string, int) {
		rec := s.Do(sitetest.Req{Method: "POST", Path: "/login",
			Form: url.Values{"username": {sitetest.Username}, "password": {pw}, "next": {next}}})
		return rec.Code, rec.Header().Get("Location"), rec.Body.String(), len(rec.Result().Cookies())
	}
	if code, _, body, ck := login("nope nope nope", ""); code != 401 || !strings.Contains(body, "Wrong username or password.") || ck != 0 {
		t.Fatalf("wrong password: %d cookies=%d", code, ck)
	}
	if code, loc, _, _ := login(sitetest.Password, "/settings/security"); code != 303 || loc != "/settings/security" {
		t.Fatalf("sign in: %d %q", code, loc)
	}
	if _, loc, _, _ := login(sitetest.Password, "https://evil.example/"); loc != "/" {
		t.Errorf("open redirect: %q", loc)
	}
	sitetest.MustContain(t, s.SignIn("").MustGet("/"),
		"Dashboard", `class="hdr"`, `class="side pc-side"`, `id="keyline"`, "hx-headers",
		`<span class="bold nowrap">⌃N ⌃P</span><span class="subtle">Move, in search and actions too</span>`)
}

func TestSignInPageAnswersHead(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	rec := s.Do(sitetest.Req{Method: "HEAD", Path: "/login"})
	sitetest.ExpectCode(t, rec, 200)
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("HEAD /login redirected to %q", loc)
	}
	rec = s.Do(sitetest.Req{Method: "HEAD", Path: "/servers"})
	sitetest.ExpectCode(t, rec, 303)
	if loc := rec.Header().Get("Location"); loc != "/login?next=%2Fservers" {
		t.Fatalf("HEAD /servers: %q", loc)
	}
}

func TestSignInLockoutPage(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	for range 5 {
		s.Do(sitetest.Req{Method: "POST", Path: "/login", Form: url.Values{"username": {"admin"}, "password": {"wrong wrong wrong"}}})
	}
	rec := s.Do(sitetest.Req{Method: "POST", Path: "/login", Form: url.Values{"username": {"admin"}, "password": {sitetest.Password}}})
	sitetest.ExpectCode(t, rec, 429)
	sitetest.MustContain(t, rec.Body.String(), "Too many attempts. Try again in 15 min.")
}

func TestSignInIgnoresRealIPFromUntrustedPeer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		trusted []netip.Prefix
		want    string
	}{
		{"untrusted", nil, "203.0.113.9"},
		{"trusted", []netip.Prefix{netip.MustParsePrefix("203.0.113.0/24")}, "10.9.9.9"},
	} {
		s := sitetest.New(t, sitetest.Options{TrustedProxies: tc.trusted})
		rec := s.Do(sitetest.Req{Method: "POST", Path: "/login", Addr: "203.0.113.9:555",
			Header: http.Header{"X-Real-IP": {"10.9.9.9"}},
			Form:   url.Values{"username": {"admin"}, "password": {sitetest.Password}}})
		sitetest.ExpectCode(t, rec, 303)
		var ip string
		sitetest.Must(t, s.App.DB.R.GetContext(t.Context(), &ip, `SELECT created_ip FROM sessions`))
		if ip != tc.want {
			t.Errorf("%s: session IP %q, want %q", tc.name, ip, tc.want)
		}
	}
}

func TestSignInPageLanguage(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	get := func(al string) string {
		return s.Do(sitetest.Req{Path: "/login", Header: http.Header{"Accept-Language": {al}}}).Body.String()
	}
	sitetest.MustContain(t, get("ru-RU,ru;q=0.9"), "Вход")
	sitetest.MustContain(t, get("en-US"), "Sign in")
	// Unmatched browser uses default language, not a member's own.
	sitetest.Must(t, s.App.Auth.SetLanguage(t.Context(), 1, "ru"))
	sitetest.MustContain(t, get("de"), "Sign in")
	sitetest.Must(t, s.App.Settings.Set(t.Context(), events.ActorCLI, "general", map[string]string{"general.language": "ru"}))
	sitetest.MustContain(t, get("de"), "Вход")
	sitetest.MustContain(t, get("en-US"), "Sign in")
	// Signed in: member's language applies.
	sitetest.MustContain(t, s.SignIn("").MustGet("/", http.Header{"Accept-Language": {"en"}}), "Настройки")
}

func TestLanguageChangesInSettings(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	sitetest.MustContain(t, l.MustGet("/settings/general"),
		`action="/settings/general/language"`, `<option value="en" selected>English</option>`, `<option value="ru">Русский</option>`)
	l.MustRedirect("/settings/general/language", url.Values{"lang": {"ru"}, "next": {"/settings/security"}}, "/settings/general?language=saved")
	sitetest.MustContain(t, l.MustGet("/settings/general?language=saved"),
		"Ваш язык", `<option value="ru" selected>Русский</option>`, "Сохранено.")
	if a, _ := s.App.Auth.Member(t.Context(), 1); a.Language != "ru" {
		t.Errorf("admin language = %q", a.Language)
	}
	l.MustPost("/settings/general/language", url.Values{"lang": {"fr"}}, 400)
}

func TestNoLanguageSwitchOutsideSettings(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	for _, path := range []string{"/", "/settings/general", "/settings/security", "/jobs", "/activity"} {
		page := l.MustGet(path)
		sitetest.MustNotContain(t, page, `data-action="me.language`, "/me/language", ">Русский</button>")
		sitetest.MustContain(t, page, `data-action="auth.sign_out"`)
	}
	if rec := l.Post("/me/language", url.Values{"lang": {"ru"}}); rec.Code == 303 {
		t.Errorf("the old switch still answers: %d", rec.Code)
	}
	if a, _ := s.App.Auth.Member(t.Context(), 1); a.Language != "en" {
		t.Error("the language changed outside Settings")
	}
}

func TestHeaderShowsNameAndSignOut(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	for _, path := range []string{"/", "/settings/general", "/jobs"} {
		page := l.MustGet(path)
		hdr := sitetest.Between(page, `<header class="hdr">`, "</header>")
		sitetest.MustContain(t, hdr,
			`<div class="hdr-cell hdr-admin"><span class="admin-name" title="admin">admin</span></div>`,
			`<form method="post" action="/logout" class="hdr-out">`,
			`name="_csrf" value="`+l.CSRF+`"`,
			`<button type="submit" class="hdr-out-btn pc-seg" data-action="auth.sign_out" data-key="" title="Sign out"><svg`,
			`</svg><span class="sr">Sign out</span></button>`,
			`<a href="/settings" class="pc-btn hidden" data-action="nav.settings" data-key="">Settings</a>`)
		sitetest.MustNotContain(t, hdr, "data-menu-toggle", "admin-pop", "aria-haspopup", "▾", "data-dialog-open")
		sitetest.MustContain(t, page, `href="/settings" data-goto=","`)
	}
	sitetest.ExpectCode(t, s.Do(sitetest.Req{Method: http.MethodPost, Path: "/logout", Cookies: []*http.Cookie{l.Cookie}}), 403)
	l.MustGet("/")
	l.MustRedirect("/logout", nil, "/login")
	rec := l.Get("/")
	sitetest.ExpectCode(t, rec, 303)
	if !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
		t.Errorf("session outlived Sign out: %q", rec.Header().Get("Location"))
	}
}

func TestPagesHaveNoInlineScriptOrStyle(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	s.SignIn("198.51.100.4:1")
	pages := map[string]string{
		"/": l.MustGet("/"), "/settings/general": l.MustGet("/settings/general"),
		"/settings/security": l.MustGet("/settings/security"), "/404": l.Get("/nope").Body.String(),
		"/search": l.MustGet("/search?q="),
		"/login":  s.Do(sitetest.Req{Path: "/login?ended=idle&next=/settings"}).Body.String(),
	}
	for name, body := range pages {
		if len(body) < 50 {
			t.Errorf("%s: empty page", name)
		}
		sitetest.AssertNoInline(t, name, body)
	}
}

func TestSearchFindsPages(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	body := l.MustGet("/search?q=sec")
	sitetest.MustContain(t, body, `href="/settings/security"`, "Security")
	sitetest.MustNotContain(t, body, "General")
	sitetest.MustContain(t, l.MustGet("/search?q="), `href="/"`, `href="/settings/general"`)
	_ = s.App.Auth.SetLanguage(t.Context(), 1, "ru")
	sitetest.MustContain(t, l.MustGet("/search?q="+url.QueryEscape("безоп")), "Безопасность")
}
