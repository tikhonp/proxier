// Package jobs is the platform's persistent job runner, scheduler, and log store.
package jobs

import (
	"bytes"
	"cmp"
	"context"
	crand "crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math/rand/v2"
	"net/url"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

type (
	Queue string
	State string
)

const (
	Provisioning          Queue = "provisioning"
	Checks                Queue = "checks"
	Routers               Queue = "routers"
	Refresh               Queue = "refresh"
	Discovery             Queue = "discovery"
	Notify                Queue = "notify"
	Maintenance           Queue = "maintenance"
	Queued                State = "queued"
	Running               State = "running"
	Succeeded             State = "succeeded"
	Failed                State = "failed"
	Cancelled             State = "cancelled"
	Interrupted           State = "interrupted"
	QuietRetention              = 24 * time.Hour
	JobRetention                = 30 * 24 * time.Hour
	FailedJobRetention          = 90 * 24 * time.Hour
	SignInRetention             = 30 * 24 * time.Hour
	NotificationRetention       = 90 * 24 * time.Hour
	MaxPayload                  = 64 << 10
	leaseFor                    = 60 * time.Second
	leaseRenew                  = 20 * time.Second
	reapEvery                   = 10 * time.Second
	stallAfter                  = 30 * time.Second
	maxErrorChars               = 4000
	HeadLines                   = 5000
	TailLines                   = 5000
	MaxLineLength               = 4000
	truncatedSuffix             = "… (truncated)"
	flushEvery                  = 250 * time.Millisecond
	flushLines                  = 100
	Redacted                    = "•••"
	jobColumns                  = `id, queue, type, resource_key, coalescing_key, subject_type, subject_id, state, payload, secrets, quiet, merged, attempt, max_attempts, run_after, cancel_requested_at, COALESCE(cancel_requested_by, '') AS cancel_requested_by, created_by, COALESCE(retry_of, 0) AS retry_of, created_at, started_at, finished_at, error, error_step, log_lines, log_dropped`
	logSelect                   = `SELECT l.id, l.seq, l.time, l.level, l.step, l.attempt, l.text FROM job_log_lines l JOIN jobs j ON j.id = l.job_id WHERE l.job_id = ? AND (l.level != 'marker' OR j.log_dropped > 0)`
)

var (
	Concurrency            = map[Queue]int{Provisioning: 2, Checks: 8, Routers: 2, Refresh: 2, Discovery: 1, Notify: 1, Maintenance: 1}
	ScheduleEnabledChanged = events.Type{Name: "schedule.enabled_changed", Module: "platform", Description: "A schedule was switched on or off."}
	ErrSkipped             = errors.New("jobs: skipped, the resource is busy")
	ErrCancelled           = errors.New("jobs: cancelled")
	ErrUnknownType         = errors.New("jobs: unknown job type")
	ErrPayloadTooLarge     = errors.New("jobs: payload over 64 KiB")
	ErrNotRetryable        = errors.New("jobs: only failed or cancelled jobs can be retried")
	ErrNotActive           = errors.New("jobs: the job has already finished")
	ErrNotFound            = errors.New("jobs: no such job")
	errLost                = errors.New("jobs: job no longer owned by this runner")
)

type Type struct {
	Name        string
	Queue       Queue
	MaxAttempts int
	Backoff     []time.Duration
	Steps       []Step
	Merge       func(queued, incoming json.RawMessage) (json.RawMessage, error)
	OnRetry     func(ctx context.Context, tx *sqlx.Tx, j Info) error
	OnFailed    func(ctx context.Context, tx *sqlx.Tx, j Info, err error) error
	OnSucceeded func(ctx context.Context, tx *sqlx.Tx, j Info) error
	OnCancelled func(ctx context.Context, tx *sqlx.Tx, j Info, by string) error
	NoResume    bool
	Quiet       bool
}
type Step struct {
	Name string
	Run  func(ctx context.Context, r *Run) error
}
type Info struct {
	ID          int64           `db:"id"`
	Type        string          `db:"type"`
	Queue       Queue           `db:"queue"`
	Attempt     int             `db:"attempt"`
	MaxAttempts int             `db:"max_attempts"`
	ResourceKey string          `db:"resource_key"`
	Subject     events.Subject  `db:"-"`
	CreatedBy   string          `db:"created_by"`
	RetryOf     int64           `db:"retry_of"`
	Step        string          `db:"-"`
	RawPayload  json.RawMessage `db:"-"`
}
type Request struct {
	Type, ResourceKey, CoalescingKey, CreatedBy string
	Payload                                     any
	Secrets                                     map[string]string
	Delay                                       time.Duration
	Subject                                     events.Subject
	SkipIfBusy                                  bool
	// TimerAt sets an absolute deadline instead of a delay. A timer leaves
	// any job already queued under the same key untouched, including retries.
	TimerAt time.Time
}
type Enqueued struct {
	ID     int64
	Merged bool
}
type Schedule struct {
	Name, At, Setting string
	Every, Jitter     time.Duration
	Request           func(ctx context.Context) (Request, error)
}
type DemoPayload struct {
	Seconds    int  `json:"seconds"`
	IntervalMS int  `json:"interval_ms"`
	Fail       bool `json:"fail"`
}
type RetryOptions struct {
	Payload map[string]any
	Secrets map[string]string
}
type Job struct {
	Info
	State             State           `db:"state"`
	Payload           json.RawMessage `db:"-"`
	Merged            int             `db:"merged"`
	RunAfter          db.Time         `db:"run_after"`
	CreatedAt         db.Time         `db:"created_at"`
	StartedAt         db.Time         `db:"started_at"`
	FinishedAt        db.Time         `db:"finished_at"`
	Error             string          `db:"error"`
	ErrorStep         string          `db:"error_step"`
	CancelRequestedBy string          `db:"cancel_requested_by"`
	CancelRequestedAt db.Time         `db:"cancel_requested_at"`
	LogLines          int             `db:"log_lines"`
	LogDropped        int             `db:"log_dropped"`
	Quiet             bool            `db:"quiet"`
}
type jobRow struct {
	Job
	CoalescingKey string `db:"coalescing_key"`
	SubjectType   string `db:"subject_type"`
	SubjectID     string `db:"subject_id"`
	PayloadText   string `db:"payload"`
	Secrets       []byte `db:"secrets"`
}
type StepState struct {
	Name        string  `db:"name"`
	State       string  `db:"state"`
	Error       string  `db:"error"`
	Attempt     int     `db:"attempt"`
	StartedAt   db.Time `db:"started_at"`
	FinishedAt  db.Time `db:"finished_at"`
	CarriedFrom int64   `db:"carried_from"`
}
type LogLine struct {
	ID      int64   `db:"id"`
	Seq     int     `db:"seq"`
	Time    db.Time `db:"time"`
	Level   string  `db:"level"`
	Step    string  `db:"step"`
	Attempt int     `db:"attempt"`
	Text    string  `db:"text"`
}
type Held struct {
	ID    int64  `db:"id"`
	Type  string `db:"type"`
	State State  `db:"state"`
}
type Filter struct {
	States     []State
	Type       string
	Subject    events.Subject
	HideChecks bool
	Own        *events.Own
	Before     int64
	Limit      int
}
type permanent struct{ err error }
type deferral struct {
	d      time.Duration
	reason string
}

func (i Info) Actor() string             { return events.JobActor(i.ID) }
func (i Info) DecodePayload(v any) error { return json.Unmarshal(i.RawPayload, v) }
func (p permanent) Error() string        { return p.err.Error() }
func (p permanent) Unwrap() error        { return p.err }
func (d deferral) Error() string         { return fmt.Sprintf("deferred for %s: %s", d.d, d.reason) }
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}
func IsPermanent(err error) bool                 { var p permanent; return errors.As(err, &p) }
func Defer(d time.Duration, reason string) error { return deferral{d, reason} }
func MaintenanceJob(name string, s ...Step) Type {
	return Type{Name: name, Queue: Maintenance, MaxAttempts: 1, Quiet: true, Steps: s}
}
func Periodic(name string, every, jitter time.Duration, coalesce string) Schedule {
	return Schedule{Name: name, Every: every, Jitter: jitter, Request: func(context.Context) (Request, error) { return Request{Type: name, CoalescingKey: coalesce}, nil }}
}
func CancellableStep(name string, fn func(context.Context, *Run) error) Step {
	return Step{Name: name, Run: func(ctx context.Context, r *Run) error {
		sctx, stop := r.Context(ctx)
		defer stop()
		if err := fn(sctx, r); err != nil && r.cancelCtx.Err() != nil {
			return ErrCancelled
		} else {
			return err
		}
	}}
}
func RecordFailed(ctx context.Context, tx sqlx.ExtContext, ev *events.Catalog, j Info, err error) error {
	_, rerr := ev.Record(ctx, tx, events.Event{Type: "job.failed", Actor: j.Actor(), Subject: events.IntSubject("job", j.ID), Payload: map[string]any{"type": j.Type, "step": j.Step, "error": cut(err.Error(), 500)}})
	return rerr
}

