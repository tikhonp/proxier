package pages_test

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

func TestDashboardShowsNotificationHealth(t *testing.T) {
	s, l, _ := telegramSite(t)
	page := l.MustGet("/")
	sitetest.MustContain(t, page, "Notifications are not configured", "/settings/integrations/telegram")
	sitetest.MustNotContain(t, page, "Failed notifications", "Telegram failing")

	saveToken(t, l)
	page = l.MustGet("/")
	sitetest.MustNotContain(t, page, "not configured")
	sitetest.MustContain(t, page, "Your notifications have nowhere to go")

	setChat(t, l, "5", "")
	sitetest.MustNotContain(t, l.MustGet("/"), "nowhere to go")

	anna := s.Join("anna", access.PresetOperator.Grant(), "198.51.100.2:1")
	s.Exec(`INSERT INTO notifications (event_id, channel, member_id, lang, message, state, attempts, last_error, created_at)
		VALUES (7, 'telegram', 1, 'en', '{"emoji":"🔴","title":"nl-2 is down","body":"","url":"","button":""}', 'failed', 4, 'telegram: 502 Bad Gateway', ?)`, db.Now())
	sitetest.MustContain(t, l.MustGet("/"),
		"Failed notifications", "nl-2 is down", "telegram: 502 Bad Gateway", "/notifications/1/retry", "Telegram failing", `id="failed-notifications"`)
	sitetest.MustNotContain(t, anna.MustGet("/"), "Failed notifications", "Telegram failing")

	anna.MustRedirect("/notifications/1/retry", nil, "/")
	if n := s.Count(`SELECT count(*) FROM notifications WHERE id = 1 AND state = 'failed'`); n != 1 {
		t.Fatalf("anna retried member 1's notification")
	}
	s.Exec(`UPDATE notifications SET created_at = ?`, db.At(time.Now().Add(-8*24*time.Hour)))
	sitetest.MustNotContain(t, l.MustGet("/"), "Failed notifications")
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

func TestDashboardShowsModuleAreasInOrder(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{areaModule{}}})
	page := s.SignIn("").MustGet("/")
	first, second := strings.Index(page, "First area"), strings.Index(page, "Second area")
	if first < 0 || second < first {
		t.Fatalf("areas missing or out of order:\n%s", page)
	}
	sitetest.MustContain(t, page, "first body", "second body")
	sitetest.MustNotContain(t, page, "Nothing needs attention.")

	s = sitetest.New(t, sitetest.Options{Modules: []module.Module{areaModule{fail: true}}})
	s.SignIn("").MustGet("/")
}
