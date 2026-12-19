package pages_test

import (
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func record(t *testing.T, s *sitetest.Site, typ string, subj events.Subject, actor string, payload map[string]any) {
	t.Helper()
	sitetest.Must(t, s.App.DB.Write(t.Context(), func(tx *sqlx.Tx) error {
		_, err := s.App.Events.Record(t.Context(), tx, events.Event{Type: typ, Subject: subj, Actor: actor, Payload: payload})
		return err
	}))
}

func TestActivitySentences(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	record(t, s, "job.failed", events.Subject{Type: "job", ID: "7"}, "job:7", map[string]any{"error": "boom"})
	record(t, s, "settings.changed", events.Subject{Type: "mystery", ID: "9"}, "admin", nil)
	sitetest.MustContain(t, l.MustGet("/activity"), `href="/jobs/7"`, "#7", "failed: boom", "mystery:9", "job #7")

	record(t, s, "auth.signed_in", events.Subject{Type: "member", ID: "1"}, events.MemberActor(1), map[string]any{"ip": "::1"})
	body := strings.Join(strings.Fields(l.MustGet("/activity")), " ")
	sitetest.MustContain(t, body, "Signed in as", `class="text">admin</a> from ::1`)
}

// Before members, the one admin acted as "admin" on admin:1: those rows name member 1.
func TestActivityNamesMembersAndTheOldAdmin(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	s.Exec(`UPDATE members SET username = 'alex' WHERE id = 1`)
	s.Exec(`DELETE FROM events`)
	record(t, s, "auth.password_changed", events.Subject{Type: "admin", ID: "1"}, "admin", map[string]any{"via": "ui"})
	record(t, s, "auth.totp_enabled", events.Subject{Type: "member", ID: "1"}, events.MemberActor(1), nil)
	body := strings.Join(strings.Fields(l.MustGet("/activity")), " ")
	sitetest.MustContain(t, body,
		`<span class="actor" title="alex">alex</span> <span class="subtle">Changed the password of <a href="/settings/members/1" class="text">alex</a>`,
		`<span class="actor" title="alex">alex</span> <span class="subtle">Turned on the authenticator app of <a href="/settings/members/1" class="text">alex</a>`)
	sitetest.MustNotContain(t, body, "member:1", `<span class="actor" title="admin">admin</span>`)
}

func TestActivityFilters(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	for range 55 {
		record(t, s, "backup.completed", events.Subject{}, "system", nil)
	}
	record(t, s, "backup.failed", events.Subject{}, "system", map[string]any{"error": "disk full"})

	body := l.MustGet("/activity?type=backup.failed")
	sitetest.MustContain(t, body, "disk full")
	sitetest.MustNotContain(t, body, "Wrote a database backup")
	all := l.MustGet("/activity")
	if n := strings.Count(all, `class="row actrow`); n != 50 || !strings.Contains(all, "before=") {
		t.Fatalf("first page: %d rows, before=%v", n, strings.Contains(all, "before="))
	}
	sitetest.MustContain(t, l.MustGet("/activity?module=platform&range=24h"), "disk full")
	sitetest.MustNotContain(t, l.MustGet("/activity?module=nothing"), "disk full")
}