type System struct {
	Now                        func() time.Time
	Grace, Poll, SchedulerPoll time.Duration
	d                          *db.DB
	v                          *vault.Vault
	ev                         *events.Catalog
	st                         *settings.Store
	log                        *slog.Logger
	bootID                     string
	kickc                      map[Queue]chan struct{}
	mu                         sync.Mutex
	types                      map[string]Type
	schedules                  map[string]Schedule
	schedList                  []string
	running                    map[int64]*Run
	subs                       map[int64]map[chan struct{}]struct{}
	ticks                      map[string]time.Time
	started                    bool
	jitter                     func(max time.Duration) time.Duration
}

func New(d *db.DB, v *vault.Vault, ev *events.Catalog, st *settings.Store, log *slog.Logger) *System {
	var b [8]byte
	_, _ = crand.Read(b[:])
	kc := make(map[Queue]chan struct{}, len(Concurrency))
	for q := range Concurrency {
		kc[q] = make(chan struct{}, 1)
	}
	return &System{
		Now: time.Now, Grace: 10 * time.Second, Poll: 500 * time.Millisecond, SchedulerPoll: 5 * time.Second,
		d: d, v: v, ev: ev, st: st, log: log, bootID: hex.EncodeToString(b[:]), kickc: kc,
		types: map[string]Type{}, schedules: map[string]Schedule{}, running: map[int64]*Run{},
		subs: map[int64]map[chan struct{}]struct{}{}, ticks: map[string]time.Time{},
		jitter: func(max time.Duration) time.Duration {
			if max <= 0 {
				return 0
			}
			return time.Duration(rand.Int64N(int64(max)))
		},
	}
}

type txRun struct {
	s   *System
	ctx context.Context
	tx  *sqlx.Tx
	err error
}

func (s *System) now() db.Time { return db.At(s.Now()) }
func (s *System) write(ctx context.Context, fn func(*txRun)) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error { tr := txRun{s, ctx, tx, nil}; fn(&tr); return tr.err })
}
func (r *txRun) exec(q string, args ...any) {
	if r.err == nil {
		r.err = db.Exec(r.ctx, r.tx, q, args...)
	}
}
func (r *txRun) do(fn func() error) {
	if r.err == nil {
		r.err = fn()
	}
}
func (r *txRun) row(id int64) (row jobRow) {
	if r.err == nil {
		row, r.err = getRow(r.ctx, r.tx, id)
	}
	return row
}
func (r *txRun) log(jobID int64, level, step string, attempt int, text string) {
	r.do(func() error { return r.s.logSystem(r.ctx, r.tx, jobID, level, step, attempt, text) })
}
func (r *txRun) setStep(jobID int64, name, state, msg string) {
	r.exec(`UPDATE job_steps SET state = ?, finished_at = ?, error = ? WHERE job_id = ? AND name = ?`, state, r.s.now(), cut(msg, maxErrorChars), jobID, name)
}
func (s *System) exec(ctx context.Context, q string, args ...any) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error { return db.Exec(ctx, tx, q, args...) })
}
func (s *System) execAffected(ctx context.Context, q string, args ...any) (int64, error) {
	var n int64
	err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		n, err = db.ExecAffected(ctx, tx, q, args...)
		return err
	})
	return n, err
}
func sendNonBlock(c chan struct{}) {
	select {
	case c <- struct{}{}:
	default:
	}
}
func (s *System) notify(id int64) {
	s.mu.Lock()
	for c := range s.subs[id] {
		sendNonBlock(c)
	}
	s.mu.Unlock()
}
func (s *System) Watch(id int64) (<-chan struct{}, func()) {
	c := make(chan struct{}, 1)
	s.mu.Lock()
	if s.subs[id] == nil {
		s.subs[id] = map[chan struct{}]struct{}{}
	}
	s.subs[id][c] = struct{}{}
	s.mu.Unlock()
	return c, func() {
		s.mu.Lock()
		delete(s.subs[id], c)
		if len(s.subs[id]) == 0 {
			delete(s.subs, id)
		}
		s.mu.Unlock()
	}
}
func (s *System) TypeInfo(name string) (Type, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.types[name]
	return t, ok
}
func (s *System) schedule(name string) (Schedule, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.schedules[name]
	return c, ok
}
func (s *System) Types() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.types))
}
func (s *System) Busy(ctx context.Context, key string) (bool, error) {
	return s.BusyExcept(ctx, key)
}
func (s *System) typePtr(name string) *Type {
	if t, ok := s.TypeInfo(name); ok {
		return &t
	}
	return nil
}

func (s *System) Register(module string, types ...Type) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf("job type "+f, a...)) }
	for _, t := range types {
		switch {
		case !strings.HasPrefix(t.Name, module+"."):
			bad("%q must start with %q", t.Name, module+".")
		case s.types[t.Name].Name != "":
			bad("%q registered twice", t.Name)
		case Concurrency[t.Queue] == 0:
			bad("%q: unknown queue %q", t.Name, t.Queue)
		case t.MaxAttempts < 1:
			bad("%q: MaxAttempts must be at least 1", t.Name)
		case len(t.Steps) == 0:
			bad("%q has no steps", t.Name)
		default:
			names, ok := map[string]bool{}, true
			for _, st := range t.Steps {
				if st.Name == "" || st.Run == nil || names[st.Name] {
					bad("%q: step %q is empty or repeated", t.Name, st.Name)
					ok = false
					break
				}
				names[st.Name] = true
			}
			if ok {
				s.types[t.Name] = t
			}
		}
	}
	return errors.Join(errs...)
}
func (s *System) sealSecrets(id int64, m map[string]string) ([]byte, error) {
	if len(m) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return s.v.Seal(b, fmt.Sprintf("job:%d:payload", id)), nil
}
func (s *System) openSecrets(id int64, blob []byte) (map[string]string, error) {
	m := map[string]string{}
	if len(blob) == 0 {
		return m, nil
	}
	b, err := s.v.Open(blob, fmt.Sprintf("job:%d:payload", id))
	if err != nil {
		return nil, fmt.Errorf("jobs: open secrets of job %d: %w", id, err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]string{}
	}
	return m, nil
}
func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }

