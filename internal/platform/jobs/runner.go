package jobs

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"runtime/debug"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	leaseFor      = 60 * time.Second
	leaseRenew    = 20 * time.Second
	reapEvery     = 10 * time.Second
	stallAfter    = 30 * time.Second
	maxErrorChars = 4000
)

var errLost = errors.New("jobs: job no longer owned by this runner")

// Start interrupts orphans of other boots, runs pools/scheduler/reaper until ctx
// ends, waits up to Grace for running steps, and interrupts anything still active.
func (s *System) Start(ctx context.Context) error {
	s.mu.Lock()
	s.started = true
	s.mu.Unlock()
	bg := context.WithoutCancel(ctx)
	if err := s.interruptWhere(bg, "Interrupted by restart", `boot_id != ?`, s.bootID); err != nil {
		return fmt.Errorf("jobs: interrupt orphans: %w", err)
	}

	jobCtx, cancelJobs := context.WithCancel(bg)
	defer cancelJobs()
	var loops, work sync.WaitGroup
	spawn := func(fn func()) { loops.Add(1); go func() { defer loops.Done(); fn() }() }
	for q, n := range Concurrency {
		spawn(func() { s.poolLoop(ctx, jobCtx, &work, q, n) })
	}
	spawn(func() {
		tickLoop(ctx, s.SchedulerPoll, true, func() {
			s.tick("scheduler")
			if err := s.RunSchedules(ctx); err != nil && ctx.Err() == nil {
				s.log.Error("jobs: scheduler", "error", err)
			}
		})
	})
	spawn(func() {
		tickLoop(ctx, reapEvery, false, func() {
			if err := s.Reap(ctx); err != nil && ctx.Err() == nil {
				s.log.Error("jobs: reap", "error", err)
			}
		})
	})

	<-ctx.Done()
	loops.Wait()
	done := make(chan struct{})
	go func() { work.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(s.Grace):
	}
	cancelJobs()
	work.Wait()
	return s.interruptWhere(bg, "Interrupted by restart", `boot_id = ?`, s.bootID)
}

func tickLoop(ctx context.Context, every time.Duration, immediate bool, fn func()) {
	t := time.NewTicker(every)
	defer t.Stop()
	if immediate {
		fn()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}

func (s *System) tick(name string) {
	s.mu.Lock()
	s.ticks[name] = s.Now()
	s.mu.Unlock()
}

func (s *System) poolLoop(ctx, jobCtx context.Context, work *sync.WaitGroup, q Queue, n int) {
	sem, t := make(chan struct{}, n), time.NewTicker(s.Poll)
	defer t.Stop()
	for {
		s.tick("queue:" + string(q))
		for len(sem) < n {
			id, ok, err := s.claim(ctx, q)
			if err != nil {
				if ctx.Err() == nil {
					s.log.Error("jobs: claim", "queue", q, "error", err)
				}
				break
			}
			if !ok {
				break
			}
			sem <- struct{}{}
			work.Add(1)
			go func() { defer work.Done(); defer s.Kick(); defer func() { <-sem }(); s.runJob(jobCtx, id) }()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kickc[q]:
		}
	}
}

func kickChans() map[Queue]chan struct{} {
	m := make(map[Queue]chan struct{}, len(Concurrency))
	for q := range Concurrency {
		m[q] = make(chan struct{}, 1)
	}
	return m
}

// Kick wakes the pools after an enqueue so a job starts without waiting for Poll.
func (s *System) Kick() {
	for _, c := range s.kickc {
		select {
		case c <- struct{}{}:
		default:
		}
	}
}

func (s *System) claim(ctx context.Context, q Queue) (id int64, ok bool, err error) {
	now := s.now()
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		var e error
		id, ok, e = db.GetOpt[int64](ctx, tx, `
			UPDATE jobs SET state = 'running', attempt = attempt + (state = 'queued'), boot_id = ?, lease_until = ?,
				started_at = COALESCE(started_at, ?)
			WHERE id = (
				SELECT j.id FROM jobs j
				WHERE j.queue = ? AND j.state IN ('queued', 'interrupted') AND j.run_after <= ?
				  AND (j.resource_key = '' OR NOT EXISTS (
					SELECT 1 FROM jobs r WHERE r.resource_key = j.resource_key
					  AND (r.state = 'running' OR (r.state = 'interrupted' AND j.state = 'queued'))))
				ORDER BY j.run_after, j.id LIMIT 1)
			RETURNING id`, s.bootID, db.At(s.Now().Add(leaseFor)), now, string(q), now)
		return e
	})
	return id, ok, err
}

