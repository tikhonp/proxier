package jobs_test

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
)

const day = 24 * time.Hour

func scheduled(t *testing.T, h *jobstest.Harness, c jobs.Schedule) {
	t.Helper()
	reg(t, h.Sys, simple("test.round", nop))
	if c.Name == "" {
		c.Name = "test.round"
	}
	c.Request = func(context.Context) (jobs.Request, error) { return jobs.Request{Type: "test.round"}, nil }
	must(t, h.Sys.RegisterSchedules("test", c))
}

func TestSchedules(t *testing.T) {
	t.Run("no overlap, skip counter, missed run, and setting override", func(t *testing.T) {
		h := newH(t)
		scheduled(t, h, jobs.Schedule{Every: time.Hour, Setting: "test.every"})
		must(t, h.Sys.RunSchedules(bg))
		h.Clock.Advance(10 * time.Hour)
		must(t, h.Sys.RunSchedules(bg))
		h.Clock.Advance(time.Hour) // job still queued -> skipped
		must(t, h.Sys.RunSchedules(bg))
		if count(t, h, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatal("schedule overlapped")
		}
		var s struct {
			Skipped int     `db:"skipped"`
			At      *string `db:"last_skipped_at"`
			Next    string  `db:"next_run_at"`
		}
		if err := h.DB.R.Get(&s, `SELECT skipped, last_skipped_at, next_run_at FROM schedules WHERE name = 'test.round'`); err != nil || s.Skipped != 1 || s.At == nil ||
			s.Next != h.Clock.Now().Add(time.Hour).UTC().Format(db.TimeLayout) {
			t.Fatalf("%+v %v", s, err)
		}

		h2 := newH(t)
		scheduled(t, h2, jobs.Schedule{Every: time.Hour, Setting: "test.every"})
		must(t, h2.Settings.Set(bg, "admin", "test", map[string]string{"test.every": "10m"}))
		must(t, h2.Sys.RunSchedules(bg))
		h2.Clock.Advance(11 * time.Minute)
		must(t, h2.Sys.RunSchedules(bg))
		if count(t, h2, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatal("setting override ignored")
		}
	})

	t.Run("NextRun intervals, jitter, timezones, DST", func(t *testing.T) {
		h := newH(t)
		h.Sys.SetJitter(func(max time.Duration) time.Duration { return max / 2 })
		now := time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC)
		for _, tc := range []struct {
			name, tz string
			sc       jobs.Schedule
			at, want time.Time
		}{
			{"interval", "", jobs.Schedule{Every: 5 * time.Minute}, now, now.Add(5 * time.Minute)},
			{"jitter", "", jobs.Schedule{Every: 5 * time.Minute, Jitter: 20 * time.Second}, now, now.Add(5*time.Minute + 10*time.Second)},
			{"Moscow tomorrow", "Europe/Moscow", jobs.Schedule{At: "03:30"}, now, time.Date(2026, 3, 11, 0, 30, 0, 0, time.UTC)},
			{"Moscow later today", "Europe/Moscow", jobs.Schedule{At: "23:30"}, time.Date(2026, 3, 10, 20, 0, 0, 0, time.UTC), time.Date(2026, 3, 10, 20, 30, 0, 0, time.UTC)},
			{"Berlin DST", "Europe/Berlin", jobs.Schedule{At: "03:30"}, time.Date(2026, 3, 28, 12, 0, 0, 0, time.UTC), time.Date(2026, 3, 29, 1, 30, 0, 0, time.UTC)},
		} {
			if tc.tz != "" {
				must(t, h.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": tc.tz}))
			}
			if got := h.Sys.NextRun(tc.sc, tc.at); !got.Equal(tc.want) {
				t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
			}
		}
	})

	t.Run("enable/disable without catch-up and loop", func(t *testing.T) {
		h := newH(t)
		scheduled(t, h, jobs.Schedule{Every: time.Hour})
		must(t, h.Sys.RunSchedules(bg))
		for _, tc := range []struct {
			on   bool
			want int
		}{{true, 0}, {false, 1}, {false, 1}} {
			must(t, h.Sys.SetScheduleEnabled(bg, "test.round", tc.on, "admin"))
			if got := count(t, h, `SELECT count(*) FROM events WHERE type = 'schedule.enabled_changed'`); got != tc.want {
				t.Fatalf("enabled=%v: %d events", tc.on, got)
			}
		}
		if h.Sys.SetScheduleEnabled(bg, "test.nope", true, "admin") == nil {
			t.Fatal("unknown schedule accepted")
		}
		h.Clock.Advance(10 * time.Hour)
		must(t, h.Sys.RunSchedules(bg))
		if count(t, h, `SELECT count(*) FROM jobs`) != 0 || count(t, h, `SELECT skipped FROM schedules WHERE name = 'test.round'`) != 0 {
			t.Fatal("disabled schedule ran or skipped")
		}
		must(t, h.Sys.SetScheduleEnabled(bg, "test.round", true, "admin"))
		must(t, h.Sys.RunSchedules(bg)) // no catch-up
		if count(t, h, `SELECT count(*) FROM jobs`) != 0 || count(t, h, `SELECT count(*) FROM events WHERE type = 'schedule.enabled_changed'`) != 2 {
			t.Fatal("enable caught up or missed event")
		}
		h.Start(h.Sys)
		h.Clock.Advance(61 * time.Minute)
		h.WaitFor("scheduled job succeeded", func() bool {
			return count(t, h, `SELECT count(*) FROM jobs WHERE state = 'succeeded' AND created_by = 'schedule:test.round'`) == 1
		})
	})
}

