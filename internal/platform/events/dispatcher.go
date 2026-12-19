package events

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

// Subscriber reacts to committed events (ADR 0002).
type Subscriber struct {
	Name   string   // cursor key, "<module>.<what>", e.g. "platform.notifier"
	Types  []string // nil: every type
	Handle func(ctx context.Context, tx *sqlx.Tx, e Event) error
}

const (
	batchSize     = 100
	stallAfter    = 30 * time.Second
	minRetryDelay = time.Second
	maxRetryDelay = time.Minute
)

// Dispatcher delivers committed events to subscribers, one goroutine and one
// cursor each. A subscriber never skips an event: a failing handler gets the
// same event again, with backoff, and later events wait.
type Dispatcher struct {
	Poll       func() time.Duration
	Now        func() time.Time
	RetryDelay time.Duration

	d     *db.DB
	log   *slog.Logger
	mu    sync.Mutex
	subs  []Subscriber
	ticks map[string]time.Time
	begun bool
}

func NewDispatcher(d *db.DB, log *slog.Logger) *Dispatcher {
	return &Dispatcher{
		Poll: func() time.Duration { return 500 * time.Millisecond }, Now: time.Now, RetryDelay: minRetryDelay,
		d: d, log: log, ticks: map[string]time.Time{},
	}
}

func (d *Dispatcher) Subscribe(s Subscriber) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	switch {
	case d.begun:
		return errors.New("events: Subscribe after Start")
	case s.Name == "" || s.Handle == nil:
		return errors.New("events: a subscriber needs a name and a handler")
	}
	for _, o := range d.subs {
		if o.Name == s.Name {
			return fmt.Errorf("events: subscriber %q registered twice", s.Name)
		}
	}
	d.subs = append(d.subs, s)
	return nil
}

func (d *Dispatcher) Start(ctx context.Context) error {
	d.mu.Lock()
	d.begun = true
	subs := slices.Clone(d.subs)
	d.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range subs {
		if err := d.d.Write(ctx, func(tx *sqlx.Tx) error {
			return db.Exec(ctx, tx, `
				INSERT INTO event_cursors (subscriber, last_event_id, updated_at)
				VALUES (?, COALESCE((SELECT MAX(id) FROM events), 0), ?)
				ON CONFLICT (subscriber) DO NOTHING`, s.Name, db.Now())
		}); err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
		wg.Add(1)
		go func() { defer wg.Done(); d.loop(ctx, s) }()
	}
	<-ctx.Done()
	wg.Wait()
	return nil
}

func (d *Dispatcher) tick(name string) {
	d.mu.Lock()
	d.ticks[name] = d.Now()
	d.mu.Unlock()
}

func (d *Dispatcher) loop(ctx context.Context, s Subscriber) {
	var delay time.Duration
	for {
		d.tick(s.Name)
		n, err := d.step(ctx, s)
		wait := d.Poll()
		switch {
		case err != nil && ctx.Err() == nil:
			if delay == 0 {
				delay = d.RetryDelay
			} else {
				delay = min(delay*2, maxRetryDelay)
			}
			wait = delay
			d.log.Error("events: subscriber failed", "subscriber", s.Name, "error", err, "retry_in", delay)
			d.recordFailure(ctx, s, err)
		case err == nil:
			delay = 0
			if n == batchSize {
				wait = 0
			}
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		} else if ctx.Err() != nil {
			return
		}
	}
}

func (d *Dispatcher) recordFailure(ctx context.Context, s Subscriber, err error) {
	msg := err.Error()
	if len(msg) > 1000 {
		msg = msg[:1000]
	}
	_ = d.d.Write(context.WithoutCancel(ctx), func(tx *sqlx.Tx) error {
		return db.Exec(ctx, tx, `UPDATE event_cursors SET failing_since = COALESCE(failing_since, ?), last_error = ? WHERE subscriber = ?`,
			db.Now(), msg, s.Name)
	})
}

func (d *Dispatcher) step(ctx context.Context, s Subscriber) (int, error) {
	cursor, err := db.Get[int64](ctx, d.d.R, `SELECT last_event_id FROM event_cursors WHERE subscriber = ?`, s.Name)
	if err != nil {
		return 0, err
	}
	evs, err := After(ctx, d.d.R, cursor, batchSize)
	if err != nil || len(evs) == 0 {
		return 0, err
	}
	var skipped int64
	flush := func() error {
		if skipped == 0 {
			return nil
		}
		id := skipped
		skipped = 0
		return d.d.Write(ctx, func(tx *sqlx.Tx) error { return advance(ctx, tx, s.Name, id) })
	}
	for _, e := range evs {
		if s.Types != nil && !slices.Contains(s.Types, e.Type) {
			skipped = e.ID
			continue
		}
		if err := flush(); err != nil {
			return len(evs), err
		}
		err := d.d.Write(ctx, func(tx *sqlx.Tx) (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("handler panicked: %v", p)
				}
			}()
			if err := s.Handle(ctx, tx, e); err != nil {
				return err
			}
			return advance(ctx, tx, s.Name, e.ID)
		})
		if err != nil {
			return len(evs), fmt.Errorf("event %d (%s): %w", e.ID, e.Type, err)
		}
	}
	return len(evs), flush()
}

func advance(ctx context.Context, tx *sqlx.Tx, name string, id int64) error {
	return db.Exec(ctx, tx, `
		UPDATE event_cursors SET last_event_id = ?, updated_at = ?, failing_since = NULL, last_error = '' WHERE subscriber = ?`,
		id, db.Now(), name)
}

func (d *Dispatcher) Health() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.begun {
		return nil
	}
	for name, at := range d.ticks {
		if d.Now().Sub(at) > stallAfter {
			return fmt.Errorf("events: subscriber %s stalled", name)
		}
	}
	return nil
}
