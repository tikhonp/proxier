package pages_test

import (
	"net/url"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestNotificationsPageTogglesRules(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	page := l.MustGet("/settings/notifications")
	sitetest.MustContain(t, page,
		"job.failed", "backup.failed", `aria-checked="true"`, "default: on",
		"There is no Telegram bot yet", "/settings/integrations/telegram",
		`<details class="rules" open`, `<summary class="pc-title"><h2>`, ` events`)
	sitetest.MustNotContain(t, page, "notification.failed")

	l.MustRedirect("/settings/notifications/job.failed", url.Values{"enabled": {"0"}}, "/settings/notifications#rule-job.failed")
	sitetest.MustContain(t, l.MustGet("/settings/notifications"), `id="rule-job.failed"`, "1 changed")
	rules, err := s.App.Notify.Rules(t.Context(), 1, access.PresetOwner.Grant())
	sitetest.Must(t, err)
	for _, r := range rules {
		if r.Type.Name == "job.failed" && (r.Enabled || !r.Default) {
			t.Errorf("%+v", r)
		}
	}
	changed := l.MustGet("/settings/notifications?show=changed")
	sitetest.MustContain(t, changed, "job.failed", "changed")
	sitetest.MustNotContain(t, changed, "backup.failed")
	l.MustPost("/settings/notifications/no.such_type", url.Values{"enabled": {"1"}}, 404)
	l.MustPost("/settings/notifications/job.failed", url.Values{"enabled": {"maybe"}}, 400)
}

func TestNotificationRulesArePerMember(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	anna := s.Join("anna", access.Grant{}.With(access.Subscriptions, access.LevelOwn), "198.51.100.2:1")
	page := anna.MustGet("/settings/notifications")
	sitetest.MustContain(t, page, `id="rule-auth.signed_in"`, `id="rule-auth.password_changed"`)
	sitetest.MustNotContain(t, page, `id="rule-job.failed"`, `id="rule-member.added"`, `id="rule-backup.failed"`)

	anna.MustPost("/settings/notifications/job.failed", url.Values{"enabled": {"0"}}, 404)
	anna.MustRedirect("/settings/notifications/auth.password_changed", url.Values{"enabled": {"0"}}, "")
	sitetest.MustNotContain(t, l.MustGet("/settings/notifications"), "1 changed")
	sitetest.MustContain(t, anna.MustGet("/settings/notifications"), "1 changed")
}
