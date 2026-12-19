package events_test

import (
	"context"
	"errors"
	"fmt"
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
	f.must(c.Declare(
		events.Type{Name: "server.created", Module: "servers"},
		events.Type{Name: "server.activated", Module: "servers", Notify: true},
	))
	return f
}

func (f *fixture) must(err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatal(err)
	}
}
func (f *fixture) record(typ, id string) (eid int64) {
	f.t.Helper()
	f.must(f.d.Write(ctx, func(tx *sqlx.Tx) (err error) {
		eid, err = f.c.Record(ctx, tx, events.Event{Type: typ, Actor: events.ActorSystem, Subject: events.Subject{Type: "server", ID: id}})
		return err
	}))
	return eid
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
	dbtest.WaitFor(f.t, 5*time.Second, "cursors", func() bool {
		return dbtest.Count(f.t, f.d, `SELECT count(*) FROM event_cursors`) >= len(subs)
	})
}
func (f *fixture) cursor(name string) (id int64) {
	_ = f.d.R.Get(&id, `SELECT last_event_id FROM event_cursors WHERE subscriber = ?`, name)
	return id
}

func TestCatalogRecordAndList(t *testing.T) {
	f := newFixture(t)
	for _, bad := range []events.Type{{Name: "server.created", Module: "servers"}, {Name: "nodot", Module: "x"}, {Name: "a.b"}} {
		if f.c.Declare(bad) == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if types := f.c.Types(); len(types) != 2 || types[0].Name != "server.activated" || !types[0].Notify {
		t.Fatalf("Types = %+v", types)
	}

	if err := f.d.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := f.c.Record(ctx, tx, events.Event{Type: "server.creted", Actor: events.MemberActor(1)})
		return err
	}); !errors.Is(err, events.ErrUnknownType) {
		t.Fatalf("unknown type: %v", err)
	}
	if err := f.d.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := f.c.Record(ctx, tx, events.Event{Type: "server.created"})
		return err
	}); err == nil {
		t.Fatal("missing actor accepted")
	}
	boom := errors.New("boom")
	if err := f.d.Write(ctx, func(tx *sqlx.Tx) error {
		_, _ = f.c.Record(ctx, tx, events.Event{Type: "server.created", Actor: events.MemberActor(1)})
		return boom
	}); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if got, _ := events.After(ctx, f.d.R, 0, 10); len(got) != 0 {
		t.Fatalf("rolled-back event stored: %v", got)
	}

	var id int64
	f.must(f.d.Write(ctx, func(tx *sqlx.Tx) (err error) {
		id, err = f.c.Record(ctx, tx, events.Event{
			Type: "server.created", Subject: events.Subject{Type: "server", ID: "12"},
			Actor: events.JobActor(7), Payload: map[string]any{"ip": "203.0.113.7", "template_version": 3},
		})
		return err
	}))
	got, err := events.After(ctx, f.d.R, 0, 10)
	if err != nil || len(got) != 1 || got[0].ID != id || got[0].Module != "servers" || got[0].Subject.String() != "server:12" ||
		got[0].Actor != "job:7" || got[0].Payload["ip"] != "203.0.113.7" || got[0].Payload["template_version"] != float64(3) || got[0].Time.IsZero() {
		t.Fatalf("After: %+v %v", got, err)
	}
	if more, _ := events.After(ctx, f.d.R, id, 10); len(more) != 0 {
		t.Fatalf("After(last) = %v", more)
	}

	// List filters & legacy admin alias.
	f2 := newFixture(t)
	f2.record("server.created", "1")
	f2.record("server.activated", "1")
	f2.record("server.created", "2")
	last := f2.record("server.activated", "2")
	list := func(fl events.Filter) []events.Event {
		out, err := events.List(ctx, f2.d.R, fl)
		f2.must(err)
		return out
	}
	if all := list(events.Filter{}); len(all) != 4 || all[0].ID != last ||
		len(list(events.Filter{Type: "server.created"})) != 2 || len(list(events.Filter{Subject: events.Subject{Type: "server", ID: "2"}})) != 2 ||
		len(list(events.Filter{Module: "servers", Actor: "system", Limit: 3})) != 3 ||
		len(list(events.Filter{Since: time.Now().Add(time.Hour)})) != 0 {
		t.Fatal("filter mismatch")
	}
	if page := list(events.Filter{Limit: 2, Before: last}); len(page) != 2 || page[0].ID != last-1 {
		t.Fatalf("paging: %+v", page)
	}

	f3 := newFixture(t)
	for _, actor := range []string{"admin", events.MemberActor(1), events.MemberActor(2), events.ActorSystem} {
		_ = f3.d.Write(ctx, func(tx *sqlx.Tx) error {
			_, err := f3.c.Record(ctx, tx, events.Event{Type: "server.created", Actor: actor, Subject: events.Subject{Type: "server", ID: "1"}})
			return err
		})
	}
	for actor, want := range map[string]string{"member:1": "member:1 admin", "admin": "member:1 admin", "member:2": "member:2", "system": "system", "member:9": ""} {
		out, _ := events.List(ctx, f3.d.R, events.Filter{Actor: actor})
		var actors []string
		for _, e := range out {
			actors = append(actors, e.Actor)
		}
		if strings.Join(actors, " ") != want {
			t.Errorf("actor %s: %q, want %q", actor, strings.Join(actors, " "), want)
		}
	}
}

