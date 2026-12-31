package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
)

const day = 24 * time.Hour

var bg = context.Background()

type stepFn = func(context.Context, *jobs.Run) error

func nop(context.Context, *jobs.Run) error { return nil }
func mkType(name string, q jobs.Queue, run stepFn) jobs.Type {
	return jobs.Type{Name: name, Queue: q, MaxAttempts: 1, Steps: []jobs.Step{{Name: "run", Run: run}}}
}
func simple(name string, run stepFn) jobs.Type { return mkType(name, jobs.Checks, run) }
func inc(n *atomic.Int32) stepFn {
	return func(context.Context, *jobs.Run) error { n.Add(1); return nil }
}
func errOf[T any](_ T, err error) error { return err }
func must1[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

type rig struct {
	*jobstest.Harness
	t *testing.T
}

func newRig(t *testing.T) *rig { t.Helper(); return &rig{jobstest.New(t), t} }
func (r *rig) must(err error)  { r.t.Helper(); r.check(err == nil, "%v", err) }
func (r *rig) wantErr(err, want error) {
	r.t.Helper()
	r.check(errors.Is(err, want), "got %v, want %v", err, want)
}
func (r *rig) reg(types ...jobs.Type)     { r.t.Helper(); r.must(r.Sys.Register("test", types...)) }
func (r *rig) exec(q string, args ...any) { r.t.Helper(); dbtest.MustExec(r.t, r.DB, q, args...) }
func (r *rig) cnt(q string, a ...any) int { r.t.Helper(); return dbtest.Count(r.t, r.DB, q, a...) }
func (r *rig) job(id int64) jobs.Job      { r.t.Helper(); return must1(r.Sys.Job(bg, id))(r.t) }
func (r *rig) state(id int64, s jobs.State) {
	r.t.Helper()
	r.check(r.State(id) == s, "job %d = %s, want %s", id, r.State(id), s)
}
func (r *rig) drainState(id int64, s jobs.State) { r.t.Helper(); r.Drain(); r.state(id, s) }
func (r *rig) check(cond bool, msg string, args ...any) {
	r.t.Helper()
	if !cond {
		r.t.Fatalf(msg, args...)
	}
}
func (r *rig) jobsCnt(where string, a ...any) int {
	r.t.Helper()
	if where != "" {
		where = " WHERE " + where
	}
	return r.cnt(`SELECT count(*) FROM jobs`+where, a...)
}
func (r *rig) enq(req jobs.Request) jobs.Enqueued {
	r.t.Helper()
	if req.CreatedBy == "" {
		req.CreatedBy = "admin"
	}
	return must1(r.Sys.EnqueueNow(bg, req))(r.t)
}
func (r *rig) logs(id int64) (out []string) {
	r.t.Helper()
	r.must(r.DB.R.Select(&out, `SELECT text FROM job_log_lines WHERE job_id = ? ORDER BY id`, id))
	return out
}

type gate struct {
	n  atomic.Int32
	ch chan struct{}
}

func newGate() *gate     { return &gate{ch: make(chan struct{})} }
func (g *gate) release() { close(g.ch) }
func (g *gate) step(ctx context.Context, _ *jobs.Run) error {
	g.n.Add(1)
	select {
	case <-g.ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestCoalescingEnqueueAndTx(t *testing.T) {
	r, g := newRig(t), newGate()
	r.reg(simple("test.sync", nop), simple("test.gate", g.step), simple("test.redeploy", nop), simple("test.check", nop),
		jobs.Type{Name: "test.a", Queue: jobs.Checks, MaxAttempts: 2, Backoff: []time.Duration{time.Hour},
			Steps: []jobs.Step{{Name: "run", Run: func(context.Context, *jobs.Run) error { return errors.New("boom") }}}}, simple("test.b", nop))

	a := r.enq(jobs.Request{Type: "test.sync", Payload: map[string]any{"a": 1}, CoalescingKey: "3", Delay: 10 * time.Second})
	b := r.enq(jobs.Request{Type: "test.sync", Payload: map[string]any{"b": 2}, CoalescingKey: "3", Delay: 60 * time.Second})
	c := r.enq(jobs.Request{Type: "test.sync", CoalescingKey: "3", Delay: 5 * time.Second})
	j := r.job(a.ID)
	var p map[string]int
	_ = json.Unmarshal(j.Payload, &p)
	r.check(!a.Merged && b.Merged && c.Merged && a.ID == b.ID && a.ID == c.ID && p["a"] == 1 && p["b"] == 2 && j.Merged == 2 &&
		j.RunAfter.Equal(r.Clock.Now().Add(60*time.Second)) && r.jobsCnt(`type = 'test.sync'`) == 1, "merge: %+v", j)

	r.enq(jobs.Request{Type: "test.redeploy", ResourceKey: "server:12", Delay: time.Hour})
	r.wantErr(errOf(r.Sys.EnqueueNow(bg, jobs.Request{Type: "test.check", ResourceKey: "server:12", SkipIfBusy: true, CreatedBy: "system"})), jobs.ErrSkipped)
	r.enq(jobs.Request{Type: "test.check", ResourceKey: "server:13", SkipIfBusy: true, CreatedBy: "system", Delay: time.Hour})

	boom, before := errors.New("caller failed"), r.jobsCnt("")
	txEnq := func(extra error) error {
		return r.DB.Write(bg, func(tx *sqlx.Tx) error {
			return errors.Join(errOf(r.Sys.Enqueue(bg, tx, jobs.Request{Type: "test.sync", Delay: time.Hour, CreatedBy: "admin"})), extra)
		})
	}
	r.wantErr(txEnq(boom), boom)
	r.check(r.jobsCnt("") == before, "rollback count")
	r.must(txEnq(nil))
	r.check(r.jobsCnt("") == before+1, "tx commit missing")

	half := strings.Repeat("y", 40<<10)
	big := r.enq(jobs.Request{Type: "test.sync", Payload: map[string]string{"a": half}, CoalescingKey: "big", Delay: time.Hour})
	for _, tc := range []struct {
		req  jobs.Request
		want error
	}{
		{jobs.Request{Type: "test.nope", CreatedBy: "admin"}, jobs.ErrUnknownType},
		{jobs.Request{Type: "test.sync"}, nil},
		{jobs.Request{Type: "test.sync", Payload: map[string]string{"v": strings.Repeat("x", 70<<10)}, CreatedBy: "admin"}, jobs.ErrPayloadTooLarge},
		{jobs.Request{Type: "test.sync", Payload: map[string]string{"b": half}, CoalescingKey: "big", Delay: time.Hour, CreatedBy: "admin"}, jobs.ErrPayloadTooLarge},
	} {
		err := errOf(r.Sys.EnqueueNow(bg, tc.req))
		r.check(err != nil && (tc.want == nil || errors.Is(err, tc.want)), "req %s: %v want %v", tc.req.Type, err, tc.want)
	}
	j = r.job(big.ID)
	r.check(j.Merged == 0 && !strings.Contains(string(j.Payload), `"b"`), "queued job mutated")

	r.Start(r.Sys)
	req := jobs.Request{Type: "test.gate", CoalescingKey: "3", ResourceKey: "router:3"}
	first := r.enq(req)
	r.WaitFor("first running", func() bool { return g.n.Load() >= 1 })
	second, third := r.enq(req), r.enq(req)
	r.check(second.ID != first.ID && !second.Merged && third.ID == second.ID && third.Merged, "second=%+v third=%+v", second, third)
	x := r.enq(jobs.Request{Type: "test.a", CoalescingKey: "k"})
	g.release()
	r.drainState(x.ID, jobs.Queued)
	y, z := r.enq(jobs.Request{Type: "test.a", CoalescingKey: "k", Delay: time.Minute}), r.enq(jobs.Request{Type: "test.b", CoalescingKey: "k", Delay: time.Minute})
	r.check(r.jobsCnt(`type = 'test.gate'`) == 2 && !y.Merged && y.ID != x.ID && !z.Merged && z.ID != y.ID, "x=%+v y=%+v z=%+v", x, y, z)
}

func TestQueriesDemoSchedulesRetentionAndLogging(t *testing.T) {
	t.Run("Busy, Holding, CancelQueued, DemoJob", func(t *testing.T) {
		r, g := newRig(t), newGate()
		r.reg(simple("test.hold", g.step), simple("test.resume", nop))
		types, _ := r.Sys.PlatformTypes()
		r.must(r.Sys.Register("platform", types...))
		r.Start(r.Sys)
		busy := func(k string) bool { return must1(r.Sys.Busy(bg, k))(t) }
		r.enq(jobs.Request{Type: "test.hold", ResourceKey: "server:7", Delay: time.Hour})
		r.check(!busy("server:7"), "queued job made key busy")
		r.enq(jobs.Request{Type: "test.hold", ResourceKey: "server:7"})
		r.enq(jobs.Request{Type: "test.hold", ResourceKey: "server:8"})
		r.WaitFor("jobs running", func() bool { return g.n.Load() >= 2 })
		held, none := must1(r.Sys.Holding(bg, "server:7"))(t), must1(r.Sys.Holding(bg, "server:9"))(t)
		r.check(busy("server:7") && !busy("server:9") && len(held) == 2 && held[0].State == jobs.Queued && held[1].State == jobs.Running && held[0].Type == "test.hold" && len(none) == 0, "held=%+v", held)
		g.release()
		r.WaitFor("key free", func() bool { return !busy("server:7") })

		a := r.enq(jobs.Request{Type: "test.resume", Subject: events.Subject{Type: "server", ID: "1"}, Delay: time.Hour})
		b := r.enq(jobs.Request{Type: "test.resume", Subject: events.Subject{Type: "server", ID: "2"}, Delay: time.Hour})
		var n int
		r.must(r.DB.Write(bg, func(tx *sqlx.Tx) (err error) {
			n, err = r.Sys.CancelQueued(bg, tx, "test.resume", events.Subject{Type: "server", ID: "1"}, "admin")
			return err
		}))
		r.check(n == 1, "cancelled %d", n)
		r.state(a.ID, jobs.Cancelled)
		r.state(b.ID, jobs.Queued)

		done := r.enq(jobs.Request{Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 3, IntervalMS: 5}})
		r.drainState(done.ID, jobs.Succeeded)
		r.check(slices.Contains(r.logs(done.ID), "Counting: 3 of 3") && slices.Contains(r.logs(done.ID), "Done"), "demo logs")
		can := r.enq(jobs.Request{Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 100000, IntervalMS: 5}})
		r.WaitFor("counting lines", func() bool {
			return r.cnt(`SELECT count(*) FROM job_log_lines WHERE job_id = ? AND text LIKE 'Counting%'`, can.ID) >= 3
		})
		r.must(r.Sys.Cancel(bg, can.ID, "admin"))
		r.drainState(can.ID, jobs.Cancelled)
		fail := r.enq(jobs.Request{Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 1, IntervalMS: 5, Fail: true}})
		r.Drain()
		j := r.job(fail.ID)
		r.check(j.State == jobs.Failed && j.Error == "demo failure, as asked" && j.ErrorStep == "finish" && r.cnt(`SELECT count(*) FROM events WHERE type = 'job.failed'`) == 1, "demo fail: %+v", j)
	})

	t.Run("Schedules, NextRun, and SetScheduleEnabled", func(t *testing.T) {
		r := newRig(t)
		addSched := func(name string, c jobs.Schedule) {
			r.reg(simple(name, nop))
			c.Name, c.Request = name, func(context.Context) (jobs.Request, error) { return jobs.Request{Type: name}, nil }
			r.must(r.Sys.RegisterSchedules("test", c))
		}
		addSched("test.round", jobs.Schedule{Every: time.Hour, Setting: "test.every"})
		for _, d := range []time.Duration{0, 10 * time.Hour, time.Hour} {
			r.Clock.Advance(d)
			r.must(r.Sys.RunSchedules(bg))
		}
		var skipped int
		var at *string
		var next string
		r.must(r.DB.R.QueryRowx(`SELECT skipped, last_skipped_at, next_run_at FROM schedules WHERE name = 'test.round'`).Scan(&skipped, &at, &next))
		r.check(r.jobsCnt(`type = 'test.round'`) == 1 && skipped == 1 && at != nil && next == r.Clock.Now().Add(time.Hour).UTC().Format(db.TimeLayout), "%d %v %s", skipped, at, next)

		r.Sys.SetJitter(func(max time.Duration) time.Duration { return max / 2 })
		now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
		for _, tc := range []struct {
			tz       string
			sc       jobs.Schedule
			at, want time.Time
		}{
			{"", jobs.Schedule{Every: 5 * time.Minute}, now, now.Add(5 * time.Minute)},
			{"", jobs.Schedule{Every: 5 * time.Minute, Jitter: 20 * time.Second}, now, now.Add(5*time.Minute + 10*time.Second)},
			{"Europe/Moscow", jobs.Schedule{At: "03:30"}, now, time.Date(2026, 3, 11, 0, 30, 0, 0, time.UTC)},
			{"Europe/Moscow", jobs.Schedule{At: "23:30"}, time.Date(2026, 3, 10, 20, 0, 0, 0, time.UTC), time.Date(2026, 3, 10, 20, 30, 0, 0, time.UTC)},
			{"Europe/Berlin", jobs.Schedule{At: "03:30"}, time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC), time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC)},
			{"Europe/Berlin", jobs.Schedule{At: "02:30"}, time.Date(2026, 3, 29, 12, 0, 0, 0, time.UTC), time.Date(2026, 3, 30, 0, 30, 0, 0, time.UTC)},
		} {
			if tc.tz != "" {
				r.must(r.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": tc.tz}))
			}
			r.check(r.Sys.NextRun(tc.sc, tc.at).Equal(tc.want), "%s %+v: got %v want %v", tc.tz, tc.sc, r.Sys.NextRun(tc.sc, tc.at), tc.want)
		}

		addSched("test.ov", jobs.Schedule{Every: time.Hour, Setting: "test.every"})
		r.must(r.Settings.Set(bg, "admin", "test", map[string]string{"test.every": "10m"}))
		r.must(r.Sys.RunSchedules(bg))
		r.Clock.Advance(11 * time.Minute)
		r.must(r.Sys.RunSchedules(bg))
		r.check(r.jobsCnt(`type = 'test.ov'`) == 1, "setting override ignored")

		addSched("test.tog", jobs.Schedule{Every: time.Hour})
		r.must(r.Sys.RunSchedules(bg))
		evCnt := func() int { return r.cnt(`SELECT count(*) FROM events WHERE type = 'schedule.enabled_changed'`) }
		for _, tc := range []struct {
			on   bool
			want int
		}{{true, 0}, {false, 1}, {false, 1}} {
			r.must(r.Sys.SetScheduleEnabled(bg, "test.tog", tc.on, "admin"))
			r.check(evCnt() == tc.want, "enabled=%v", tc.on)
		}
		r.check(r.Sys.SetScheduleEnabled(bg, "test.nope", true, "admin") != nil, "unknown schedule accepted")
		r.Clock.Advance(10 * time.Hour)
		r.must(r.Sys.RunSchedules(bg))
		r.check(r.jobsCnt(`type = 'test.tog'`) == 0 && r.cnt(`SELECT skipped FROM schedules WHERE name = 'test.tog'`) == 0, "disabled ran/skipped")
		r.must(r.Sys.SetScheduleEnabled(bg, "test.tog", true, "admin"))
		r.must(r.Sys.RunSchedules(bg))
		r.check(r.jobsCnt(`type = 'test.tog'`) == 0 && evCnt() == 2, "enable catch-up/event")
		r.Start(r.Sys)
		r.Clock.Advance(61 * time.Minute)
		r.WaitFor("scheduled job succeeded", func() bool { return r.jobsCnt(`state = 'succeeded' AND created_by = 'schedule:test.tog'`) == 1 })
	})

	t.Run("Retention", func(t *testing.T) {
		r := newRig(t)
		ago := func(d time.Duration) db.Time { return db.At(r.Clock.Now().Add(-d)) }
		q := simple("test.check", nop)
		q.Quiet = true
		r.reg(q, simple("test.sync", nop))
		fin := func(typ, state string, d time.Duration, att int) int64 {
			e := r.enq(jobs.Request{Type: typ})
			r.exec(`UPDATE jobs SET state = ?, finished_at = ?, attempt = ? WHERE id = ?`, state, ago(d), att, e.ID)
			return e.ID
		}
		ok31 := fin("test.sync", "succeeded", 31*day, 1)
		r.exec(`INSERT INTO job_log_lines (job_id, seq, time, level, attempt, text) VALUES (?, 1, ?, 'info', 1, 'x')`, ok31, ago(31*day))
		cases := []struct {
			id   int64
			keep bool
		}{
			{fin("test.sync", "failed", 31*day, 1), true}, {ok31, false},
			{fin("test.sync", "failed", 90*day, 1), true}, {fin("test.sync", "failed", 90*day+time.Millisecond, 1), false},
			{fin("test.sync", "cancelled", 30*day, 0), true}, {fin("test.sync", "cancelled", 30*day+time.Millisecond, 0), false},
			{fin("test.check", "succeeded", day, 1), true}, {fin("test.check", "succeeded", day+time.Millisecond, 1), false},
			{fin("test.check", "succeeded", 30*day, 1), false}, {fin("test.check", "failed", 25*time.Hour, 1), true},
			{fin("test.check", "succeeded", 25*time.Hour, 2), true}, {fin("test.check", "cancelled", 25*time.Hour, 0), true},
			{fin("test.sync", "succeeded", 25*time.Hour, 1), true}, {fin("test.sync", "succeeded", 30*day, 1), true},
		}
		r.check(must1(r.Sys.PruneJobs(bg))(t) == 5, "PruneJobs count")
		for i, tc := range cases {
			r.check((r.jobsCnt(`id = ?`, tc.id) == 1) == tc.keep, "case %d keep=%v", i, tc.keep)
		}
		r.check(r.cnt(`SELECT count(*) FROM job_log_lines WHERE job_id = ?`, ok31)+r.cnt(`SELECT count(*) FROM job_steps WHERE job_id = ?`, ok31) == 0, "children outlived job")

		r.exec(`INSERT INTO members (username, password_hash, language, webauthn_user_id, created_at, created_by, password_changed_at) VALUES ('a', 'x', 'en', x'01', ?, 'cli', ?)`, ago(90*day), ago(90*day))
		r.exec(`INSERT INTO sign_in_attempts (ip, time, success) VALUES ('1.1.1.1', ?, 0), ('1.1.1.1', ?, 1)`, ago(31*day), ago(day))
		old60, old31, future := ago(60*day), ago(31*day), db.At(r.Clock.Now().Add(10*day))
		r.exec(`INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, ended_at, end_reason) VALUES
			(x'01',1,?,?,?,'ip','ip',?,'signed_out'), (x'02',1,?,?,?,'ip','ip',?,'signed_out'), (x'03',1,?,?,?,'ip','ip',NULL,NULL), (x'04',1,?,?,?,'ip','ip',NULL,NULL)`,
			old60, old60, future, old31, old60, old60, future, ago(2*day), old60, old60, old31, old60, old60, future)
		a, s, err := r.Sys.PruneSignIn(bg)
		r.check(err == nil && a == 1 && s == 2 && r.cnt(`SELECT count(*) FROM sessions`) == 2, "PruneSignIn: %d %d %v", a, s, err)
		old := ago(90*day + time.Millisecond)
		r.exec(`INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES
			(1,'telegram',1,'en','{}','sent',?), (2,'telegram',1,'en','{}','failed',?), (3,'telegram',1,'en','{}','queued',?),
			(4,'telegram',1,'en','{}','sent',?), (5,'telegram',1,'en','{}','failed',?)`, old, old, old, ago(90*day), ago(2*day))
		r.reg(mkType("test.send", jobs.Notify, nop))
		delivery := r.enq(jobs.Request{Type: "test.send", Delay: day}).ID
		r.exec(`INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at, job_id)
			VALUES (6,'telegram',1,'en','{}','queued',?,?)`, old, delivery)

		types, schedules := r.Sys.PlatformTypes()
		r.must(r.Sys.Register("platform", types...))
		r.must(r.Sys.RegisterSchedules("platform", schedules...))
		// The old worker finished both original steps before it stopped.
		id := r.enq(jobs.Request{Type: "platform.retention"}).ID
		r.exec(`DELETE FROM job_steps WHERE job_id = ? AND name = 'notifications'`, id)
		r.exec(`UPDATE job_steps SET state = 'succeeded', attempt = 1 WHERE job_id = ?`, id)
		r.exec(`UPDATE jobs SET state = 'interrupted', attempt = 1 WHERE id = ?`, id)
		r.Start(r.Sys)
		r.drainState(id, jobs.Succeeded)
		r.check(r.cnt(`SELECT count(*) FROM job_steps WHERE job_id = ? AND name = 'notifications' AND state = 'succeeded'`, id) == 1, "missing notifications step on resume")
		r.check(r.cnt(`SELECT count(*) FROM notifications`) == 3 && r.cnt(`SELECT count(*) FROM notifications WHERE event_id < 4`) == 0, "retention should keep recent and pending notifications")
		r.must(r.Sys.Cancel(bg, delivery, "admin"))
		r.check(must1(r.Sys.PruneNotifications(bg))(t) == 1 && r.cnt(`SELECT count(*) FROM notifications WHERE event_id = 6`) == 0, "expired notification kept after cancellation")
	})

	t.Run("Retention resumes after an interrupted batch", func(t *testing.T) {
		r := newRig(t)
		old := db.At(r.Clock.Now().Add(-31 * day))
		recent := db.At(r.Clock.Now().Add(-25 * time.Hour))
		// Five jobs qualify under both retention rules. Each must count only once.
		r.exec(`WITH RECURSIVE seq(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM seq WHERE i < 23)
			INSERT INTO jobs (queue, type, state, quiet, attempt, max_attempts, run_after, created_by, created_at, finished_at)
			SELECT 'checks', 'test.check', 'succeeded', 1, 1, 1, ?, 'system', ?, CASE WHEN i <= 5 THEN ? ELSE ? END
			FROM seq`, old, old, old, recent)
		r.exec(`CREATE TRIGGER stop_prune BEFORE DELETE ON jobs WHEN (SELECT count(*) FROM jobs) = 10
			BEGIN SELECT RAISE(ABORT, 'stop pruning'); END`)
		n, err := r.Sys.PruneJobs(bg)
		r.check(err != nil && strings.Contains(err.Error(), "stop pruning"), "unexpected error: %v", err)
		r.check(n == 10 && r.jobsCnt("") == 13, "committed %d deletions", n)
		r.exec(`DROP TRIGGER stop_prune`)
		m := must1(r.Sys.PruneJobs(bg))(t)
		r.check(m == 13 && r.jobsCnt("") == 0, "removed %d jobs after restart", m)
	})

	t.Run("Logging redaction, truncation, Writer, head/tail marker", func(t *testing.T) {
		r := newRig(t)
		uuid, esc, sec := "3f6c1c0e-8c1d-4c57-9a0e-52d1f0b6a111", "a b&c=d", "SECRETSECRETSECRETSECRET"
		r.reg(
			simple("test.redact", func(_ context.Context, run *jobs.Run) error {
				run.Log().Redact(uuid)
				for _, m := range []string{"logging in with hunter2-root-password", "client id " + uuid, "link /s/tok_ABCDEF123 ok", "GET /x?p=" + url.QueryEscape(esc), "raw " + esc, strings.Repeat("x", 5000), strings.Repeat("a", 3990) + sec + strings.Repeat("b", 100)} {
					run.Log().Info("%s", m)
				}
				w := run.Log().Writer("info")
				_, _ = fmt.Fprint(w, "one\ntw")
				_, _ = fmt.Fprint(w, "o\r\nthree")
				return w.Close()
			}),
			simple("test.many", func(_ context.Context, run *jobs.Run) error {
				var p struct{ N int }
				_ = run.Payload(&p)
				for i := 1; i <= p.N; i++ {
					run.Log().Info("line %d", i)
				}
				return nil
			}),
		)
		r.Start(r.Sys)
		e1 := r.enq(jobs.Request{Type: "test.redact", Secrets: map[string]string{"pw": "hunter2-root-password", "tok": "tok_ABCDEF123", "esc": esc, "sec": sec}})
		e2, e3 := r.enq(jobs.Request{Type: "test.many", Payload: map[string]int{"N": 14999}}), r.enq(jobs.Request{Type: "test.many", Payload: map[string]int{"N": 6000}})
		r.drainState(e1.ID, jobs.Succeeded)
		r.state(e2.ID, jobs.Succeeded)
		r.state(e3.ID, jobs.Succeeded)

		lines := r.logs(e1.ID)
		all := strings.Join(lines, "\n")
		for _, leaked := range []string{"hunter2", uuid, "tok_ABCDEF", esc, url.QueryEscape(esc), "SECRET"} {
			r.check(!strings.Contains(all, leaked), "%q leaked", leaked)
		}
		for _, want := range []string{"logging in with •••", "link /s/••• ok", "GET /x?p=•••", "raw •••"} {
			r.check(slices.Contains(lines, want), "missing %q", want)
		}
		n := len(lines)
		r.check(utf8.RuneCountInString(lines[n-5]) == 4000+len([]rune("… (truncated)")) && strings.HasSuffix(lines[n-5], "… (truncated)") &&
			strings.Contains(lines[n-4], "•••") && slices.Equal(lines[n-3:], []string{"one", "two", "three"}), "truncation/writer")

		var kept []jobs.LogLine
		r.must(r.DB.R.Select(&kept, `SELECT id, seq, time, level, step, attempt, text FROM job_log_lines WHERE job_id = ? ORDER BY id`, e2.ID))
		tail := must1(r.Sys.LogTail(bg, e2.ID, 3))(t)
		r.check(r.job(e2.ID).LogDropped == 5000 && len(kept) == 10001 && kept[0].Level == "step" && kept[1].Text == "line 1" && kept[4999].Text == "line 4999" &&
			kept[5000].Level == "marker" && kept[5000].Text == "… 5000 lines dropped …" && kept[5001].Text == "line 10000" && kept[10000].Text == "line 14999" &&
			slices.IsSortedFunc(kept, func(a, b jobs.LogLine) int { return int(a.ID - b.ID) }) && len(tail) == 3 && tail[2].Text == "line 14999" &&
			!slices.ContainsFunc(must1(r.Sys.LogAfter(bg, e3.ID, 0, 20000))(t), func(l jobs.LogLine) bool { return l.Level == "marker" }), "head/tail/marker")
	})
}