func (s *System) runJob(jobCtx context.Context, id int64) {
	bg := context.WithoutCancel(jobCtx)
	row, err := getRow(bg, s.d.R, id)
	if err != nil {
		s.log.Error("jobs: load claimed job", "id", id, "error", err)
		return
	}
	run := &Run{s: s, info: row.info(), payload: []byte(row.PayloadText), cancel: make(chan struct{}), log: newLogger(s, id)}
	if run.secrets, err = s.openSecrets(id, row.Secrets); err != nil {
		s.log.Error("jobs: open secrets", "id", id, "error", err)
		run.secrets = map[string]string{}
	}
	for _, v := range run.secrets {
		run.log.Redact(v)
	}
	if !row.CancelRequestedAt.IsZero() {
		run.requestCancel(row.CancelRequestedBy)
	}
	s.mu.Lock()
	s.running[id] = run
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.running[id] == run {
			delete(s.running, id)
		}
		s.mu.Unlock()
	}()
	defer s.flusher(bg, run)()

	t, ok := s.typeOf(row.Type)
	if !ok {
		s.finishFailed(bg, run, nil, "", Permanent(fmt.Errorf("%w: %q", ErrUnknownType, row.Type)))
		return
	}
	states, err := s.ensureSteps(bg, id, t)
	if err != nil {
		s.log.Error("jobs: steps", "id", id, "error", err)
		return
	}

	for _, st := range t.Steps {
		if states[st.Name] == "succeeded" {
			continue
		}
		if by, cancelled, err := s.cancelRequested(bg, id); err == nil && cancelled {
			s.finishCancelled(bg, run, &t, by)
			return
		}
		if !s.ownedExec(bg, run, "start step", false, func(tx *sqlx.Tx) error {
			return db.Exec(bg, tx, `
				UPDATE job_steps SET state = 'running', attempt = ?, started_at = ?, finished_at = NULL, error = ''
				WHERE job_id = ? AND name = ?`, run.info.Attempt, s.now(), id, st.Name)
		}) {
			return
		}
		run.log.setStep(st.Name, run.info.Attempt)
		run.log.add("step", st.Name)
		err := s.safeStep(jobCtx, st, run)
		_ = run.log.Flush(bg)
		if jobCtx.Err() != nil && err != nil {
			return
		}
		if err != nil {
			s.stepFailed(bg, run, &t, st.Name, err)
			return
		}
		if !s.ownedExec(bg, run, "end step", true, func(tx *sqlx.Tx) error {
			return s.setStep(bg, tx, id, st.Name, "succeeded", "")
		}) {
			return
		}
	}
	s.finishSucceeded(bg, run, &t)
}

func (s *System) safeStep(ctx context.Context, st Step, run *Run) (err error) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("jobs: step panicked", "job", run.info.ID, "step", st.Name, "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return st.Run(ctx, run)
}

