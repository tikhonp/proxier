package notify_test

import (
	"context"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

var (
	bg    = context.Background()
	owner = access.PresetOwner.Grant()
)

const (
	token    = "123456:TEST-token"
	chat     = "-1001"
	password = "correct horse battery"
)

type names struct {
	mu sync.Mutex
	by map[string]string
}

func (n *names) SubjectTypes() []string { return []string{"server"} }
func (n *names) NameSubjects(_ context.Context, _ string, ids []string) (map[string]ui.SubjectRef, error) {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := map[string]ui.SubjectRef{}
	for _, id := range ids {
		if name, ok := n.by[id]; ok {
			out[id] = ui.SubjectRef{Label: name, Href: "/servers/" + id}
		}
	}
	return out, nil
}
func (n *names) rename(id, name string) { n.mu.Lock(); n.by[id] = name; n.mu.Unlock() }

type owners struct {
	mu sync.Mutex
	by map[string]int64
}

func (o *owners) Owner(_ context.Context, s events.Subject) (int64, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	id, ok := o.by[s.String()]
	return id, ok, nil
}
func (o *owners) give(s events.Subject, m int64) { o.mu.Lock(); o.by[s.String()] = m; o.mu.Unlock() }

var testTypes = []events.Type{
	{Name: "test.server_down", Module: "test", Notify: true, Emoji: "🔴", Description: "A server is down."},
	{Name: "test.server_degraded", Module: "test", Emoji: "🟡", Description: "A server is degraded."},
	{Name: "test.custom", Module: "test", Notify: true, Emoji: "🧭", Description: "Rendered by its module."},
	{Name: "test.link_shared", Module: "subscriptions", Notify: true, Emoji: "🔗", Description: "A link looks shared."},
	{Name: "test.health", Module: "test", Notify: true, Emoji: "🟣", Description: "Grouped by state.",
		Group: func(p map[string]any) string { s, _ := p["to"].(string); return s }, GroupHref: "/servers"},
}

var testMessages = i18n.Messages{
	"notify.open":                      {EN: "Open in Proxier", RU: "Открыть в Proxier"},
	"notify.test.server_down":          {EN: "{subject} is down", RU: "{subject} недоступен"},
	"notify.test.server_down.body":     {EN: "Unreachable over SSH ({reason}).", RU: "Недоступен по SSH ({reason})."},
	"notify.test.server_degraded":      {EN: "{subject} is degraded", RU: "{subject} работает с перебоями"},
	"notify.auth.signed_in":            {EN: "Signed in from a new IP {ip}", RU: "Вход с нового адреса {ip}"},
	"notify.auth.locked":               {EN: "{failures} failed sign-ins from {ip}", RU: "Неудачных входов с {ip}: {failures}"},
	"notify.auth.password_changed":     {EN: "The admin password was changed", RU: "Пароль администратора изменён"},
	"notify.test.health":               {EN: "{subject} is {to}", RU: "{subject}: {to}"},
	"notify.test.link_shared":          {EN: "{subject} looks shared", RU: "{subject}: похоже, ссылкой делятся"},
	"notify.member.added":              {EN: "{username} was added", RU: "Добавлен участник {username}"},
	"notify.test.health.body":          {EN: "Because {why}.", RU: "Потому что {why}."},
	"notify.test.health.group.blocked": {EN: "{n} server is blocked|{n} servers are blocked", RU: "{n} сервер заблокирован|{n} сервера заблокированы|{n} серверов заблокированы"},
	"notify.group":                     {EN: "{n} notification|{n} notifications", RU: "{n} уведомление|{n} уведомления|{n} уведомлений"},
}

type Options struct{ NoDispatcher, NoJobs, NotSetUp bool }

type env struct {
	t      *testing.T
	h      *jobstest.Harness
	svc    *notify.Service
	auth   *auth.Service
	tg     *telegram.Fake
	ch     *telegram.Channel
	clk    *dbtest.Clock
	names  *names
	owners *owners
	base   *url.URL
	mark   int
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func newEnv(t *testing.T, o Options) *env {
	t.Helper()
	h, clk := jobstest.New(t), dbtest.NewClock(time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC))
	e := &env{t: t, h: h, clk: clk, names: &names{by: map[string]string{"12": "nl-2"}}, owners: &owners{by: map[string]int64{}}}
	must(t, h.Events.Declare(append(append([]events.Type(nil), testTypes...), append(auth.Events, notify.FailedEvent)...)...))
	must(t, h.Settings.Register(telegram.Section))
	cat := i18n.NewCatalog()
	must(t, cat.Add("test", testMessages))

	e.auth = auth.New(h.DB, h.Vault, h.Events, h.Settings)
	e.auth.Params = auth.Params{Memory: 1024, Time: 1, Threads: 1}
	must(t, e.auth.CreateFirstMember(bg, "admin", password))

	e.base, _ = url.Parse("https://proxier.test")
	e.svc = notify.New(h.DB, h.Events, cat, h.Sys, e.auth, h.Settings, e.base, dbtest.Discard)
	e.svc.Now = h.Clock.Now
	must(t, e.svc.AddNamer(e.names))
	e.svc.AddOwner(e.owners)
	must(t, h.Sys.Register("platform", e.svc.JobType()))

	e.tg = telegram.NewFake(t, token)
	e.tg.Now = clk.Now
	e.ch = telegram.NewChannel(h.Settings, nil, e.tg.URL())
	e.ch.Now = clk.Now
	e.ch.Sleep = func(_ context.Context, d time.Duration) error { clk.Advance(d); return nil }
	must(t, e.svc.AddChannel(e.ch))
	if !o.NotSetUp {
		e.configure()
	}
	if !o.NoDispatcher {
		e.startDispatcher()
	}
	if !o.NoJobs {
		h.Start(h.Sys)
	}
	return e
}

func (e *env) startDispatcher() {
	e.t.Helper()
	d := events.NewDispatcher(e.h.DB, dbtest.Discard)
	d.Poll = func() time.Duration { return 5 * time.Millisecond }
	must(e.t, d.Subscribe(e.svc.Subscriber()))
	ctx, cancel := context.WithCancel(bg)
	done := make(chan struct{})
	go func() { defer close(done); _ = d.Start(ctx) }()
	e.t.Cleanup(func() { cancel(); <-done })
	e.h.WaitFor("notifier cursor", func() bool {
		return e.count(`SELECT count(*) FROM event_cursors WHERE subscriber = ?`, notify.SubscriberName) == 1
	})
}

func (e *env) configure() {
	e.t.Helper()
	must(e.t, e.h.Settings.Set(bg, events.MemberActor(1), "telegram", map[string]string{"telegram.bot_token": token, "telegram.bot_username": "proxier_test_bot"}))
	must(e.t, e.auth.SetTelegramChat(bg, 1, chat, "alex"))
}

func (e *env) join(username string, g access.Grant, lang i18n.Lang, chatID string) int64 {
	e.t.Helper()
	id, setup, err := e.auth.AddMember(bg, auth.Session{MemberID: 1}, password, username, g)
	must(e.t, err)
	_, err = e.auth.CompleteSetup(bg, setup, password, lang, "192.0.2.1", "test")
	must(e.t, err)
	if chatID != "" {
		must(e.t, e.auth.SetTelegramChat(bg, id, chatID, username))
	}
	return id
}

func (e *env) sync()  { e.t.Helper(); e.settle(); e.h.Drain() }
func (e *env) fresh() { e.t.Helper(); e.sync(); e.mark = len(e.tg.Sent()) }
func (e *env) to(chatID string) (out []telegram.Sent) {
	for _, m := range e.tg.Sent()[e.mark:] {
		if m.ChatID == chatID {
			out = append(out, m)
		}
	}
	return out
}
func (e *env) record(typ string, subject events.Subject, payload map[string]any) (id int64) {
	e.t.Helper()
	must(e.t, e.h.DB.Write(bg, func(tx *sqlx.Tx) (err error) {
		id, err = e.h.Events.Record(bg, tx, events.Event{Type: typ, Subject: subject, Actor: events.ActorSystem, Payload: payload})
		return err
	}))
	return id
}
func (e *env) health(id, to string) int64 {
	return e.record("test.health", events.Subject{Type: "server", ID: id}, map[string]any{"to": to, "why": "tcp"})
}
func (e *env) down(id string) int64 {
	return e.record("test.server_down", events.Subject{Type: "server", ID: id}, map[string]any{"reason": "timeout"})
}
func (e *env) settle() {
	e.t.Helper()
	e.h.WaitFor("notifier catch up", func() bool {
		var behind int
		return e.h.DB.R.Get(&behind, `SELECT (SELECT COALESCE(MAX(id), 0) FROM events) - last_event_id FROM event_cursors WHERE subscriber = ?`, notify.SubscriberName) == nil && behind == 0
	})
}
func (e *env) sent(n int) []telegram.Sent {
	e.t.Helper()
	e.h.WaitFor("messages sent", func() bool { return len(e.tg.Sent()) >= e.mark+n })
	return e.tg.Sent()[e.mark:]
}
func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	return dbtest.Count(e.t, e.h.DB, q, args...)
}
func (e *env) exhaust() {
	e.t.Helper()
	for range 4 {
		e.h.Drain()
		e.h.Clock.Advance(6 * time.Minute)
	}
	e.h.Drain()
}

