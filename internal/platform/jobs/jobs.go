// Package jobs is the platform's persistent job runner, scheduler, and log store.
package jobs

import (
	"context"
	crand "crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

// Queue is a worker pool's name.
type Queue string

const (
	Provisioning Queue = "provisioning"
	Checks       Queue = "checks"
	Routers      Queue = "routers"
	Refresh      Queue = "refresh"
	Discovery    Queue = "discovery"
	Notify       Queue = "notify"
	Maintenance  Queue = "maintenance"
)

// Concurrency is how many jobs each queue runs at once.
var Concurrency = map[Queue]int{
	Provisioning: 2, Checks: 8, Routers: 2, Refresh: 2, Discovery: 1, Notify: 1, Maintenance: 1,
}

// State is a job's lifecycle state.
type State string

const (
	Queued      State = "queued"
	Running     State = "running"
	Succeeded   State = "succeeded"
	Failed      State = "failed"
	Cancelled   State = "cancelled"
	Interrupted State = "interrupted"
)

// Type is a kind of job registered by a module at startup.
type Type struct {
	Name        string
	Queue       Queue
	MaxAttempts int             // at least 1
	Backoff     []time.Duration // wait before attempt 2, 3, ...; last repeats
	Steps       []Step          // at least one, unique names
	Merge       func(queued, incoming json.RawMessage) (json.RawMessage, error)
	OnFailed    func(ctx context.Context, tx *sqlx.Tx, j Info, err error) error
	OnSucceeded func(ctx context.Context, tx *sqlx.Tx, j Info) error
	OnCancelled func(ctx context.Context, tx *sqlx.Tx, j Info, by string) error
	NoResume    bool // fail on restart instead of resuming
	Quiet       bool // delete clean successes after QuietRetention
}

// Step is one named, idempotent step of a job.
type Step struct {
	Name string
	Run  func(ctx context.Context, r *Run) error
}

// Info describes a job to its callbacks.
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

// Actor returns "job:<id>".
func (i Info) Actor() string { return events.JobActor(i.ID) }

// DecodePayload unmarshals the job's JSON payload into v.
func (i Info) DecodePayload(v any) error { return json.Unmarshal(i.RawPayload, v) }

// CancellableStep wraps fn with a context cancelled when r.Cancelling() closes.
func CancellableStep(name string, fn func(context.Context, *Run) error) Step {
	return Step{Name: name, Run: func(ctx context.Context, r *Run) error {
		sctx, stop := r.Context(ctx)
		defer stop()
		err := fn(sctx, r)
		if err != nil {
			select {
			case <-r.Cancelling():
				return ErrCancelled
			default:
			}
		}
		return err
	}}
}

// MaintenanceJob builds a quiet single-attempt maintenance job type.
func MaintenanceJob(name string, steps ...Step) Type {
	return Type{Name: name, Queue: Maintenance, MaxAttempts: 1, Quiet: true, Steps: steps}
}

// Periodic builds a schedule that enqueues a job with optional coalescing key.
func Periodic(name string, every, jitter time.Duration, coalesce string) Schedule {
	return Schedule{
		Name: name, Every: every, Jitter: jitter,
		Request: func(context.Context) (Request, error) { return Request{Type: name, CoalescingKey: coalesce}, nil },
	}
}

// RecordFailed records the platform's standard job.failed event inside tx.
func RecordFailed(ctx context.Context, tx sqlx.ExtContext, ev *events.Catalog, j Info, err error) error {
	_, rerr := ev.Record(ctx, tx, events.Event{
		Type: "job.failed", Actor: j.Actor(), Subject: events.IntSubject("job", j.ID),
		Payload: map[string]any{"type": j.Type, "step": j.Step, "error": cut(err.Error(), 500)},
	})
	return rerr
}

// Request asks to enqueue a job.
type Request struct {
	Type          string
	Payload       any
	Secrets       map[string]string
	ResourceKey   string
	CoalescingKey string
	Delay         time.Duration
	Subject       events.Subject
	CreatedBy     string
	SkipIfBusy    bool
}

// QuietRetention is how long a clean quiet job is kept.
const QuietRetention = 24 * time.Hour

// Enqueued is the result of enqueueing a request.
type Enqueued struct {
	ID     int64
	Merged bool
}

var (
	ErrSkipped         = errors.New("jobs: skipped, the resource is busy")
	ErrCancelled       = errors.New("jobs: cancelled")
	ErrUnknownType     = errors.New("jobs: unknown job type")
	ErrPayloadTooLarge = errors.New("jobs: payload over 64 KiB")
	ErrNotRetryable    = errors.New("jobs: only failed or cancelled jobs can be retried")
	ErrNotActive       = errors.New("jobs: the job has already finished")
	ErrNotFound        = errors.New("jobs: no such job")
)

// MaxPayload is the largest payload in bytes.
const MaxPayload = 64 << 10

type permanent struct{ err error }

func (p permanent) Error() string { return p.err.Error() }
func (p permanent) Unwrap() error { return p.err }

// Permanent marks err as not worth another attempt.
func Permanent(err error) error {
	if err == nil {
		return nil
	}
	return permanent{err}
}

// IsPermanent reports whether err wraps a Permanent error.
func IsPermanent(err error) bool {
	var p permanent
	return errors.As(err, &p)
}

type deferral struct {
	d      time.Duration
	reason string
}

func (d deferral) Error() string { return fmt.Sprintf("deferred for %s: %s", d.d, d.reason) }

// Defer queues the job again after d without counting the attempt.
func Defer(d time.Duration, reason string) error { return deferral{d, reason} }

// System owns the queues, workers and scheduler of one process.
type System struct {
	Now           func() time.Time
	Grace         time.Duration
	Poll          time.Duration
	SchedulerPoll time.Duration

	d      *db.DB
	v      *vault.Vault
	ev     *events.Catalog
	st     *settings.Store
	log    *slog.Logger
	bootID string
	hub    *hub
	kickc  map[Queue]chan struct{}

	mu        sync.Mutex
	types     map[string]Type
	schedules map[string]Schedule
	schedList []string
	running   map[int64]*Run
	ticks     map[string]time.Time
	started   bool
	jitter    func(max time.Duration) time.Duration
}

// New builds a System. Register types before Start.
func New(d *db.DB, v *vault.Vault, ev *events.Catalog, st *settings.Store, log *slog.Logger) *System {
	var b [8]byte
	_, _ = crand.Read(b[:])
	return &System{
		Now: time.Now, Grace: 10 * time.Second, Poll: 500 * time.Millisecond, SchedulerPoll: 5 * time.Second,
		d: d, v: v, ev: ev, st: st, log: log, bootID: hex.EncodeToString(b[:]), hub: newHub(), kickc: kickChans(),
		types: map[string]Type{}, schedules: map[string]Schedule{}, running: map[int64]*Run{}, ticks: map[string]time.Time{},
		jitter: func(max time.Duration) time.Duration {
			if max <= 0 {
				return 0
			}
			return time.Duration(rand.Int64N(int64(max)))
		},
	}
}

func (s *System) now() db.Time { return db.At(s.Now()) }

// Register adds a module's job types.
func (s *System) Register(module string, types ...Type) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, t := range types {
		switch {
		case !strings.HasPrefix(t.Name, module+"."):
			errs = append(errs, fmt.Errorf("job type %q must start with %q", t.Name, module+"."))
		case s.types[t.Name].Name != "":
			errs = append(errs, fmt.Errorf("job type %q registered twice", t.Name))
		case Concurrency[t.Queue] == 0:
			errs = append(errs, fmt.Errorf("job type %q: unknown queue %q", t.Name, t.Queue))
		case t.MaxAttempts < 1:
			errs = append(errs, fmt.Errorf("job type %q: MaxAttempts must be at least 1", t.Name))
		case len(t.Steps) == 0:
			errs = append(errs, fmt.Errorf("job type %q has no steps", t.Name))
		default:
			names, bad := map[string]bool{}, false
			for _, st := range t.Steps {
				if st.Name == "" || st.Run == nil || names[st.Name] {
					errs = append(errs, fmt.Errorf("job type %q: step %q is empty or repeated", t.Name, st.Name))
					bad = true
					break
				}
				names[st.Name] = true
			}
			if !bad {
				s.types[t.Name] = t
			}
		}
	}
	return errors.Join(errs...)
}

