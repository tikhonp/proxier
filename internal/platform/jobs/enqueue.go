package jobs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

type jobSpec struct {
	queue         Queue
	typ           string
	resourceKey   string
	coalescingKey string
	subject       events.Subject
	payload       json.RawMessage
	quiet         bool
	maxAttempts   int
	runAfter      db.Time
	createdBy     string
	retryOf       int64
}

func (s *System) insertJob(ctx context.Context, tx *sqlx.Tx, sp jobSpec, secrets map[string]string, steps []Step, carried map[string]bool) (int64, error) {
	id, err := db.Insert(ctx, tx, `
		INSERT INTO jobs (queue, type, resource_key, coalescing_key, subject_type, subject_id, state, payload,
			quiet, max_attempts, run_after, created_by, retry_of, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'queued', ?, ?, ?, ?, ?, ?, ?)`,
		sp.queue, sp.typ, sp.resourceKey, sp.coalescingKey, sp.subject.Type, sp.subject.ID, string(sp.payload),
		sp.quiet, sp.maxAttempts, sp.runAfter, sp.createdBy, db.Nullable(sp.retryOf), s.now())
	if err != nil {
		return 0, err
	}
	if blob, err := s.sealSecrets(id, secrets); err != nil {
		return 0, err
	} else if blob != nil {
		if err := db.Exec(ctx, tx, `UPDATE jobs SET secrets = ? WHERE id = ?`, blob, id); err != nil {
			return 0, err
		}
	}
	for i, st := range steps {
		state, from := "pending", any(nil)
		if carried[st.Name] {
			state, from = "succeeded", sp.retryOf
		}
		if err := db.Exec(ctx, tx, `INSERT INTO job_steps (job_id, idx, name, state, carried_from) VALUES (?, ?, ?, ?, ?)`,
			id, i, st.Name, state, from); err != nil {
			return 0, err
		}
	}
	return id, nil
}

// Enqueue inserts a job inside tx, merging into an unstarted queued job with the same CoalescingKey.
func (s *System) Enqueue(ctx context.Context, tx *sqlx.Tx, r Request) (Enqueued, error) {
	t, ok := s.typeOf(r.Type)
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
	if len(payload) > MaxPayload {
		return Enqueued{}, ErrPayloadTooLarge
	}
	if r.SkipIfBusy && r.ResourceKey != "" {
		if busy, err := db.Exists(ctx, tx, `SELECT count(*) FROM jobs WHERE resource_key = ? AND state IN ('running', 'queued', 'interrupted')`, r.ResourceKey); err != nil {
			return Enqueued{}, err
		} else if busy {
			return Enqueued{}, ErrSkipped
		}
	}
	runAfter := db.At(s.Now().Add(r.Delay))
	if r.CoalescingKey != "" {
		q, found, err := db.GetOpt[struct {
			ID       int64   `db:"id"`
			Payload  string  `db:"payload"`
			Secrets  []byte  `db:"secrets"`
			RunAfter db.Time `db:"run_after"`
		}](ctx, tx, `SELECT id, payload, secrets, run_after FROM jobs WHERE type = ? AND coalescing_key = ? AND state = 'queued' AND attempt = 0`, r.Type, r.CoalescingKey)
		if err != nil {
			return Enqueued{}, err
		}
		if found {
			return s.merge(ctx, tx, t, r, payload, runAfter, q.ID, q.Payload, q.Secrets, q.RunAfter)
		}
	}
	subject := r.Subject
	if subject.Type == "" {
		subject = parseResourceKey(r.ResourceKey)
	}
	id, err := s.insertJob(ctx, tx, jobSpec{
		queue: t.Queue, typ: t.Name, resourceKey: r.ResourceKey, coalescingKey: r.CoalescingKey,
		subject: subject, payload: payload, quiet: t.Quiet, maxAttempts: t.MaxAttempts, runAfter: runAfter, createdBy: r.CreatedBy,
	}, r.Secrets, t.Steps, nil)
	if err != nil {
		return Enqueued{}, fmt.Errorf("jobs: enqueue %s: %w", r.Type, err)
	}
	return Enqueued{ID: id}, nil
}

func (s *System) merge(ctx context.Context, tx *sqlx.Tx, t Type, r Request, incoming json.RawMessage,
	runAfter db.Time, id int64, queued string, secrets []byte, queuedRunAfter db.Time) (Enqueued, error) {
	mergeFn := t.Merge
	if mergeFn == nil {
		mergeFn = mergeObjects
	}
	merged, err := mergeFn(json.RawMessage(queued), incoming)
	if err != nil {
		return Enqueued{}, fmt.Errorf("jobs: merge into job %d: %w", id, err)
	}
	if len(merged) > MaxPayload {
		return Enqueued{}, ErrPayloadTooLarge
	}
	if queuedRunAfter.After(runAfter.Time) {
		runAfter = queuedRunAfter
	}
	blob := secrets
	if len(r.Secrets) > 0 {
		cur, err := s.openSecrets(id, secrets)
		if err != nil {
			return Enqueued{}, err
		}
		maps.Copy(cur, r.Secrets)
		if blob, err = s.sealSecrets(id, cur); err != nil {
			return Enqueued{}, err
		}
	}
	return Enqueued{ID: id, Merged: true}, db.Exec(ctx, tx, `UPDATE jobs SET payload = ?, secrets = ?, run_after = ?, merged = merged + 1 WHERE id = ?`,
		string(merged), blob, runAfter, id)
}

// EnqueueNow enqueues in its own transaction and kicks the pools.
func (s *System) EnqueueNow(ctx context.Context, r Request) (e Enqueued, err error) {
	if err = s.d.Write(ctx, func(tx *sqlx.Tx) error { e, err = s.Enqueue(ctx, tx, r); return err }); err == nil {
		s.Kick()
	}
	return e, err
}

func marshalObject(v any) (json.RawMessage, error) {
	if v == nil {
		return json.RawMessage("{}"), nil
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("jobs: payload: %w", err)
	}
	if b = bytes.TrimSpace(b); len(b) == 0 || b[0] != '{' {
		if string(b) == "null" {
			return json.RawMessage("{}"), nil
		}
		return nil, errors.New("jobs: payload must be a JSON object")
	}
	return b, nil
}

func mergeObjects(a, b json.RawMessage) (json.RawMessage, error) {
	var ma, mb map[string]json.RawMessage
	if err := json.Unmarshal(a, &ma); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, &mb); err != nil {
		return nil, err
	}
	if ma == nil {
		ma = map[string]json.RawMessage{}
	}
	maps.Copy(ma, mb)
	return json.Marshal(ma)
}

// RunNow moves a queued job's run_after to now.
func (s *System) RunNow(ctx context.Context, id int64) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		ok, err := db.ExecChanged(ctx, tx, `UPDATE jobs SET run_after = ? WHERE id = ? AND state = 'queued'`, s.now(), id)
		if err == nil && !ok {
			return ErrNotActive
		}
		return err
	})
}
