package jobs_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
)

var bg = context.Background()

func nop(context.Context, *jobs.Run) error { return nil }
func newH(t *testing.T) *jobstest.Harness  { t.Helper(); return jobstest.New(t) }
func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func reg(t *testing.T, s *jobs.System, types ...jobs.Type) {
	t.Helper()
	must(t, s.Register("test", types...))
}
func simple(name string, run func(context.Context, *jobs.Run) error) jobs.Type {
	return jobs.Type{Name: name, Queue: jobs.Checks, MaxAttempts: 1, Steps: []jobs.Step{{Name: "run", Run: run}}}
}
func enq(t *testing.T, h *jobstest.Harness, r jobs.Request) jobs.Enqueued {
	t.Helper()
	if r.CreatedBy == "" {
		r.CreatedBy = "admin"
	}
	e, err := h.Sys.EnqueueNow(bg, r)
	must(t, err)
	return e
}
func count(t *testing.T, h *jobstest.Harness, q string, args ...any) int {
	t.Helper()
	return dbtest.Count(t, h.DB, q, args...)
}
func logs(t *testing.T, h *jobstest.Harness, id int64) []string {
	t.Helper()
	var out []string
	must(t, h.DB.R.Select(&out, `SELECT text FROM job_log_lines WHERE job_id = ? ORDER BY id`, id))
	return out
}
func mustState(t *testing.T, h *jobstest.Harness, id int64, want jobs.State) {
	t.Helper()
	if got := h.State(id); got != want {
		t.Fatalf("job %d state = %s, want %s", id, got, want)
	}
}
func job(t *testing.T, h *jobstest.Harness, id int64) jobs.Job {
	t.Helper()
	j, err := h.Sys.Job(bg, id)
	must(t, err)
	return j
}

type gate struct {
	reached atomic.Int32
	ch      chan struct{}
}

