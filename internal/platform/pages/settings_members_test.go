package pages_test

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/auth/authtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/obs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	totpSecretRe = regexp.MustCompile(`class="totp-secret">([A-Z2-7]+)<`)
	setupLinkRe  = regexp.MustCompile(`data-copy="(http://proxier\.test/setup/[A-Za-z0-9_-]+)"`)
)

func totpCode(secret string, t time.Time) string {
	raw, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	m := hmac.New(sha1.New, raw)
	_ = binary.Write(m, binary.BigEndian, uint64(t.Unix()/30))
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:off+4])&0x7fffffff)%1_000_000)
}
func hiddenField(t *testing.T, page, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(page)
	wantTrue(t, m != nil, "no "+name+" field")
	return m[1]
}
func levels(g access.Grant, extra ...string) url.Values {
	v := vals(extra...)
	for _, a := range access.Areas() {
		v.Set("level."+string(a), string(g.Level(a)))
	}
	return v
}
func addThroughTheUI(t *testing.T, l *sitetest.Login, username string, g access.Grant) (string, string) {
	t.Helper()
	page, _, _ := strings.Cut(l.MustRedirect("/settings/members", levels(g, "username", username, "password", sitetest.Password), ""), "?")
	m := setupLinkRe.FindStringSubmatch(l.MustGet(page + "?added=1"))
	wantTrue(t, m != nil, page+" shows no setup link")
	return page, strings.TrimPrefix(m[1], "http://proxier.test")
}

func TestSettingsSessionsPasswordAndVersion(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	s.Now = time.Now().UTC().Add(-5 * time.Minute)
	laptop, phone := s.SignIn(""), s.SignIn("198.51.100.4:1")
	s.Advance(5 * time.Minute)

	assertNeedsCSRF(t, laptop, vals("general.instance_name", "Changed"), "/settings/general")
	eq(t, setting(t, s, "general.instance_name"), "Proxier", "after csrf fail")
	has(t, laptop.MustPost("/settings/general", vals("general.time_zone", "Mars/Olympus", "general.instance_name", "Other"), 422), "unknown time zone", "Mars/Olympus")
	eq(t, setting(t, s, "general.instance_name"), "Proxier", "after invalid save")
	laptop.MustRedirect("/settings/general", vals("general.instance_name", "Changed"), "")
	eq(t, setting(t, s, "general.instance_name"), "Changed", "saved instance name")
	has(t, laptop.MustPost("/settings/security/lockout", vals("security.lockout_failures", "2"), 422), `value="2"`)
	laptop.MustRedirect("/settings/security/lockout", vals("security.lockout_failures", "3", "security.lockout_window", "10m"), "")
	n, _ := s.App.Settings.GetInt(t.Context(), "security.lockout_failures")
	eq(t, n, 3, "lockout failures")

	was := obs.AppVersion
	obs.AppVersion = "main-abc1234"
	t.Cleanup(func() { obs.AppVersion = was })
	for _, p := range []string{"/", "/jobs"} {
		has(t, laptop.MustGet(p), `<div class="side-ver" title="Version main-abc1234">main-abc1234</div></nav>`)
	}
	has(t, laptop.MustGet("/settings/general"), `<dt>Version</dt><dd><span class="v">main-abc1234</span>`)

	sec := laptop.MustGet("/settings/security")
	has(t, sec, "Chrome on macOS", "this one", "2 open", "2 sessions, including this one, will end.")
	wantTrue(t, strings.Contains(sec, "ago") || strings.Contains(sec, "just now"), "relative times missing")
	laptop.MustRedirect("/settings/security/sessions/"+i64s(phone.ID)+"/sign-out", nil, "/settings/security")
	code(t, phone.Get("/"), 303)
	has(t, laptop.MustGet("/settings/security"), "signed out")

	for _, f := range []url.Values{
		vals("old", sitetest.Password, "new", "a brand new password", "again", "a different one!!"),
		vals("old", "wrong wrong wrong", "new", "a brand new password", "again", "a brand new password"),
		vals("old", sitetest.Password, "new", "short", "again", "short"),
	} {
		laptop.MustPost("/settings/security/password", f, 422)
	}
	phone = s.SignIn("198.51.100.4:1")
	laptop.MustRedirect("/settings/security/password", vals("old", sitetest.Password, "new", "a brand new password", "again", "a brand new password"), "")
	code(t, phone.Get("/"), 303)
	laptop.MustGet("/")
	laptop.MustRedirect("/settings/security/sessions/"+i64s(laptop.ID)+"/sign-out", nil, "/login")

	s2 := sitetest.New(t, sitetest.Options{})
	a, b := s2.SignIn(""), s2.SignIn("198.51.100.4:1")
	a.MustRedirect("/settings/security/sessions/sign-out-everywhere", nil, "/login")
	code(t, a.Get("/"), 303)
	code(t, b.Get("/"), 303)
}