func TestRetention(t *testing.T) {
	ago := func(h *jobstest.Harness, d time.Duration) db.Time { return db.At(h.Clock.Now().Add(-d)) }
	h := newH(t)
	q := simple("test.check", nop)
	q.Quiet = true
	reg(t, h.Sys, q, simple("test.sync", nop))

	fin := func(typ, state string, d time.Duration, attempt int) int64 {
		e := enq(t, h, jobs.Request{Type: typ})
		dbtest.MustExec(t, h.DB, `UPDATE jobs SET state = ?, finished_at = ?, attempt = ? WHERE id = ?`, state, ago(h, d), attempt, e.ID)
		return e.ID
	}
	ok31 := fin("test.sync", "succeeded", 31*day, 1)
	dbtest.MustExec(t, h.DB, `INSERT INTO job_log_lines (job_id, seq, time, level, attempt, text) VALUES (?, 1, ?, 'info', 1, 'x')`, ok31, ago(h, 31*day))
	cases := map[string]struct {
		id   int64
		keep bool
	}{
		"failed31": {fin("test.sync", "failed", 31*day, 1), true}, "ok31": {ok31, false},
		"failed91": {fin("test.sync", "failed", 91*day, 1), false}, "ok29": {fin("test.sync", "succeeded", 29*day, 1), true},
		"cleanQ": {fin("test.check", "succeeded", 25*time.Hour, 1), false}, "freshQ": {fin("test.check", "succeeded", 23*time.Hour, 1), true},
		"failedQ": {fin("test.check", "failed", 25*time.Hour, 1), true}, "retriedQ": {fin("test.check", "succeeded", 25*time.Hour, 2), true},
		"canceledQ": {fin("test.check", "cancelled", 25*time.Hour, 0), true}, "loud25h": {fin("test.sync", "succeeded", 25*time.Hour, 1), true},
	}
	if n, err := h.Sys.PruneJobs(bg); err != nil || n != 3 {
		t.Fatalf("PruneJobs: %d %v", n, err)
	}
	for name, tc := range cases {
		if (count(t, h, `SELECT count(*) FROM jobs WHERE id = ?`, tc.id) == 1) != tc.keep {
			t.Errorf("%s: want keep=%v", name, tc.keep)
		}
	}
	if count(t, h, `SELECT count(*) FROM job_log_lines WHERE job_id = ?`, ok31) != 0 || count(t, h, `SELECT count(*) FROM job_steps WHERE job_id = ?`, ok31) != 0 {
		t.Fatal("children outlived deleted job")
	}

	dbtest.MustExec(t, h.DB, `INSERT INTO members (username, password_hash, language, webauthn_user_id, created_at, created_by, password_changed_at) VALUES ('a', 'x', 'en', x'01', ?, 'cli', ?)`, ago(h, 90*day), ago(h, 90*day))
	dbtest.MustExec(t, h.DB, `INSERT INTO sign_in_attempts (ip, time, success) VALUES ('1.1.1.1', ?, 0), ('1.1.1.1', ?, 1)`, ago(h, 31*day), ago(h, day))
	future := db.At(h.Clock.Now().Add(10 * day))
	for _, s := range []struct {
		tok        string
		exp, ended any
		reason     any
	}{
		{"ended-old", future, ago(h, 31*day), "signed_out"}, {"ended-recent", future, ago(h, 2*day), "signed_out"},
		{"expired-old", ago(h, 31*day), nil, nil}, {"open", future, nil, nil},
	} {
		dbtest.MustExec(t, h.DB, `INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, ended_at, end_reason)
			VALUES (CAST(? AS BLOB), 1, ?, ?, ?, 'ip', 'ip', ?, ?)`, s.tok, ago(h, 60*day), ago(h, 60*day), s.exp, s.ended, s.reason)
	}
	if a, s, err := h.Sys.PruneSignIn(bg); err != nil || a != 1 || s != 2 || count(t, h, `SELECT count(*) FROM sessions`) != 2 {
		t.Fatalf("PruneSignIn: %d %d %v", a, s, err)
	}
	for i, n := range []struct {
		state string
		age   time.Duration
	}{{"sent", 91 * day}, {"failed", 91 * day}, {"queued", 91 * day}, {"sent", 89 * day}, {"failed", 2 * day}} {
		dbtest.MustExec(t, h.DB, `INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES (?, 'telegram', 1, 'en', '{}', ?, ?)`, i+1, n.state, ago(h, n.age))
	}
	if n, err := h.Sys.PruneNotifications(bg); err != nil || n != 3 || count(t, h, `SELECT count(*) FROM notifications`) != 2 {
		t.Fatalf("PruneNotifications: %d %v", n, err)
	}
	types, schedules := h.Sys.PlatformTypes()
	must(t, h.Sys.Register("platform", types...))
	must(t, h.Sys.RegisterSchedules("platform", schedules...))
	h.Start(h.Sys)
	e := enq(t, h, jobs.Request{Type: "platform.retention"})
	h.Drain()
	mustState(t, h, e.ID, jobs.Succeeded)
}

