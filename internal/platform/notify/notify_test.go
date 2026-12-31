package notify_test

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

const (
	token, chat, password                    = "123456:TEST-token", "-1001", "correct horse battery"
	annaChat, borisChat, carolChat, daveChat = "201", "202", "203", "204"
)

var (
	bg            = context.Background()
	owner         = access.PresetOwner.Grant()
	subsOwn       = access.Grant{}.With(access.Subscriptions, access.LevelOwn)
	subsManageAll = access.Grant{}.With(access.Subscriptions, access.LevelManageAll)
	subsViewAll   = access.Grant{}.With(access.Subscriptions, access.LevelViewAll)
	serversManage = access.Grant{}.With(access.Servers, access.LevelManage)

	testTypes = []events.Type{
		{Name: "test.server_down", Module: "test", Notify: true, Emoji: "🔴", Description: "A server is down."},
		{Name: "test.server_degraded", Module: "test", Emoji: "🟡", Description: "A server is degraded."},
		{Name: "test.custom", Module: "test", Notify: true, Emoji: "🧭", Description: "Rendered by its module."},
		{Name: "test.link_shared", Module: "subscriptions", Notify: true, Emoji: "🔗", Description: "A link looks shared."},
		{Name: "test.health", Module: "test", Notify: true, Emoji: "🟣", Description: "Grouped by state.",
			Group: func(p map[string]any) string { s, _ := p["to"].(string); return s }, GroupHref: "/servers"},
	}
	testMessages = i18n.Messages{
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
)

func must1[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

type hooks struct {
	mu     sync.Mutex
	names  map[string]string
	owners map[string]int64
}

func (h *hooks) SubjectTypes() []string { return []string{"server"} }
func (h *hooks) NameSubjects(_ context.Context, _ string, ids []string) (map[string]ui.SubjectRef, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := map[string]ui.SubjectRef{}
	for _, id := range ids {
		if name, ok := h.names[id]; ok {
			out[id] = ui.SubjectRef{Label: name, Href: "/servers/" + id}
		}
	}
	return out, nil
}
func (h *hooks) Owner(_ context.Context, s events.Subject) (int64, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id, ok := h.owners[s.String()]
	return id, ok, nil
}
func (h *hooks) rename(id, name string)         { h.mu.Lock(); h.names[id] = name; h.mu.Unlock() }
func (h *hooks) give(s events.Subject, m int64) { h.mu.Lock(); h.owners[s.String()] = m; h.mu.Unlock() }
func (*hooks) RenderNotification(_ context.Context, ev events.Event, loc *i18n.Localizer) (notify.Message, bool, error) {
	if ev.Type != "test.custom" {
		return notify.Message{}, false, nil
	}
	return notify.Message{Title: "Custom <" + string(loc.Lang) + ">", Body: "by the module"}, true, nil
}

type Options struct{ NoDispatcher, NoJobs, NotSetUp bool }

type env struct {
	t     *testing.T
	h     *jobstest.Harness
	svc   *notify.Service
	auth  *auth.Service
	tg    *telegram.Fake
	ch    *telegram.Channel
	clk   *dbtest.Clock
	hooks *hooks
	base  *url.URL
	mark  int
}

func (e *env) must(err error) { e.t.Helper(); e.check(err == nil, "%v", err) }
func (e *env) check(ok bool, msg string, args ...any) {
	e.t.Helper()
	if !ok {
		e.t.Fatalf(msg, args...)
	}
}

func newEnv(t *testing.T, o Options) *env {
	t.Helper()
	h, clk := jobstest.New(t), dbtest.NewClock(time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC))
	e := &env{t: t, h: h, clk: clk, hooks: &hooks{names: map[string]string{"12": "nl-2"}, owners: map[string]int64{}}}
	cat := i18n.NewCatalog()
	e.must(errors.Join(h.Events.Declare(append(append([]events.Type(nil), testTypes...), append(auth.Events, notify.FailedEvent)...)...),
		h.Settings.Register(telegram.Section), cat.Add("test", testMessages)))
	e.auth = auth.New(h.DB, h.Vault, h.Events, h.Settings)
	e.auth.Params = auth.Params{Memory: 1024, Time: 1, Threads: 1}
	e.must(e.auth.CreateFirstMember(bg, "admin", password))
	e.base, _ = url.Parse("https://proxier.test")
	e.svc = notify.New(h.DB, h.Events, cat, h.Sys, e.auth, h.Settings, e.base, dbtest.Discard)
	e.svc.Now = h.Clock.Now
	e.svc.AddOwner(e.hooks)
	e.tg = telegram.NewFake(t, token)
	e.tg.Now = clk.Now
	e.ch = telegram.NewChannel(h.Settings, nil, e.tg.URL())
	e.ch.Now = clk.Now
	e.ch.Sleep = func(_ context.Context, d time.Duration) error { clk.Advance(d); return nil }
	e.must(errors.Join(e.svc.AddNamer(e.hooks), h.Sys.Register("platform", e.svc.JobType()), e.svc.AddChannel(e.ch)))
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
	e.must(d.Subscribe(e.svc.Subscriber()))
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
	e.must(e.h.Settings.Set(bg, events.MemberActor(1), "telegram", map[string]string{"telegram.bot_token": token, "telegram.bot_username": "proxier_test_bot"}))
	e.must(e.auth.SetTelegramChat(bg, 1, chat, "alex"))
}
func (e *env) join(username string, g access.Grant, lang i18n.Lang, chatID string) int64 {
	e.t.Helper()
	id, setup, err := e.auth.AddMember(bg, auth.Session{MemberID: 1}, password, username, g)
	e.must(err)
	_, err = e.auth.CompleteSetup(bg, setup, password, lang, "192.0.2.1", "test")
	e.must(err)
	if chatID != "" {
		e.must(e.auth.SetTelegramChat(bg, id, chatID, username))
	}
	return id
}
func (e *env) sync()  { e.t.Helper(); e.settle(); e.h.Drain() }
func (e *env) fresh() { e.t.Helper(); e.sync(); e.mark = len(e.tg.Sent()) }
func (e *env) advanceGroup() {
	e.t.Helper()
	e.settle()
	e.h.Clock.Advance(notify.GroupWindow)
	e.h.Drain()
}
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
	e.must(e.h.DB.Write(bg, func(tx *sqlx.Tx) (err error) {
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
func (e *env) count(q string, a ...any) int { e.t.Helper(); return dbtest.Count(e.t, e.h.DB, q, a...) }
func (e *env) failed(member int64, back time.Duration) []notify.Notification {
	e.t.Helper()
	return must1(e.svc.Failed(bg, member, e.h.Clock.Now().Add(-back), 10))(e.t)
}
func (e *env) exhaust() {
	e.t.Helper()
	for range 4 {
		e.h.Drain()
		e.h.Clock.Advance(6 * time.Minute)
	}
	e.h.Drain()
}
func (e *env) jobAttempt() (jobs.State, int, time.Time) {
	var st string
	var att int
	var ra db.Time
	if e.h.DB.R.QueryRowx(`SELECT state, attempt, run_after FROM jobs WHERE type = 'platform.notify' ORDER BY id LIMIT 1`).Scan(&st, &att, &ra) != nil {
		return "", 0, time.Time{}
	}
	return jobs.State(st), att, ra.Time
}
func link(id string) events.Subject { return events.Subject{Type: "link", ID: id} }

func TestNotifierBehavior(t *testing.T) {
	t.Run("render, language, NotifyIf, rule off, custom renderer", func(t *testing.T) {
		e := newEnv(t, Options{NoDispatcher: true})
		e.must(e.svc.AddRenderer("test", e.hooks))
		e.startDispatcher()
		e.down("12")
		e.sync()
		m := e.sent(1)[0]
		e.check(m.Text == "🔴 <b>nl-2 is down</b>\nUnreachable over SSH (timeout)." && m.ChatID == chat && m.ParseMode == "HTML" &&
			m.PreviewsOff && m.ButtonText == "Open in Proxier" && m.ButtonURL == "https://proxier.test/servers/12" &&
			e.count(`SELECT count(*) FROM notifications WHERE state = 'sent' AND attempts = 1`) == 1, "%+v", m)

		e.fresh()
		e.record("test.custom", events.Subject{Type: "server", ID: "12"}, nil)
		e.settle()
		cm := e.sent(1)[0]
		e.check(cm.Text == "🧭 <b>Custom &lt;en&gt;</b>\nby the module" && cm.ButtonText == "Open in Proxier" && cm.ButtonURL == "https://proxier.test/servers/12", "custom: %+v", cm)

		e.must(e.auth.SetLanguage(bg, 1, i18n.RU))
		e.fresh()
		e.down("12")
		e.settle()
		ru := e.sent(1)[0]
		e.check(ru.Text == "🔴 <b>nl-2 недоступен</b>\nНедоступен по SSH (timeout)." && ru.ButtonText == "Открыть в Proxier", "ru: %+v", ru)
		e.must(e.auth.SetLanguage(bg, 1, i18n.EN))

		e.fresh()
		admin := events.Subject{Type: "admin", ID: "1"}
		e.record("auth.signed_in", admin, map[string]any{"ip": "198.51.100.4", "user_agent": "x", "new_ip": false})
		e.sync()
		e.check(len(e.sent(0)) == 0, "known IP notified")
		e.record("auth.signed_in", admin, map[string]any{"ip": "203.0.113.7", "user_agent": "x", "new_ip": true})
		e.settle()
		s := e.sent(1)[0]
		e.check(strings.Contains(s.Text, "203.0.113.7") && strings.HasPrefix(s.Text, "🔐") && s.ButtonURL == "https://proxier.test/settings/security", "new IP: %+v", s)

		e.must(e.svc.SetRule(bg, 1, owner, "test.server_down", false))
		e.fresh()
		id := e.down("12")
		e.record("test.server_degraded", events.Subject{Type: "server", ID: "12"}, nil)
		e.sync()
		list := must1(events.List(bg, e.h.DB.R, events.Filter{Type: "test.server_down", Limit: 1}))(t)
		e.check(len(e.sent(0)) == 0 && len(list) == 1 && list[0].ID == id, "rule off")
	})

	t.Run("dedup, queue-time render + rebased URL, unconfigured no-backlog", func(t *testing.T) {
		e := newEnv(t, Options{NoDispatcher: true})
		id := e.down("12")
		evs := must1(events.After(bg, e.h.DB.R, id-1, 10))(t)
		for range 2 {
			e.must(e.h.DB.Write(bg, func(tx *sqlx.Tx) error { return e.svc.Subscriber().Handle(bg, tx, evs[0]) }))
		}
		e.h.Drain()
		e.check(len(e.sent(1)) == 1 && e.count(`SELECT count(*) FROM notifications`) == 1 && e.count(`SELECT count(*) FROM jobs WHERE type = 'platform.notify'`) == 1, "dedup")

		e2 := newEnv(t, Options{NoJobs: true})
		e2.down("12")
		e2.settle()
		e2.hooks.rename("12", "nl-2-renamed")
		e2.base.Host = "new.example"
		e2.h.Start(e2.h.Sys)
		got := e2.sent(1)[0]
		e2.check(strings.Contains(got.Text, "nl-2 is down") && !strings.Contains(got.Text, "renamed") && got.ButtonURL == "https://new.example/servers/12", "%+v", got)

		e3 := newEnv(t, Options{NotSetUp: true})
		e3.check(!must1(e3.svc.Configured(bg))(t), "configured")
		e3.down("12")
		e3.sync()
		e3.check(e3.count(`SELECT count(*) FROM notifications`) == 0, "queued while unconfigured")
		e3.configure()
		e3.sync()
		e3.check(len(e3.tg.Sent()) == 0, "sent backlog")
		e3.down("12")
		e3.settle()
		e3.check(len(e3.sent(1)) == 1, "did not send after configure")
	})
}

// Older retries kept their group key and left job_id unchanged until send.
func (e *env) legacyRetry(id int64) int64 {
	e.t.Helper()
	sys, delivery := e.h.NewSystem(), e.svc.JobType()
	delivery.OnRetry = nil
	e.must(sys.Register("platform", delivery))
	retry := must1(sys.Retry(bg, id, "admin"))(e.t)
	dbtest.MustExec(e.t, e.h.DB, `UPDATE jobs SET coalescing_key = (SELECT coalescing_key FROM jobs WHERE id = ?) WHERE id = ?`, id, retry)
	return retry
}

func TestRetentionWhileRetryingAGroup(t *testing.T) {
	e := newEnv(t, Options{NoJobs: true})
	e.tg.SetDown(true)
	e.health("12", "blocked")
	e.health("13", "blocked")
	e.settle()
	e.h.Clock.Advance(notify.GroupWindow)
	stop := e.h.Start(e.h.Sys)
	e.exhaust()
	stop()
	failed := e.failed(1, time.Hour)
	e.check(len(failed) == 2, "expected two failed notifications")

	original := failed[0].JobID
	first := e.legacyRetry(original)
	_, err := e.h.Sys.Retry(bg, original, "admin")
	e.check(errors.Is(err, jobs.ErrNotRetryable), "competing retry: %v", err)
	e.must(e.h.Sys.Cancel(bg, first, "admin"))

	// The next retry grew before it was cancelled.
	legacy := e.legacyRetry(first)
	e.health("14", "blocked")
	e.settle()
	e.h.Clock.Advance(jobs.NotificationRetention)
	e.must(e.h.Sys.Cancel(bg, legacy, "admin"))
	e.check(e.count(`SELECT count(*) FROM notifications WHERE job_id = ? AND state = 'failed'`, legacy) == 3, "cancellation split a group")

	// Before the upgrade the two oldest messages still pointed to the original job.
	dbtest.MustExec(t, e.h.DB, `UPDATE notifications SET job_id = ? WHERE id IN (?, ?)`, original, failed[0].ID, failed[1].ID)
	e.check(must1(e.h.Sys.PruneNotifications(bg))(t) == 0, "cleanup split a failed group")
	_, err = e.h.Sys.Retry(bg, original, "admin")
	e.check(errors.Is(err, jobs.ErrNotRetryable), "original job reclaimed part of the group: %v", err)

	// A new group with the same key must wait in its own window.
	e.health("15", "blocked")
	e.settle()
	e.must(e.svc.Retry(bg, 1, failed[0].ID))
	retry := must1(db.Get[int64](bg, e.h.DB.R, `SELECT id FROM jobs WHERE retry_of = ?`, legacy))(t)
	e.check(e.count(`SELECT count(*) FROM notifications WHERE job_id = ? AND state = 'queued'`, retry) == 3, "retry left failed messages behind")
	e.h.Clock.Advance(time.Millisecond)
	e.check(must1(e.h.Sys.PruneNotifications(bg))(t) == 0, "cleanup removed a queued retry")

	e.tg.SetDown(false)
	e.h.Start(e.h.Sys)
	e.h.Drain()
	sent := e.tg.Sent()
	e.check(e.h.State(retry) == jobs.Succeeded && len(sent) == 1 && strings.Contains(sent[0].Text, "3 servers are blocked"), "retry sent %v", sent)
	e.check(must1(e.h.Sys.PruneNotifications(bg))(t) == 3 && e.count(`SELECT count(*) FROM notifications WHERE state = 'queued'`) == 1, "cleanup should leave only the new group")
}

func TestRetentionBeforeRetryStarts(t *testing.T) {
	e := newEnv(t, Options{NoJobs: true})
	e.down("12")
	e.health("13", "blocked")
	e.health("14", "blocked")
	e.settle()
	for _, id := range must1(db.Select[int64](bg, e.h.DB.R, `SELECT DISTINCT job_id FROM notifications`))(t) {
		e.must(e.h.Sys.Cancel(bg, id, "admin"))
		e.legacyRetry(id)
	}
	e.h.Clock.Advance(jobs.NotificationRetention + time.Hour)
	e.check(must1(e.h.Sys.PruneJobs(bg))(t) == 2, "original delivery jobs still present")
	for _, state := range []jobs.State{jobs.Queued, jobs.Running, jobs.Interrupted} {
		dbtest.MustExec(t, e.h.DB, `UPDATE jobs SET state = ? WHERE queue = 'notify'`, state)
		e.check(must1(e.h.Sys.PruneNotifications(bg))(t) == 0, "cleanup removed a %s retry", state)
	}
	e.h.Start(e.h.Sys)
	e.h.Drain()
	e.check(len(e.tg.Sent()) == 2 && e.count(`SELECT count(*) FROM notifications WHERE state = 'sent'`) == 3, "retries did not resume")
}

func TestCancelAfterSendKeepsNotificationSent(t *testing.T) {
	e := newEnv(t, Options{NoJobs: true})
	e.health("12", "blocked")
	e.settle()
	e.h.Clock.Advance(notify.GroupWindow)
	stop := e.h.Start(e.h.Sys)
	e.h.Drain()
	stop()
	// The worker stopped after saving the send step but before finishing the job.
	id := must1(db.Get[int64](bg, e.h.DB.R, `SELECT job_id FROM notifications`))(t)
	dbtest.MustExec(t, e.h.DB, `UPDATE jobs SET state = 'interrupted', finished_at = NULL WHERE id = ?`, id)
	e.must(e.h.Sys.Cancel(bg, id, "admin"))
	e.check(e.count(`SELECT count(*) FROM notifications WHERE state = 'sent'`) == 1 &&
		e.count(`SELECT count(*) FROM events WHERE type = 'notification.failed'`) == 0, "cancellation reported a delivered message as failed")
	_, err := e.h.Sys.Retry(bg, id, "admin")
	e.check(errors.Is(err, jobs.ErrNotRetryable), "retried a sent message: %v", err)

	// Older workers marked the delivery failed but left its send time intact.
	dbtest.MustExec(t, e.h.DB, `UPDATE notifications SET state = 'failed'`)
	_, err = e.h.Sys.Retry(bg, id, "admin")
	e.check(errors.Is(err, jobs.ErrNotRetryable), "retried a completed send: %v", err)

	// A retry could inherit the completed send and then gain a new member.
	retry := e.legacyRetry(id)
	dbtest.MustExec(t, e.h.DB, `UPDATE job_steps SET state = 'succeeded', carried_from = ? WHERE job_id = ?`, id, retry)
	e.health("13", "blocked")
	e.settle()
	e.h.Clock.Advance(notify.GroupWindow)
	e.h.Start(e.h.Sys)
	e.h.Drain()
	e.check(e.h.State(retry) == jobs.Succeeded && len(e.tg.Sent()) == 2 &&
		e.count(`SELECT count(*) FROM notifications WHERE state = 'sent' AND attempts = 1`) == 2, "legacy retry skipped or repeated a send")
}

func TestDeliveryGroupingRecipientsAndRules(t *testing.T) {
	t.Run("pacing, 429 defer, outage, recovery, retry, and grouping", func(t *testing.T) {
		e := newEnv(t, Options{})
		for i := range 30 {
			id := string(rune('a' + i))
			e.hooks.rename(id, "srv-"+id)
			e.down(id)
		}
		got := e.sent(30)
		for i, m := range got {
			e.check((i == 0 || m.At.Sub(got[i-1].At) >= time.Second) && strings.Contains(m.Text, "srv-"+string(rune('a'+i))+" is down"), "msg %d: %+v", i, m)
		}

		e2 := newEnv(t, Options{})
		e2.tg.FailNext(telegram.Failure{Code: 429, Description: "Too Many Requests: retry after 20", RetryAfter: 20})
		e2.down("12")
		e2.h.WaitFor("deferred", func() bool { st, _, _ := e2.jobAttempt(); return st == jobs.Queued && len(e2.tg.Calls()) > 0 })
		_, _, ra := e2.jobAttempt()
		e2.check(ra.Sub(e2.h.Clock.Now()) == 20*time.Second && len(e2.tg.Sent()) == 0, "429 wait")
		e2.h.Clock.Advance(20 * time.Second)
		e2.sent(1)
		e2.h.Drain()
		_, att, _ := e2.jobAttempt()
		e2.check(att == 1 && e2.count(`SELECT count(*) FROM notifications WHERE state = 'sent' AND attempts = 1`) == 1, "deferred attempt counted")

		e3 := newEnv(t, Options{})
		e3.tg.SetDown(true)
		first := e3.down("12")
		e3.settle()
		e3.exhaust()
		e3.sync()
		failed := e3.failed(1, time.Hour)
		evs := must1(events.List(bg, e3.h.DB.R, events.Filter{Type: "notification.failed", Limit: 10}))(t)
		e3.check(len(failed) == 1 && failed[0].EventID == first && failed[0].Attempts == 4 && failed[0].LastError != "" && must1(e3.svc.LatestFailed(bg, 1))(t) &&
			len(evs) == 1 && evs[0].Subject == (events.Subject{Type: "event", ID: strconv.FormatInt(first, 10)}) &&
			evs[0].Payload["channel"] == "telegram" && e3.count(`SELECT count(*) FROM events WHERE type = 'job.failed'`) == 0 && e3.count(`SELECT count(*) FROM notifications`) == 1, "outage")
		e3.tg.SetDown(false)
		e3.hooks.rename("13", "nl-3")
		e3.down("13")
		e3.check(strings.Contains(e3.sent(1)[0].Text, "nl-3"), "recovery")
		e3.h.Drain()
		e3.check(!must1(e3.svc.LatestFailed(bg, 1))(t), "warning not cleared")
		e3.must(e3.svc.Retry(bg, 1, failed[0].ID))
		e3.check(strings.Contains(e3.sent(2)[1].Text, "nl-2 is down"), "retry")
		e3.h.Drain()
		e3.check(e3.count(`SELECT count(*) FROM notifications WHERE state = 'sent'`) == 2, "retry sent")

		e4 := newEnv(t, Options{})
		e4.hooks.rename("13", "de-1")
		e4.hooks.rename("14", "fi-1")
		e4.health("12", "blocked")
		e4.health("13", "blocked")
		e4.health("14", "down")
		e4.sync()
		e4.check(len(e4.tg.Sent()) == 0, "sent inside window")
		e4.health("14", "blocked")
		e4.advanceGroup()
		var group, lone telegram.Sent
		for _, m := range e4.sent(2) {
			if strings.Contains(m.Text, "servers are blocked") {
				group = m
			} else {
				lone = m
			}
		}
		e4.check(group.Text == "🟣 <b>3 servers are blocked</b>\nnl-2 is blocked: Because tcp.\nde-1 is blocked: Because tcp.\nfi-1 is blocked: Because tcp." &&
			group.ButtonURL == "https://proxier.test/servers" && lone.Text == "🟣 <b>fi-1 is down</b>\nBecause tcp." &&
			e4.count(`SELECT count(*) FROM notifications WHERE state = 'sent' AND attempts = 1`) == 4, "group=%+v lone=%+v", group, lone)
		e4.health("12", "blocked")
		e4.advanceGroup()
		e4.check(strings.HasPrefix(e4.sent(3)[2].Text, "🟣 <b>nl-2 is blocked</b>"), "lone group")

		e5 := newEnv(t, Options{})
		e5.hooks.rename("13", "de-1")
		e5.tg.SetDown(true)
		e5.health("12", "blocked")
		e5.health("13", "blocked")
		e5.settle()
		e5.h.Clock.Advance(notify.GroupWindow)
		e5.exhaust()
		failed = e5.failed(1, notify.GroupWindow*100)
		e5.check(len(failed) == 2 && e5.count(`SELECT count(*) FROM notifications WHERE state = 'failed' AND attempts = 4`) == 2, "group fail")
		e5.tg.SetDown(false)
		e5.must(e5.svc.Retry(bg, 1, failed[1].ID))
		e5.check(strings.HasPrefix(e5.sent(1)[0].Text, "🟣 <b>2 servers are blocked</b>"), "group retry")
		e5.h.Drain()
		e5.check(e5.count(`SELECT count(*) FROM notifications WHERE state = 'sent'`) == 2, "group marked sent")
	})

	t.Run("audience routing, per-recipient groups, isolated failure, removal, rules", func(t *testing.T) {
		e := newEnv(t, Options{})
		anna := e.join("anna", subsOwn, i18n.EN, annaChat)
		e.join("boris", subsManageAll, i18n.EN, borisChat)
		e.join("carol", subsViewAll, i18n.EN, carolChat)
		dave := e.join("dave", serversManage, i18n.RU, daveChat)
		erin := e.join("erin", subsManageAll, i18n.EN, "205")
		e.must(e.svc.SetRule(bg, erin, subsManageAll, "test.link_shared", false))
		e.join("nochat", serversManage, i18n.EN, "")
		e.hooks.give(link("5"), anna)
		e.hooks.give(link("6"), 1)

		e.fresh()
		e.record("test.link_shared", link("5"), nil)
		e.sync()
		got := map[string]int{}
		for _, m := range e.sent(0) {
			got[m.ChatID]++
		}
		e.check(maps.Equal(got, map[string]int{chat: 1, annaChat: 1, borisChat: 1}), "link 5: %v", got)

		e.fresh()
		e.record("test.link_shared", link("6"), nil)
		e.sync()
		e.check(len(e.to(annaChat)) == 0 && len(e.to(chat)) == 1, "link 6")

		e.fresh()
		e.record(auth.SignedInEvent, auth.MemberSubject(anna), map[string]any{"ip": "203.0.113.7", "user_agent": "x", "new_ip": true})
		e.sync()
		msgs := e.sent(1)
		e.check(len(msgs) == 1 && msgs[0].ChatID == annaChat && strings.Contains(msgs[0].Text, "203.0.113.7"), "new IP")

		e.fresh()
		e.record("member.added", auth.MemberSubject(9), map[string]any{"username": "zoe", "access": "viewer"})
		e.down("12")
		e.sync()
		e.check(len(e.to(chat)) == 2 && strings.Contains(e.to(chat)[0].Text, "zoe was added") &&
			e.to(chat)[1].Text == "🔴 <b>nl-2 is down</b>\nUnreachable over SSH (timeout)." &&
			len(e.to(daveChat)) == 1 && e.to(daveChat)[0].Text == "🔴 <b>nl-2 недоступен</b>\nНедоступен по SSH (timeout)." &&
			e.to(daveChat)[0].ButtonText == "Открыть в Proxier" && e.count(`SELECT count(*) FROM notifications WHERE state != 'sent'`) == 0, "owner/dave")

		e.fresh()
		e.health("12", "blocked")
		e.health("13", "blocked")
		e.advanceGroup()
		e.check(strings.Contains(e.to(chat)[0].Text, "2 servers are blocked") && strings.Contains(e.to(daveChat)[0].Text, "2 сервера заблокированы"), "lang groups")

		e.fresh()
		e.tg.Block(daveChat)
		e.down("12")
		e.settle()
		e.exhaust()
		failed := e.failed(dave, time.Hour)
		e.check(len(failed) == 1 && failed[0].Attempts == 4 && len(e.failed(1, time.Hour)) == 0 &&
			!must1(e.svc.LatestFailed(bg, 1))(t) && must1(e.svc.LatestFailed(bg, dave))(t) && len(e.to(chat)) == 1 &&
			e.svc.Retry(bg, 1, failed[0].ID) == notify.ErrNotFailed, "isolated fail")
		e.tg.Unblock(daveChat)
		e.must(e.svc.Retry(bg, dave, failed[0].ID))
		e.h.Drain()
		e.check(len(e.to(daveChat)) == 1 && len(e.to(chat)) == 1, "after retry")

		e2 := newEnv(t, Options{NoJobs: true})
		anna2 := e2.join("anna", serversManage, i18n.EN, annaChat)
		e2.down("12")
		e2.settle()
		queued := e2.count(`SELECT count(*) FROM notifications WHERE member_id = ?`, anna2)
		e2.check(queued > 0, "nothing queued")
		_, err := e2.auth.RemoveMember(bg, 1, anna2)
		e2.must(err)
		later := e2.down("13")
		e2.record("test.link_shared", auth.MemberSubject(anna2), nil)
		e2.settle()
		e2.h.Start(e2.h.Sys)
		e2.exhaust()
		e2.settle()
		e2.check(len(e2.to(annaChat)) == 0 && len(e2.to(chat)) >= 3 &&
			e2.count(`SELECT count(*) FROM notifications WHERE member_id = ? AND state = 'failed'`, anna2) == queued &&
			e2.count(`SELECT count(*) FROM notifications WHERE member_id = ? AND event_id >= ?`, anna2, later) == 0, "removed member")

		rows := func() int { return e2.count(`SELECT count(*) FROM notification_rules WHERE member_id = 1`) }
		changed := func() int {
			return e2.count(`SELECT count(*) FROM events WHERE type = 'member.notifications_changed' AND subject_type = 'member' AND subject_id = '1' AND actor = 'member:1' AND json_extract(payload, '$.keys') LIKE 'notifications.%'`)
		}
		e2.must(e2.svc.SetRule(bg, 1, owner, "test.server_down", true))
		e2.check(rows() == 0 && changed() == 0, "no-op")
		e2.must(e2.svc.SetRule(bg, 1, owner, "test.server_down", false))
		e2.must(e2.svc.SetRule(bg, 1, owner, "test.server_degraded", true))
		e2.check(rows() == 2 && changed() == 2, "non-default")
		e2.must(e2.svc.SetRule(bg, 1, owner, "test.server_down", true))
		e2.must(e2.svc.SetRule(bg, 1, owner, "test.server_degraded", false))
		e2.check(rows() == 0 && changed() == 4, "restored")
		for _, bad := range []string{"no.such_type", "notification.failed"} {
			e2.check(errors.Is(e2.svc.SetRule(bg, 1, owner, bad, true), notify.ErrUnknownRule), "%s", bad)
		}

		sub := e2.join("sub", subsOwn, i18n.EN, "")
		e2.must(e2.svc.SetRule(bg, sub, subsOwn, "test.link_shared", false))
		for _, r := range must1(e2.svc.Rules(bg, 1, owner))(t) {
			e2.check(!strings.HasPrefix(r.Type.Name, "notification.") && (r.Type.Name != "test.link_shared" || r.Enabled), "owner rule: %+v", r)
		}
		byName := map[string]bool{}
		for _, r := range must1(e2.svc.Rules(bg, sub, subsOwn))(t) {
			byName[r.Type.Name] = r.Enabled
		}
		for name, want := range map[string]bool{"test.link_shared": false, "auth.signed_in": true, "auth.password_changed": true} {
			on, ok := byName[name]
			e2.check(ok && on == want, "sub %s: %v %v", name, ok, on)
		}
		for _, hidden := range []string{"test.server_down", "member.added", "auth.locked"} {
			_, ok := byName[hidden]
			e2.check(!ok, "sub has %s", hidden)
		}
		e2.check(errors.Is(e2.svc.SetRule(bg, sub, subsOwn, "test.server_down", false), notify.ErrUnknownRule), "out-of-reach SetRule")
	})
}