func TestTOTPAndPasskeyFlows(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	has(t, l.MustGet("/settings/security"), "Authenticator app", "Passkeys", `action="/settings/security/totp/setup"`, "Set up…")
	hl(t, l.MustPost("/settings/security/totp/setup", vals("password", "wrong wrong wrong"), 422), ss{"The current password is wrong."}, ss{`class="qr"`})

	page := l.MustPost("/settings/security/totp/setup", vals("password", sitetest.Password), 200)
	has(t, page, `class="qr"`, `autocomplete="one-time-code"`)
	token, secret := hiddenField(t, page, "token"), totpSecretRe.FindStringSubmatch(page)[1]
	wrong := l.MustPost("/settings/security/totp/enable", vals("token", token, "code", "000000"), 422)
	has(t, wrong, "Wrong code.")
	eq(t, hiddenField(t, wrong, "token"), token, "token changed on retry")
	sitetest.AssertNoInline(t, "setup", wrong)
	l.MustRedirect("/settings/security/totp/enable", vals("token", token, "code", totpCode(secret, s.Now)), "/settings/security?totp=on")
	has(t, l.MustGet("/settings/security?totp=on"), "The authenticator app is on.", `action="/settings/security/totp/disable"`)
	s.Advance(30 * time.Second)

	signIn := func() *httptest.ResponseRecorder {
		return doPost(s, "/login", vals("username", sitetest.Username, "password", sitetest.Password, "next", "/settings"))
	}
	rec := signIn()
	body := expect(t, rec, 200, `action="/login/code"`, "proxier manage reset-2fa")
	eq(t, len(rec.Result().Cookies()), 0, "cookie before code")
	sitetest.AssertNoInline(t, "code step", body)

	pending := hiddenField(t, body, "pending")
	postCode := func(c string) *httptest.ResponseRecorder {
		return doPost(s, "/login/code", vals("pending", pending, "code", c, "next", "/settings"))
	}
	rec = postCode("000000")
	expect(t, rec, 401, "Wrong code.")
	eq(t, len(rec.Result().Cookies()), 0, "cookie on wrong code")
	expectRedir(t, postCode(totpCode(secret, s.Now)), "/settings", 1)
	pending = hiddenField(t, signIn().Body.String(), "pending")
	s.Advance(auth.PendingTTL)
	expect(t, postCode(totpCode(secret, s.Now)), 401, "The sign-in ran out.", `name="password"`)
	l.MustPost("/settings/security/totp/disable", vals("password", "wrong wrong wrong"), 422)
	l.MustRedirect("/settings/security/totp/disable", vals("password", sitetest.Password), "/settings/security?totp=off")

	lacks(t, doGet(s, "/login").Body.String(), "passkey.js", "data-passkey-signin", "webauthn")
	ceremony := func(r *httptest.ResponseRecorder, act func([]byte) []byte, next string) []byte {
		code(t, r, 200)
		var o struct {
			Token   string          `json:"token"`
			Options json.RawMessage `json:"options"`
		}
		must(t, json.Unmarshal(r.Body.Bytes(), &o))
		m := map[string]any{"token": o.Token, "credential": json.RawMessage(act(o.Options))}
		if next != "" {
			m["next"] = next
		}
		b, _ := json.Marshal(m)
		return b
	}
	addPK := func(a *authtest.Authenticator, name string) *httptest.ResponseRecorder {
		r := l.Post("/settings/security/passkeys/options", vals("name", name, "password", sitetest.Password))
		return s.Do(sitetest.Req{Method: "POST", Path: "/settings/security/passkeys", Body: ceremony(r, a.Create, ""),
			ContentType: "application/json", Header: http.Header{"X-CSRF-Token": {l.CSRF}}, Cookies: []*http.Cookie{l.Cookie}})
	}
	loginPK := func(a *authtest.Authenticator, next string) *httptest.ResponseRecorder {
		return s.Do(sitetest.Req{Method: "POST", Path: "/login/passkey", Body: ceremony(doPost(s, "/login/passkey/options", nil), a.Get, next), ContentType: "application/json"})
	}
	a := authtest.New(t, "http://proxier.test")
	expect(t, addPK(a, "MacBook"), 200, `"redirect":"/settings/security?passkey=added"`)
	page = l.MustGet("/settings/security?passkey=added")
	has(t, page, "Passkey added.", "MacBook", "never used", `action="/settings/security/passkeys/1/remove"`)
	sitetest.AssertNoInline(t, "security with passkey", page)

	login := doGet(s, "/login").Body.String()
	has(t, login, "passkey.js", "data-passkey-signin", `autocomplete="username webauthn"`, "Sign in with a passkey")
	sitetest.AssertNoInline(t, "login with passkeys", login)
	rec = loginPK(a, "/settings")
	expect(t, rec, 200, `"redirect":"/settings"`)
	eq(t, len(rec.Result().Cookies()), 1, "passkey cookie")
	has(t, loginPK(a, "//evil.example").Body.String(), `"redirect":"/"`)

	l.MustPost("/settings/security/passkeys/1/remove", vals("password", "wrong wrong wrong"), 422)
	l.MustRedirect("/settings/security/passkeys/1/remove", vals("password", sitetest.Password), "/settings/security?passkey=removed")
	rec = loginPK(a, "/")
	expect(t, rec, 401, "That passkey wasn't accepted.")
	eq(t, len(rec.Result().Cookies()), 0, "removed passkey cookie")

	code(t, addPK(authtest.New(t, "http://evil.example"), "Key"), 422)
	assertNeedsCSRF(t, l, vals("password", sitetest.Password),
		"/settings/security/totp/setup", "/settings/security/totp/enable", "/settings/security/totp/disable",
		"/settings/security/passkeys/options", "/settings/security/passkeys", "/settings/security/passkeys/1/remove")
}