func (s *System) ensureSteps(ctx context.Context, id int64, t Type) (map[string]string, error) {
	have, err := db.SelectMap[string, string](ctx, s.d.R, `SELECT name AS k, state AS v FROM job_steps WHERE job_id = ?`, id)
	if err != nil {
		return nil, err
	}
	var missing []string
	for _, st := range t.Steps {
		if _, ok := have[st.Name]; !ok {
			missing = append(missing, st.Name)
		}
	}
	if len(missing) == 0 {
		return have, nil
	}
	return have, s.d.Write(ctx, func(tx *sqlx.Tx) error {
		for _, name := range missing {
			if err := db.Exec(ctx, tx, `
				INSERT INTO job_steps (job_id, idx, name, state)
				SELECT ?, COALESCE(MAX(idx), -1) + 1, ?, 'pending' FROM job_steps WHERE job_id = ?`, id, name, id); err != nil {
				return err
			}
			have[name] = "pending"
		}
		return nil
	})
}

func (s *System) cancelRequested(ctx context.Context, id int64) (string, bool, error) {
	r, err := db.Get[struct {
		At sql.NullString `db:"cancel_requested_at"`
		By sql.NullString `db:"cancel_requested_by"`
	}](ctx, s.d.R, `SELECT cancel_requested_at, cancel_requested_by FROM jobs WHERE id = ?`, id)
	return r.By.String, r.At.Valid, err
}

func (s *System) owned(ctx context.Context, run *Run, fn func(tx *sqlx.Tx) error) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		s.mu.Lock()
		cur := s.running[run.info.ID]
		s.mu.Unlock()
		ok, err := db.Exists(ctx, tx, `SELECT count(*) FROM jobs WHERE id = ? AND state = 'running' AND boot_id = ?`,
			run.info.ID, s.bootID)
		if err != nil {
			return err
		}
		if !ok || cur != run {
			return errLost
		}
		return fn(tx)
	})
}

func (s *System) ownedExec(ctx context.Context, run *Run, op string, notify bool, fn func(tx *sqlx.Tx) error) bool {
	err := s.owned(ctx, run, fn)
	if notify {
		s.hub.notify(run.info.ID)
	}
	if err != nil && !errors.Is(err, errLost) {
		s.log.Error("jobs: "+op, "id", run.info.ID, "error", err)
	}
	return err == nil
}

func (s *System) setStep(ctx context.Context, tx *sqlx.Tx, jobID int64, name, state, msg string) error {
	return db.Exec(ctx, tx, `UPDATE job_steps SET state = ?, finished_at = ?, error = ? WHERE job_id = ? AND name = ?`,
		state, s.now(), cut(msg, maxErrorChars), jobID, name)
}

func (s *System) stepFailed(ctx context.Context, run *Run, t *Type, step string, err error) {
	err = run.log.redactErr(err)
	var def deferral
	var perm permanent
	switch {
	case errors.Is(err, ErrCancelled):
		by, _, _ := s.cancelRequested(ctx, run.info.ID)
		s.ownedExec(ctx, run, "end step", true, func(tx *sqlx.Tx) error { return s.setStep(ctx, tx, run.info.ID, step, "cancelled", "") })
		s.finishCancelled(ctx, run, t, by)
	case errors.As(err, &def):
		run.log.Warn("Deferred for %s: %s", def.d.Round(time.Millisecond), def.reason)
		_ = run.log.Flush(ctx)
		s.requeue(ctx, run, step, err, def.d, true)
	case errors.As(err, &perm) || run.info.Attempt >= run.info.MaxAttempts:
		s.finishFailed(ctx, run, t, step, err)
	default:
		wait := backoff(t, run.info.Attempt)
		run.log.Warn("Attempt %d of %d failed: %v. Next attempt in %s.", run.info.Attempt, run.info.MaxAttempts, err, wait)
		_ = run.log.Flush(ctx)
		s.requeue(ctx, run, step, err, wait, false)
	}
}

func backoff(t *Type, attempt int) time.Duration {
	if t == nil || len(t.Backoff) == 0 || attempt < 1 {
		return 0
	}
	return t.Backoff[min(attempt-1, len(t.Backoff)-1)]
}

