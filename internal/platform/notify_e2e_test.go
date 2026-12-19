package platform_test

import (
	"context"
	"io/fs"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func setupTelegramE2E(t *testing.T, s *sitetest.Site) *telegram.Fake {
	t.Helper()
	f := telegram.NewFake(t, "777:E2E-token")
	s.App.Telegram.BaseURL = f.URL()
	if err := s.App.Settings.Set(ctx, "admin", "telegram", map[string]string{"telegram.bot_token": "777:E2E-token"}); err != nil {
		t.Fatal(err)
	}
	s.App.Dispatcher.Poll = func() time.Duration { return 5 * time.Millisecond }
	return f
}

func startNotifyPipeline(t *testing.T, s *sitetest.Site) {
	t.Helper()
	s.StartJobs()
	s.StartDispatcher()
	s.WaitFor("notifier cursor", func() bool {
		return s.Count(`SELECT count(*) FROM event_cursors WHERE subscriber = 'platform.notifier'`) == 1
	})
}

func TestFailedDemoJobReachesTelegram(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	f := setupTelegramE2E(t, s)
	if err := s.App.Auth.SetTelegramChat(ctx, 1, "42", "Alex"); err != nil {
		t.Fatal(err)
	}
	startNotifyPipeline(t, s)

	e, err := s.App.Jobs.EnqueueNow(ctx, jobs.Request{
		Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 1, IntervalMS: 1, Fail: true}, CreatedBy: "admin",
	})
	if err != nil {
		t.Fatal(err)
	}
	s.WaitFor("telegram message", func() bool { return len(f.Sent()) > 0 })
	got := f.Sent()[0]
	if got.ChatID != "42" || !strings.HasPrefix(got.Text, "🔴 <b>Job #") ||
		!strings.Contains(got.Text, "failed") || !strings.Contains(got.Text, "demo failure, as asked") {
		t.Fatalf("%q", got.Text)
	}
	if got.ButtonText != "Open in Proxier" || got.ButtonURL != "http://proxier.test/jobs/"+strconv.FormatInt(e.ID, 10) {
		t.Fatalf("%q %q", got.ButtonText, got.ButtonURL)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(f.Sent()); n != 1 {
		t.Fatalf("%d messages", n)
	}
}

type thingsModule struct{}

func (thingsModule) Name() string      { return "subscriptions" }
func (thingsModule) Migrations() fs.FS { return nil }
func (thingsModule) EventTypes() []events.Type {
	return []events.Type{{Name: "thing.flagged", Module: "subscriptions", Notify: true, Emoji: "🔗", Description: "A thing looks shared."}}
}
func (thingsModule) Messages() i18n.Messages {
	return i18n.Messages{
		"event.thing.flagged":  {EN: "Flagged {subject}", RU: "Отмечено: {subject}"},
		"notify.thing.flagged": {EN: "{subject} looks shared", RU: "{subject}: похоже, этим делятся"},
	}
}
func (thingsModule) OwnedSubjects(context.Context, int64) ([]events.Subject, error) { return nil, nil }
func (thingsModule) Owner(_ context.Context, s events.Subject) (int64, bool, error) {
	return 2, s.String() == "thing:5", nil
}

func TestNotificationReachesTheOwnerAndManageAll(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{thingsModule{}}})
	f := setupTelegramE2E(t, s)
	anna := s.Join("anna", access.Grant{}.With(access.Subscriptions, access.LevelOwn), "")
	bob := s.Join("bob", access.Grant{}.With(access.Subscriptions, access.LevelViewAll), "")
	for id, chat := range map[int64]string{1: "41", anna.Member: "42", bob.Member: "43"} {
		if err := s.App.Auth.SetTelegramChat(ctx, id, chat, ""); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.App.Auth.SetLanguage(ctx, anna.Member, i18n.RU); err != nil {
		t.Fatal(err)
	}
	startNotifyPipeline(t, s)

	if err := s.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := s.App.Events.Record(ctx, tx, events.Event{Type: "thing.flagged", Subject: events.Subject{Type: "thing", ID: "5"}, Actor: events.ActorSystem})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	s.WaitFor("2 telegram messages", func() bool { return len(f.Sent()) >= 2 })
	time.Sleep(50 * time.Millisecond)
	got := map[string]string{}
	for _, m := range f.Sent() {
		got[m.ChatID] = m.Text
	}
	if len(got) != 2 || got["41"] != "🔗 <b>thing:5 looks shared</b>" || got["42"] != "🔗 <b>thing:5: похоже, этим делятся</b>" {
		t.Fatalf("sent %v", got)
	}
}