func TestMemberSetupLinkAndAccessControl(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	owner := s.SignIn("")
	page, path := addThroughTheUI(t, owner, "anna", access.PresetViewer.Grant())
	rec := owner.Get(page)
	has(t, rec.Body.String(), "Waiting for setup")
	wantTrue(t, strings.Contains(rec.Header().Get("Cache-Control"), "no-store"), "setup link page cacheable")

	expect(t, owner.Get(path), 409, "signed in as admin")
	owner.MustPost(path, vals("password", "anna's own long password", "again", "anna's own long password"), 409)
	expect(t, doGet(s, path), 200, `value="anna"`)
	expect(t, doPost(s, path, vals("password", "anna's own long password", "again", "something else entirely")), 422, "match")
	rec = doPost(s, path, vals("password", "anna's own long password", "again", "anna's own long password"))
	expectRedir(t, rec, "/", 1)
	has(t, (&sitetest.Login{Site: s, Cookie: rec.Result().Cookies()[0]}).MustGet("/"), `title="anna"`)

	expect(t, doGet(s, path), 404, "This link doesn&#39;t work")
	code(t, doPost(s, path, vals("password", "another long password", "again", "another long password")), 404)
	_, err := s.App.Auth.SignIn(t.Context(), "Anna", "anna's own long password", "192.0.2.9", "")
	must(t, err)
	has(t, owner.MustGet("/settings/members"), ">Viewer<")

	p2, path2 := addThroughTheUI(t, owner, "boris", access.PresetViewer.Grant())
	s.Advance(auth.SetupLinkTTL)
	code(t, doGet(s, path2), 404)
	body := owner.MustGet(p2)
	has(t, body, "The setup link ran out")
	wantTrue(t, !setupLinkRe.MatchString(body), "expired link still offered")
	owner.MustRedirect(p2+"/setup-link", vals("password", sitetest.Password), "")
	m := setupLinkRe.FindStringSubmatch(owner.MustGet(p2 + "?done=link"))
	wantTrue(t, m != nil && strings.TrimPrefix(m[1], "http://proxier.test") != path2, "no new link")
	code(t, doGet(s, strings.TrimPrefix(m[1], "http://proxier.test")), 200)

	s2 := sitetest.New(t, sitetest.Options{})
	owner = s2.SignIn("")
	has(t, owner.MustPost("/settings/members", levels(access.PresetViewer.Grant(), "username", "anna", "password", "not my password"), 422), "Wrong password.")
	f := levels(access.PresetViewer.Grant(), "username", "ADMIN", "password", sitetest.Password)
	has(t, owner.MustPost("/settings/members", f, 422), "That username is taken", `value="ADMIN"`)
	r, _ := s2.App.Auth.Roster(t.Context())
	eq(t, len(r), 1, "refused adds left members")
	f.Set("level.servers", "everything")
	owner.MustPost("/settings/members", f, 400)

	has(t, owner.MustGet("/settings/members/1"), "Nobody changes their own access", `<fieldset class="access" disabled`)
	owner.MustPost("/settings/members/1/access", levels(access.PresetViewer.Grant()), 422)
	has(t, owner.MustPost("/settings/members/1/remove", nil, 409), "last active member who manages Settings")
	m1, _ := s2.App.Auth.Member(t.Context(), 1)
	wantTrue(t, !m1.Removed(), "removed anyway")
	assertNeedsCSRF(t, owner, vals(), "/settings/members", "/settings/members/1/access", "/settings/members/1/remove", "/settings/members/1/setup-link")

	lim := s2.Join("lim", access.Grant{}.With(access.Settings, access.LevelManage).With(access.Servers, access.LevelView), "")
	has(t, lim.MustGet("/settings/members/new"), `<option value="manage" disabled>Manage</option>`)
	has(t, lim.MustPost("/settings/members", levels(access.Grant{}.With(access.Servers, access.LevelManage), "username", "x", "password", sitetest.Password), 422), "a level above your own")

	anna := s2.Join("anna", access.Grant{}.With(access.Subscriptions, access.LevelOwn), "")
	expect(t, anna.Get("/jobs"), 403, "Your access to Activity and jobs doesn&#39;t reach this page")
	hl(t, expect(t, anna.Get("/settings/members", sitetest.HX), 403), ss{`class="forbidden"`}, ss{"<html"})
	anna.MustPost("/settings/members", levels(access.Grant{}), 403)
	lacks(t, anna.MustGet("/"), `href="/jobs"`, `href="/activity"`, `id="jobs-cell"`, "Notifications are not configured", `data-goto="j"`)
	hl(t, anna.MustGet("/settings/general"), ss{`action="/settings/general/language"`, `href="/settings/security"`}, ss{`href="/settings/members"`, `href="/settings/integrations"`, `action="/settings/general"`})
	lacks(t, anna.MustGet("/settings/security"), `action="/settings/security/lockout"`)
	hl(t, anna.MustGet("/search?q="), ss{`"/settings/security"`, `"/settings/notifications"`}, ss{`"/jobs"`, `"/activity"`, `"/settings/members"`, `"/settings/integrations"`})

	jid := enqDemo(t, s2, "system", events.Subject{})
	jpath := "/jobs/" + i64s(jid)
	watcher := s2.Join("watcher", access.Grant{}.With(access.Activity, access.LevelAll), "")
	lacks(t, watcher.MustGet(jpath), `data-action="job.cancel"`)
	has(t, watcher.MustPost(jpath+"/cancel", nil, 403), "Settings and members")
	j, _ := s2.App.Jobs.Job(t.Context(), jid)
	eq(t, j.State, jobs.Queued, "cancelled anyway")
	owner.MustRedirect(jpath+"/cancel", nil, jpath)

	annaPath := "/settings/members/" + i64s(anna.Member)
	owner.MustRedirect(annaPath+"/access", levels(access.Grant{}.With(access.Subscriptions, access.LevelOwn)), "")
	eq(t, s2.Count(`SELECT COUNT(*) FROM events WHERE type = 'member.access_changed'`), 0, "unchanged access recorded event")
	owner.MustRedirect(annaPath+"/access", levels(access.Grant{}.With(access.Subscriptions, access.LevelOwn).With(access.Servers, access.LevelManage)), "")
	eq(t, s2.Count(`SELECT COUNT(*) FROM events WHERE type = 'member.access_changed' AND json_extract(payload, '$.changes') = 'servers: none → manage'`), 1, "missing change event")
	owner.MustRedirect(annaPath+"/remove", nil, "")
	code(t, anna.Get("/"), 303)
	has(t, owner.MustGet("/settings/members"), ">Removed<", ">anna<")
	has(t, owner.MustGet("/activity"), `>anna</a>`)
}