func (s *System) requeue(ctx context.Context, run *Run, step string, cause error, wait time.Duration, uncounted bool) {
	s.ownedExec(ctx, run, "requeue", true, func(tx *sqlx.Tx) error {
		state := "failed"
		if uncounted {
			state = "pending"
		}
		if err := s.setStep(ctx, tx, run.info.ID, step, state, cause.Error()); err != nil {
			return err
		}
		return db.Exec(ctx, tx, `
			UPDATE jobs SET state = 'queued', run_after = ?, lease_until = NULL, boot_id = '',
				attempt = attempt - ?, error = ?, error_step = ? WHERE id = ?`,
			db.At(s.Now().Add(wait)), uncounted, cut(cause.Error(), maxErrorChars), step, run.info.ID)
	})
}

func (s *System) finishSucceeded(ctx context.Context, run *Run, t *Type) {
	_ = run.log.Flush(ctx)
	var hookErr error
	mark := func(hook bool) error {
		return s.owned(ctx, run, func(tx *sqlx.Tx) error {
			if err := db.Exec(ctx, tx, `
				UPDATE jobs SET state = 'succeeded', finished_at = ?, lease_until = NULL, secrets = NULL, error = '', error_step = ''
				WHERE id = ?`, s.now(), run.info.ID); err != nil {
				return err
			}
			if hook && t != nil && t.OnSucceeded != nil {
				hookErr = t.OnSucceeded(ctx, tx, run.info)
				return hookErr
			}
			return nil
		})
	}
	err := mark(true)
	if hookErr != nil {
		s.log.Error("jobs: OnSucceeded", "id", run.info.ID, "type", run.info.Type, "error", hookErr)
		err = mark(false)
	}
	s.hub.notify(run.info.ID)
	if err != nil && !errors.Is(err, errLost) {
		s.log.Error("jobs: finish", "id", run.info.ID, "error", err)
	}
}

func (s *System) finishFailed(ctx context.Context, run *Run, t *Type, step string, cause error) {
	run.log.Error("Failed: %v", cause)
	_ = run.log.Flush(ctx)
	s.ownedExec(ctx, run, "fail", true, func(tx *sqlx.Tx) error {
		if step != "" {
			if err := s.setStep(ctx, tx, run.info.ID, step, "failed", cause.Error()); err != nil {
				return err
			}
		}
		return s.failTx(ctx, tx, run.info, t, step, cause)
	})
}

func (s *System) failTx(ctx context.Context, tx *sqlx.Tx, j Info, t *Type, step string, cause error) error {
	j.Step = step
	if err := db.Exec(ctx, tx, `UPDATE jobs SET state = 'failed', finished_at = ?, lease_until = NULL, error = ?, error_step = ? WHERE id = ?`,
		s.now(), cut(cause.Error(), maxErrorChars), step, j.ID); err != nil {
		return err
	}
	if t != nil && t.OnFailed != nil {
		if err := t.OnFailed(ctx, tx, j, cause); err == nil {
			return nil
		} else {
			s.log.Error("jobs: OnFailed", "id", j.ID, "type", j.Type, "error", err)
		}
	}
	return RecordFailed(ctx, tx, s.ev, j, cause)
}

func (s *System) finishCancelled(ctx context.Context, run *Run, t *Type, by string) {
	if by == "" {
		by = events.ActorSystem
	}
	_ = run.log.Flush(ctx)
	s.ownedExec(ctx, run, "cancel", true, func(tx *sqlx.Tx) error {
		return s.cancelTx(ctx, tx, run.info, t, by, "Cancelled by "+by)
	})
}