func (s *System) insertJob(tr *txRun, r jobRow, secrets map[string]string, steps []Step, carried map[string]bool) int64 {
	id, err := db.Insert(tr.ctx, tr.tx, `INSERT INTO jobs (queue, type, resource_key, coalescing_key, subject_type, subject_id, state, payload, quiet, max_attempts, run_after, created_by, retry_of, created_at) VALUES (?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?)`,
		r.Queue, r.Type, r.ResourceKey, r.CoalescingKey, r.SubjectType, r.SubjectID, r.PayloadText,
		r.Quiet, r.MaxAttempts, r.RunAfter, r.CreatedBy, db.Nullable(r.RetryOf), s.now())
	tr.err = err
	tr.do(func() error {
		if blob, err := s.sealSecrets(id, secrets); err != nil || blob == nil {
			return err
		} else {
			return db.Exec(tr.ctx, tr.tx, `UPDATE jobs SET secrets = ? WHERE id = ?`, blob, id)
		}
	})
	for i, st := range steps {
		state, from := "pending", any(nil)
		if carried[st.Name] {
			state, from = "succeeded", r.RetryOf
		}
		tr.exec(`INSERT INTO job_steps (job_id, idx, name, state, carried_from) VALUES (?, ?, ?, ?, ?)`, id, i, st.Name, state, from)
	}
	return id
}
func (s *System) Enqueue(ctx context.Context, tx *sqlx.Tx, r Request) (Enqueued, error) {
	t, ok := s.TypeInfo(r.Type)
	if !ok {
		return Enqueued{}, fmt.Errorf("%w: %q", ErrUnknownType, r.Type)
	}
	if r.CreatedBy == "" {
		return Enqueued{}, errors.New("jobs: request without CreatedBy")
	}
	payload, err := marshalObject(r.Payload)
	if err != nil {
		return Enqueued{}, err
	}
	if r.SkipIfBusy && r.ResourceKey != "" {
		if busy, err := db.Exists(ctx, tx, `SELECT count(*) FROM jobs WHERE resource_key = ? AND state IN ('running', 'queued', 'interrupted')`, r.ResourceKey); err != nil || busy {
			return Enqueued{}, cmp.Or(err, ErrSkipped)
		}
	}
	var runAfter db.Time
	if r.TimerAt.IsZero() {
		runAfter = db.At(s.Now().Add(r.Delay))
	} else {
		// SQLite stores milliseconds. A timer must not fire just before its deadline.
		runAfter = db.At(r.TimerAt.Add(time.Millisecond - time.Nanosecond))
	}
	if r.CoalescingKey != "" {
		if e, merged, err := s.coalesce(ctx, tx, r, t, payload, runAfter); merged || err != nil {
			return e, err
		}
	}
	sub := r.Subject
	if sub.Type == "" {
		if typ, id, ok := strings.Cut(r.ResourceKey, ":"); ok {
			sub = events.Subject{Type: typ, ID: id}
		}
	}
	tr := txRun{s, ctx, tx, nil}
	id := s.insertJob(&tr, jobRow{
		Job:           Job{Info: Info{Queue: t.Queue, Type: t.Name, ResourceKey: r.ResourceKey, MaxAttempts: t.MaxAttempts, CreatedBy: r.CreatedBy}, Quiet: t.Quiet, RunAfter: runAfter},
		CoalescingKey: r.CoalescingKey, SubjectType: sub.Type, SubjectID: sub.ID, PayloadText: string(payload),
	}, r.Secrets, t.Steps, nil)
	if tr.err != nil {
		return Enqueued{}, fmt.Errorf("jobs: enqueue %s: %w", r.Type, tr.err)
	}
	return Enqueued{ID: id}, nil
}
func (s *System) coalesce(ctx context.Context, tx *sqlx.Tx, r Request, t Type, payload json.RawMessage, runAfter db.Time) (Enqueued, bool, error) {
	q, ok, err := db.GetOpt[jobRow](ctx, tx, `SELECT id, payload, secrets, run_after FROM jobs
		WHERE type = ? AND coalescing_key = ? AND coalescing_key != '' AND state = 'queued' AND attempt = 0`, r.Type, r.CoalescingKey)
	if !ok || err != nil {
		return Enqueued{}, false, err
	}
	if !r.TimerAt.IsZero() {
		return Enqueued{ID: q.ID, Merged: true}, true, nil
	}
	merged, err := mergePayload(t.Merge, json.RawMessage(q.PayloadText), payload)
	if err != nil {
		return Enqueued{}, false, fmt.Errorf("jobs: merge into job %d: %w", q.ID, err)
	}
	if q.RunAfter.After(runAfter.Time) {
		runAfter = q.RunAfter
	}
	if len(r.Secrets) > 0 {
		cur, err := s.openSecrets(q.ID, q.Secrets)
		if err != nil {
			return Enqueued{}, false, err
		}
		maps.Copy(cur, r.Secrets)
		if q.Secrets, err = s.sealSecrets(q.ID, cur); err != nil {
			return Enqueued{}, false, err
		}
	}
	return Enqueued{ID: q.ID, Merged: true}, true, db.Exec(ctx, tx, `UPDATE jobs SET payload = ?, secrets = ?, run_after = ?, merged = merged + 1 WHERE id = ?`, string(merged), q.Secrets, runAfter, q.ID)
}
func (s *System) EnqueueNow(ctx context.Context, r Request) (e Enqueued, err error) {
	if err = s.d.Write(ctx, func(tx *sqlx.Tx) error { e, err = s.Enqueue(ctx, tx, r); return err }); err == nil {
		s.Kick()
	}
	return e, err
}
func (s *System) RunNow(ctx context.Context, id int64) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if ok, err := db.ExecChanged(ctx, tx, `UPDATE jobs SET run_after = ? WHERE id = ? AND state = 'queued'`, s.now(), id); err != nil || !ok {
			return cmp.Or(err, ErrNotActive)
		}
		return nil
	})
}
func marshalObject(v any) (json.RawMessage, error) {
	if v == nil {
		return json.RawMessage("{}"), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("jobs: payload: %w", err)
	}
	if b = bytes.TrimSpace(b); string(b) == "null" {
		return json.RawMessage("{}"), nil
	}
	if len(b) == 0 || b[0] != '{' {
		return nil, errors.New("jobs: payload must be a JSON object")
	}
	if len(b) > MaxPayload {
		return nil, ErrPayloadTooLarge
	}
	return b, nil
}
func mergePayload(fn func(json.RawMessage, json.RawMessage) (json.RawMessage, error), a, b json.RawMessage) (json.RawMessage, error) {
	if fn == nil {
		fn = func(a, b json.RawMessage) (json.RawMessage, error) {
			var ma, mb map[string]json.RawMessage
			if err := errors.Join(json.Unmarshal(a, &ma), json.Unmarshal(b, &mb)); err != nil {
				return nil, err
			}
			if ma == nil {
				ma = map[string]json.RawMessage{}
			}
			maps.Copy(ma, mb)
			return json.Marshal(ma)
		}
	}
	out, err := fn(a, b)
	if err == nil && len(out) > MaxPayload {
		return nil, ErrPayloadTooLarge
	}
	return out, err
}