func newGate() *gate     { return &gate{ch: make(chan struct{})} }
func (g *gate) release() { close(g.ch) }
func (g *gate) wait(ctx context.Context) error {
	g.reached.Add(1)
	select {
	case <-g.ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func waitInt(t *testing.T, h *jobstest.Harness, what string, f func() int32, want int32) {
	t.Helper()
	h.WaitFor(what, func() bool { return f() >= want })
}

func TestCoalescingEnqueueAndTx(t *testing.T) {
	t.Run("merges payload and keeps later run_after", func(t *testing.T) {
		h := newH(t)
		reg(t, h.Sys, simple("test.sync", nop))
		a := enq(t, h, jobs.Request{Type: "test.sync", Payload: map[string]any{"a": 1}, CoalescingKey: "3", Delay: 10 * time.Second})
		b := enq(t, h, jobs.Request{Type: "test.sync", Payload: map[string]any{"b": 2}, CoalescingKey: "3", Delay: 60 * time.Second})
		c := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "3", Delay: 5 * time.Second})
		j := job(t, h, a.ID)
		var p map[string]int
		_ = json.Unmarshal(j.Payload, &p)
		if a.Merged || !b.Merged || !c.Merged || a.ID != b.ID || a.ID != c.ID ||
			p["a"] != 1 || p["b"] != 2 || j.Merged != 2 || !j.RunAfter.Equal(h.Clock.Now().Add(60*time.Second)) || count(t, h, `SELECT count(*) FROM jobs`) != 1 {
			t.Fatalf("a=%+v b=%+v c=%+v j=%+v", a, b, c, j)
		}
	})

	t.Run("queues one follow-up while running", func(t *testing.T) {
		h, g := newH(t), newGate()
		reg(t, h.Sys, simple("test.sync", func(ctx context.Context, _ *jobs.Run) error { return g.wait(ctx) }))
		h.Start(h.Sys)
		first := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "3", ResourceKey: "router:3"})
		waitInt(t, h, "first running", g.reached.Load, 1)
		second := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "3", ResourceKey: "router:3"})
		third := enq(t, h, jobs.Request{Type: "test.sync", CoalescingKey: "3", ResourceKey: "router:3"})
		if second.ID == first.ID || second.Merged || third.ID != second.ID || !third.Merged {
			t.Fatalf("second=%+v third=%+v", second, third)
		}
		g.release()
		h.Drain()
		if n := count(t, h, `SELECT count(*) FROM jobs`); n != 2 {
			t.Fatalf("%d jobs", n)
		}
	})

	t.Run("skips started jobs and isolates types", func(t *testing.T) {
		h := newH(t)
		reg(t, h.Sys,
			jobs.Type{Name: "test.a", Queue: jobs.Checks, MaxAttempts: 2, Backoff: []time.Duration{time.Hour},
				Steps: []jobs.Step{{Name: "run", Run: func(context.Context, *jobs.Run) error { return errors.New("boom") }}}},
			simple("test.b", nop))
		h.Start(h.Sys)
		a := enq(t, h, jobs.Request{Type: "test.a", CoalescingKey: "k"})
		h.Drain()
		mustState(t, h, a.ID, jobs.Queued)
		b := enq(t, h, jobs.Request{Type: "test.a", CoalescingKey: "k", Delay: time.Minute})
		c := enq(t, h, jobs.Request{Type: "test.b", CoalescingKey: "k", Delay: time.Minute})
		if b.Merged || b.ID == a.ID || c.Merged || c.ID == b.ID {
			t.Fatalf("a=%+v b=%+v c=%+v", a, b, c)
		}
	})

	t.Run("SkipIfBusy, caller tx, and validation", func(t *testing.T) {
		h := newH(t)
		reg(t, h.Sys, simple("test.redeploy", nop), simple("test.check", nop), simple("test.sync", nop))
		enq(t, h, jobs.Request{Type: "test.redeploy", ResourceKey: "server:12"})
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.check", ResourceKey: "server:12", SkipIfBusy: true, CreatedBy: "system"}); !errors.Is(err, jobs.ErrSkipped) {
			t.Fatalf("SkipIfBusy: %v", err)
		}
		_, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.check", ResourceKey: "server:13", SkipIfBusy: true, CreatedBy: "system"})
		must(t, err)

		boom := errors.New("caller failed")
		if err := h.DB.Write(bg, func(tx *sqlx.Tx) error {
			_, err := h.Sys.Enqueue(bg, tx, jobs.Request{Type: "test.sync", CreatedBy: "admin"})
			return errors.Join(err, boom)
		}); !errors.Is(err, boom) || count(t, h, `SELECT count(*) FROM jobs`) != 2 {
			t.Fatalf("rollback: %v", err)
		}
		must(t, h.DB.Write(bg, func(tx *sqlx.Tx) error {
			_, err := h.Sys.Enqueue(bg, tx, jobs.Request{Type: "test.sync", CreatedBy: "admin"})
			return err
		}))
		if count(t, h, `SELECT count(*) FROM jobs`) != 3 {
			t.Fatal("tx commit missing")
		}

		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.nope", CreatedBy: "admin"}); !errors.Is(err, jobs.ErrUnknownType) {
			t.Fatalf("unknown type: %v", err)
		}
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.sync"}); err == nil {
			t.Fatal("missing CreatedBy accepted")
		}
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.sync", Payload: map[string]string{"v": strings.Repeat("x", 70<<10)}, CreatedBy: "admin"}); !errors.Is(err, jobs.ErrPayloadTooLarge) {
			t.Fatalf("large payload: %v", err)
		}
		half := strings.Repeat("y", 40<<10)
		a := enq(t, h, jobs.Request{Type: "test.sync", Payload: map[string]string{"a": half}, CoalescingKey: "k", Delay: time.Minute})
		if _, err := h.Sys.EnqueueNow(bg, jobs.Request{Type: "test.sync", Payload: map[string]string{"b": half}, CoalescingKey: "k", Delay: time.Minute, CreatedBy: "admin"}); !errors.Is(err, jobs.ErrPayloadTooLarge) {
			t.Fatalf("large merge: %v", err)
		}
		if j := job(t, h, a.ID); j.Merged != 0 || strings.Contains(string(j.Payload), `"b"`) {
			t.Fatal("queued job mutated on failed merge")
		}
	})
}