func (s *System) cancelTx(ctx context.Context, tx *sqlx.Tx, j Info, t *Type, by, line string) error {
	now := s.now()
	if err := db.Exec(ctx, tx, `
		UPDATE jobs SET state = 'cancelled', finished_at = ?, lease_until = NULL,
			cancel_requested_at = COALESCE(cancel_requested_at, ?), cancel_requested_by = COALESCE(cancel_requested_by, ?)
		WHERE id = ?`, now, now, by, j.ID); err != nil {
		return err
	}
	if err := db.Exec(ctx, tx, `UPDATE job_steps SET state = 'cancelled' WHERE job_id = ? AND state IN ('pending', 'running')`, j.ID); err != nil {
		return err
	}
	if t != nil && t.OnCancelled != nil {
		j.Step, _, _ = db.GetOpt[string](ctx, tx, `SELECT name FROM job_steps WHERE job_id = ? AND state = 'cancelled' ORDER BY idx LIMIT 1`, j.ID)
		if err := t.OnCancelled(ctx, tx, j, by); err != nil {
			return err
		}
	}
	return s.logSystem(ctx, tx, j.ID, "warn", "", j.Attempt, line)
}

// Cancel stops a job immediately when queued/interrupted, or at the next step/Cancelling boundary when running.
func (s *System) Cancel(ctx context.Context, id int64, by string) error {
	if err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		r, err := getRow(ctx, tx, id)
		if err != nil {
			return err
		}
		switch r.State {
		case Queued, Interrupted:
			return s.cancelTx(ctx, tx, r.info(), s.typePtr(r.Type), by, "Cancelled by "+by)
		case Running:
			if err := db.Exec(ctx, tx, `
				UPDATE jobs SET cancel_requested_at = COALESCE(cancel_requested_at, ?),
					cancel_requested_by = COALESCE(cancel_requested_by, ?) WHERE id = ?`, s.now(), by, id); err != nil {
				return err
			}
			return s.logSystem(ctx, tx, id, "warn", "", r.Attempt, "Cancel requested by "+by)
		}
		return ErrNotActive
	}); err != nil {
		return err
	}
	s.mu.Lock()
	run := s.running[id]
	s.mu.Unlock()
	if run != nil {
		run.requestCancel(by)
	}
	s.hub.notify(id)
	return nil
}

// RetryOptions customize payload and secrets carried over on retry.
type RetryOptions struct {
	Payload map[string]any
	Secrets map[string]string
}

// Retry creates a new job linked to a failed or cancelled one.
func (s *System) Retry(ctx context.Context, id int64, by string) (newID int64, err error) {
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		newID, err = s.RetryWithTx(ctx, tx, id, by, RetryOptions{})
		return err
	})
	if err == nil {
		s.Kick()
	}
	return newID, err
}

// RetryWithTx is Retry inside the caller's write transaction; caller calls Kick after commit.
func (s *System) RetryWithTx(ctx context.Context, tx *sqlx.Tx, id int64, by string, opts RetryOptions) (int64, error) {
	r, err := getRow(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if r.State != Failed && r.State != Cancelled {
		return 0, ErrNotRetryable
	}
	t, ok := s.typeOf(r.Type)
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnknownType, r.Type)
	}
	secrets, err := s.openSecrets(id, r.Secrets)
	if err != nil {
		return 0, err
	}
	maps.Copy(secrets, opts.Secrets)
	payload := json.RawMessage(r.PayloadText)
	if len(opts.Payload) > 0 {
		patch, err := marshalObject(opts.Payload)
		if err != nil {
			return 0, err
		}
		if payload, err = mergeObjects(payload, patch); err != nil {
			return 0, err
		}
		if len(payload) > MaxPayload {
			return 0, ErrPayloadTooLarge
		}
	}
	carried, err := db.SelectMap[string, bool](ctx, tx, `SELECT name AS k, 1 AS v FROM job_steps WHERE job_id = ? AND state = 'succeeded'`, id)
	if err != nil {
		return 0, err
	}
	newID, err := s.insertJob(ctx, tx, jobSpec{
		queue: r.Queue, typ: r.Type, resourceKey: r.ResourceKey, coalescingKey: r.CoalescingKey,
		subject: events.Subject{Type: r.SubjectType, ID: r.SubjectID}, payload: payload,
		quiet: r.Quiet, maxAttempts: t.MaxAttempts, runAfter: s.now(), createdBy: by, retryOf: id,
	}, secrets, t.Steps, carried)
	if err != nil {
		return 0, fmt.Errorf("jobs: retry: %w", err)
	}
	return newID, s.logSystem(ctx, tx, newID, "info", "", 0, fmt.Sprintf("Retry of job #%d, started by %s", id, by))
}