func (r jobRow) job() Job {
	j, p := r.Job, json.RawMessage(r.PayloadText)
	j.Subject, j.RawPayload, j.Payload = events.Subject{Type: r.SubjectType, ID: r.SubjectID}, p, p
	return j
}
func getRow(ctx context.Context, q sqlx.QueryerContext, id int64) (jobRow, error) {
	r, err := db.Get[jobRow](ctx, q, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id)
	if errors.Is(err, db.ErrNotFound) {
		return r, ErrNotFound
	}
	return r, err
}
func (s *System) Job(ctx context.Context, id int64) (Job, error) {
	r, err := getRow(ctx, s.d.R, id)
	return r.job(), err
}
func (s *System) List(ctx context.Context, f Filter) ([]Job, error) {
	var where []string
	var args []any
	add := func(on bool, cond string, a ...any) {
		if on {
			where, args = append(where, cond), append(args, a...)
		}
	}
	if len(f.States) > 0 {
		for _, st := range f.States {
			args = append(args, string(st))
		}
		where = append(where, "state IN ("+placeholders(len(f.States))+")")
	}
	add(f.Type != "", "type = ?", f.Type)
	add(f.Subject.Type != "", "subject_type = ? AND subject_id = ?", f.Subject.Type, f.Subject.ID)
	add(f.HideChecks, "quiet = 0")
	add(f.Before > 0, "id < ?", f.Before)
	if f.Own != nil {
		cond, a := f.Own.Where("created_by")
		add(true, cond, a...)
	}
	q := `SELECT ` + jobColumns + ` FROM jobs`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	rows, err := db.Select[jobRow](ctx, s.d.R, q+" ORDER BY id DESC LIMIT ?", append(args, limit)...)
	if err != nil {
		return nil, fmt.Errorf("jobs: list: %w", err)
	}
	out := make([]Job, len(rows))
	for i, r := range rows {
		out[i] = r.job()
	}
	return out, nil
}
func (s *System) Steps(ctx context.Context, id int64) ([]StepState, error) {
	return db.Select[StepState](ctx, s.d.R, `SELECT name, state, error, attempt, started_at, finished_at, COALESCE(carried_from, 0) AS carried_from FROM job_steps WHERE job_id = ? ORDER BY idx`, id)
}
func (s *System) LogAfter(ctx context.Context, id, afterLineID int64, limit int) ([]LogLine, error) {
	return db.Select[LogLine](ctx, s.d.R, logSelect+` AND l.id > ? ORDER BY l.id LIMIT ?`, id, afterLineID, limit)
}
func (s *System) LogTail(ctx context.Context, id int64, limit int) ([]LogLine, error) {
	return db.Select[LogLine](ctx, s.d.R, `SELECT * FROM (`+logSelect+` ORDER BY l.id DESC LIMIT ?) ORDER BY id`, id, limit)
}
func (s *System) Holding(ctx context.Context, key string) ([]Held, error) {
	return db.Select[Held](ctx, s.d.R, `SELECT id, type, state FROM jobs WHERE resource_key = ? AND state IN ('queued', 'running', 'interrupted') ORDER BY id`, key)
}
func (s *System) SeenAt(ctx context.Context, memberID int64) (db.Time, error) {
	t, _, err := db.GetOpt[db.Time](ctx, s.d.R, `SELECT jobs_seen_at FROM members WHERE id = ?`, memberID)
	return t, err
}
func (s *System) MarkSeen(ctx context.Context, memberID int64) error {
	return s.exec(ctx, `UPDATE members SET jobs_seen_at = ? WHERE id = ?`, s.now(), memberID)
}
func (s *System) HeaderCounts(ctx context.Context, seenAt db.Time, own *events.Own) (running, failedSince int, err error) {
	cond, args := own.Where("created_by")
	if running, err = db.Count(ctx, s.d.R, `SELECT count(*) FROM jobs WHERE state = 'running' AND `+cond, args...); err == nil {
		failedSince, err = db.Count(ctx, s.d.R, `SELECT count(*) FROM jobs WHERE state = 'failed' AND (? IS NULL OR finished_at > ?) AND `+cond, append([]any{seenAt, seenAt}, args...)...)
	}
	return
}
func (s *System) BusyExcept(ctx context.Context, key string, types ...string) (bool, error) {
	q, args := `SELECT count(*) FROM jobs WHERE resource_key = ? AND state = 'running'`, []any{key}
	if len(types) > 0 {
		q += ` AND type NOT IN (` + placeholders(len(types)) + `)`
		for _, t := range types {
			args = append(args, t)
		}
	}
	return db.Exists(ctx, s.d.R, q, args...)
}
func (s *System) CancelQueued(ctx context.Context, tx *sqlx.Tx, typ string, subject events.Subject, by string) (int, error) {
	rows, err := db.Select[jobRow](ctx, tx, `SELECT `+jobColumns+` FROM jobs WHERE type = ? AND subject_type = ? AND subject_id = ? AND state = 'queued' AND attempt = 0`, typ, subject.Type, subject.ID)
	if err != nil {
		return 0, err
	}
	tp, tr := s.typePtr(typ), txRun{s, ctx, tx, nil}
	for _, r := range rows {
		s.cancelTx(&tr, r.job().Info, tp, by, "Cancelled by "+by)
		if tr.err != nil {
			return 0, tr.err
		}
		s.notify(r.ID)
	}
	return len(rows), nil
}

