package pages_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var setupLink = regexp.MustCompile(`data-copy="(http://proxier\.test/setup/[A-Za-z0-9_-]+)"`)

func levels(g access.Grant) url.Values {
	v := url.Values{}
	for _, a := range access.Areas() {
		v.Set("level."+string(a), string(g.Level(a)))
	}
	return v
}

func addThroughTheUI(t *testing.T, l *sitetest.Login, username string, g access.Grant) (string, string) {
	t.Helper()
	form := levels(g)
	form.Set("username", username)
	form.Set("password", sitetest.Password)
	page, _, _ := strings.Cut(l.MustRedirect("/settings/members", form, ""), "?")
	m := setupLink.FindStringSubmatch(l.MustGet(page + "?added=1"))
	if m == nil {
		t.Fatalf("%s shows no setup link", page)
	}
	return page, m[1]
}

func setupPath(link string) string { return strings.TrimPrefix(link, "http://proxier.test") }

func TestOwnerAddsAMemberThroughASetupLink(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	owner := s.SignIn("")
	page, link := addThroughTheUI(t, owner, "anna", access.PresetViewer.Grant())
	rec := owner.Get(page)
	sitetest.MustContain(t, rec.Body.String(), "Waiting for setup")
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatal("a page with a setup link may be kept")
	}

	path := setupPath(link)
	rec = s.Do(sitetest.Req{Path: path})
	sitetest.ExpectCode(t, rec, 200)
	sitetest.MustContain(t, rec.Body.String(), `value="anna"`)

	rec = s.Do(sitetest.Req{Method: "POST", Path: path, Form: url.Values{"password": {"anna's own long password"}, "again": {"something else entirely"}}})
	sitetest.ExpectCode(t, rec, 422)
	sitetest.MustContain(t, rec.Body.String(), "match")

	rec = s.Do(sitetest.Req{Method: "POST", Path: path, Form: url.Values{"password": {"anna's own long password"}, "again": {"anna's own long password"}}})
	if rec.Code != 303 || rec.Header().Get("Location") != "/" || len(rec.Result().Cookies()) != 1 {
		t.Fatalf("setup: %d %q", rec.Code, rec.Header().Get("Location"))
	}
	anna := &sitetest.Login{Site: s, Cookie: rec.Result().Cookies()[0]}
	sitetest.MustContain(t, anna.MustGet("/"), `title="anna"`)

	rec = s.Do(sitetest.Req{Path: path})
	sitetest.ExpectCode(t, rec, 404)
	sitetest.MustContain(t, rec.Body.String(), "This link doesn&#39;t work")
	sitetest.ExpectCode(t, s.Do(sitetest.Req{Method: "POST", Path: path, Form: url.Values{"password": {"another long password"}, "again": {"another long password"}}}), 404)
	_, err := s.App.Auth.SignIn(t.Context(), "Anna", "anna's own long password", "192.0.2.9", "")
	sitetest.Must(t, err)
	sitetest.MustContain(t, owner.MustGet("/settings/members"), ">Viewer<")
}

func TestAddingNeedsThePasswordAndAFreeUsername(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	owner := s.SignIn("")
	form := levels(access.PresetViewer.Grant())
	form.Set("username", "anna")
	form.Set("password", "not my password")
	sitetest.MustContain(t, owner.MustPost("/settings/members", form, 422), "Wrong password.")

	form.Set("username", "ADMIN")
	form.Set("password", sitetest.Password)
	sitetest.MustContain(t, owner.MustPost("/settings/members", form, 422), "That username is taken", `value="ADMIN"`)
	if r, _ := s.App.Auth.Roster(t.Context()); len(r) != 1 {
		t.Fatalf("refused adds left %d members", len(r))
	}
	form.Set("level.servers", "everything")
	owner.MustPost("/settings/members", form, 400)
}

func TestSetupLinkRefusesASignedInBrowser(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	owner := s.SignIn("")
	_, link := addThroughTheUI(t, owner, "anna", access.PresetViewer.Grant())
	path := setupPath(link)
	rec := owner.Get(path)
	sitetest.ExpectCode(t, rec, 409)
	sitetest.MustContain(t, rec.Body.String(), "signed in as admin")
	owner.MustPost(path, url.Values{"password": {"anna's own long password"}, "again": {"anna's own long password"}}, 409)
	sitetest.ExpectCode(t, s.Do(sitetest.Req{Path: path}), 200)
}

func TestExpiredSetupLinkIsRefusedAndReplaced(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	owner := s.SignIn("")
	page, link := addThroughTheUI(t, owner, "anna", access.PresetViewer.Grant())
	s.Advance(auth.SetupLinkTTL)
	sitetest.ExpectCode(t, s.Do(sitetest.Req{Path: setupPath(link)}), 404)
	body := owner.MustGet(page)
	sitetest.MustContain(t, body, "The setup link ran out")
	if setupLink.MatchString(body) {
		t.Fatal("an expired link is still offered")
	}
	owner.MustRedirect(page+"/setup-link", url.Values{"password": {sitetest.Password}}, "")
	m := setupLink.FindStringSubmatch(owner.MustGet(page + "?done=link"))
	if m == nil || m[1] == link {
		t.Fatal("no new link")
	}
	sitetest.ExpectCode(t, s.Do(sitetest.Req{Path: setupPath(m[1])}), 200)
}

