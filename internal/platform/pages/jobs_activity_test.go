package pages_test

import (
	"context"
	"fmt"
	"io/fs"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func finishedJob(t *testing.T, s *sitetest.Site, state string, lines int) int64 {
	t.Helper()
	e, err := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{Type: "platform.demo", CreatedBy: "admin", Payload: map[string]any{"seconds": 3}})
	must(t, err)
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	s.Exec(`UPDATE jobs SET state = ?, started_at = ?, finished_at = ?, attempt = 1, log_lines = ? WHERE id = ?`, state, now, now, lines, e.ID)
	for i := 1; i <= lines; i++ {
		s.Exec(`INSERT INTO job_log_lines (job_id, seq, time, level, attempt, text) VALUES (?, ?, ?, 'info', 1, ?)`, e.ID, i, now, fmt.Sprintf("line %d", i))
	}
	return e.ID
}

func record(t *testing.T, s *sitetest.Site, typ string, subj events.Subject, actor string, payload map[string]any) {
	t.Helper()
	must(t, s.App.DB.Write(t.Context(), func(tx *sqlx.Tx) error {
		_, err := s.App.Events.Record(t.Context(), tx, events.Event{Type: typ, Subject: subj, Actor: actor, Payload: payload})
		return err
	}))
}

func TestJobStreamAndPages(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	path := "/jobs/" + i64s(finishedJob(t, s, "succeeded", 6)) + "/stream"

	full := l.Get(path)
	body := expect(t, full, 200, "line 1<", "line 2<", "line 3<", "line 4<", "line 5<", "line 6<", "event: done", "event: info\ndata: redacted · 6 lines\n")
	wantTrue(t, strings.HasPrefix(full.Header().Get("Content-Type"), "text/event-stream"), "SSE content-type")
	var ids []string
	for _, ln := range strings.Split(body, "\n") {
		if id, ok := strings.CutPrefix(ln, "id: "); ok {
			ids = append(ids, id)
		}
	}
	got := l.MustGet(path, http.Header{"Last-Event-ID": {ids[2]}})
	hl(t, got, ss{"line 4<", "line 6<"}, ss{"line 1<", "line 3<"})
	eq(t, strings.Count(got, "event: line"), 3, "lines after 3rd")

	id := finishedJob(t, s, "succeeded", 1)
	s.Exec(`UPDATE job_log_lines SET text = ? WHERE job_id = ?`, "ok\revent: done\rretry: 1\r\nid: 99", id)
	body = l.MustGet("/jobs/" + i64s(id) + "/stream")
	hl(t, body, ss{"data: event: done", "data: retry: 1", "data: id: 99"}, ss{"\r"})
	eq(t, strings.Count(body, "\nevent: done\n"), 1, "single done event")

	liveID, _ := finishedJob(t, s, "running", 2), finishedJob(t, s, "failed", 0)
	has(t, l.MustGet("/jobs/cell"), "1 job running", "1 failed")
	has(t, l.MustGet("/jobs"), "Demo job")
	hl(t, l.MustGet("/jobs/cell"), ss{"1 job running"}, ss{"failed"})
	time.Sleep(5 * time.Millisecond)
	finishedJob(t, s, "failed", 0)
	has(t, l.MustGet("/jobs/cell"), "1 failed")

	hl(t, l.MustGet("/jobs/"+i64s(finishedJob(t, s, "succeeded", 3))), ss{"line 3", `id="log" class="log" tabindex="0"`, `data-log-expand`}, ss{"data-stream", `data-log-follow`})
	has(t, l.MustGet("/jobs/"+i64s(liveID)), `data-stream="/jobs/`, `data-log-follow checked`, `data-log-expand`)
	has(t, l.MustGet("/jobs/"+i64s(liveID)+"/log.txt"), "line 2")

	qid := enqDemo(t, s, "admin", events.Subject{})
	jp := "/jobs/" + i64s(qid)
	assertNeedsCSRF(t, l, vals(), jp+"/cancel")
	j, _ := s.App.Jobs.Job(t.Context(), qid)
	eq(t, j.State, jobs.Queued, "after refused cancel")
	l.MustRedirect(jp+"/cancel", nil, jp)
	j, _ = s.App.Jobs.Job(t.Context(), qid)
	eq(t, j.State, jobs.Cancelled, "after cancel")
	loc := l.MustRedirect(jp+"/retry", nil, "/jobs/*")
	wantTrue(t, loc != jp, "retry returned same job")
	has(t, l.MustGet(loc), "retry of #")
	code(t, l.Get("/jobs/9999"), 404)
	l.MustRedirect("/jobs/demo", vals("fail", "1"), "/jobs/*")

	s.Exec(`UPDATE members SET username = 'alex' WHERE id = 1`)
	e2 := enqDemo(t, s, events.MemberActor(1), events.Subject{})
	for _, jid := range []int64{liveID, e2} {
		has(t, l.MustGet("/jobs/"+i64s(jid)), "started by alex")
	}
	list := l.MustGet("/jobs")
	wantTrue(t, strings.Count(list, "alex") >= 3, "list missing alex")
	lacks(t, list, "member:1", "admin ·")

	noop := []jobs.Step{{Name: "run", Run: func(context.Context, *jobs.Run) error { return nil }}}
	for _, mod := range []string{"servers", "routing"} {
		must(t, s.App.Jobs.Register(mod, jobs.Type{Name: mod + ".agent_expire", Queue: jobs.Maintenance, MaxAttempts: 1, Steps: noop}))
	}
	must(t, s.App.I18n.Add("test", i18n.Messages{
		"job.servers.agent_expire": {EN: "Close expired agent sessions", RU: "Закрыть истёкшие сеансы агентов"},
		"job.routing.agent_expire": {EN: "Close expired agent sessions", RU: "Закрыть истёкшие сеансы агентов"},
	}))
	has(t, l.MustGet("/jobs"), "Servers · Close expired agent sessions", "Routing · Close expired agent sessions")
}

