package events_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
)

var ctx = context.Background()

func must1[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

type fixture struct {
	t *testing.T
	d *db.DB
	c *events.Catalog
	x *events.Dispatcher
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	d, c := dbtest.Open(t), events.NewCatalog()
	x := events.NewDispatcher(d, dbtest.Discard)
	x.Poll, x.RetryDelay = func() time.Duration { return 5 * time.Millisecond }, 5*time.Millisecond
	f := &fixture{t, d, c, x}
	f.must(c.Declare(events.Type{Name: "server.created", Module: "servers"}, events.Type{Name: "server.activated", Module: "servers", Notify: true}))
	return f
}
func (f *fixture) must(err error) { f.t.Helper(); f.check(err == nil, "%v", err) }
func (f *fixture) check(ok bool, msg string, args ...any) {
	f.t.Helper()
	if !ok {
		f.t.Fatalf(msg, args...)
	}
}
func (f *fixture) rec(e events.Event) (eid int64) {
	f.t.Helper()
	f.must(f.d.Write(ctx, func(tx *sqlx.Tx) (err error) { eid, err = f.c.Record(ctx, tx, e); return err }))
	return eid
}
func (f *fixture) record(typ, id string) int64 {
	return f.rec(events.Event{Type: typ, Actor: events.ActorSystem, Subject: events.Subject{Type: "server", ID: id}})
}
func (f *fixture) list(fl events.Filter) []events.Event {
	f.t.Helper()
	return must1(events.List(ctx, f.d.R, fl))(f.t)
}
func (f *fixture) start(subs ...events.Subscriber) {
	f.t.Helper()
	for _, s := range subs {
		f.must(f.x.Subscribe(s))
	}
	c, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := f.x.Start(c); err != nil {
			f.t.Errorf("Start: %v", err)
		}
	}()
	f.t.Cleanup(func() { cancel(); <-done })
	dbtest.WaitFor(f.t, 5*time.Second, "cursors", func() bool { return dbtest.Count(f.t, f.d, `SELECT count(*) FROM event_cursors`) >= len(subs) })
}
func (f *fixture) cursor(name string) (id int64) {
	_ = f.d.R.Get(&id, `SELECT last_event_id FROM event_cursors WHERE subscriber = ?`, name)
	return id
}

func TestCatalogRecordAndList(t *testing.T) {
	f := newFixture(t)
	for _, bad := range []events.Type{{Name: "server.created", Module: "servers"}, {Name: "nodot", Module: "x"}, {Name: "a.b"}} {
		f.check(f.c.Declare(bad) != nil, "accepted %+v", bad)
	}
	types := f.c.Types()
	f.check(len(types) == 2 && types[0].Name == "server.activated" && types[0].Notify, "Types = %+v", types)

	recErr := func(ev events.Event, extra error) error {
		return f.d.Write(ctx, func(tx *sqlx.Tx) error { _, err := f.c.Record(ctx, tx, ev); return errors.Join(err, extra) })
	}
	boom := errors.New("boom")
	f.check(errors.Is(recErr(events.Event{Type: "server.creted", Actor: events.MemberActor(1)}, nil), events.ErrUnknownType) &&
		recErr(events.Event{Type: "server.created"}, nil) != nil &&
		errors.Is(recErr(events.Event{Type: "server.created", Actor: events.MemberActor(1)}, boom), boom) &&
		len(must1(events.After(ctx, f.d.R, 0, 10))(t)) == 0, "record errors/rollback")

	id := f.rec(events.Event{Type: "server.created", Subject: events.Subject{Type: "server", ID: "12"}, Actor: events.JobActor(7), Payload: map[string]any{"ip": "203.0.113.7", "template_version": 3}})
	got := must1(events.After(ctx, f.d.R, 0, 10))(t)
	f.check(len(got) == 1 && got[0].ID == id && got[0].Module == "servers" && got[0].Subject.String() == "server:12" &&
		got[0].Actor == "job:7" && got[0].Payload["ip"] == "203.0.113.7" && got[0].Payload["template_version"] == float64(3) &&
		!got[0].Time.IsZero() && len(must1(events.After(ctx, f.d.R, id, 10))(t)) == 0, "After")

	f2 := newFixture(t)
	f2.record("server.created", "1")
	f2.record("server.activated", "1")
	f2.record("server.created", "2")
	last := f2.record("server.activated", "2")
	all, page := f2.list(events.Filter{}), f2.list(events.Filter{Limit: 2, Before: last})
	f2.check(len(all) == 4 && all[0].ID == last && len(f2.list(events.Filter{Type: "server.created"})) == 2 &&
		len(f2.list(events.Filter{Subject: events.Subject{Type: "server", ID: "2"}})) == 2 &&
		len(f2.list(events.Filter{Module: "servers", Actor: "system", Limit: 3})) == 3 &&
		len(f2.list(events.Filter{Since: time.Now().Add(time.Hour)})) == 0 && len(page) == 2 && page[0].ID == last-1, "filters/paging")

	f3 := newFixture(t)
	for _, actor := range []string{"admin", events.MemberActor(1), events.MemberActor(2), events.ActorSystem} {
		f3.rec(events.Event{Type: "server.created", Actor: actor, Subject: events.Subject{Type: "server", ID: "1"}})
	}
	for actor, want := range map[string]string{"member:1": "member:1 admin", "admin": "member:1 admin", "member:2": "member:2", "system": "system", "member:9": ""} {
		var actors []string
		for _, e := range f3.list(events.Filter{Actor: actor}) {
			actors = append(actors, e.Actor)
		}
		f3.check(strings.Join(actors, " ") == want, "actor %s: %q want %q", actor, strings.Join(actors, " "), want)
	}
}