func TestALimitedMemberSeesOnlyTheirAreas(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	anna := s.Join("anna", access.Grant{}.With(access.Subscriptions, access.LevelOwn), "")

	rec := anna.Get("/jobs")
	sitetest.ExpectCode(t, rec, 403)
	sitetest.MustContain(t, rec.Body.String(), "Your access to Activity and jobs doesn&#39;t reach this page")

	rec = anna.Get("/settings/members", sitetest.HX)
	sitetest.ExpectCode(t, rec, 403)
	sitetest.MustContain(t, rec.Body.String(), `class="forbidden"`)
	sitetest.MustNotContain(t, rec.Body.String(), "<html")
	anna.MustPost("/settings/members", levels(access.Grant{}), 403)

	sitetest.MustNotContain(t, anna.MustGet("/"),
		`href="/jobs"`, `href="/activity"`, `id="jobs-cell"`, "Notifications are not configured", `data-goto="j"`)

	gen := anna.MustGet("/settings/general")
	sitetest.MustNotContain(t, gen, `href="/settings/members"`, `href="/settings/integrations"`, `action="/settings/general"`)
	sitetest.MustContain(t, gen, `action="/settings/general/language"`, `href="/settings/security"`)
	sitetest.MustNotContain(t, anna.MustGet("/settings/security"), `action="/settings/security/lockout"`)

	hits := anna.MustGet("/search?q=")
	sitetest.MustNotContain(t, hits, `"/jobs"`, `"/activity"`, `"/settings/members"`, `"/settings/integrations"`)
	sitetest.MustContain(t, hits, `"/settings/security"`, `"/settings/notifications"`)
}

func TestCancellingAJobNeedsItsArea(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	e, err := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{Type: "platform.demo", CreatedBy: "system", Delay: time.Hour})
	sitetest.Must(t, err)
	path := "/jobs/" + strconv.FormatInt(e.ID, 10)
	watcher := s.Join("watcher", access.Grant{}.With(access.Activity, access.LevelAll), "")
	sitetest.MustNotContain(t, watcher.MustGet(path), `data-action="job.cancel"`)
	sitetest.MustContain(t, watcher.MustPost(path+"/cancel", nil, 403), "Settings and members")
	if j, _ := s.App.Jobs.Job(t.Context(), e.ID); j.State != jobs.Queued {
		t.Fatalf("cancelled anyway: %s", j.State)
	}
	s.SignIn("").MustRedirect(path+"/cancel", nil, path)
}

func TestNobodyChangesTheirOwnAccessOrRemovesTheLastSettingsManager(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	owner := s.SignIn("")
	sitetest.MustContain(t, owner.MustGet("/settings/members/1"), "Nobody changes their own access", `<fieldset class="access" disabled`)
	owner.MustPost("/settings/members/1/access", levels(access.PresetViewer.Grant()), 422)
	sitetest.MustContain(t, owner.MustPost("/settings/members/1/remove", nil, 409), "last active member who manages Settings")
	if m, _ := s.App.Auth.Member(t.Context(), 1); m.Removed() {
		t.Fatal("removed anyway")
	}
	for _, p := range []string{"/settings/members", "/settings/members/1/access", "/settings/members/1/remove", "/settings/members/1/setup-link"} {
		sitetest.ExpectCode(t, s.Do(sitetest.Req{Method: "POST", Path: p, Form: url.Values{}, Cookies: []*http.Cookie{owner.Cookie}}), 403)
	}
}

func TestALevelAboveYourOwnIsRefused(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	lim := s.Join("lim", access.Grant{}.With(access.Settings, access.LevelManage).With(access.Servers, access.LevelView), "")
	sitetest.MustContain(t, lim.MustGet("/settings/members/new"), `<option value="manage" disabled>Manage</option>`)
	form := levels(access.Grant{}.With(access.Servers, access.LevelManage))
	form.Set("username", "x")
	form.Set("password", sitetest.Password)
	sitetest.MustContain(t, lim.MustPost("/settings/members", form, 422), "a level above your own")
}

func TestRemovingAMemberEndsTheirSessionAndKeepsTheirName(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	owner := s.SignIn("")
	anna := s.Join("anna", access.PresetOperator.Grant(), "")
	owner.MustRedirect("/settings/members/2/remove", nil, "")
	sitetest.ExpectCode(t, anna.Get("/"), 303)
	sitetest.MustContain(t, owner.MustGet("/settings/members"), ">Removed<", ">anna<")
	sitetest.MustContain(t, owner.MustGet("/activity"), `>anna</a>`)
}

func TestSavingTheSameLevelsRecordsNothing(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	owner := s.SignIn("")
	s.Join("anna", access.PresetViewer.Grant(), "")
	owner.MustRedirect("/settings/members/2/access", levels(access.PresetViewer.Grant()), "")
	if n := s.Count(`SELECT COUNT(*) FROM events WHERE type = 'member.access_changed'`); n != 0 {
		t.Fatalf("access_changed events: %d", n)
	}
	owner.MustRedirect("/settings/members/2/access", levels(access.PresetViewer.Grant().With(access.Servers, access.LevelManage)), "")
	if n := s.Count(`SELECT COUNT(*) FROM events WHERE type = 'member.access_changed' AND json_extract(payload, '$.changes') = 'servers: view → manage'`); n != 1 {
		t.Fatalf("the change: %d", n)
	}
}