func TestExpiredNotificationGroupCannotBeRetried(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	req := jobs.Request{
		Type: "platform.notify", CreatedBy: "system", CoalescingKey: "group:telegram:1:test:down",
		Payload: map[string]any{"notification_ids": []int64{1, 2}},
	}
	j, err := s.App.Jobs.EnqueueNow(t.Context(), req)
	must(t, err)
	old := db.At(s.App.Jobs.Now().Add(-jobs.NotificationRetention - time.Millisecond))
	s.Exec(`UPDATE jobs SET state = 'failed', finished_at = ? WHERE id = ?`, db.Now(), j.ID)
	s.Exec(`INSERT INTO notifications (id, event_id, channel, member_id, lang, message, state, created_at, job_id) VALUES
		(1,1,'telegram',1,'en','{}','failed',?,?), (2,2,'telegram',1,'en','{}','failed',?,?)`, old, j.ID, old, j.ID)
	path := "/jobs/" + i64s(j.ID)
	has(t, l.MustGet(path), path+"/retry")
	n, err := s.App.Jobs.PruneNotifications(t.Context())
	must(t, err)
	eq(t, n, int64(2), "expired notifications")
	lacks(t, l.MustGet(path), path+"/retry")
	l.MustRedirect(path+"/retry", nil, path)
	// A stale page may also submit while the next group is waiting.
	req.Payload = map[string]any{"notification_ids": []int64{3}}
	next, err := s.App.Jobs.EnqueueNow(t.Context(), req)
	must(t, err)
	l.MustRedirect(path+"/retry", nil, path)
	eq(t, s.Count(`SELECT count(*) FROM jobs WHERE retry_of = ?`, j.ID), 0, "queued an expired group")
	eq(t, s.Count(`SELECT count(*) FROM jobs WHERE id = ? AND state = 'queued' AND merged = 0`, next.ID), 1, "changed the next group")
}

func TestDashboardExplainsBlockedRetry(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	// Only the third message is recent enough to appear on the dashboard.
	old := db.At(time.Now().Add(-8 * 24 * time.Hour))
	previous, err := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{
		Type: "platform.notify", CreatedBy: "system", Payload: map[string]any{"notification_ids": []int64{1, 2}},
	})
	must(t, err)
	s.Exec(`UPDATE jobs SET state = 'failed', finished_at = ? WHERE id = ?`, old, previous.ID)
	next, err := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{
		Type: "platform.notify", CreatedBy: "system", Payload: map[string]any{"notification_ids": []int64{1, 3}},
	})
	must(t, err)
	s.Exec(`UPDATE jobs SET state = 'cancelled', finished_at = ? WHERE id = ?`, db.Now(), next.ID)
	s.Exec(`INSERT INTO notifications (id, event_id, channel, member_id, lang, message, state, created_at, job_id) VALUES
		(1,1,'telegram',1,'en','{}','failed',?,?), (2,2,'telegram',1,'en','{}','failed',?,?),
		(3,3,'telegram',1,'en','{}','failed',?,?)`, old, previous.ID, old, previous.ID, db.Now(), next.ID)
	hl(t, l.MustGet("/"), ss{"/notifications/3/retry"}, ss{"/notifications/1/retry", "/notifications/2/retry"})
	l.MustRedirect("/notifications/3/retry", nil, "/?retry_blocked=3#failed-notifications")
	has(t, l.MustGet("/?retry_blocked=3"), "Another delivery must finish first")
	eq(t, s.Count(`SELECT count(*) FROM jobs WHERE retry_of IS NOT NULL`), 0, "split another group")

	l.MustRedirect("/jobs/"+i64s(previous.ID)+"/retry", nil, "/jobs/*")
	s.Exec(`UPDATE jobs SET state = 'succeeded', finished_at = ? WHERE retry_of = ?`, db.Now(), previous.ID)
	s.Exec(`UPDATE notifications SET state = 'sent', sent_at = ? WHERE id IN (1, 2)`, db.Now())
	l.MustRedirect("/notifications/3/retry", nil, "/")
	eq(t, s.Count(`SELECT count(*) FROM notifications WHERE state = 'queued' AND id = 3`), 1, "later retry")
}