func (s *System) typeOf(name string) (Type, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.types[name]
	return t, ok
}

func (s *System) typePtr(name string) *Type {
	if t, ok := s.typeOf(name); ok {
		return &t
	}
	return nil
}

func scheduleActor(name string) string { return "schedule:" + name }

func parseResourceKey(k string) events.Subject {
	if typ, id, ok := strings.Cut(k, ":"); ok {
		return events.Subject{Type: typ, ID: id}
	}
	return events.Subject{}
}

func secretAAD(id int64) string { return fmt.Sprintf("job:%d:payload", id) }

func (s *System) sealSecrets(id int64, m map[string]string) ([]byte, error) {
	if len(m) == 0 {
		return nil, nil
	}
	b, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return s.v.Seal(b, secretAAD(id)), nil
}

func (s *System) openSecrets(id int64, blob []byte) (map[string]string, error) {
	m := map[string]string{}
	if len(blob) == 0 {
		return m, nil
	}
	b, err := s.v.Open(blob, secretAAD(id))
	if err != nil {
		return nil, fmt.Errorf("jobs: open secrets of job %d: %w", id, err)
	}
	return m, json.Unmarshal(b, &m)
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func placeholders(n int) string { return strings.TrimSuffix(strings.Repeat("?,", n), ",") }