func (s *System) RegisterSchedules(module string, sch ...Schedule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf("schedule "+f, a...)) }
	for _, c := range sch {
		switch {
		case !strings.HasPrefix(c.Name, module+"."):
			bad("%q must start with %q", c.Name, module+".")
		case s.schedules[c.Name].Name != "":
			bad("%q registered twice", c.Name)
		case (c.Every > 0) == (c.At != ""):
			bad("%q needs exactly one of Every and At", c.Name)
		case c.At != "" && !validClock(c.At):
			bad("%q: At %q is not HH:MM", c.Name, c.At)
		case c.Request == nil:
			bad("%q has no Request", c.Name)
		default:
			s.schedules[c.Name], s.schedList = c, append(s.schedList, c.Name)
		}
	}
	return errors.Join(errs...)
}
func validClock(v string) bool { _, err := time.Parse("15:04", v); return err == nil && len(v) == 5 }
func (s *System) next(ctx context.Context, c Schedule, now time.Time) time.Time {
	every, at := c.Every, c.At
	if c.Setting != "" && s.st != nil {
		if v, err := s.st.Get(ctx, c.Setting); err == nil && v != "" {
			if every > 0 {
				if d, err := time.ParseDuration(v); err == nil && d > 0 {
					every = d
				}
			} else if validClock(v) {
				at = v
			}
		}
	}
	if every > 0 {
		return now.Add(every + s.jitter(c.Jitter))
	}
	loc := s.st.Location(ctx, time.UTC)
	tt, _ := time.Parse("15:04", at)
	l := now.In(loc)
	t := time.Date(l.Year(), l.Month(), l.Day(), tt.Hour(), tt.Minute(), 0, 0, loc)
	if !t.After(now) {
		t = time.Date(l.Year(), l.Month(), l.Day()+1, tt.Hour(), tt.Minute(), 0, 0, loc)
	}
	return t.Add(s.jitter(c.Jitter))
}
func (s *System) RunSchedules(ctx context.Context) error {
	s.mu.Lock()
	names := slices.Clone(s.schedList)
	s.mu.Unlock()
	var errs []error
	for _, name := range names {
		errs = append(errs, s.runSchedule(ctx, name))
	}
	return errors.Join(errs...)
}
func (s *System) runSchedule(ctx context.Context, name string) error {
	c, _ := s.schedule(name)
	now := s.Now()
	var enabled, live bool
	var nextRun db.Time
	var lastJob sql.NullInt64
	if err := s.d.R.QueryRowxContext(ctx, `SELECT enabled, next_run_at, last_job_id, EXISTS (SELECT 1 FROM jobs j WHERE j.id = schedules.last_job_id AND j.state IN ('queued', 'running', 'interrupted')) FROM schedules WHERE name = ?`, name).Scan(&enabled, &nextRun, &lastJob, &live); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return s.exec(ctx, `INSERT OR IGNORE INTO schedules (name, next_run_at) VALUES (?, ?)`, name, db.At(s.next(ctx, c, now)))
		}
		return err
	}
	if !enabled || nextRun.After(now) {
		return nil
	}
	next := db.At(s.next(ctx, c, now))
	skip := func(tx *sqlx.Tx) error {
		return db.Exec(ctx, tx, `UPDATE schedules SET skipped = skipped + 1, last_skipped_at = ?, next_run_at = ? WHERE name = ?`, s.now(), next, name)
	}
	if live {
		s.log.Info("jobs: schedule skipped, its last job is still active", "schedule", name, "job", lastJob.Int64)
		return s.d.Write(ctx, skip)
	}
	req, err := c.Request(ctx)
	if err != nil {
		return fmt.Errorf("schedule %s: %w", name, err)
	}
	req.CreatedBy = "schedule:" + name
	if err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		e, err := s.Enqueue(ctx, tx, req)
		if errors.Is(err, ErrSkipped) {
			return skip(tx)
		}
		if err != nil {
			return err
		}
		return db.Exec(ctx, tx, `UPDATE schedules SET last_run_at = ?, last_job_id = ?, next_run_at = ? WHERE name = ?`, s.now(), e.ID, next, name)
	}); err == nil {
		s.Kick()
	}
	return err
}
func (s *System) SetScheduleEnabled(ctx context.Context, name string, enabled bool, actor string) error {
	c, ok := s.schedule(name)
	if !ok {
		return fmt.Errorf("jobs: unknown schedule %q", name)
	}
	next := db.At(s.next(ctx, c, s.Now()))
	return s.write(ctx, func(tr *txRun) {
		tr.exec(`INSERT OR IGNORE INTO schedules (name, next_run_at) VALUES (?, ?)`, name, next)
		if tr.err != nil {
			return
		}
		if cur, err := db.Get[bool](ctx, tr.tx, `SELECT enabled FROM schedules WHERE name = ?`, name); err != nil || cur == enabled {
			tr.err = err
			return
		}
		tr.exec(`UPDATE schedules SET enabled = ?, next_run_at = ? WHERE name = ?`, enabled, next, name)
		tr.do(func() error {
			_, err := s.ev.Record(ctx, tr.tx, events.Event{Type: ScheduleEnabledChanged.Name, Actor: actor, Subject: events.Subject{Type: "schedule", ID: name}, Payload: map[string]any{"name": name, "enabled": enabled}})
			return err
		})
	})
}
func (s *System) PlatformTypes() ([]Type, []Schedule) {
	decode := func(r *Run) (DemoPayload, error) {
		var p DemoPayload
		err := r.Payload(&p)
		return p, Permanent(err)
	}
	return []Type{
		{Name: "platform.retention", Queue: Maintenance, MaxAttempts: 1, Steps: []Step{
			{Name: "jobs", Run: func(ctx context.Context, r *Run) error {
				n, err := s.PruneJobs(ctx)
				r.Log().Info("Removed %d finished jobs", n)
				return err
			}},
			{Name: "signin", Run: func(ctx context.Context, r *Run) error {
				a, b, err := s.PruneSignIn(ctx)
				r.Log().Info("Removed %d sign-in attempts and %d old sessions", a, b)
				return err
			}},
			{Name: "notifications", Run: func(ctx context.Context, r *Run) error {
				n, err := s.PruneNotifications(ctx)
				r.Log().Info("Removed %d old notifications", n)
				return err
			}},
		}},
		{Name: "platform.demo", Queue: Maintenance, MaxAttempts: 1, Steps: []Step{
			{Name: "prepare", Run: func(_ context.Context, r *Run) error {
				for _, line := range []string{"Preparing the demo", "Checking the weather on the moon", "Ready"} {
					r.Log().Info("%s", line)
				}
				return nil
			}},
			{Name: "count", Run: func(ctx context.Context, r *Run) error {
				p, err := decode(r)
				if err != nil {
					return err
				}
				interval, n := p.IntervalMS, p.Seconds
				if interval <= 0 {
					interval = 1000
				}
				if n <= 0 {
					n = 60
				}
				t := time.NewTicker(time.Duration(interval) * time.Millisecond)
				defer t.Stop()
				for i := 1; i <= n; i++ {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-r.Cancelling():
						r.Log().Warn("Stopped at %d of %d", i-1, n)
						return ErrCancelled
					case <-t.C:
						r.Log().Info("Counting: %d of %d", i, n)
					}
				}
				return nil
			}},
			{Name: "finish", Run: func(_ context.Context, r *Run) error {
				if p, err := decode(r); err != nil {
					return err
				} else if p.Fail {
					return errors.New("demo failure, as asked")
				}
				r.Log().Info("Done")
				return nil
			}},
		}},
	}, []Schedule{{Name: "platform.retention", At: "05:00", Request: func(context.Context) (Request, error) { return Request{Type: "platform.retention"}, nil }}}
}
func (s *System) PruneJobs(ctx context.Context) (int64, error) {
	now := s.Now()
	// Each job can have 10,000 log lines. Release the writer between small
	// batches so workers can renew leases even when the logs are full.
	// Query jobs_quiet separately to skip retained non-quiet jobs. The time
	// ranges must not overlap. Duplicate IDs would make PruneBatches see a
	// short delete and stop early.
	return db.PruneBatches(ctx, s.d, 10, `DELETE FROM jobs WHERE id IN (
		SELECT id FROM jobs WHERE state = 'failed' AND finished_at < ?1
		UNION ALL
		SELECT id FROM jobs WHERE state IN ('succeeded', 'cancelled') AND finished_at < ?2
		UNION ALL
		SELECT id FROM jobs INDEXED BY jobs_quiet
		WHERE quiet = 1 AND state = 'succeeded' AND attempt <= 1
		  AND finished_at >= ?2 AND finished_at < ?3
		LIMIT ?4)`,
		db.At(now.Add(-FailedJobRetention)), db.At(now.Add(-JobRetention)), db.At(now.Add(-QuietRetention)))
}
func (s *System) PruneNotifications(ctx context.Context) (int64, error) {
	// A failed group expires with its newest member. Older retries only set
	// job_id when sending started, so also keep every ID in the job payload.
	cutoff := db.At(s.Now().Add(-NotificationRetention))
	return db.PruneBatches(ctx, s.d, 5000, `WITH recent_messages AS (
			SELECT id, job_id FROM notifications WHERE state IN ('failed', 'queued') AND created_at >= ?
		), keep_jobs AS (
			SELECT id FROM jobs WHERE queue = 'notify' AND state IN ('queued', 'running', 'interrupted')
			UNION
			SELECT job_id FROM recent_messages WHERE job_id IS NOT NULL
			UNION
			SELECT j.id FROM jobs j, json_each(j.payload, '$.notification_ids') n
			WHERE j.queue = 'notify' AND j.state IN ('failed', 'cancelled') AND json_valid(j.payload)
			AND n.value IN (SELECT id FROM recent_messages)
		)
		DELETE FROM notifications WHERE id IN (
			SELECT id FROM notifications WHERE created_at < ?
			AND (job_id IS NULL OR job_id NOT IN (SELECT id FROM keep_jobs))
			AND id NOT IN (
				SELECT n.value FROM jobs j, json_each(COALESCE(j.payload -> 'notification_ids', j.payload -> 'notification_id')) n
				WHERE j.id IN (SELECT id FROM keep_jobs) AND json_valid(j.payload) AND n.type = 'integer'
			)
			LIMIT ?
		)`, cutoff, cutoff)
}
func (s *System) PruneSignIn(ctx context.Context) (int64, int64, error) {
	cutoff := db.At(s.Now().Add(-SignInRetention))
	var attempts, sessions int64
	err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		if attempts, err = db.ExecAffected(ctx, tx, `DELETE FROM sign_in_attempts WHERE time < ?`, cutoff); err == nil {
			sessions, err = db.ExecAffected(ctx, tx, `DELETE FROM sessions WHERE (ended_at IS NOT NULL AND ended_at < ?) OR expires_at < ?`, cutoff, cutoff)
		}
		return err
	})
	return attempts, sessions, err
}

type Run struct {
	s         *System
	info      Info
	log       *Logger
	cancelCtx context.Context
	cancelFn  context.CancelFunc
	mu        sync.Mutex
	payload   json.RawMessage
	secrets   map[string]string
}