func TestQueriesAndDemo(t *testing.T) {
	t.Run("Busy, Holding, CancelQueued", func(t *testing.T) {
		h, g := newH(t), newGate()
		reg(t, h.Sys, simple("test.hold", func(ctx context.Context, _ *jobs.Run) error { return g.wait(ctx) }), simple("test.resume", nop))
		h.Start(h.Sys)
		busy := func(k string) bool { b, err := h.Sys.Busy(bg, k); must(t, err); return b }
		if busy("server:7") {
			t.Fatal("busy with no job")
		}
		enq(t, h, jobs.Request{Type: "test.hold", ResourceKey: "server:7", Delay: time.Hour})
		if busy("server:7") {
			t.Fatal("queued job made key busy")
		}
		enq(t, h, jobs.Request{Type: "test.hold", ResourceKey: "server:7"})
		enq(t, h, jobs.Request{Type: "test.hold", ResourceKey: "server:8"})
		waitInt(t, h, "jobs running", g.reached.Load, 2)
		if !busy("server:7") || busy("server:9") {
			t.Fatal("unexpected busy state")
		}
		if held, err := h.Sys.Holding(bg, "server:7"); err != nil || len(held) != 2 || held[0].State != jobs.Queued || held[1].State != jobs.Running || held[0].Type != "test.hold" {
			t.Fatalf("held: %+v %v", held, err)
		}
		if none, _ := h.Sys.Holding(bg, "server:9"); len(none) != 0 {
			t.Fatalf("other key: %+v", none)
		}
		g.release()
		h.WaitFor("key free", func() bool { return !busy("server:7") })

		a := enq(t, h, jobs.Request{Type: "test.resume", Subject: events.Subject{Type: "server", ID: "1"}, Delay: time.Hour})
		b := enq(t, h, jobs.Request{Type: "test.resume", Subject: events.Subject{Type: "server", ID: "2"}, Delay: time.Hour})
		var n int
		must(t, h.DB.Write(bg, func(tx *sqlx.Tx) (err error) {
			n, err = h.Sys.CancelQueued(bg, tx, "test.resume", events.Subject{Type: "server", ID: "1"}, "admin")
			return err
		}))
		if n != 1 {
			t.Fatalf("cancelled %d", n)
		}
		mustState(t, h, a.ID, jobs.Cancelled)
		mustState(t, h, b.ID, jobs.Queued)
	})

	t.Run("DemoJob counts, cancels, fails", func(t *testing.T) {
		h := newH(t)
		types, _ := h.Sys.PlatformTypes()
		must(t, h.Sys.Register("platform", types...))
		h.Start(h.Sys)

		ok := enq(t, h, jobs.Request{Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 3, IntervalMS: 5}})
		h.Drain()
		mustState(t, h, ok.ID, jobs.Succeeded)
		if l := logs(t, h, ok.ID); !slices.Contains(l, "Counting: 3 of 3") || !slices.Contains(l, "Done") {
			t.Fatalf("%q", l)
		}

		can := enq(t, h, jobs.Request{Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 100000, IntervalMS: 5}})
		h.WaitFor("counting lines", func() bool {
			return count(t, h, `SELECT count(*) FROM job_log_lines WHERE job_id = ? AND text LIKE 'Counting%'`, can.ID) >= 3
		})
		must(t, h.Sys.Cancel(bg, can.ID, "admin"))
		h.Drain()
		mustState(t, h, can.ID, jobs.Cancelled)

		fail := enq(t, h, jobs.Request{Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 1, IntervalMS: 5, Fail: true}})
		h.Drain()
		if j := job(t, h, fail.ID); j.State != jobs.Failed || j.Error != "demo failure, as asked" || j.ErrorStep != "finish" ||
			count(t, h, `SELECT count(*) FROM events WHERE type = 'job.failed'`) != 1 {
			t.Fatalf("%+v", j)
		}
	})
}
