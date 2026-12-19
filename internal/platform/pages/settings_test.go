package pages_test

import (
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/obs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestPostWithoutCSRFTokenIsRefused(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	sitetest.ExpectCode(t, s.Do(sitetest.Req{Method: "POST", Path: "/settings/general", Cookies: []*http.Cookie{l.Cookie},
		Form: url.Values{"general.instance_name": {"Changed"}}}), 403)
	if got, _ := s.App.Settings.Get(t.Context(), "general.instance_name"); got != "Proxier" {
		t.Errorf("instance name changed to %q", got)
	}
	l.MustRedirect("/settings/general", url.Values{"general.instance_name": {"Changed"}}, "")
	if got, _ := s.App.Settings.Get(t.Context(), "general.instance_name"); got != "Changed" {
		t.Errorf("instance name %q", got)
	}
}

func TestGeneralSettingsShowFieldErrors(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	body := l.MustPost("/settings/general", url.Values{"general.time_zone": {"Mars/Olympus"}, "general.instance_name": {"Other"}}, 422)
	sitetest.MustContain(t, body, "unknown time zone", "Mars/Olympus")
	if got, _ := s.App.Settings.Get(t.Context(), "general.instance_name"); got != "Proxier" {
		t.Errorf("a refused save wrote %q", got)
	}
	if got, _ := s.App.Settings.Get(t.Context(), "general.time_zone"); got == "Mars/Olympus" {
		t.Error("the bad zone was saved")
	}
}

func TestSecurityPageListsAndEndsSessions(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	laptop := s.SignIn("")
	phone := s.SignIn("198.51.100.4:1")

	sitetest.MustContain(t, laptop.MustGet("/settings/security"), "Chrome on macOS", "this one", "2 open")
	laptop.MustRedirect("/settings/security/sessions/"+strconv.FormatInt(phone.ID, 10)+"/sign-out", nil, "/settings/security")
	sitetest.ExpectCode(t, phone.Get("/"), 303)
	sitetest.MustContain(t, laptop.MustGet("/settings/security"), "signed out")
	laptop.MustRedirect("/settings/security/sessions/"+strconv.FormatInt(laptop.ID, 10)+"/sign-out", nil, "/login")
}

func TestSignOutEverywhereDialogAndEffect(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	a, b := s.SignIn(""), s.SignIn("198.51.100.4:1")
	sitetest.MustContain(t, a.MustGet("/settings/security"), "2 sessions, including this one, will end.")
	a.MustRedirect("/settings/security/sessions/sign-out-everywhere", nil, "/login")
	sitetest.ExpectCode(t, a.Get("/"), 303)
	sitetest.ExpectCode(t, b.Get("/"), 303)
}

func TestChangePasswordThroughTheUI(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	laptop, phone := s.SignIn(""), s.SignIn("198.51.100.4:1")
	for _, f := range []url.Values{
		{"old": {sitetest.Password}, "new": {"a brand new password"}, "again": {"a different one!!"}},
		{"old": {"wrong wrong wrong"}, "new": {"a brand new password"}, "again": {"a brand new password"}},
		{"old": {sitetest.Password}, "new": {"short"}, "again": {"short"}},
	} {
		laptop.MustPost("/settings/security/password", f, 422)
	}
	phone.MustGet("/")
	laptop.MustRedirect("/settings/security/password", url.Values{"old": {sitetest.Password}, "new": {"a brand new password"}, "again": {"a brand new password"}}, "")
	sitetest.ExpectCode(t, phone.Get("/"), 303)
	laptop.MustGet("/")
}

func TestLockoutSettingsSave(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	sitetest.MustContain(t, l.MustPost("/settings/security/lockout", url.Values{"security.lockout_failures": {"2"}}, 422), `value="2"`)
	l.MustRedirect("/settings/security/lockout", url.Values{"security.lockout_failures": {"3"}, "security.lockout_window": {"10m"}}, "")
	if n, _ := s.App.Settings.GetInt(t.Context(), "security.lockout_failures"); n != 3 {
		t.Errorf("failures = %d", n)
	}
}

func TestLastSeenShownInRelativeTime(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	s.Now = time.Now().UTC().Add(-5 * time.Minute)
	l := s.SignIn("")
	s.Advance(5 * time.Minute)
	if body := l.MustGet("/settings/security"); !strings.Contains(body, "ago") && !strings.Contains(body, "just now") {
		t.Error("relative times missing")
	}
}

func TestRunningVersionIsShown(t *testing.T) {
	was := obs.AppVersion
	obs.AppVersion = "main-abc1234"
	t.Cleanup(func() { obs.AppVersion = was })
	l := sitetest.New(t, sitetest.Options{}).SignIn("")
	for _, path := range []string{"/", "/jobs"} {
		sitetest.MustContain(t, l.MustGet(path), `<div class="side-ver" title="Version main-abc1234">main-abc1234</div></nav>`)
	}
	sitetest.MustContain(t, l.MustGet("/settings/general"), `<dt>Version</dt><dd><span class="v">main-abc1234</span>`)
}