func (r *Run) Info() Info {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.info
}
func (r *Run) Log() *Logger                { return r.log }
func (r *Run) Cancelling() <-chan struct{} { return r.cancelCtx.Done() }
func (r *Run) Payload(v any) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return json.Unmarshal(r.payload, v)
}
func (r *Run) Secret(name string) (string, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.secrets[name]
	return v, ok, nil
}
func (r *Run) SavePayload(ctx context.Context, v any) error {
	b, err := marshalObject(v)
	if err == nil {
		err = r.s.exec(ctx, `UPDATE jobs SET payload = ? WHERE id = ?`, string(b), r.info.ID)
	}
	if err != nil {
		return err
	}
	r.mu.Lock()
	r.payload, r.info.RawPayload = b, b
	r.mu.Unlock()
	return nil
}
func (r *Run) Context(ctx context.Context) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithCancel(ctx)
	if r.cancelCtx.Err() != nil {
		cancel()
		return cctx, cancel
	}
	stop := context.AfterFunc(r.cancelCtx, cancel)
	return cctx, func() { stop(); cancel() }
}
func (r *Run) DeleteSecret(ctx context.Context, name string) error {
	r.mu.Lock()
	if _, ok := r.secrets[name]; !ok {
		r.mu.Unlock()
		return nil
	}
	rest := maps.Clone(r.secrets)
	delete(rest, name)
	r.mu.Unlock()
	blob, err := r.s.sealSecrets(r.info.ID, rest)
	if err == nil {
		err = r.s.exec(ctx, `UPDATE jobs SET secrets = ? WHERE id = ?`, blob, r.info.ID)
	}
	if err != nil {
		return fmt.Errorf("jobs: delete secret: %w", err)
	}
	r.mu.Lock()
	r.secrets = rest
	r.mu.Unlock()
	return nil
}

type pending struct {
	seq, attempt      int
	time              db.Time
	level, step, text string
}
type Logger struct {
	s       *System
	jobID   int64
	flushMu sync.Mutex
	mu      sync.Mutex
	buf     []pending
	secrets []string
	step    string
	attempt int
	kick    chan struct{}
}
type redactedError struct {
	err  error
	text string
}
type lineWriter struct {
	l           *Logger
	level, part string
}

func (e redactedError) Error() string                { return e.text }
func (e redactedError) Unwrap() error                { return e.err }
func (l *Logger) Debug(format string, args ...any)   { l.add("debug", fmt.Sprintf(format, args...)) }
func (l *Logger) Info(format string, args ...any)    { l.add("info", fmt.Sprintf(format, args...)) }
func (l *Logger) Warn(format string, args ...any)    { l.add("warn", fmt.Sprintf(format, args...)) }
func (l *Logger) Error(format string, args ...any)   { l.add("error", fmt.Sprintf(format, args...)) }
func (l *Logger) Writer(level string) io.WriteCloser { return &lineWriter{l: l, level: level} }

