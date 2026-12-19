package jobs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

// Job is a stored job, for the UI.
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

const jobColumns = `id, queue, type, resource_key, coalescing_key, subject_type, subject_id, state, payload, secrets,
	quiet, merged, attempt, max_attempts, run_after, cancel_requested_at,
	COALESCE(cancel_requested_by, '') AS cancel_requested_by, created_by, COALESCE(retry_of, 0) AS retry_of,
	created_at, started_at, finished_at, error, error_step, log_lines, log_dropped`

func (r jobRow) job() Job {
	j := r.Job
	j.Subject = events.Subject{Type: r.SubjectType, ID: r.SubjectID}
	j.RawPayload = json.RawMessage(r.PayloadText)
	j.Payload = j.RawPayload
	return j
}

func (r jobRow) info() Info { return r.job().Info }

func getRow(ctx context.Context, q sqlx.QueryerContext, id int64) (jobRow, error) {
	r, err := db.Get[jobRow](ctx, q, `SELECT `+jobColumns+` FROM jobs WHERE id = ?`, id)
	if errors.Is(err, db.ErrNotFound) {
		return r, ErrNotFound
	}
	return r, err
}

// Job reads one job.
func (s *System) Job(ctx context.Context, id int64) (Job, error) {
	r, err := getRow(ctx, s.d.R, id)
	return r.job(), err
}

// Filter narrows List.
type Filter struct {
	States     []State
	Type       string
	Subject    events.Subject
	HideChecks bool
	Own        *events.Own
	Before     int64
	Limit      int
}

// List returns jobs, newest first.
func (s *System) List(ctx context.Context, f Filter) ([]Job, error) {
	var where []string
	var args []any
	if len(f.States) > 0 {
		where = append(where, "state IN ("+placeholders(len(f.States))+")")
		for _, st := range f.States {
			args = append(args, string(st))
		}
	}
	if f.Type != "" {
		where, args = append(where, "type = ?"), append(args, f.Type)
	}
	if f.Subject.Type != "" {
		where, args = append(where, "subject_type = ? AND subject_id = ?"), append(args, f.Subject.Type, f.Subject.ID)
	}
	if f.HideChecks {
		where = append(where, "quiet = 0")
	}
	if f.Before > 0 {
		where, args = append(where, "id < ?"), append(args, f.Before)
	}
	if f.Own != nil {
		cond, a := f.Own.Where("created_by")
		where, args = append(where, cond), append(args, a...)
	}
	q := `SELECT ` + jobColumns + ` FROM jobs`
	if len(where) > 0 {
		q += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := db.Select[jobRow](ctx, s.d.R, q+" ORDER BY id DESC LIMIT ?", append(args, cmp.Or(f.Limit, 50))...)
	if err != nil {
		return nil, fmt.Errorf("jobs: list: %w", err)
	}
	out := make([]Job, len(rows))
	for i, r := range rows {
		out[i] = r.job()
	}
	return out, nil
}

// StepState is one step of a job.
type StepState struct {
	Name        string  `db:"name"`
	State       string  `db:"state"`
	Error       string  `db:"error"`
	Attempt     int     `db:"attempt"`
	StartedAt   db.Time `db:"started_at"`
	FinishedAt  db.Time `db:"finished_at"`
	CarriedFrom int64   `db:"carried_from"`
}

// Steps lists a job's steps in order.
func (s *System) Steps(ctx context.Context, id int64) ([]StepState, error) {
	return db.Select[StepState](ctx, s.d.R, `
		SELECT name, state, error, attempt, started_at, finished_at, COALESCE(carried_from, 0) AS carried_from
		FROM job_steps WHERE job_id = ? ORDER BY idx`, id)
}

// LogLine is one stored line.
type LogLine struct {
	ID      int64   `db:"id"`
	Seq     int     `db:"seq"`
	Time    db.Time `db:"time"`
	Level   string  `db:"level"`
	Step    string  `db:"step"`
	Attempt int     `db:"attempt"`
	Text    string  `db:"text"`
}

const logSelect = `SELECT l.id, l.seq, l.time, l.level, l.step, l.attempt, l.text
	FROM job_log_lines l JOIN jobs j ON j.id = l.job_id
	WHERE l.job_id = ? AND (l.level != 'marker' OR j.log_dropped > 0)`

// LogAfter returns up to limit lines after afterLineID, oldest first.
func (s *System) LogAfter(ctx context.Context, id, afterLineID int64, limit int) ([]LogLine, error) {
	return db.Select[LogLine](ctx, s.d.R, logSelect+` AND l.id > ? ORDER BY l.id LIMIT ?`, id, afterLineID, limit)
}

// LogTail returns the last limit lines, oldest first.
func (s *System) LogTail(ctx context.Context, id int64, limit int) ([]LogLine, error) {
	return db.Select[LogLine](ctx, s.d.R, `SELECT * FROM (`+logSelect+` ORDER BY l.id DESC LIMIT ?) ORDER BY id`, id, limit)
}

// HeaderCounts returns running jobs and jobs failed since seenAt for own.
func (s *System) HeaderCounts(ctx context.Context, seenAt db.Time, own *events.Own) (running, failedSince int, err error) {
	cond, args := own.Where("created_by")
	if running, err = db.Count(ctx, s.d.R, `SELECT count(*) FROM jobs WHERE state = 'running' AND `+cond, args...); err != nil {
		return
	}
	failedSince, err = db.Count(ctx, s.d.R, `
		SELECT count(*) FROM jobs WHERE state = 'failed' AND (? IS NULL OR finished_at > ?) AND `+cond,
		append([]any{seenAt, seenAt}, args...)...)
	return
}

// SeenAt returns when memberID last opened the Jobs page.
func (s *System) SeenAt(ctx context.Context, memberID int64) (db.Time, error) {
	t, _, err := db.GetOpt[db.Time](ctx, s.d.R, `SELECT jobs_seen_at FROM members WHERE id = ?`, memberID)
	return t, err
}

// MarkSeen records that memberID viewed the Jobs page.
func (s *System) MarkSeen(ctx context.Context, memberID int64) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		return db.Exec(ctx, tx, `UPDATE members SET jobs_seen_at = ? WHERE id = ?`, s.now(), memberID)
	})
}