func (s *System) flusher(ctx context.Context, run *Run) func() {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t, last := time.NewTicker(flushEvery*time.Millisecond), time.Now()
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
			case <-run.log.kick:
			}
			if err := run.log.Flush(ctx); err != nil {
				s.log.Error("jobs: flush log", "id", run.info.ID, "error", err)
			}
			if time.Since(last) >= leaseRenew {
				last = time.Now()
				if err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
					return db.Exec(ctx, tx, `UPDATE jobs SET lease_until = ? WHERE id = ? AND state = 'running' AND boot_id = ?`,
						db.At(s.Now().Add(leaseFor)), run.info.ID, s.bootID)
				}); err != nil {
					s.log.Error("jobs: renew lease", "id", run.info.ID, "error", err)
				}
			}
		}
	}()
	return func() { close(quit); <-done; _ = run.log.Flush(ctx) }
}

func (s *System) interruptWhere(ctx context.Context, line, where string, args ...any) error {
	ids, err := db.Select[int64](ctx, s.d.R, `SELECT id FROM jobs WHERE state = 'running' AND `+where, args...)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		s.mu.Lock()
		delete(s.running, id)
		s.mu.Unlock()
		errs = append(errs, s.d.Write(ctx, func(tx *sqlx.Tx) error {
			r, err := getRow(ctx, tx, id)
			if err != nil || r.State != Running {
				return err
			}
			if t, ok := s.typeOf(r.Type); ok && t.NoResume {
				if err := s.logSystem(ctx, tx, id, "error", "", r.Attempt, line+": this job cannot resume"); err != nil {
					return err
				}
				return s.failTx(ctx, tx, r.info(), &t, "", errors.New("interrupted by restart"))
			}
			if err := db.Exec(ctx, tx, `UPDATE jobs SET state = 'interrupted', run_after = ?, lease_until = NULL WHERE id = ?`, s.now(), id); err != nil {
				return err
			}
			if err := db.Exec(ctx, tx, `UPDATE job_steps SET state = 'pending' WHERE job_id = ? AND state = 'running'`, id); err != nil {
				return err
			}
			return s.logSystem(ctx, tx, id, "warn", "", r.Attempt, line)
		}))
		s.hub.notify(id)
	}
	return errors.Join(errs...)
}

// Reap interrupts running jobs of this boot whose lease expired.
func (s *System) Reap(ctx context.Context) error {
	return s.interruptWhere(ctx, "Interrupted: the runner stopped responding", `boot_id = ? AND lease_until < ?`, s.bootID, s.now())
}

// Health is nil while every pool and scheduler keep looping and no lease expired.
func (s *System) Health() error {
	s.mu.Lock()
	started := s.started
	var stalled []string
	for name, at := range s.ticks {
		if s.Now().Sub(at) > stallAfter {
			stalled = append(stalled, name)
		}
	}
	s.mu.Unlock()
	if !started {
		return nil
	}
	if len(stalled) > 0 {
		return fmt.Errorf("jobs: stalled: %v", stalled)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	n, err := db.Count(ctx, s.d.R, `SELECT count(*) FROM jobs WHERE state = 'running' AND boot_id = ? AND lease_until < ?`, s.bootID, s.now())
	if err != nil {
		return err
	}
	if n > 0 {
		return fmt.Errorf("jobs: %d running job(s) with an expired lease", n)
	}
	return nil
}