func TestConcurrencyCancelAndRetries(t *testing.T) {
	t.Run("queue limit, resource key serialization, and kick", func(t *testing.T) {
		r, g, live := newRig(t), newGate(), map[string]int{}
		var mu sync.Mutex
		var overlap atomic.Bool
		r.reg(mkType("test.provision", jobs.Provisioning, g.step), simple("test.sync", func(_ context.Context, run *jobs.Run) error {
			k := run.Info().ResourceKey
			mu.Lock()
			if live[k]++; live[k] > 1 {
				overlap.Store(true)
			}
			mu.Unlock()
			time.Sleep(25 * time.Millisecond)
			mu.Lock()
			live[k]--
			mu.Unlock()
			return nil
		}))
		r.Start(r.Sys)
		for i := range 3 {
			r.enq(jobs.Request{Type: "test.provision", ResourceKey: fmt.Sprintf("server:%d", i+1)})
		}
		r.WaitFor("two running", func() bool { return g.n.Load() >= 2 })
		time.Sleep(80 * time.Millisecond)
		r.check(r.jobsCnt(`state = 'running'`) == 2 && r.jobsCnt(`state = 'queued'`) == 1, "running/queued split")
		g.release()
		for range 4 {
			r.enq(jobs.Request{Type: "test.sync", ResourceKey: "router:3"})
		}
		r.drainState(r.enq(jobs.Request{Type: "test.sync", ResourceKey: "router:4"}).ID, jobs.Succeeded)
		r.check(!overlap.Load() && r.jobsCnt(`state = 'succeeded'`) == 8, "concurrency/resource key")

		r2 := newRig(t)
		r2.Sys.Poll = time.Hour
		r2.reg(simple("test.check", func(context.Context, *jobs.Run) error { time.Sleep(20 * time.Millisecond); return nil }), mkType("test.provision", jobs.Provisioning, nop))
		r2.Start(r2.Sys)
		time.Sleep(40 * time.Millisecond)
		ids := []int64{r2.enq(jobs.Request{Type: "test.check", ResourceKey: "server:1"}).ID, r2.enq(jobs.Request{Type: "test.check", ResourceKey: "server:1"}).ID, r2.enq(jobs.Request{Type: "test.provision"}).ID}
		r2.WaitFor("kicked jobs succeeded", func() bool {
			return !slices.ContainsFunc(ids, func(id int64) bool { return r2.State(id) != jobs.Succeeded })
		})
	})

	t.Run("cancel queued, step boundary, and mid-step", func(t *testing.T) {
		r, g, started := newRig(t), newGate(), make(chan struct{})
		var ran, second, onCancelled atomic.Int32
		var by string
		r.reg(simple("test.sync", inc(&ran)),
			jobs.Type{Name: "test.provision", Queue: jobs.Provisioning, MaxAttempts: 1,
				Steps: []jobs.Step{{Name: "install", Run: g.step}, {Name: "configure", Run: inc(&second)}},
				OnCancelled: func(_ context.Context, _ *sqlx.Tx, _ jobs.Info, who string) error {
					onCancelled.Add(1)
					by = who
					return nil
				}},
			simple("test.long", func(ctx context.Context, run *jobs.Run) error {
				close(started)
				select {
				case <-run.Cancelling():
					return jobs.ErrCancelled
				case <-ctx.Done():
					return ctx.Err()
				}
			}))
		q := r.enq(jobs.Request{Type: "test.sync", Delay: time.Hour})
		r.must(r.Sys.Cancel(bg, q.ID, "admin"))
		r.state(q.ID, jobs.Cancelled)
		r.wantErr(r.Sys.Cancel(bg, q.ID, "admin"), jobs.ErrNotActive)
		r.Clock.Advance(2 * time.Hour)
		r.Start(r.Sys)

		p, l := r.enq(jobs.Request{Type: "test.provision", ResourceKey: "server:12"}), r.enq(jobs.Request{Type: "test.long"})
		r.WaitFor("install running", func() bool { return g.n.Load() >= 1 })
		<-started
		r.must(r.Sys.Cancel(bg, p.ID, "admin"))
		r.must(r.Sys.Cancel(bg, l.ID, "admin"))
		g.release()
		r.drainState(p.ID, jobs.Cancelled)
		r.state(l.ID, jobs.Cancelled)
		r.check(ran.Load() == 0 && second.Load() == 0 && onCancelled.Load() == 1 && by == "admin" && slices.Contains(r.logs(p.ID), "Cancelled by admin"), "cancel state")
	})

	t.Run("backoff, Defer, cross-release step match, Retry and RetryWithTx", func(t *testing.T) {
		r := newRig(t)
		var a, b, c, defRuns atomic.Int32
		failOnce := func(n *atomic.Int32, err error) stepFn {
			return func(context.Context, *jobs.Run) error {
				if n.Add(1) == 1 {
					return err
				}
				return nil
			}
		}
		v1 := jobs.Type{Name: "test.sync", Queue: jobs.Routers, MaxAttempts: 2, Backoff: []time.Duration{time.Minute},
			Steps: []jobs.Step{{Name: "a", Run: inc(&a)}, {Name: "b", Run: failOnce(&b, errors.New("router unreachable"))}}}
		r.reg(v1, mkType("test.send", jobs.Notify, failOnce(&defRuns, jobs.Defer(time.Minute, "rate limited"))))
		stop := r.Start(r.Sys)
		e, d := r.enq(jobs.Request{Type: "test.sync", ResourceKey: "router:3"}), r.enq(jobs.Request{Type: "test.send"})
		r.Drain()
		je, jd := r.job(e.ID), r.job(d.ID)
		r.check(je.State == jobs.Queued && je.Attempt == 1 && je.RunAfter.After(r.Clock.Now().Add(59*time.Second)) && jd.State == jobs.Queued && jd.Attempt == 0, "je=%+v jd=%+v", je, jd)
		stop()

		next, v2 := r.NewSystem(), v1
		v2.Steps = []jobs.Step{{Name: "a", Run: inc(&a)}, {Name: "c", Run: inc(&c)}, v1.Steps[1]}
		r.must(next.Register("test", v2, mkType("test.send", jobs.Notify, nop)))
		r.Clock.Advance(2 * time.Minute)
		r.Start(next)
		r.drainState(e.ID, jobs.Succeeded)
		var attempts []int
		r.must(r.DB.R.Select(&attempts, `SELECT DISTINCT attempt FROM job_log_lines WHERE job_id = ? AND level = 'step' ORDER BY attempt`, e.ID))
		r.check(r.job(d.ID).State == jobs.Succeeded && r.job(d.ID).Attempt == 1 && a.Load() == 1 && c.Load() == 1 && b.Load() == 2 && slices.Equal(attempts, []int{1, 2}), "retry/steps")

		r2 := newRig(t)
		var first, second atomic.Int32
		var fail atomic.Bool
		fail.Store(true)
		var seen sync.Map
		r2.reg(jobs.Type{Name: "test.provision", Queue: jobs.Provisioning, MaxAttempts: 1, Steps: []jobs.Step{
			{Name: "connect", Run: inc(&first)},
			{Name: "install", Run: func(_ context.Context, run *jobs.Run) error {
				second.Add(1)
				var p map[string]any
				_ = run.Payload(&p)
				pw, _, _ := run.Secret("root_password")
				other, _, _ := run.Secret("other")
				seen.Store(run.Info().ID, fmt.Sprintf("%v|%v|%s|%s", p["a"], p["b"], pw, other))
				if fail.Load() {
					return errors.New("apt failed")
				}
				return nil
			}},
		}})
		r2.Start(r2.Sys)
		p := r2.enq(jobs.Request{Type: "test.provision", ResourceKey: "server:1", Payload: map[string]any{"a": "kept", "b": false}, Secrets: map[string]string{"root_password": "old", "other": "stays"}})
		r2.drainState(p.ID, jobs.Failed)
		r2.wantErr(errOf(r2.Sys.Retry(bg, 999, "admin")), jobs.ErrNotFound)
		boom, before := errors.New("boom"), r2.jobsCnt("")
		r2.wantErr(r2.DB.Write(bg, func(tx *sqlx.Tx) error {
			return errors.Join(errOf(r2.Sys.RetryWithTx(bg, tx, p.ID, "admin", jobs.RetryOptions{})), boom)
		}), boom)
		r2.check(r2.jobsCnt("") == before, "rolled-back retry")
		fail.Store(false)
		var id int64
		r2.must(r2.DB.Write(bg, func(tx *sqlx.Tx) (err error) {
			id, err = r2.Sys.RetryWithTx(bg, tx, p.ID, "admin", jobs.RetryOptions{Payload: map[string]any{"b": true}, Secrets: map[string]string{"root_password": "new"}})
			return err
		}))
		r2.Sys.Kick()
		r2.Drain()
		steps, _ := r2.Sys.Steps(bg, id)
		got, _ := seen.Load(id)
		r2.check(r2.job(id).State == jobs.Succeeded && r2.job(id).RetryOf == p.ID && first.Load() == 1 && second.Load() == 2 &&
			steps[0].CarriedFrom == p.ID && steps[1].CarriedFrom == 0 && got == "kept|true|new|stays", "steps=%+v got=%v", steps, got)
		r2.wantErr(errOf(r2.Sys.Retry(bg, id, "admin")), jobs.ErrNotRetryable)
	})
}

