package jobs_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

func provisioning(name string, run func(context.Context, *jobs.Run) error) jobs.Type {
	return jobs.Type{Name: name, Queue: jobs.Provisioning, MaxAttempts: 1, Steps: []jobs.Step{{Name: "run", Run: run}}}
}

func TestConcurrencyAndResourceKeys(t *testing.T) {
	t.Run("queue limit and resource key serialization", func(t *testing.T) {
		h, g := newH(t), newGate()
		var mu sync.Mutex
		live := map[string]int{}
		var overlap atomic.Bool
		reg(t, h.Sys,
			provisioning("test.provision", func(ctx context.Context, _ *jobs.Run) error { return g.wait(ctx) }),
			simple("test.sync", func(_ context.Context, r *jobs.Run) error {
				k := r.Info().ResourceKey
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
		h.Start(h.Sys)
		for i := range 3 {
			enq(t, h, jobs.Request{Type: "test.provision", ResourceKey: fmt.Sprintf("server:%d", i+1)})
		}
		waitInt(t, h, "two running", g.reached.Load, 2)
		time.Sleep(80 * time.Millisecond)
		if count(t, h, `SELECT count(*) FROM jobs WHERE state = 'running'`) != 2 || count(t, h, `SELECT count(*) FROM jobs WHERE state = 'queued'`) != 1 {
			t.Fatal("wrong running/queued split")
		}
		g.release()
		for range 4 {
			enq(t, h, jobs.Request{Type: "test.sync", ResourceKey: "router:3"})
		}
		other := enq(t, h, jobs.Request{Type: "test.sync", ResourceKey: "router:4"})
		h.Drain()
		if overlap.Load() || h.State(other.ID) != jobs.Succeeded || count(t, h, `SELECT count(*) FROM jobs WHERE state = 'succeeded'`) != 8 {
			t.Fatal("concurrency or resource key check failed")
		}
	})

	t.Run("kick wakes every pool and key waiters", func(t *testing.T) {
		h := newH(t)
		h.Sys.Poll = time.Hour
		reg(t, h.Sys,
			simple("test.check", func(context.Context, *jobs.Run) error { time.Sleep(20 * time.Millisecond); return nil }),
			provisioning("test.provision", nop))
		h.Start(h.Sys)
		time.Sleep(40 * time.Millisecond)
		ids := []int64{
			enq(t, h, jobs.Request{Type: "test.check", ResourceKey: "server:1"}).ID,
			enq(t, h, jobs.Request{Type: "test.check", ResourceKey: "server:1"}).ID,
			enq(t, h, jobs.Request{Type: "test.provision"}).ID,
		}
		h.WaitFor("kicked jobs succeeded", func() bool {
			for _, id := range ids {
				if h.State(id) != jobs.Succeeded {
					return false
				}
			}
			return true
		})
	})
}

func TestCancelModes(t *testing.T) {
	t.Run("queued, step boundary, and mid-step Cancelling", func(t *testing.T) {
		h, g, started := newH(t), newGate(), make(chan struct{})
		var ran, second, onCancelled atomic.Int32
		var by string
		reg(t, h.Sys,
			simple("test.sync", func(context.Context, *jobs.Run) error { ran.Add(1); return nil }),
			jobs.Type{Name: "test.provision", Queue: jobs.Provisioning, MaxAttempts: 1,
				Steps: []jobs.Step{
					{Name: "install", Run: func(ctx context.Context, _ *jobs.Run) error { return g.wait(ctx) }},
					{Name: "configure", Run: func(context.Context, *jobs.Run) error { second.Add(1); return nil }},
				},
				OnCancelled: func(_ context.Context, _ *sqlx.Tx, _ jobs.Info, who string) error {
					onCancelled.Add(1)
					by = who
					return nil
				}},
			simple("test.long", func(ctx context.Context, r *jobs.Run) error {
				close(started)
				select {
				case <-r.Cancelling():
					return jobs.ErrCancelled
				case <-ctx.Done():
					return ctx.Err()
				}
			}))

		q := enq(t, h, jobs.Request{Type: "test.sync", Delay: time.Hour})
		must(t, h.Sys.Cancel(bg, q.ID, "admin"))
		mustState(t, h, q.ID, jobs.Cancelled)
		if err := h.Sys.Cancel(bg, q.ID, "admin"); !errors.Is(err, jobs.ErrNotActive) {
			t.Fatalf("second cancel: %v", err)
		}
		h.Clock.Advance(2 * time.Hour)
		h.Start(h.Sys)

		p := enq(t, h, jobs.Request{Type: "test.provision", ResourceKey: "server:12"})
		l := enq(t, h, jobs.Request{Type: "test.long"})
		waitInt(t, h, "install running", g.reached.Load, 1)
		<-started
		must(t, h.Sys.Cancel(bg, p.ID, "admin"))
		must(t, h.Sys.Cancel(bg, l.ID, "admin"))
		g.release()
		h.Drain()
		mustState(t, h, p.ID, jobs.Cancelled)
		mustState(t, h, l.ID, jobs.Cancelled)
		if ran.Load() != 0 || second.Load() != 0 || onCancelled.Load() != 1 || by != "admin" || !slices.Contains(logs(t, h, p.ID), "Cancelled by admin") {
			t.Fatalf("ran=%d second=%d onCancelled=%d by=%q", ran.Load(), second.Load(), onCancelled.Load(), by)
		}
	})
}

func TestRetriesBackoffAndResume(t *testing.T) {
	t.Run("backoff, Defer, and cross-release step match", func(t *testing.T) {
		h := newH(t)
		var a, b, c, defRuns atomic.Int32
		inc := func(n *atomic.Int32) func(context.Context, *jobs.Run) error {
			return func(context.Context, *jobs.Run) error { n.Add(1); return nil }
		}
		v1 := jobs.Type{Name: "test.sync", Queue: jobs.Routers, MaxAttempts: 2, Backoff: []time.Duration{time.Minute}, Steps: []jobs.Step{
			{Name: "a", Run: inc(&a)},
			{Name: "b", Run: func(context.Context, *jobs.Run) error {
				if b.Add(1) == 1 {
					return errors.New("router unreachable")
				}
				return nil
			}},
		}}
		reg(t, h.Sys, v1, jobs.Type{Name: "test.send", Queue: jobs.Notify, MaxAttempts: 1, Steps: []jobs.Step{{Name: "send", Run: func(context.Context, *jobs.Run) error {
			if defRuns.Add(1) == 1 {
				return jobs.Defer(time.Minute, "rate limited")
			}
			return nil
		}}}})
		stop := h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "test.sync", ResourceKey: "router:3"})
		d := enq(t, h, jobs.Request{Type: "test.send"})
		h.Drain()
		if j := job(t, h, e.ID); j.State != jobs.Queued || j.Attempt != 1 || !j.RunAfter.After(h.Clock.Now().Add(59*time.Second)) {
			t.Fatalf("sync: %+v", j)
		}
		if j := job(t, h, d.ID); j.State != jobs.Queued || j.Attempt != 0 {
			t.Fatalf("defer: %+v", j)
		}
		stop()

		// Release adds step "c" between "a" and "b".
		next, v2 := h.NewSystem(), v1
		v2.Steps = []jobs.Step{{Name: "a", Run: inc(&a)}, {Name: "c", Run: inc(&c)}, v1.Steps[1]}
		reg(t, next, v2, jobs.Type{Name: "test.send", Queue: jobs.Notify, MaxAttempts: 1, Steps: []jobs.Step{{Name: "send", Run: nop}}})
		h.Clock.Advance(2 * time.Minute)
		h.Start(next)
		h.Drain()
		mustState(t, h, e.ID, jobs.Succeeded)
		if j := job(t, h, d.ID); j.State != jobs.Succeeded || j.Attempt != 1 {
			t.Fatalf("defer final: %+v", j)
		}
		if a.Load() != 1 || c.Load() != 1 || b.Load() != 2 {
			t.Fatalf("a=%d b=%d c=%d", a.Load(), b.Load(), c.Load())
		}
		var attempts []int
		if err := h.DB.R.Select(&attempts, `SELECT DISTINCT attempt FROM job_log_lines WHERE job_id = ? AND level = 'step' ORDER BY attempt`, e.ID); err != nil || !slices.Equal(attempts, []int{1, 2}) {
			t.Fatalf("attempts=%v err=%v", attempts, err)
		}
	})

	t.Run("Retry and RetryWithTx carry steps and patch payload/secrets", func(t *testing.T) {
		h := newH(t)
		var first, second atomic.Int32
		var fail atomic.Bool
		fail.Store(true)
		var seen sync.Map
		reg(t, h.Sys, jobs.Type{Name: "test.provision", Queue: jobs.Provisioning, MaxAttempts: 1, Steps: []jobs.Step{
			{Name: "connect", Run: func(context.Context, *jobs.Run) error { first.Add(1); return nil }},
			{Name: "install", Run: func(_ context.Context, r *jobs.Run) error {
				second.Add(1)
				var p struct {
					A string `json:"a"`
					B bool   `json:"b"`
				}
				if err := r.Payload(&p); err != nil {
					return err
				}
				pw, _, _ := r.Secret("root_password")
				other, _, _ := r.Secret("other")
				seen.Store(r.Info().ID, fmt.Sprintf("%s|%v|%s|%s", p.A, p.B, pw, other))
				if fail.Load() {
					return errors.New("apt failed")
				}
				return nil
			}},
		}})
		h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "test.provision", ResourceKey: "server:1",
			Payload: map[string]any{"a": "kept", "b": false}, Secrets: map[string]string{"root_password": "old", "other": "stays"}})
		h.Drain()
		mustState(t, h, e.ID, jobs.Failed)
		if _, err := h.Sys.Retry(bg, 999, "admin"); !errors.Is(err, jobs.ErrNotFound) {
			t.Fatalf("missing retry: %v", err)
		}
		boom, before := errors.New("boom"), count(t, h, `SELECT count(*) FROM jobs`)
		if err := h.DB.Write(bg, func(tx *sqlx.Tx) error {
			_, err := h.Sys.RetryWithTx(bg, tx, e.ID, "admin", jobs.RetryOptions{})
			return errors.Join(err, boom)
		}); !errors.Is(err, boom) || count(t, h, `SELECT count(*) FROM jobs`) != before {
			t.Fatalf("rolled-back retry: %v", err)
		}
		fail.Store(false)
		var id int64
		must(t, h.DB.Write(bg, func(tx *sqlx.Tx) (err error) {
			id, err = h.Sys.RetryWithTx(bg, tx, e.ID, "admin", jobs.RetryOptions{
				Payload: map[string]any{"b": true}, Secrets: map[string]string{"root_password": "new"},
			})
			return err
		}))
		h.Sys.Kick()
		h.Drain()
		j := job(t, h, id)
		steps, _ := h.Sys.Steps(bg, id)
		got, _ := seen.Load(id)
		if j.State != jobs.Succeeded || j.RetryOf != e.ID || first.Load() != 1 || second.Load() != 2 ||
			steps[0].CarriedFrom != e.ID || steps[1].CarriedFrom != 0 || got != "kept|true|new|stays" {
			t.Fatalf("j=%+v steps=%+v got=%v", j, steps, got)
		}
		if _, err := h.Sys.Retry(bg, id, "admin"); !errors.Is(err, jobs.ErrNotRetryable) {
			t.Fatalf("retry succeeded: %v", err)
		}
	})
}