func TestDispatcherDeliveryRetryTxFilterAndHealth(t *testing.T) {
	f := newFixture(t)
	f.record("server.created", "1")
	f.record("server.created", "2")
	var mu sync.Mutex
	var ordered, filtered, retried []string
	var retryFailed, txFailed bool
	push := func(dst *[]string) func(context.Context, *sqlx.Tx, events.Event) error {
		return func(_ context.Context, _ *sqlx.Tx, e events.Event) error {
			mu.Lock()
			*dst = append(*dst, e.Subject.ID)
			mu.Unlock()
			return nil
		}
	}
	f.start(
		events.Subscriber{Name: "test.order", Handle: push(&ordered)},
		events.Subscriber{Name: "test.filter", Types: []string{"server.activated"}, Handle: push(&filtered)},
		events.Subscriber{Name: "test.retry", Types: []string{"server.created"}, Handle: func(_ context.Context, _ *sqlx.Tx, e events.Event) error {
			mu.Lock()
			defer mu.Unlock()
			retried = append(retried, e.Subject.ID)
			if e.Subject.ID == "b" && !retryFailed {
				retryFailed = true
				return errors.New("not yet")
			}
			return nil
		}},
		events.Subscriber{Name: "test.tx", Types: []string{"server.created"}, Handle: func(ctx context.Context, tx *sqlx.Tx, e events.Event) error {
			if e.Subject.ID != "a" {
				return nil
			}
			if _, err := f.c.Record(ctx, tx, events.Event{Type: "server.activated", Actor: events.ActorSystem, Subject: events.Subject{Type: "server", ID: "tx"}}); err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			if !txFailed {
				txFailed = true
				return errors.New("crash before commit")
			}
			return nil
		}},
	)
	var last int64
	f.must(f.d.Write(ctx, func(tx *sqlx.Tx) (err error) {
		for _, id := range []string{"a", "b", "c"} {
			if last, err = f.c.Record(ctx, tx, events.Event{Type: "server.created", Actor: events.ActorSystem, Subject: events.Subject{Type: "server", ID: id}}); err != nil {
				return err
			}
		}
		return nil
	}))
	dbtest.WaitFor(t, 5*time.Second, "subscribers caught up", func() bool {
		return f.cursor("test.order") > last && f.cursor("test.filter") > last && f.cursor("test.retry") >= last && f.cursor("test.tx") >= last
	})
	mu.Lock()
	f.check(slices.Equal(retried, []string{"a", "b", "b", "c"}) && slices.Equal(filtered, []string{"tx"}) &&
		slices.Equal(ordered, []string{"a", "b", "c", "tx"}) &&
		dbtest.Count(t, f.d, `SELECT count(*) FROM events WHERE type = 'server.activated'`) == 1,
		"retried=%v filtered=%v ordered=%v", retried, filtered, ordered)
	mu.Unlock()

	f2 := newFixture(t)
	nop := func(context.Context, *sqlx.Tx, events.Event) error { return nil }
	f2.must(f2.x.Subscribe(events.Subscriber{Name: "a.b", Handle: nop}))
	f2.check(f2.x.Subscribe(events.Subscriber{Name: "a.b", Handle: nop}) != nil && f2.x.Subscribe(events.Subscriber{Name: "a.c"}) != nil, "bad sub accepted")
	clk := dbtest.NewClock(time.Now())
	f2.x.Now, f2.x.Poll = clk.Now, func() time.Duration { return time.Hour }
	f2.start()
	dbtest.WaitFor(t, 5*time.Second, "tick", func() bool { return f2.x.Health() == nil })
	time.Sleep(50 * time.Millisecond)
	clk.Advance(time.Minute)
	f2.check(f2.x.Health() != nil, "stalled subscriber passed health")
}
