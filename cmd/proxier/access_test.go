package main

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	everyMember = []string{
		"POST /logout", "GET /", "GET /search", "GET /settings", "GET /settings/general", "POST /settings/general/language",
		"GET /settings/security", "POST /settings/security/password", "POST /settings/security/totp/setup", "POST /settings/security/totp/enable", "POST /settings/security/totp/disable",
		"POST /settings/security/passkeys/options", "POST /settings/security/passkeys", "POST /settings/security/passkeys/:id/remove",
		"POST /settings/security/sessions/:id/sign-out", "POST /settings/security/sessions/sign-out-everywhere",
		"GET /settings/notifications", "POST /settings/notifications/:type", "POST /settings/notifications/telegram/detect",
		"POST /settings/notifications/telegram/chat", "POST /settings/notifications/telegram/test", "POST /notifications/:id/retry",
	}
	paramsRe      = regexp.MustCompile(`:[a-z_]+|\*`)
	forbiddenArea = regexp.MustCompile(`data-area="([a-z]+)"`)
)

type route struct{ method, path string }

func (r route) String() string { return r.method + " " + r.path }

// TestEverySignedInRouteChecksAnArea walks every route across all modules, verifying
// a member with no access gets 403 naming an area and low-level grants reach only their routes.
func TestEverySignedInRouteChecksAnArea(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: modules()})
	nobody := s.Join("nobody", access.Grant{}, "")
	var rs []route
	for _, ri := range s.Handler.(*echo.Echo).Router().Routes() {
		if slices.Contains([]string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}, ri.Method) {
			rs = append(rs, route{ri.Method, ri.Path})
		}
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].String() < rs[j].String() })
	do := func(l *sitetest.Login, r route) *httptest.ResponseRecorder {
		req := sitetest.Req{Method: r.method, Path: paramsRe.ReplaceAllString(r.path, "1")}
		if r.method != http.MethodGet {
			req.Form = map[string][]string{}
		}
		if l != nil {
			req.Cookies, req.Header = []*http.Cookie{l.Cookie}, http.Header{"X-Csrf-Token": {l.CSRF}, "Hx-Request": {"true"}}
		}
		return s.Do(req)
	}

	areas, all, seenAreas, open := map[route]access.Area{}, make(map[string]bool, len(rs)), map[access.Area]bool{}, 0
	for _, r := range rs {
		all[r.String()] = true
		if rec := do(nil, r); rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "/login") {
			open++
		} else if !slices.Contains(everyMember, r.String()) {
			if rec := do(nobody, r); rec.Code != http.StatusForbidden {
				t.Errorf("%s: %d for a member with no access, want 403 (or list it in everyMember)", r, rec.Code)
			} else if m := forbiddenArea.FindStringSubmatch(rec.Body.String()); m == nil || !access.Area(m[1]).Valid() {
				t.Errorf("%s: refusal names no area: %q", r, rec.Body.String())
			} else {
				areas[r], seenAreas[access.Area(m[1])] = access.Area(m[1]), true
			}
		}
	}
	for _, r := range everyMember {
		if !all[r] {
			t.Errorf("everyMember lists %s, which is no route", r)
		}
	}
	if open == 0 || len(areas) < 200 {
		t.Fatalf("walked %d open and %d guarded routes: too little", open, len(areas))
	}
	for _, a := range access.Areas() {
		if !seenAreas[a] {
			t.Errorf("no route checks %s", a)
		}
	}

	t.Run("LowLevelsReachOnlyTheirRoutes", func(t *testing.T) {
		low := s.Join("low", access.Grant{}.With(access.Servers, access.LevelView).With(access.RouterScripts, access.LevelOwn).With(access.Routing, access.LevelOwn), "")
		reached := map[access.Area][]string{}
		for _, r := range rs {
			if a := areas[r]; (a == access.Servers || a == access.RouterScripts || a == access.Routing) && do(low, r).Code != http.StatusForbidden {
				reached[a] = append(reached[a], r.String())
			}
		}
		if !slices.Equal(reached[access.Servers], []string{"GET /servers"}) {
			t.Errorf("servers: view reaches %v", reached[access.Servers])
		}
		if len(reached[access.RouterScripts]) == 0 {
			t.Error("routerscripts: own reaches nothing")
		}
		for _, r := range reached[access.RouterScripts] {
			if (strings.HasPrefix(r, "POST ") && !strings.Contains(r, "/generate") && !strings.Contains(r, "/fetch-url")) ||
				strings.HasSuffix(r, "/new") || strings.Contains(r, "/draft") || strings.Contains(r, "/publish") || strings.Contains(r, "/agent") {
				t.Errorf("routerscripts: own reaches %s, which needs manage_all", r)
			}
		}
		shared := regexp.MustCompile(`/routing/import|/routing/services/:id/(switch|refresh)|^POST /routing/services/:id/snapshots/|/routing/lists/:id/refresh|^POST /routing/catalog|^POST /routing/services$`)
		for _, r := range reached[access.Routing] {
			if shared.MatchString(r) {
				t.Errorf("routing: own reaches %s, which needs manage_all", r)
			}
		}
		if !slices.Contains(reached[access.Routing], "POST /routing/lists") {
			t.Errorf("routing: own can't make a list: %v", reached[access.Routing])
		}
	})
}