func (l *Logger) Redact(secrets ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, v := range secrets {
		if v == "" {
			continue
		}
		for _, form := range []string{v, url.QueryEscape(v)} {
			if !slices.Contains(l.secrets, form) {
				l.secrets = append(l.secrets, form)
			}
		}
	}
	slices.SortStableFunc(l.secrets, func(a, b string) int { return len(b) - len(a) })
}
func (l *Logger) redactLocked(text string) string {
	for _, sec := range l.secrets {
		text = strings.ReplaceAll(text, sec, Redacted)
	}
	return text
}
func (l *Logger) redactErr(err error) error {
	l.mu.Lock()
	text := l.redactLocked(err.Error())
	l.mu.Unlock()
	if text == err.Error() {
		return err
	}
	return redactedError{err, text}
}
func (l *Logger) add(level, text string) {
	l.mu.Lock()
	if text = l.redactLocked(text); len([]rune(text)) > MaxLineLength {
		text = cut(text, MaxLineLength) + truncatedSuffix
	}
	l.buf = append(l.buf, pending{time: l.s.now(), level: level, step: l.step, attempt: l.attempt, text: text})
	full := len(l.buf) >= flushLines
	l.mu.Unlock()
	if full {
		sendNonBlock(l.kick)
	}
}
func (w *lineWriter) Write(p []byte) (int, error) {
	w.part += string(p)
	for line, rest, ok := strings.Cut(w.part, "\n"); ok; line, rest, ok = strings.Cut(w.part, "\n") {
		w.l.add(w.level, strings.TrimRight(line, "\r"))
		w.part = rest
	}
	return len(p), nil
}
func (w *lineWriter) Close() error {
	if w.part != "" {
		w.l.add(w.level, strings.TrimRight(w.part, "\r"))
		w.part = ""
	}
	return nil
}
func (l *Logger) Flush(ctx context.Context) error {
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.mu.Lock()
	lines := l.buf
	l.buf = nil
	l.mu.Unlock()
	if len(lines) == 0 {
		return nil
	}
	if err := l.s.d.Write(ctx, func(tx *sqlx.Tx) error { return appendLines(ctx, tx, l.jobID, lines) }); err != nil {
		l.mu.Lock()
		l.buf = append(lines, l.buf...)
		l.mu.Unlock()
		return err
	}
	l.s.notify(l.jobID)
	return nil
}
func appendLines(ctx context.Context, tx *sqlx.Tx, jobID int64, lines []pending) error {
	var count, dropped int
	if err := tx.QueryRowxContext(ctx, `SELECT log_lines, log_dropped FROM jobs WHERE id = ?`, jobID).Scan(&count, &dropped); err != nil {
		return err
	}
	rows := make([]pending, 0, len(lines)+1)
	for _, p := range lines {
		if count++; count == HeadLines+1 {
			rows = append(rows, pending{time: p.time, level: "marker"})
		}
		p.seq = count
		rows = append(rows, p)
	}
	tr := txRun{ctx: ctx, tx: tx}
	for chunk := range slices.Chunk(rows, 100) {
		args := make([]any, 0, len(chunk)*7)
		for _, p := range chunk {
			args = append(args, jobID, p.seq, p.time, p.level, p.step, p.attempt, p.text)
		}
		tr.exec(`INSERT INTO job_log_lines (job_id, seq, time, level, step, attempt, text) VALUES `+strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?),", len(chunk)), ","), args...)
	}
	if keep := HeadLines + TailLines; count > keep {
		dropped = count - keep
		tr.exec(`DELETE FROM job_log_lines WHERE job_id = ? AND seq > ? AND seq <= ?`, jobID, HeadLines, count-TailLines)
		tr.exec(`UPDATE job_log_lines SET text = ? WHERE job_id = ? AND seq = 0`, fmt.Sprintf("… %d lines dropped …", dropped), jobID)
	}
	tr.exec(`UPDATE jobs SET log_lines = ?, log_dropped = ? WHERE id = ?`, count, dropped, jobID)
	return tr.err
}
func (s *System) logSystem(ctx context.Context, tx *sqlx.Tx, jobID int64, level, step string, attempt int, text string) error {
	return appendLines(ctx, tx, jobID, []pending{{time: s.now(), level: level, step: step, attempt: attempt, text: text}})
}
func (s *System) LogLine(ctx context.Context, tx *sqlx.Tx, jobID int64, level, text string) error {
	return s.logSystem(ctx, tx, jobID, level, "", 0, text)
}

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
	for q, n := range Concurrency {
		loops.Go(func() { s.poolLoop(ctx, jobCtx, &work, q, n) })
	}
	tick := func(every time.Duration, immediate bool, fn func() error, label string) {
		loops.Go(func() {
			t := time.NewTicker(every)
			defer t.Stop()
			run := func() {
				if err := fn(); err != nil && ctx.Err() == nil {
					s.log.Error("jobs: "+label, "error", err)
				}
			}
			if immediate {
				run()
			}
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
					run()
				}
			}
		})
	}
	tick(s.SchedulerPoll, true, func() error { s.tick("scheduler"); return s.RunSchedules(ctx) }, "scheduler")
	tick(reapEvery, false, func() error { return s.Reap(ctx) }, "reap")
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
func (s *System) tick(name string) { s.mu.Lock(); s.ticks[name] = s.Now(); s.mu.Unlock() }
func (s *System) Kick() {
	for _, c := range s.kickc {
		sendNonBlock(c)
	}
}
func (s *System) poolLoop(ctx, jobCtx context.Context, work *sync.WaitGroup, q Queue, n int) {
	sem, t := make(chan struct{}, n), time.NewTicker(s.Poll)
	defer t.Stop()
	for {
		s.tick("queue:" + string(q))
		for len(sem) < n {
			id, ok, err := s.claim(ctx, q)
			if err != nil && ctx.Err() == nil {
				s.log.Error("jobs: claim", "queue", q, "error", err)
			}
			if !ok || err != nil {
				break
			}
			sem <- struct{}{}
			work.Go(func() { defer s.Kick(); defer func() { <-sem }(); s.runJob(jobCtx, id) })
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.kickc[q]:
		}
	}
}
func (s *System) claim(ctx context.Context, q Queue) (int64, bool, error) {
	now := s.now()
	var id int64
	var ok bool
	err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id, ok, err = db.GetOpt[int64](ctx, tx, `UPDATE jobs SET state = 'running', attempt = attempt + (state = 'queued'), boot_id = ?, lease_until = ?, started_at = COALESCE(started_at, ?)
			WHERE id = (SELECT j.id FROM jobs j WHERE j.queue = ? AND j.state IN ('queued', 'interrupted') AND j.run_after <= ?
				AND (j.resource_key = '' OR NOT EXISTS (SELECT 1 FROM jobs r WHERE r.resource_key = j.resource_key AND (r.state = 'running' OR (r.state = 'interrupted' AND j.state = 'queued'))))
				ORDER BY j.run_after, j.id LIMIT 1) RETURNING id`, s.bootID, db.At(s.Now().Add(leaseFor)), now, string(q), now)
		return err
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
	cctx, cfn := context.WithCancel(context.Background())
	defer cfn()
	info := row.job().Info
	run := &Run{s: s, info: info, payload: info.RawPayload, cancelCtx: cctx, cancelFn: cfn, log: &Logger{s: s, jobID: id, kick: make(chan struct{}, 1)}}
	if run.secrets, err = s.openSecrets(id, row.Secrets); err != nil {
		s.log.Error("jobs: open secrets", "id", id, "error", err)
		run.secrets = map[string]string{}
	}
	for _, v := range run.secrets {
		run.log.Redact(v)
	}
	if !row.CancelRequestedAt.IsZero() {
		cfn()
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

	t, ok := s.TypeInfo(row.Type)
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
		if !s.ownedTx(bg, run, "start step", false, func(tr *txRun) {
			tr.exec(`UPDATE job_steps SET state = 'running', carried_from = NULL, attempt = ?, started_at = ?, finished_at = NULL, error = '' WHERE job_id = ? AND name = ?`, run.info.Attempt, s.now(), id, st.Name)
		}) {
			return
		}
		run.log.mu.Lock()
		run.log.step, run.log.attempt = st.Name, run.info.Attempt
		run.log.mu.Unlock()
		run.log.add("step", st.Name)
		err := s.runStep(jobCtx, run, st)
		_ = run.log.Flush(bg)
		if err != nil {
			if jobCtx.Err() == nil {
				s.stepFailed(bg, run, &t, st.Name, err)
			}
			return
		}
		if !s.ownedTx(bg, run, "end step", true, func(tr *txRun) { tr.setStep(id, st.Name, "succeeded", "") }) {
			return
		}
	}
	s.finishSucceeded(bg, run, &t)
}
func (s *System) runStep(ctx context.Context, run *Run, st Step) (err error) {
	defer func() {
		if p := recover(); p != nil {
			s.log.Error("jobs: step panicked", "job", run.info.ID, "step", st.Name, "panic", p, "stack", string(debug.Stack()))
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return st.Run(ctx, run)
}
func (s *System) ensureSteps(ctx context.Context, id int64, t Type) (map[string]string, error) {
	// Older notification retries could gain messages after inheriting a
	// successful send. Let send check which messages still need delivery.
	have, err := db.SelectMap[string, string](ctx, s.d.R, `SELECT name AS k,
		CASE WHEN ? AND carried_from IS NOT NULL THEN 'pending' ELSE state END AS v
		FROM job_steps WHERE job_id = ?`, t.Queue == Notify, id)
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
	err = s.write(ctx, func(tr *txRun) {
		for _, name := range missing {
			tr.exec(`INSERT INTO job_steps (job_id, idx, name, state) SELECT ?, COALESCE(MAX(idx), -1) + 1, ?, 'pending' FROM job_steps WHERE job_id = ?`, id, name, id)
			have[name] = "pending"
		}
	})
	return have, err
}
func (s *System) cancelRequested(ctx context.Context, id int64) (string, bool, error) {
	var at, by sql.NullString
	err := s.d.R.QueryRowxContext(ctx, `SELECT cancel_requested_at, cancel_requested_by FROM jobs WHERE id = ?`, id).Scan(&at, &by)
	return by.String, at.Valid, err
}
func (s *System) owned(ctx context.Context, run *Run, fn func(*txRun)) error {
	return s.write(ctx, func(tr *txRun) {
		s.mu.Lock()
		cur := s.running[run.info.ID]
		s.mu.Unlock()
		if ok, err := db.Exists(ctx, tr.tx, `SELECT count(*) FROM jobs WHERE id = ? AND state = 'running' AND boot_id = ?`, run.info.ID, s.bootID); err != nil || !ok || cur != run {
			tr.err = cmp.Or(err, errLost)
			return
		}
		fn(tr)
	})
}
func (s *System) ownedTx(ctx context.Context, run *Run, op string, notify bool, fn func(*txRun)) bool {
	err := s.owned(ctx, run, fn)
	if notify {
		s.notify(run.info.ID)
	}
	if err != nil && !errors.Is(err, errLost) {
		s.log.Error("jobs: "+op, "id", run.info.ID, "error", err)
	}
	return err == nil
}
func (s *System) stepFailed(ctx context.Context, run *Run, t *Type, step string, err error) {
	err = run.log.redactErr(err)
	var def deferral
	var wait time.Duration
	uncounted, stepState := false, "failed"
	switch {
	case errors.Is(err, ErrCancelled):
		by, _, _ := s.cancelRequested(ctx, run.info.ID)
		s.finishCancelled(ctx, run, t, by)
		return
	case errors.As(err, &def):
		wait, uncounted, stepState = def.d, true, "pending"
		run.log.Warn("Deferred for %s: %s", def.d.Round(time.Millisecond), def.reason)
	case IsPermanent(err) || run.info.Attempt >= run.info.MaxAttempts:
		s.finishFailed(ctx, run, t, step, err)
		return
	default:
		if t != nil && len(t.Backoff) > 0 && run.info.Attempt >= 1 {
			wait = t.Backoff[min(run.info.Attempt-1, len(t.Backoff)-1)]
		}
		run.log.Warn("Attempt %d of %d failed: %v. Next attempt in %s.", run.info.Attempt, run.info.MaxAttempts, err, wait)
	}
	_ = run.log.Flush(ctx)
	s.ownedTx(ctx, run, "requeue", true, func(tr *txRun) {
		tr.setStep(run.info.ID, step, stepState, err.Error())
		tr.exec(`UPDATE jobs SET state = 'queued', run_after = ?, lease_until = NULL, boot_id = '', attempt = attempt - ?, error = ?, error_step = ? WHERE id = ?`,
			db.At(s.Now().Add(wait)), uncounted, cut(err.Error(), maxErrorChars), step, run.info.ID)
	})
}
func (s *System) finishSucceeded(ctx context.Context, run *Run, t *Type) {
	_ = run.log.Flush(ctx)
	var hookErr error
	mark := func(hook bool) error {
		return s.owned(ctx, run, func(tr *txRun) {
			tr.exec(`UPDATE jobs SET state = 'succeeded', finished_at = ?, lease_until = NULL, secrets = NULL, error = '', error_step = '' WHERE id = ?`, s.now(), run.info.ID)
			if hook && t != nil && t.OnSucceeded != nil {
				tr.do(func() error { hookErr = t.OnSucceeded(ctx, tr.tx, run.info); return hookErr })
			}
		})
	}
	err := mark(true)
	if hookErr != nil {
		s.log.Error("jobs: OnSucceeded", "id", run.info.ID, "type", run.info.Type, "error", hookErr)
		err = mark(false)
	}
	s.notify(run.info.ID)
	if err != nil && !errors.Is(err, errLost) {
		s.log.Error("jobs: finish", "id", run.info.ID, "error", err)
	}
}
func (s *System) finishFailed(ctx context.Context, run *Run, t *Type, step string, cause error) {
	run.log.Error("Failed: %v", cause)
	_ = run.log.Flush(ctx)
	s.ownedTx(ctx, run, "fail", true, func(tr *txRun) {
		if step != "" {
			tr.setStep(run.info.ID, step, "failed", cause.Error())
		}
		s.failTx(tr, run.info, t, step, cause)
	})
}
func (s *System) failTx(tr *txRun, j Info, t *Type, step string, cause error) {
	j.Step = step
	tr.exec(`UPDATE jobs SET state = 'failed', finished_at = ?, lease_until = NULL, error = ?, error_step = ? WHERE id = ?`, s.now(), cut(cause.Error(), maxErrorChars), step, j.ID)
	tr.do(func() error {
		if t != nil && t.OnFailed != nil {
			if err := t.OnFailed(tr.ctx, tr.tx, j, cause); err == nil {
				return nil
			} else {
				s.log.Error("jobs: OnFailed", "id", j.ID, "type", j.Type, "error", err)
			}
		}
		return RecordFailed(tr.ctx, tr.tx, s.ev, j, cause)
	})
}
func (s *System) finishCancelled(ctx context.Context, run *Run, t *Type, by string) {
	_ = run.log.Flush(ctx)
	by = cmp.Or(by, events.ActorSystem)
	s.ownedTx(ctx, run, "cancel", true, func(tr *txRun) { s.cancelTx(tr, run.info, t, by, "Cancelled by "+by) })
}
func (s *System) cancelTx(tr *txRun, j Info, t *Type, by, line string) {
	now := s.now()
	tr.exec(`UPDATE jobs SET state = 'cancelled', finished_at = ?, lease_until = NULL, cancel_requested_at = COALESCE(cancel_requested_at, ?), cancel_requested_by = COALESCE(cancel_requested_by, ?) WHERE id = ?`, now, now, by, j.ID)
	tr.exec(`UPDATE job_steps SET state = 'cancelled', finished_at = CASE WHEN state = 'running' THEN ? ELSE finished_at END WHERE job_id = ? AND state IN ('pending', 'running')`, now, j.ID)
	if t != nil && t.OnCancelled != nil {
		tr.do(func() error {
			j.Step, _, _ = db.GetOpt[string](tr.ctx, tr.tx, `SELECT name FROM job_steps WHERE job_id = ? AND state = 'cancelled' ORDER BY idx LIMIT 1`, j.ID)
			return t.OnCancelled(tr.ctx, tr.tx, j, by)
		})
	}
	tr.log(j.ID, "warn", "", j.Attempt, line)
}
func (s *System) Cancel(ctx context.Context, id int64, by string) error {
	if err := s.write(ctx, func(tr *txRun) {
		r := tr.row(id)
		if tr.err != nil {
			return
		}
		switch r.State {
		case Queued, Interrupted:
			s.cancelTx(tr, r.job().Info, s.typePtr(r.Type), by, "Cancelled by "+by)
		case Running:
			tr.exec(`UPDATE jobs SET cancel_requested_at = COALESCE(cancel_requested_at, ?), cancel_requested_by = COALESCE(cancel_requested_by, ?) WHERE id = ?`, s.now(), by, id)
			tr.log(id, "warn", "", r.Attempt, "Cancel requested by "+by)
		default:
			tr.err = ErrNotActive
		}
	}); err != nil {
		return err
	}
	s.mu.Lock()
	run := s.running[id]
	s.mu.Unlock()
	if run != nil {
		run.cancelFn()
	}
	s.notify(id)
	return nil
}
func (s *System) Retry(ctx context.Context, id int64, by string) (newID int64, err error) {
	if err = s.d.Write(ctx, func(tx *sqlx.Tx) error { newID, err = s.RetryWithTx(ctx, tx, id, by, RetryOptions{}); return err }); err == nil {
		s.Kick()
	}
	return newID, err
}
func (s *System) RetryWithTx(ctx context.Context, tx *sqlx.Tx, id int64, by string, opts RetryOptions) (int64, error) {
	r, err := getRow(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	if r.State != Failed && r.State != Cancelled {
		return 0, ErrNotRetryable
	}
	t, ok := s.TypeInfo(r.Type)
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
		if err == nil {
			payload, err = mergePayload(nil, payload, patch)
		}
		if err != nil {
			return 0, err
		}
	}
	carried, err := db.SelectMap[string, bool](ctx, tx, `SELECT name AS k, 1 AS v FROM job_steps WHERE job_id = ? AND state = 'succeeded'`, id)
	if err != nil {
		return 0, err
	}
	r.PayloadText, r.MaxAttempts, r.RunAfter, r.CreatedBy, r.RetryOf = string(payload), t.MaxAttempts, s.now(), by, id
	// Retry the original messages now. Later events have their own group window.
	if r.Queue == Notify {
		r.CoalescingKey, carried = "", nil
	}
	tr := txRun{s, ctx, tx, nil}
	newID := s.insertJob(&tr, r, secrets, t.Steps, carried)
	if tr.err != nil {
		return 0, fmt.Errorf("jobs: retry: %w", tr.err)
	}
	if t.OnRetry != nil {
		r.ID, r.Attempt = newID, 0
		if err := t.OnRetry(ctx, tx, r.job().Info); err != nil {
			return 0, err
		}
	}
	return newID, s.logSystem(ctx, tx, newID, "info", "", 0, fmt.Sprintf("Retry of job #%d, started by %s", id, by))
}
func (s *System) flusher(ctx context.Context, run *Run) func() {
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t, last := time.NewTicker(flushEvery), time.Now()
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
				if err := s.exec(ctx, `UPDATE jobs SET lease_until = ? WHERE id = ? AND state = 'running' AND boot_id = ?`, db.At(s.Now().Add(leaseFor)), run.info.ID, s.bootID); err != nil {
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
		errs = append(errs, s.write(ctx, func(tr *txRun) {
			r := tr.row(id)
			if tr.err != nil || r.State != Running {
				return
			}
			if t, ok := s.TypeInfo(r.Type); ok && t.NoResume {
				tr.log(id, "error", "", r.Attempt, line+": this job cannot resume")
				s.failTx(tr, r.job().Info, &t, "", errors.New("interrupted by restart"))
				return
			}
			tr.exec(`UPDATE jobs SET state = 'interrupted', run_after = ?, lease_until = NULL WHERE id = ?`, s.now(), id)
			tr.exec(`UPDATE job_steps SET state = 'pending' WHERE job_id = ? AND state = 'running'`, id)
			tr.log(id, "warn", "", r.Attempt, line)
		}))
		s.notify(id)
	}
	return errors.Join(errs...)
}
func (s *System) Reap(ctx context.Context) error {
	return s.interruptWhere(ctx, "Interrupted: the runner stopped responding", `boot_id = ? AND lease_until < ?`, s.bootID, s.now())
}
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
	if n, err := db.Count(ctx, s.d.R, `SELECT count(*) FROM jobs WHERE state = 'running' AND boot_id = ? AND lease_until < ?`, s.bootID, s.now()); err != nil || n > 0 {
		return cmp.Or(err, fmt.Errorf("jobs: %d running job(s) with an expired lease", n))
	}
	return nil
}