func TestRestartShutdownReapAndHealth(t *testing.T) {
	t.Run("restart resumes normal job and fails NoResume", func(t *testing.T) {
		h, g, g2 := newH(t), newGate(), newGate()
		var first, second atomic.Int32
		mk := func() []jobs.Type {
			once := simple("test.once", func(ctx context.Context, _ *jobs.Run) error { return g2.wait(ctx) })
			once.NoResume = true
			return []jobs.Type{
				{Name: "test.sync", Queue: jobs.Routers, MaxAttempts: 1, Steps: []jobs.Step{
					{Name: "prepare", Run: func(context.Context, *jobs.Run) error { first.Add(1); return nil }},
					{Name: "push", Run: func(ctx context.Context, r *jobs.Run) error {
						if second.Add(1) == 1 {
							return g.wait(ctx)
						}
						r.Log().Info("pushed")
						return nil
					}},
				}},
				once,
			}
		}
		reg(t, h.Sys, mk()...)
		h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "test.sync", ResourceKey: "router:3"})
		e2 := enq(t, h, jobs.Request{Type: "test.once"})
		waitInt(t, h, "push running", g.reached.Load, 1)
		waitInt(t, h, "once running", g2.reached.Load, 1)

		b := h.NewSystem()
		reg(t, b, mk()...)
		h.Start(b)
		h.WaitFor("both settled", func() bool { return h.State(e.ID) == jobs.Succeeded && h.State(e2.ID) == jobs.Failed })
		lines := logs(t, h, e.ID)
		if j := job(t, h, e.ID); first.Load() != 1 || second.Load() != 2 || j.Attempt != 1 ||
			!slices.Contains(lines, "Interrupted by restart") || !slices.Contains(lines, "pushed") {
			t.Fatalf("resumed: first=%d second=%d attempt=%d lines=%q", first.Load(), second.Load(), j.Attempt, lines)
		}
		if j2 := job(t, h, e2.ID); j2.Error != "interrupted by restart" || count(t, h, `SELECT count(*) FROM events WHERE type = 'job.failed'`) != 1 {
			t.Fatalf("noresume: %+v", j2)
		}
		g.release()
		g2.release()
		time.Sleep(60 * time.Millisecond)
		mustState(t, h, e.ID, jobs.Succeeded)
	})

	t.Run("shutdown interrupts, reap recovers expired lease, health detects stall", func(t *testing.T) {
		h, g := newH(t), newGate()
		reg(t, h.Sys, simple("test.long", func(ctx context.Context, _ *jobs.Run) error { return g.wait(ctx) }))
		stop := h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "test.long"})
		waitInt(t, h, "running", g.reached.Load, 1)
		stop()
		mustState(t, h, e.ID, jobs.Interrupted)
		if !slices.Contains(logs(t, h, e.ID), "Interrupted by restart") {
			t.Fatal(logs(t, h, e.ID))
		}

		h2, g2 := newH(t), newGate()
		reg(t, h2.Sys, simple("test.stuck", func(ctx context.Context, _ *jobs.Run) error { return g2.wait(ctx) }))
		h2.Start(h2.Sys)
		s := enq(t, h2, jobs.Request{Type: "test.stuck"})
		waitInt(t, h2, "stuck running", g2.reached.Load, 1)
		must(t, h2.Sys.Health())
		h2.Clock.Advance(2 * time.Minute)
		if h2.Sys.Health() == nil {
			t.Fatal("expected unhealthy on expired lease")
		}
		must(t, h2.Sys.Reap(bg))
		if !slices.Contains(logs(t, h2, s.ID), "Interrupted: the runner stopped responding") {
			t.Fatal(logs(t, h2, s.ID))
		}
		h2.WaitFor("healthy again", func() bool { return h2.Sys.Health() == nil })

		h3 := newH(t)
		h3.Sys.SetTick("queue:checks", h3.Clock.Now())
		must(t, h3.Sys.Health())
		h3.Clock.Advance(31 * time.Second)
		if h3.Sys.Health() == nil {
			t.Fatal("stalled pool should fail health")
		}
		h3.Sys.SetTick("queue:checks", h3.Clock.Now())
		must(t, h3.Sys.Health())
	})
}