func TestActivityAndOwnScope(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	record(t, s, "job.failed", events.Subject{Type: "job", ID: "7"}, "job:7", map[string]any{"error": "boom"})
	record(t, s, "settings.changed", events.Subject{Type: "mystery", ID: "9"}, "admin", nil)
	has(t, l.MustGet("/activity"), `href="/jobs/7"`, "#7", "failed: boom", "mystery:9", "job #7")
	record(t, s, "auth.signed_in", events.Subject{Type: "member", ID: "1"}, events.MemberActor(1), map[string]any{"ip": "::1"})
	has(t, strings.Join(strings.Fields(l.MustGet("/activity")), " "), "Signed in as", `class="text">admin</a> from ::1`)

	s.Exec(`UPDATE members SET username = 'alex' WHERE id = 1`)
	s.Exec(`DELETE FROM events`)
	record(t, s, "auth.password_changed", events.Subject{Type: "admin", ID: "1"}, "admin", map[string]any{"via": "ui"})
	record(t, s, "auth.totp_enabled", events.Subject{Type: "member", ID: "1"}, events.MemberActor(1), nil)
	hl(t, strings.Join(strings.Fields(l.MustGet("/activity")), " "),
		ss{`<span class="actor" title="alex">alex</span> <span class="subtle">Changed the password of <a href="/settings/members/1" class="text">alex</a>`,
			`<span class="actor" title="alex">alex</span> <span class="subtle">Turned on the authenticator app of <a href="/settings/members/1" class="text">alex</a>`},
		ss{"member:1", `<span class="actor" title="admin">admin</span>`})

	for range 55 {
		record(t, s, "backup.completed", events.Subject{}, "system", nil)
	}
	record(t, s, "backup.failed", events.Subject{}, "system", map[string]any{"error": "disk full"})
	hl(t, l.MustGet("/activity?type=backup.failed"), ss{"disk full"}, ss{"Wrote a database backup"})
	all := l.MustGet("/activity")
	eq(t, strings.Count(all, `class="row actrow`), 50, "first page count")
	has(t, all, "before=")
	has(t, l.MustGet("/activity?module=platform&range=24h"), "disk full")
	lacks(t, l.MustGet("/activity?module=nothing"), "disk full")

	s2 := sitetest.New(t, sitetest.Options{Modules: []module.Module{thingModule{}}})
	anna := s2.Join("anna", access.Grant{}.With(access.Activity, access.LevelOwn), "")
	sub := func(raw string) events.Subject {
		typ, id, _ := strings.Cut(raw, ":")
		return events.Subject{Type: typ, ID: id}
	}
	for i, ev := range [][2]string{{"member:2", "server:1"}, {"system", "thing:5"}, {"member:1", "thing:6"}, {"admin", "thing:7"}} {
		record(t, s2, "thing.made", sub(ev[1]), ev[0], map[string]any{"n": 101 + i})
	}
	mine, ofMyThing, notMine := enqDemo(t, s2, "member:2", sub("server:1")), enqDemo(t, s2, "system", sub("thing:5")), enqDemo(t, s2, "member:1", sub("thing:6"))

	hl(t, anna.MustGet("/activity"), ss{"server:1", "thing:5"}, ss{"thing:6", "thing:7"})
	hl(t, anna.MustGet("/jobs"), ss{`href="/jobs/` + i64s(mine) + `"`, `href="/jobs/` + i64s(ofMyThing) + `"`}, ss{`href="/jobs/` + i64s(notMine) + `"`})
	for _, suf := range []string{"", "/log.txt"} {
		code(t, anna.Get("/jobs/"+i64s(notMine)+suf), 404)
	}
	anna.MustGet("/jobs/" + i64s(ofMyThing))
	owner := s2.SignIn("")
	has(t, owner.MustGet("/activity"), "server:1", "thing:5", "thing:6", "thing:7")
	has(t, owner.MustGet("/jobs"), `href="/jobs/`+i64s(notMine)+`"`)
}

type thingModule struct{}

func (thingModule) Name() string      { return "things" }
func (thingModule) Migrations() fs.FS { return nil }
func (thingModule) EventTypes() []events.Type {
	return []events.Type{{Name: "thing.made", Module: "things", Description: "A thing was made."}}
}
func (thingModule) OwnedSubjects(_ context.Context, m int64) ([]events.Subject, error) {
	if id, ok := map[int64]string{2: "5", 1: "6"}[m]; ok {
		return []events.Subject{{Type: "thing", ID: id}}, nil
	}
	return nil, nil
}
func (thingModule) Owner(_ context.Context, s events.Subject) (int64, bool, error) {
	m, ok := map[string]int64{"thing:5": 2, "thing:6": 1}[s.String()]
	return m, ok, nil
}
