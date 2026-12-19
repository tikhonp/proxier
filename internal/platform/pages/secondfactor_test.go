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
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/auth/authtest"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func code(secret string, t time.Time) string {
	raw, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(secret)
	if err != nil {
		panic(err)
	}
	m := hmac.New(sha1.New, raw)
	_ = binary.Write(m, binary.BigEndian, uint64(t.Unix()/30))
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	return fmt.Sprintf("%06d", (binary.BigEndian.Uint32(sum[off:off+4])&0x7fffffff)%1_000_000)
}

func field(t *testing.T, page, name string) string {
	t.Helper()
	m := regexp.MustCompile(`name="` + name + `" value="([^"]*)"`).FindStringSubmatch(page)
	if m == nil {
		t.Fatalf("no %s field in\n%s", name, page)
	}
	return m[1]
}

var totpSecretRe = regexp.MustCompile(`class="totp-secret">([A-Z2-7]+)<`)

func turnOnApp(t *testing.T, s *sitetest.Site, l *sitetest.Login) string {
	t.Helper()
	page := l.MustPost("/settings/security/totp/setup", url.Values{"password": {sitetest.Password}}, 200)
	secret := totpSecretRe.FindStringSubmatch(page)
	if secret == nil {
		t.Fatalf("no secret shown:\n%s", page)
	}
	l.MustRedirect("/settings/security/totp/enable", url.Values{"token": {field(t, page, "token")}, "code": {code(secret[1], s.Now)}}, "/settings/security?totp=on")
	s.Advance(30 * time.Second)
	return secret[1]
}

func TestAuthenticatorAppSetupInSettings(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	sitetest.MustContain(t, l.MustGet("/settings/security"),
		"Authenticator app", "Passkeys", `action="/settings/security/totp/setup"`, "Set up…")

	bad := l.MustPost("/settings/security/totp/setup", url.Values{"password": {"wrong wrong wrong"}}, 422)
	sitetest.MustContain(t, bad, "The current password is wrong.")
	sitetest.MustNotContain(t, bad, `class="qr"`)

	page := l.MustPost("/settings/security/totp/setup", url.Values{"password": {sitetest.Password}}, 200)
	sitetest.MustContain(t, page, `class="qr"`, `autocomplete="one-time-code"`)
	token := field(t, page, "token")
	wrong := l.MustPost("/settings/security/totp/enable", url.Values{"token": {token}, "code": {"000000"}}, 422)
	sitetest.MustContain(t, wrong, "Wrong code.")
	if field(t, wrong, "token") != token {
		t.Fatal("token changed on retry")
	}
	sitetest.AssertNoInline(t, "setup", wrong)

	secret := totpSecretRe.FindStringSubmatch(page)[1]
	l.MustRedirect("/settings/security/totp/enable", url.Values{"token": {token}, "code": {code(secret, s.Now)}}, "/settings/security?totp=on")
	sitetest.MustContain(t, l.MustGet("/settings/security?totp=on"), "The authenticator app is on.", `action="/settings/security/totp/disable"`)
	l.MustPost("/settings/security/totp/disable", url.Values{"password": {"wrong wrong wrong"}}, 422)
	l.MustRedirect("/settings/security/totp/disable", url.Values{"password": {sitetest.Password}}, "/settings/security?totp=off")
}

func TestSignInAsksForTheCode(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	secret := turnOnApp(t, s, s.SignIn(""))
	signIn := func() *httptest.ResponseRecorder {
		return s.Do(sitetest.Req{Method: "POST", Path: "/login",
			Form: url.Values{"username": {sitetest.Username}, "password": {sitetest.Password}, "next": {"/settings"}}})
	}
	rec := signIn()
	sitetest.ExpectCode(t, rec, 200)
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("cookie set before code")
	}
	page := rec.Body.String()
	sitetest.MustContain(t, page, `action="/login/code"`, "proxier manage reset-2fa")
	sitetest.AssertNoInline(t, "code step", page)

	pending := field(t, page, "pending")
	postCode := func(c string) *httptest.ResponseRecorder {
		return s.Do(sitetest.Req{Method: "POST", Path: "/login/code", Form: url.Values{"pending": {pending}, "code": {c}, "next": {"/settings"}}})
	}
	rec = postCode("000000")
	sitetest.ExpectCode(t, rec, 401)
	sitetest.MustContain(t, rec.Body.String(), "Wrong code.")
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("cookie set on wrong code")
	}
	rec = postCode(code(secret, s.Now))
	if rec.Code != 303 || rec.Header().Get("Location") != "/settings" || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("right code: %d %q", rec.Code, rec.Header().Get("Location"))
	}

	pending = field(t, signIn().Body.String(), "pending")
	s.Advance(auth.PendingTTL)
	rec = postCode(code(secret, s.Now))
	sitetest.ExpectCode(t, rec, 401)
	sitetest.MustContain(t, rec.Body.String(), "The sign-in ran out.", `name="password"`)
}