type customRenderer struct{}

func (customRenderer) RenderNotification(_ context.Context, ev events.Event, loc *i18n.Localizer) (notify.Message, bool, error) {
	if ev.Type != "test.custom" {
		return notify.Message{}, false, nil
	}
	return notify.Message{Title: "Custom <" + string(loc.Lang) + ">", Body: "by the module"}, true, nil
}

func TestNotifierBehavior(t *testing.T) {
	t.Run("render, language, NotifyIf, rule off, and custom renderer", func(t *testing.T) {
		e := newEnv(t, Options{NoDispatcher: true})
		must(t, e.svc.AddRenderer("test", customRenderer{}))
		e.startDispatcher()

		e.down("12")
		e.sync()
		if m := e.sent(1)[0]; m.Text != "🔴 <b>nl-2 is down</b>\nUnreachable over SSH (timeout)." || m.ChatID != chat ||
			m.ParseMode != "HTML" || !m.PreviewsOff || m.ButtonText != "Open in Proxier" || m.ButtonURL != "https://proxier.test/servers/12" ||
			e.count(`SELECT count(*) FROM notifications WHERE state = 'sent' AND attempts = 1`) != 1 {
			t.Fatalf("%+v", m)
		}

		e.fresh()
		e.record("test.custom", events.Subject{Type: "server", ID: "12"}, nil)
		e.settle()
		if m := e.sent(1)[0]; m.Text != "🧭 <b>Custom &lt;en&gt;</b>\nby the module" || m.ButtonText != "Open in Proxier" || m.ButtonURL != "https://proxier.test/servers/12" {
			t.Fatalf("custom: %+v", m)
		}

		must(t, e.auth.SetLanguage(bg, 1, i18n.RU))
		e.fresh()
		e.down("12")
		e.settle()
		if ru := e.sent(1)[0]; ru.Text != "🔴 <b>nl-2 недоступен</b>\nНедоступен по SSH (timeout)." || ru.ButtonText != "Открыть в Proxier" {
			t.Fatalf("ru: %+v", ru)
		}
		must(t, e.auth.SetLanguage(bg, 1, i18n.EN))

		e.fresh()
		admin := events.Subject{Type: "admin", ID: "1"}
		e.record("auth.signed_in", admin, map[string]any{"ip": "198.51.100.4", "user_agent": "x", "new_ip": false})
		e.sync()
		if len(e.sent(0)) != 0 {
			t.Fatal("known IP notified")
		}
		e.record("auth.signed_in", admin, map[string]any{"ip": "203.0.113.7", "user_agent": "x", "new_ip": true})
		e.settle()
		if s := e.sent(1)[0]; !strings.Contains(s.Text, "203.0.113.7") || !strings.HasPrefix(s.Text, "🔐") || s.ButtonURL != "https://proxier.test/settings/security" {
			t.Fatalf("new IP: %+v", s)
		}

		must(t, e.svc.SetRule(bg, 1, owner, "test.server_down", false))
		e.fresh()
		id := e.down("12")
		e.record("test.server_degraded", events.Subject{Type: "server", ID: "12"}, nil)
		e.sync()
		if len(e.sent(0)) != 0 {
			t.Fatal("rule-off event notified")
		}
		if list, err := events.List(bg, e.h.DB.R, events.Filter{Type: "test.server_down", Limit: 1}); err != nil || len(list) != 1 || list[0].ID != id {
			t.Fatalf("activity missing: %v %v", list, err)
		}
	})

	t.Run("dedup, queue-time render + rebased URL, unconfigured no-backlog", func(t *testing.T) {
		e := newEnv(t, Options{NoDispatcher: true})
		id := e.down("12")
		evs, err := events.After(bg, e.h.DB.R, id-1, 10)
		must(t, err)
		for range 2 {
			must(t, e.h.DB.Write(bg, func(tx *sqlx.Tx) error { return e.svc.Subscriber().Handle(bg, tx, evs[0]) }))
		}
		e.h.Drain()
		if len(e.sent(1)) != 1 || e.count(`SELECT count(*) FROM notifications`) != 1 || e.count(`SELECT count(*) FROM jobs WHERE type = 'platform.notify'`) != 1 {
			t.Fatal("duplicate delivery produced duplicates")
		}

		e2 := newEnv(t, Options{NoJobs: true})
		e2.down("12")
		e2.settle()
		e2.names.rename("12", "nl-2-renamed")
		e2.base.Host = "new.example"
		e2.h.Start(e2.h.Sys)
		if got := e2.sent(1)[0]; !strings.Contains(got.Text, "nl-2 is down") || strings.Contains(got.Text, "renamed") || got.ButtonURL != "https://new.example/servers/12" {
			t.Fatalf("%+v", got)
		}

		e3 := newEnv(t, Options{NotSetUp: true})
		if ok, err := e3.svc.Configured(bg); err != nil || ok {
			t.Fatalf("configured: %v %v", ok, err)
		}
		e3.down("12")
		e3.sync()
		if e3.count(`SELECT count(*) FROM notifications`) != 0 {
			t.Fatal("queued while unconfigured")
		}
		e3.configure()
		e3.sync()
		if len(e3.tg.Sent()) != 0 {
			t.Fatal("sent backlog")
		}
		e3.down("12")
		e3.settle()
		if len(e3.sent(1)) != 1 {
			t.Fatal("did not send after configure")
		}
	})
}
