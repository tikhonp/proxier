package jobs

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

// ScheduleEnabledChanged is recorded when the admin switches a schedule.
var ScheduleEnabledChanged = events.Type{
	Name: "schedule.enabled_changed", Module: "platform", Description: "A schedule was switched on or off.",
}

// Schedule runs a job on a rhythm.
type Schedule struct {
	Name    string
	Every   time.Duration
	At      string // "03:30" in display time zone
	Jitter  time.Duration
	Setting string // optional settings key overriding Every or At
	Request func(ctx context.Context) (Request, error)
}

// RegisterSchedules adds a module's schedules.
func (s *System) RegisterSchedules(module string, sch ...Schedule) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	for _, c := range sch {
		switch {
		case !strings.HasPrefix(c.Name, module+"."):
			errs = append(errs, fmt.Errorf("schedule %q must start with %q", c.Name, module+"."))
		case s.schedules[c.Name].Name != "":
			errs = append(errs, fmt.Errorf("schedule %q registered twice", c.Name))
		case (c.Every > 0) == (c.At != ""):
			errs = append(errs, fmt.Errorf("schedule %q needs exactly one of Every and At", c.Name))
		case c.At != "" && !validClock(c.At):
			errs = append(errs, fmt.Errorf("schedule %q: At %q is not HH:MM", c.Name, c.At))
		case c.Request == nil:
			errs = append(errs, fmt.Errorf("schedule %q has no Request", c.Name))
		default:
			s.schedules[c.Name] = c
			s.schedList = append(s.schedList, c.Name)
		}
	}
	return errors.Join(errs...)
}

func validClock(v string) bool {
	_, err := time.Parse("15:04", v)
	return err == nil && len(v) == 5
}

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
	var t time.Time
	if every > 0 {
		t = now.Add(every)
	} else {
		loc := s.st.Location(ctx, time.UTC)
		tt, _ := time.Parse("15:04", at)
		l := now.In(loc)
		t = time.Date(l.Year(), l.Month(), l.Day(), tt.Hour(), tt.Minute(), 0, 0, loc)
		if !t.After(now) {
			t = time.Date(l.Year(), l.Month(), l.Day()+1, tt.Hour(), tt.Minute(), 0, 0, loc)
		}
	}
	return t.Add(s.jitter(c.Jitter))
}

type scheduleRow struct {
	Name        string        `db:"name"`
	Enabled     bool          `db:"enabled"`
	NextRunAt   db.Time       `db:"next_run_at"`
	LastJobID   sql.NullInt64 `db:"last_job_id"`
	LastJobLive bool          `db:"live"`
}

// RunSchedules enqueues due schedules, skipping any whose last job is still active.
func (s *System) RunSchedules(ctx context.Context) error {
	s.mu.Lock()
	names := append([]string(nil), s.schedList...)
	s.mu.Unlock()
	var errs []error
	for _, name := range names {
		errs = append(errs, s.runSchedule(ctx, name))
	}
	return errors.Join(errs...)
}

func (s *System) markSkipped(ctx context.Context, tx *sqlx.Tx, next db.Time, name string) error {
	return db.Exec(ctx, tx, `UPDATE schedules SET skipped = skipped + 1, last_skipped_at = ?, next_run_at = ? WHERE name = ?`,
		s.now(), next, name)
}

func (s *System) runSchedule(ctx context.Context, name string) error {
	s.mu.Lock()
	c := s.schedules[name]
	s.mu.Unlock()
	now := s.Now()

	row, ok, err := db.GetOpt[scheduleRow](ctx, s.d.R, `
		SELECT name, enabled, next_run_at, last_job_id,
			EXISTS (SELECT 1 FROM jobs j WHERE j.id = schedules.last_job_id AND j.state IN ('queued', 'running', 'interrupted')) AS live
		FROM schedules WHERE name = ?`, name)
	if err != nil {
		return err
	}
	if !ok {
		next := db.At(s.next(ctx, c, now))
		return s.d.Write(ctx, func(tx *sqlx.Tx) error {
			return db.Exec(ctx, tx, `INSERT OR IGNORE INTO schedules (name, next_run_at) VALUES (?, ?)`, name, next)
		})
	}
	if !row.Enabled || row.NextRunAt.After(now) {
		return nil
	}
	next := db.At(s.next(ctx, c, now))
	if row.LastJobLive {
		s.log.Info("jobs: schedule skipped, its last job is still active", "schedule", name, "job", row.LastJobID.Int64)
		return s.d.Write(ctx, func(tx *sqlx.Tx) error { return s.markSkipped(ctx, tx, next, name) })
	}
	req, err := c.Request(ctx)
	if err != nil {
		return fmt.Errorf("schedule %s: %w", name, err)
	}
	req.CreatedBy = scheduleActor(name)
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		e, err := s.Enqueue(ctx, tx, req)
		if errors.Is(err, ErrSkipped) {
			return s.markSkipped(ctx, tx, next, name)
		}
		if err != nil {
			return err
		}
		return db.Exec(ctx, tx, `UPDATE schedules SET last_run_at = ?, last_job_id = ?, next_run_at = ? WHERE name = ?`,
			s.now(), e.ID, next, name)
	})
	if err == nil {
		s.Kick()
	}
	return err
}

// SetScheduleEnabled switches a schedule on or off without catch-up, recording
// schedule.enabled_changed only when the state changes.
func (s *System) SetScheduleEnabled(ctx context.Context, name string, enabled bool, actor string) error {
	s.mu.Lock()
	c, ok := s.schedules[name]
	s.mu.Unlock()
	if !ok {
		return fmt.Errorf("jobs: unknown schedule %q", name)
	}
	next := db.At(s.next(ctx, c, s.Now()))
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if err := db.Exec(ctx, tx, `INSERT OR IGNORE INTO schedules (name, next_run_at) VALUES (?, ?)`, name, next); err != nil {
			return err
		}
		cur, err := db.Get[bool](ctx, tx, `SELECT enabled FROM schedules WHERE name = ?`, name)
		if err != nil || cur == enabled {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE schedules SET enabled = ?, next_run_at = ? WHERE name = ?`, enabled, next, name); err != nil {
			return err
		}
		_, err = s.ev.Record(ctx, tx, events.Event{
			Type: ScheduleEnabledChanged.Name, Actor: actor, Subject: events.Subject{Type: "schedule", ID: name},
			Payload: map[string]any{"name": name, "enabled": enabled},
		})
		return err
	})
}