const origin = "http://proxier.test"

func passkeyCeremony(t *testing.T, rec *httptest.ResponseRecorder, act func([]byte) []byte, extra map[string]any) []byte {
	t.Helper()
	sitetest.ExpectCode(t, rec, 200)
	var o struct {
		Token   string          `json:"token"`
		Options json.RawMessage `json:"options"`
	}
	sitetest.Must(t, json.Unmarshal(rec.Body.Bytes(), &o))
	m := map[string]any{"token": o.Token, "credential": json.RawMessage(act(o.Options))}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

func addPasskey(t *testing.T, l *sitetest.Login, a *authtest.Authenticator, name string) *httptest.ResponseRecorder {
	t.Helper()
	rec := l.Post("/settings/security/passkeys/options", url.Values{"name": {name}, "password": {sitetest.Password}})
	return l.Site.Do(sitetest.Req{Method: "POST", Path: "/settings/security/passkeys",
		Body: passkeyCeremony(t, rec, a.Create, nil), ContentType: "application/json",
		Header: http.Header{"X-CSRF-Token": {l.CSRF}}, Cookies: []*http.Cookie{l.Cookie}})
}

func signInWithPasskey(t *testing.T, s *sitetest.Site, a *authtest.Authenticator, next string) *httptest.ResponseRecorder {
	t.Helper()
	rec := s.Do(sitetest.Req{Method: "POST", Path: "/login/passkey/options"})
	return s.Do(sitetest.Req{Method: "POST", Path: "/login/passkey",
		Body: passkeyCeremony(t, rec, a.Get, map[string]any{"next": next}), ContentType: "application/json"})
}

func TestPasskeyAddedInSettingsSignsIn(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	sitetest.MustNotContain(t, s.Do(sitetest.Req{Path: "/login"}).Body.String(), "passkey.js", "data-passkey-signin", "webauthn")

	a := authtest.New(t, origin)
	rec := addPasskey(t, l, a, "MacBook")
	sitetest.ExpectCode(t, rec, 200)
	sitetest.MustContain(t, rec.Body.String(), `"redirect":"/settings/security?passkey=added"`)

	page := l.MustGet("/settings/security?passkey=added")
	sitetest.MustContain(t, page, "Passkey added.", "MacBook", "never used", `action="/settings/security/passkeys/1/remove"`)
	sitetest.AssertNoInline(t, "security with a passkey", page)

	login := s.Do(sitetest.Req{Path: "/login"}).Body.String()
	sitetest.MustContain(t, login, "passkey.js", "data-passkey-signin", `autocomplete="username webauthn"`, "Sign in with a passkey")
	sitetest.AssertNoInline(t, "login with passkeys", login)

	rec = signInWithPasskey(t, s, a, "/settings")
	sitetest.ExpectCode(t, rec, 200)
	sitetest.MustContain(t, rec.Body.String(), `"redirect":"/settings"`)
	if len(rec.Result().Cookies()) != 1 {
		t.Fatal("no session cookie")
	}
	sitetest.MustContain(t, signInWithPasskey(t, s, a, "//evil.example").Body.String(), `"redirect":"/"`)

	l.MustPost("/settings/security/passkeys/1/remove", url.Values{"password": {"wrong wrong wrong"}}, 422)
	l.MustRedirect("/settings/security/passkeys/1/remove", url.Values{"password": {sitetest.Password}}, "/settings/security?passkey=removed")

	rec = signInWithPasskey(t, s, a, "/")
	sitetest.ExpectCode(t, rec, 401)
	sitetest.MustContain(t, rec.Body.String(), "That passkey wasn't accepted.")
	if len(rec.Result().Cookies()) != 0 {
		t.Fatal("cookie set for removed passkey")
	}
}

func TestPasskeyFromAnotherOriginIsNotAdded(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	sitetest.ExpectCode(t, addPasskey(t, s.SignIn(""), authtest.New(t, "http://evil.example"), "Key"), 422)
}

func TestSecondFactorChangesNeedTheCSRFToken(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	for _, path := range []string{
		"/settings/security/totp/setup", "/settings/security/totp/enable", "/settings/security/totp/disable",
		"/settings/security/passkeys/options", "/settings/security/passkeys", "/settings/security/passkeys/1/remove",
	} {
		sitetest.ExpectCode(t, s.Do(sitetest.Req{Method: "POST", Path: path, Cookies: []*http.Cookie{l.Cookie}, Form: url.Values{"password": {sitetest.Password}}}), 403)
	}
}