func TestLogging(t *testing.T) {
	run := func(t *testing.T, fn func(*jobs.Run), secrets map[string]string) (*jobstest.Harness, int64, []string) {
		h := newH(t)
		reg(t, h.Sys, simple("test.log", func(_ context.Context, r *jobs.Run) error { fn(r); return nil }))
		h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "test.log", Secrets: secrets})
		h.Drain()
		mustState(t, h, e.ID, jobs.Succeeded)
		return h, e.ID, logs(t, h, e.ID)
	}

	t.Run("redaction, truncation, and Writer", func(t *testing.T) {
		uuid, esc, sec := "3f6c1c0e-8c1d-4c57-9a0e-52d1f0b6a111", "a b&c=d", "SECRETSECRETSECRETSECRET"
		_, _, lines := run(t, func(r *jobs.Run) {
			r.Log().Redact(uuid)
			r.Log().Info("logging in with %s", "hunter2-root-password")
			r.Log().Info("client id %s", uuid)
			r.Log().Info("link /s/%s ok", "tok_ABCDEF123")
			r.Log().Info("GET /x?p=%s", url.QueryEscape(esc))
			r.Log().Info("raw %s", esc)
			r.Log().Info("%s", strings.Repeat("x", 5000))
			r.Log().Info("%s%s%s", strings.Repeat("a", 3990), sec, strings.Repeat("b", 100))
			w := r.Log().Writer("info")
			_, _ = fmt.Fprint(w, "one\ntw")
			_, _ = fmt.Fprint(w, "o\r\nthree")
			_ = w.Close()
		}, map[string]string{"pw": "hunter2-root-password", "tok": "tok_ABCDEF123", "esc": esc, "sec": sec})

		all := strings.Join(lines, "\n")
		for _, leaked := range []string{"hunter2", uuid, "tok_ABCDEF", esc, url.QueryEscape(esc), "SECRET"} {
			if strings.Contains(all, leaked) {
				t.Fatalf("%q leaked", leaked)
			}
		}
		for _, want := range []string{"logging in with •••", "link /s/••• ok", "GET /x?p=•••", "raw •••"} {
			if !slices.Contains(lines, want) {
				t.Fatalf("missing %q", want)
			}
		}
		n := len(lines)
		long, cutSec := lines[n-5], lines[n-4]
		if utf8.RuneCountInString(long) != 4000+len([]rune("… (truncated)")) || !strings.HasSuffix(long, "… (truncated)") || !strings.Contains(cutSec, "•••") {
			t.Fatalf("truncation/redaction bad: len=%d", utf8.RuneCountInString(long))
		}
		if lines[n-3] != "one" || lines[n-2] != "two" || lines[n-1] != "three" {
			t.Fatalf("writer: %q", lines[n-3:])
		}
	})

	t.Run("head/tail marker and hidden before drop", func(t *testing.T) {
		h, id, _ := run(t, func(r *jobs.Run) {
			for i := 1; i <= 14999; i++ {
				r.Log().Info("line %d", i)
			}
		}, nil)
		if j := job(t, h, id); j.LogDropped != 5000 {
			t.Fatalf("dropped %d", j.LogDropped)
		}
		var kept []struct {
			ID    int64  `db:"id"`
			Level string `db:"level"`
			Text  string `db:"text"`
		}
		must(t, h.DB.R.Select(&kept, `SELECT id, level, text FROM job_log_lines WHERE job_id = ? ORDER BY id`, id))
		if len(kept) != 10001 || kept[0].Level != "step" || kept[1].Text != "line 1" || kept[4999].Text != "line 4999" ||
			kept[5000].Level != "marker" || kept[5000].Text != "… 5000 lines dropped …" ||
			kept[5001].Text != "line 10000" || kept[10000].Text != "line 14999" {
			t.Fatalf("len=%d marker=%+v", len(kept), kept[5000])
		}
		for i := 1; i < len(kept); i++ {
			if kept[i].ID <= kept[i-1].ID {
				t.Fatal("non-monotonic line ids")
			}
		}
		if tail, err := h.Sys.LogTail(bg, id, 3); err != nil || len(tail) != 3 || tail[2].Text != "line 14999" {
			t.Fatalf("%+v %v", tail, err)
		}

		h2, id2, _ := run(t, func(r *jobs.Run) {
			for i := 1; i <= 6000; i++ {
				r.Log().Info("line %d", i)
			}
		}, nil)
		after, err := h2.Sys.LogAfter(bg, id2, 0, 20000)
		must(t, err)
		for _, l := range after {
			if l.Level == "marker" {
				t.Fatal("marker shown without drop")
			}
		}
	})
}