func TestDispatcherDeliveryRetryTxFilterAndHealth(t *testing.T) {
	f := newFixture(t)
	for i := 1; i <= 2; i++ {
		f.record("server.created", fmt.Sprint(i)) // history must not be replayed
	}
	var mu sync.Mutex
	var ordered, filtered, retried []string
	retryFailed, txFailed := false, false
	f.start(
		events.Subscriber{Name: "test.order", Handle: func(_ context.Context, _ *sqlx.Tx, e events.Event) error {
			mu.Lock()
			ordered = append(ordered, e.Subject.ID)
			mu.Unlock()
			return nil
		}},
		events.Subscriber{Name: "test.filter", Types: []string{"server.activated"}, Handle: func(_ context.Context, _ *sqlx.Tx, e events.Event) error {
			mu.Lock()
			filtered = append(filtered, e.Subject.ID)
			mu.Unlock()
			return nil
		}},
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
	f.record("server.created", "a")
	f.record("server.created", "b")
	last := f.record("server.created", "c")
	dbtest.WaitFor(t, 5*time.Second, "subscribers caught up", func() bool {
		return f.cursor("test.order") > last && f.cursor("test.filter") > last && f.cursor("test.retry") >= last && f.cursor("test.tx") >= last
	})
	mu.Lock()
	if !slices.Equal(retried, []string{"a", "b", "b", "c"}) || !slices.Equal(filtered, []string{"tx"}) ||
		dbtest.Count(t, f.d, `SELECT count(*) FROM events WHERE type = 'server.activated'`) != 1 || len(ordered) != 4 || ordered[0] != "a" {
		t.Fatalf("retried=%v filtered=%v ordered=%v", retried, filtered, ordered)
	}
	mu.Unlock()

	f2 := newFixture(t)
	nop := func(context.Context, *sqlx.Tx, events.Event) error { return nil }
	f2.must(f2.x.Subscribe(events.Subscriber{Name: "a.b", Handle: nop}))
	if f2.x.Subscribe(events.Subscriber{Name: "a.b", Handle: nop}) == nil || f2.x.Subscribe(events.Subscriber{Name: "a.c"}) == nil {
		t.Fatal("bad subscriber accepted")
	}
	clk := dbtest.NewClock(time.Now())
	f2.x.Now, f2.x.Poll = clk.Now, func() time.Duration { return time.Hour }
	f2.start()
	dbtest.WaitFor(t, 5*time.Second, "tick", func() bool { return f2.x.Health() == nil })
	time.Sleep(50 * time.Millisecond)
	clk.Advance(time.Minute)
	if f2.x.Health() == nil {
		t.Fatal("stalled subscriber passed health")
	}
}
