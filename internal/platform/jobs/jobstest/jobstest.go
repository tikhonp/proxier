// Package jobstest provides a jobs.System harness with a fake clock for tests.
package jobstest

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/testwait"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

type Clock = dbtest.Clock
type Harness struct {
	T        testing.TB
	DB       *db.DB
	Vault    *vault.Vault
	Events   *events.Catalog
	Settings *settings.Store
	Clock    *Clock
	Sys      *jobs.System
}

var Types = []events.Type{
	{Name: "job.failed", Module: "platform", Notify: true, Emoji: "🔴", Description: "A job failed."},
	jobs.ScheduleEnabledChanged,
}

func New(t testing.TB) *Harness {
	t.Helper()
	d, ev := dbtest.Open(t), events.NewCatalog()
	v, err := vault.New(make([]byte, vault.KeySize))
	st := settings.New(d, v, ev)
	must(t, errors.Join(err, ev.Declare(append(Types, settings.ChangedEvent)...), st.Register(settings.Section{Name: "general", Module: "platform", Fields: []settings.Field{
		{Key: "general.instance_name", Kind: settings.String, Default: "Proxier", MaxLen: 64},
		{Key: "general.time_zone", Kind: settings.String, Default: "UTC", MaxLen: 64},
		{Key: "general.language", Kind: settings.Enum, Default: "en", Options: []string{"en", "ru"}},
	}}, settings.Section{Name: "test", Module: "platform", Fields: []settings.Field{
		{Key: "test.every", Kind: settings.Duration, Default: "1h0m0s"},
	}})))
	h := &Harness{T: t, DB: d, Vault: v, Events: ev, Settings: st, Clock: dbtest.NewClock(time.Date(2026, 3, 10, 12, 0, 0, 0, time.UTC))}
	h.Sys = h.NewSystem()
	return h
}
func (h *Harness) NewSystem() *jobs.System {
	s := jobs.New(h.DB, h.Vault, h.Events, h.Settings, dbtest.Discard)
	s.Now, s.Poll, s.SchedulerPoll, s.Grace = h.Clock.Now, 5*time.Millisecond, 20*time.Millisecond, 200*time.Millisecond
	return s
}
func (h *Harness) Start(sys *jobs.System) (stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := sys.Start(ctx); err != nil {
			h.T.Errorf("jobs: Start: %v", err)
		}
	}()
	stop = sync.OnceFunc(func() { cancel(); <-done })
	h.T.Cleanup(stop)
	return stop
}
func (h *Harness) Drain() {
	h.T.Helper()
	for calm, deadline := 0, testwait.Deadline(60*time.Second); time.Now().Before(deadline); {
		if dbtest.Count(h.T, h.DB, `SELECT count(*) FROM jobs WHERE state IN ('running', 'interrupted') OR (state = 'queued' AND run_after <= ?)`, db.At(h.Clock.Now())) == 0 {
			if calm++; calm >= 3 {
				return
			}
		} else {
			calm = 0
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.T.Fatal("jobs did not become idle")
}
func (h *Harness) WaitFor(what string, cond func() bool) {
	h.T.Helper()
	dbtest.WaitFor(h.T, 30*time.Second, what, cond)
}
func (h *Harness) State(id int64) jobs.State {
	h.T.Helper()
	j, err := h.Sys.Job(context.Background(), id)
	must(h.T, err)
	return j.State
}
func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