// Types lists the registered job types, sorted.
func (s *System) Types() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.types))
}

// TypeInfo looks up a registered job type.
func (s *System) TypeInfo(name string) (Type, bool) { return s.typeOf(name) }

// Busy reports whether a job holding key is running now.
func (s *System) Busy(ctx context.Context, key string) (bool, error) { return s.BusyExcept(ctx, key) }

// BusyExcept is Busy ignoring running jobs of types.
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

// CancelQueued cancels unstarted queued jobs of typ for subject inside tx.
func (s *System) CancelQueued(ctx context.Context, tx *sqlx.Tx, typ string, subject events.Subject, by string) (int, error) {
	ids, err := db.Select[int64](ctx, tx, `
		SELECT id FROM jobs WHERE type = ? AND subject_type = ? AND subject_id = ? AND state = 'queued' AND attempt = 0`,
		typ, subject.Type, subject.ID)
	if err != nil {
		return 0, err
	}
	tp := s.typePtr(typ)
	for _, id := range ids {
		r, err := getRow(ctx, tx, id)
		if err != nil {
			return 0, err
		}
		if err := s.cancelTx(ctx, tx, r.info(), tp, by, "Cancelled by "+by); err != nil {
			return 0, err
		}
		s.hub.notify(id)
	}
	return len(ids), nil
}

// Held is an active job holding a resource key.
type Held struct {
	ID    int64  `db:"id"`
	Type  string `db:"type"`
	State State  `db:"state"`
}

// Holding lists queued, running or interrupted jobs holding key, oldest first.
func (s *System) Holding(ctx context.Context, key string) ([]Held, error) {
	return db.Select[Held](ctx, s.d.R, `
		SELECT id, type, state FROM jobs WHERE resource_key = ? AND state IN ('queued', 'running', 'interrupted') ORDER BY id`, key)
}
