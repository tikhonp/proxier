package jobs_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

func TestWithdrawTimer(t *testing.T) {
	r := newRig(t)
	timer, hooked := simple("test.timer", nop), simple("test.hooked", nop)
	timer.Quiet, hooked.Quiet = true, true
	hooked.OnCancelled = func(context.Context, *sqlx.Tx, jobs.Info, string) error { return nil }
	r.reg(timer, hooked, simple("test.other", nop))
	queue := func(typ, key, actor string) int64 {
		return r.enq(jobs.Request{Type: typ, CoalescingKey: key, CreatedBy: actor, TimerAt: r.Clock.Now().Add(time.Minute)}).ID
	}
	withdraw := func(typ, key string) {
		t.Helper()
		var notify func()
		r.must(r.DB.Write(bg, func(tx *sqlx.Tx) (err error) {
			notify, err = r.Sys.WithdrawTimer(bg, tx, typ, key)
			return err
		}))
		if notify != nil {
			notify()
		}
	}

	id := queue(timer.Name, "one", "job:1")
	queue(timer.Name, "one", "job:2")
	other := queue(timer.Name, "two", "job:1")
	wake, stop := r.Sys.Watch(id)
	defer stop()
	aborted := errors.New("result not saved")
	r.wantErr(r.DB.Write(bg, func(tx *sqlx.Tx) error {
		if _, err := r.Sys.WithdrawTimer(bg, tx, timer.Name, "one"); err != nil {
			return err
		}
		return aborted
	}), aborted)
	r.state(id, jobs.Queued)
	select {
	case <-wake:
		t.Fatal("rolled back withdrawal woke the watcher")
	default:
	}
	withdraw(timer.Name, "one")
	withdraw(timer.Name, "one")
	r.check(errors.Is(errOf(r.Sys.Job(bg, id)), jobs.ErrNotFound), "timer still in history")
	r.check(r.cnt(`SELECT count(*) FROM job_steps WHERE job_id = ?`, id) == 0, "timer left a pending step")
	r.state(other, jobs.Queued)
	select {
	case <-wake:
	default:
		t.Fatal("withdrawal missed the watcher")
	}

	r.must(r.Sys.Cancel(bg, other, "member:1"))
	retry := must1(r.Sys.Retry(bg, other, "job:2"))(t)
	queue(timer.Name, "two", "job:3")
	withdraw(timer.Name, "two")
	r.state(other, jobs.Cancelled)
	r.state(retry, jobs.Queued)
	r.check(r.job(retry).RunAfter.Equal(r.Clock.Now()), "timer delayed the retry")
	r.check(len(r.logs(other)) == 1, "member cancellation lost its log")

	merged := queue(timer.Name, "shared", "job:1")
	r.enq(jobs.Request{Type: timer.Name, CoalescingKey: "shared", CreatedBy: "member:1"})
	withdraw(timer.Name, "shared")
	r.state(merged, jobs.Queued)

	for _, tc := range []struct{ typ, key, actor string }{
		{timer.Name, "manual", "member:1"},
		{timer.Name, "", "job:1"},
		{hooked.Name, "hook", "job:1"},
		{"test.other", "loud", "job:1"},
	} {
		j := queue(tc.typ, tc.key, tc.actor)
		withdraw(tc.typ, tc.key)
		r.state(j, jobs.Queued)
	}
	// A deferred job can be queued with zero attempts after starting.
	started := queue(timer.Name, "deferred", "job:1")
	r.exec(`UPDATE jobs SET started_at = created_at WHERE id = ?`, started)
	withdraw(timer.Name, "deferred")
	r.state(started, jobs.Queued)
}

func TestTimerClaimedBeforeWithdrawal(t *testing.T) {
	r, g := newRig(t), newGate()
	timer := simple("test.timer", g.step)
	timer.Quiet = true
	r.reg(timer)
	at := r.Clock.Now().Add(time.Minute + time.Nanosecond)
	id := r.enq(jobs.Request{Type: timer.Name, CoalescingKey: "one", CreatedBy: "job:1", TimerAt: at}).ID
	r.Clock.Advance(time.Minute)
	r.check(r.job(id).RunAfter.After(r.Clock.Now()), "timer rounded down to before its deadline")
	r.Clock.Advance(time.Millisecond)
	r.Start(r.Sys)
	r.WaitFor("timer running", func() bool { return g.n.Load() == 1 })
	r.must(r.DB.Write(bg, func(tx *sqlx.Tx) error {
		_, err := r.Sys.WithdrawTimer(bg, tx, timer.Name, "one")
		return err
	}))
	g.release()
	r.drainState(id, jobs.Succeeded)
}