func TestFailuresHooksSecretsAndRegister(t *testing.T) {
	t.Run("permanent error, redaction, OnFailed, and OnSucceeded", func(t *testing.T) {
		h := newH(t)
		must(t, h.Events.Declare(events.Type{Name: "test.sync_failed", Module: "platform"}))
		var runs atomic.Int32
		var sawCause, keyFree bool
		gone := errors.New("exit status 1")

		okT := simple("test.change", nop)
		okT.OnSucceeded = func(ctx context.Context, tx *sqlx.Tx, j jobs.Info) error {
			var n int
			err := tx.GetContext(ctx, &n, `SELECT count(*) FROM jobs WHERE resource_key = ? AND state = 'running'`, j.ResourceKey)
			keyFree = n == 0
			return err
		}
		badT := simple("test.broken_hook", nop)
		badT.OnSucceeded = func(context.Context, *sqlx.Tx, jobs.Info) error { return errors.New("hook down") }
		reg(t, h.Sys,
			jobs.Type{Name: "test.perm", Queue: jobs.Routers, MaxAttempts: 3, Backoff: []time.Duration{time.Second},
				Steps: []jobs.Step{{Name: "push", Run: func(context.Context, *jobs.Run) error {
					runs.Add(1)
					return jobs.Permanent(errors.New("bad credentials"))
				}}}},
			jobs.Type{Name: "test.redact", Queue: jobs.Routers, MaxAttempts: 2, Backoff: []time.Duration{0},
				Steps: []jobs.Step{{Name: "push", Run: func(_ context.Context, r *jobs.Run) error {
					r.Log().Redact("uuid-added-by-module")
					return fmt.Errorf("stderr: login hunter2-root-password, client uuid-added-by-module: %w", gone)
				}}},
				OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, err error) error {
					sawCause = errors.Is(err, gone)
					_, e := h.Events.Record(ctx, tx, events.Event{Type: "test.sync_failed", Actor: j.Actor(), Subject: j.Subject, Payload: map[string]any{"error": err.Error()}})
					return e
				}},
			okT, badT)
		h.Start(h.Sys)
		p := enq(t, h, jobs.Request{Type: "test.perm", ResourceKey: "router:3"})
		r := enq(t, h, jobs.Request{Type: "test.redact", ResourceKey: "router:4", Secrets: map[string]string{"pw": "hunter2-root-password"}})
		a := enq(t, h, jobs.Request{Type: "test.change", ResourceKey: "server:1"})
		b := enq(t, h, jobs.Request{Type: "test.broken_hook", ResourceKey: "server:2"})
		h.Drain()

		evs, err := events.After(bg, h.DB.R, 0, 10)
		must(t, err)
		if j := job(t, h, p.ID); j.State != jobs.Failed || runs.Load() != 1 || j.Error != "bad credentials" || j.ErrorStep != "push" {
			t.Fatalf("perm: %+v", j)
		}
		want := "stderr: login •••, client •••: exit status 1"
		var stepErr string
		_ = h.DB.R.Get(&stepErr, `SELECT error FROM job_steps WHERE job_id = ?`, r.ID)
		if j := job(t, h, r.ID); j.State != jobs.Failed || j.Error != want || !sawCause || stepErr != want {
			t.Fatalf("redact: %+v stepErr=%q", j, stepErr)
		}
		for _, l := range logs(t, h, r.ID) {
			if strings.Contains(l, "hunter2") || strings.Contains(l, "uuid-added") {
				t.Fatalf("secret leaked: %q", l)
			}
		}
		byType := map[string]events.Event{}
		for _, ev := range evs {
			byType[ev.Type] = ev
		}
		if fe := byType["job.failed"]; fe.Payload["type"] != "test.perm" || fe.Actor != events.JobActor(p.ID) || fe.Subject != (events.Subject{Type: "job", ID: "1"}) {
			t.Fatalf("job.failed: %+v", fe)
		}
		if byType["test.sync_failed"].Payload["error"] != want || !keyFree {
			t.Fatalf("hooks: ev=%+v keyFree=%v", byType["test.sync_failed"], keyFree)
		}
		mustState(t, h, a.ID, jobs.Succeeded)
		mustState(t, h, b.ID, jobs.Succeeded)
	})

	t.Run("secrets seal, delete, re-seal on retry, and Register validation", func(t *testing.T) {
		h := newH(t)
		var readBack string
		var gone bool
		reg(t, h.Sys, jobs.Type{Name: "test.provision", Queue: jobs.Provisioning, MaxAttempts: 1, Steps: []jobs.Step{
			{Name: "login", Run: func(ctx context.Context, r *jobs.Run) error {
				v, ok, _ := r.Secret("root_password")
				if !ok {
					t.Error("secret missing")
				}
				readBack = v
				return r.DeleteSecret(ctx, "root_password")
			}},
			{Name: "after", Run: func(_ context.Context, r *jobs.Run) error {
				var blob []byte
				if err := h.DB.R.Get(&blob, `SELECT secrets FROM jobs WHERE id = ?`, r.Info().ID); err != nil {
					return err
				}
				m, err := h.Sys.OpenSecretsForTest(r.Info().ID, blob)
				if err != nil {
					return err
				}
				_, hasPW := m["root_password"]
				_, hasKeep := m["keep"]
				gone = !hasPW && hasKeep
				if _, ok, _ := r.Secret("root_password"); ok {
					t.Error("deleted secret still in run")
				}
				return jobs.Permanent(context.Canceled)
			}},
		}})
		h.Start(h.Sys)
		e := enq(t, h, jobs.Request{Type: "test.provision", Secrets: map[string]string{"root_password": "hunter2", "keep": "k"}})
		var blob []byte
		_ = h.DB.R.Get(&blob, `SELECT secrets FROM jobs WHERE id = ?`, e.ID)
		if len(blob) == 0 || strings.Contains(string(blob), "hunter2") {
			t.Fatal("secrets not sealed")
		}
		if _, err := h.Vault.Open(blob, "job:999:payload"); err == nil {
			t.Fatal("wrong AAD accepted")
		}
		_, err := h.Vault.Open(blob, "job:1:payload")
		must(t, err)
		h.Drain()
		if readBack != "hunter2" || !gone {
			t.Fatalf("readBack=%q gone=%v", readBack, gone)
		}
		id, err := h.Sys.Retry(bg, e.ID, "admin")
		must(t, err)
		_ = h.DB.R.Get(&blob, `SELECT secrets FROM jobs WHERE id = ?`, id)
		if _, err := h.Vault.Open(blob, "job:1:payload"); err == nil {
			t.Fatal("retry kept old AAD")
		}
		_, err = h.Vault.Open(blob, "job:2:payload")
		must(t, err)

		for name, typ := range map[string]jobs.Type{
			"wrong prefix": simple("other.x", nop),
			"no steps":     {Name: "test.x", Queue: jobs.Checks, MaxAttempts: 1},
			"no attempts":  {Name: "test.x", Queue: jobs.Checks, Steps: simple("", nop).Steps},
			"bad queue":    {Name: "test.x", Queue: "nope", MaxAttempts: 1, Steps: simple("", nop).Steps},
			"duplicate":    simple("test.provision", nop),
		} {
			if err := h.Sys.Register("test", typ); err == nil {
				t.Errorf("%s accepted", name)
			}
		}
	})
}