func TestRestartReapHealthHooksAndSecrets(t *testing.T) {
	t.Run("restart and no-resume", func(t *testing.T) {
		r, g, g2 := newRig(t), newGate(), newGate()
		var first, second atomic.Int32
		mk := func() []jobs.Type {
			once := simple("test.once", g2.step)
			once.NoResume = true
			return []jobs.Type{{Name: "test.sync", Queue: jobs.Routers, MaxAttempts: 1, Steps: []jobs.Step{
				{Name: "prepare", Run: inc(&first)},
				{Name: "push", Run: func(ctx context.Context, run *jobs.Run) error {
					if second.Add(1) == 1 {
						return g.step(ctx, run)
					}
					run.Log().Info("pushed")
					return nil
				}},
			}}, once}
		}
		r.reg(mk()...)
		r.Start(r.Sys)
		e, e2 := r.enq(jobs.Request{Type: "test.sync", ResourceKey: "router:3"}), r.enq(jobs.Request{Type: "test.once"})
		r.WaitFor("both running", func() bool { return g.n.Load() >= 1 && g2.n.Load() >= 1 })
		b := r.NewSystem()
		r.must(b.Register("test", mk()...))
		r.Start(b)
		r.WaitFor("both settled", func() bool { return r.State(e.ID) == jobs.Succeeded && r.State(e2.ID) == jobs.Failed })
		r.check(first.Load() == 1 && second.Load() == 2 && r.job(e.ID).Attempt == 1 && slices.Contains(r.logs(e.ID), "Interrupted by restart") && slices.Contains(r.logs(e.ID), "pushed") &&
			r.job(e2.ID).Error == "interrupted by restart" && r.cnt(`SELECT count(*) FROM events WHERE type = 'job.failed'`) == 1, "restart/noresume")
		g.release()
		g2.release()
		time.Sleep(60 * time.Millisecond)
		r.state(e.ID, jobs.Succeeded)
	})

	startStuck := func(t *testing.T, name string) (*rig, int64, func()) {
		t.Helper()
		rr, gg := newRig(t), newGate()
		rr.reg(simple(name, gg.step))
		stop := rr.Start(rr.Sys)
		id := rr.enq(jobs.Request{Type: name}).ID
		rr.WaitFor(name+" running", func() bool { return gg.n.Load() >= 1 })
		return rr, id, stop
	}

	t.Run("shutdown interrupts running job", func(t *testing.T) {
		r2, elID, stop := startStuck(t, "test.long")
		stop()
		r2.state(elID, jobs.Interrupted)
		r2.check(slices.Contains(r2.logs(elID), "Interrupted by restart"), "shutdown log")
	})

	t.Run("reap and health", func(t *testing.T) {
		r3, sID, _ := startStuck(t, "test.stuck")
		r3.must(r3.Sys.Health())
		r3.Clock.Advance(2 * time.Minute)
		r3.check(r3.Sys.Health() != nil, "expired lease healthy")
		r3.must(r3.Sys.Reap(bg))
		r3.check(slices.Contains(r3.logs(sID), "Interrupted: the runner stopped responding"), "reap log")
		r3.WaitFor("healthy again", func() bool { return r3.Sys.Health() == nil })

		sys := r3.NewSystem()
		sys.SetTick("queue:checks", r3.Clock.Now())
		r3.must(sys.Health())
		r3.Clock.Advance(31 * time.Second)
		r3.check(sys.Health() != nil, "stalled pool healthy")
		sys.SetTick("queue:checks", r3.Clock.Now())
		r3.must(sys.Health())
	})

	t.Run("permanent, redaction, hooks, secrets, and Register", func(t *testing.T) {
		r := newRig(t)
		r.must(r.Events.Declare(events.Type{Name: "test.sync_failed", Module: "platform"}))
		var runs atomic.Int32
		var sawCause, keyFree, goneSec bool
		var readBack string
		gone := errors.New("exit status 1")
		okT, badT := simple("test.change", nop), simple("test.broken_hook", nop)
		okT.OnSucceeded = func(ctx context.Context, tx *sqlx.Tx, j jobs.Info) error {
			n, err := db.Count(ctx, tx, `SELECT count(*) FROM jobs WHERE resource_key = ? AND state = 'running'`, j.ResourceKey)
			keyFree = n == 0
			return err
		}
		badT.OnSucceeded = func(context.Context, *sqlx.Tx, jobs.Info) error { return errors.New("hook down") }
		r.reg(
			jobs.Type{Name: "test.perm", Queue: jobs.Routers, MaxAttempts: 3, Backoff: []time.Duration{time.Second},
				Steps: []jobs.Step{{Name: "push", Run: func(context.Context, *jobs.Run) error {
					runs.Add(1)
					return jobs.Permanent(errors.New("bad credentials"))
				}}}},
			jobs.Type{Name: "test.redact", Queue: jobs.Routers, MaxAttempts: 2, Backoff: []time.Duration{0},
				Steps: []jobs.Step{{Name: "push", Run: func(_ context.Context, run *jobs.Run) error {
					run.Log().Redact("uuid-added-by-module")
					return fmt.Errorf("stderr: login hunter2-root-password, client uuid-added-by-module: %w", gone)
				}}},
				OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, err error) error {
					sawCause = errors.Is(err, gone)
					return errOf(r.Events.Record(ctx, tx, events.Event{Type: "test.sync_failed", Actor: j.Actor(), Subject: j.Subject, Payload: map[string]any{"error": err.Error()}}))
				}},
			okT, badT,
			jobs.Type{Name: "test.sec", Queue: jobs.Provisioning, MaxAttempts: 1, Steps: []jobs.Step{
				{Name: "login", Run: func(ctx context.Context, run *jobs.Run) error {
					v, has, err := run.Secret("root_password")
					if err != nil {
						return err
					}
					if !has {
						return errors.New("secret missing")
					}
					readBack = v
					return run.DeleteSecret(ctx, "root_password")
				}},
				{Name: "after", Run: func(_ context.Context, run *jobs.Run) error {
					var blob []byte
					if err := r.DB.R.Get(&blob, `SELECT secrets FROM jobs WHERE id = ?`, run.Info().ID); err != nil {
						return err
					}
					m, err := r.Sys.OpenSecretsForTest(run.Info().ID, blob)
					if err != nil {
						return err
					}
					_, hasPW := m["root_password"]
					_, hasKeep := m["keep"]
					_, still, err := run.Secret("root_password")
					if err != nil {
						return err
					}
					goneSec = !hasPW && hasKeep && !still
					return jobs.Permanent(context.Canceled)
				}},
			}})
		secJob := r.enq(jobs.Request{Type: "test.sec", Secrets: map[string]string{"root_password": "hunter2", "keep": "k"}})
		var blob []byte
		_ = r.DB.R.Get(&blob, `SELECT secrets FROM jobs WHERE id = ?`, secJob.ID)
		r.check(len(blob) > 0 && !strings.Contains(string(blob), "hunter2") && errOf(r.Vault.Open(blob, "job:999:payload")) != nil, "secrets AAD")
		r.must(errOf(r.Vault.Open(blob, fmt.Sprintf("job:%d:payload", secJob.ID))))

		r.Start(r.Sys)
		p := r.enq(jobs.Request{Type: "test.perm", ResourceKey: "router:3"})
		rd := r.enq(jobs.Request{Type: "test.redact", ResourceKey: "router:4", Secrets: map[string]string{"pw": "hunter2-root-password"}})
		a, b := r.enq(jobs.Request{Type: "test.change", ResourceKey: "server:1"}), r.enq(jobs.Request{Type: "test.broken_hook", ResourceKey: "server:2"})
		r.Drain()

		jp, jrd, jsec := r.job(p.ID), r.job(rd.ID), r.job(secJob.ID)
		want := "stderr: login •••, client •••: exit status 1"
		var stepErr string
		_ = r.DB.R.Get(&stepErr, `SELECT error FROM job_steps WHERE job_id = ?`, rd.ID)
		r.check(jp.State == jobs.Failed && runs.Load() == 1 && jp.Error == "bad credentials" && jp.ErrorStep == "push" &&
			jrd.State == jobs.Failed && jrd.Error == want && sawCause && stepErr == want &&
			jsec.State == jobs.Failed && jsec.ErrorStep == "after" && jsec.Error == context.Canceled.Error() && readBack == "hunter2" && goneSec &&
			!slices.ContainsFunc(r.logs(rd.ID), func(l string) bool { return strings.Contains(l, "hunter2") || strings.Contains(l, "uuid-added") }), "perm/redact/sec: %+v", jsec)
		byType := map[string]events.Event{}
		for _, ev := range must1(events.After(bg, r.DB.R, 0, 10))(t) {
			if ev.Type != "job.failed" || ev.Payload["type"] == "test.perm" {
				byType[ev.Type] = ev
			}
		}
		fe := byType["job.failed"]
		r.check(fe.Payload["type"] == "test.perm" && fe.Actor == events.JobActor(p.ID) && fe.Subject == events.IntSubject("job", p.ID) &&
			byType["test.sync_failed"].Payload["error"] == want && keyFree, "hooks: %+v keyFree=%v", byType, keyFree)
		r.state(a.ID, jobs.Succeeded)
		r.state(b.ID, jobs.Succeeded)

		id := must1(r.Sys.Retry(bg, secJob.ID, "admin"))(t)
		_ = r.DB.R.Get(&blob, `SELECT secrets FROM jobs WHERE id = ?`, id)
		r.check(errOf(r.Vault.Open(blob, fmt.Sprintf("job:%d:payload", secJob.ID))) != nil, "retry kept old AAD")
		r.must(errOf(r.Vault.Open(blob, fmt.Sprintf("job:%d:payload", id))))

		for name, typ := range map[string]jobs.Type{
			"wrong prefix": simple("other.x", nop), "no steps": {Name: "test.x", Queue: jobs.Checks, MaxAttempts: 1},
			"no attempts": {Name: "test.x", Queue: jobs.Checks, Steps: simple("", nop).Steps},
			"bad queue":   {Name: "test.x", Queue: "nope", MaxAttempts: 1, Steps: simple("", nop).Steps},
			"duplicate":   simple("test.sec", nop),
		} {
			r.check(r.Sys.Register("test", typ) != nil, "%s accepted", name)
		}
	})
}
