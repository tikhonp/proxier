package auth_test

import (
	"context"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
)

func TestOwnership(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	dbtest.MustExec(t, d, `CREATE TABLE own_things (id INTEGER PRIMARY KEY AUTOINCREMENT, owner_id INTEGER NOT NULL) STRICT`)
	dbtest.MustExec(t, d, `CREATE TABLE own_notes (id INTEGER PRIMARY KEY AUTOINCREMENT, owner_id INTEGER NOT NULL) STRICT`)
	dbtest.MustExec(t, d, `INSERT INTO own_things (owner_id) VALUES (2), (2), (0)`)
	dbtest.MustExec(t, d, `INSERT INTO own_notes (owner_id) VALUES (2)`)

	ev := events.NewCatalog()
	if err := ev.Declare(events.Type{Name: "demo.handed_over", Module: "demo"}); err != nil {
		t.Fatal(err)
	}
	own := auth.Ownership{
		DB: d, Events: ev, Now: func() time.Time { return time.Date(2026, 6, 1, 0, 0, 0, 0, time.UTC) },
		Subscriber: "demo.handover", EventType: "demo.handed_over",
		Tables: []auth.OwnedTable{
			{Table: "own_things", Kind: "things", Subject: "thing"},
			{Table: "own_notes", Kind: "notes"},
		},
	}

	subs, err := own.OwnedSubjects(ctx, 2)
	if err != nil || len(subs) != 2 || subs[0].String() != "thing:1" || subs[1].String() != "thing:2" {
		t.Fatalf("OwnedSubjects = %v, %v", subs, err)
	}
	if owner, ok, err := own.Owner(ctx, events.IntSubject("thing", 1)); err != nil || !ok || owner != 2 {
		t.Fatalf("Owner(1) = %d, %v, %v", owner, ok, err)
	}
	if _, ok, err := own.Owner(ctx, events.IntSubject("thing", 3)); err != nil || ok {
		t.Fatalf("shared Owner(3) = %v, %v", ok, err)
	}

	sub := own.HandOverSubscriber()
	removed := events.Event{
		Type: "member.removed", Subject: events.IntSubject("member", 2), Actor: "member:1",
		Payload: map[string]any{"username": "anna", "heir": float64(1), "heir_username": "admin"},
	}
	if err := d.Write(ctx, func(tx *sqlx.Tx) error { return sub.Handle(ctx, tx, removed) }); err != nil {
		t.Fatal(err)
	}
	// Second delivery finds nothing to move and records no duplicate event.
	if err := d.Write(ctx, func(tx *sqlx.Tx) error { return sub.Handle(ctx, tx, removed) }); err != nil {
		t.Fatal(err)
	}
	got, err := events.List(ctx, d.R, events.Filter{Type: "demo.handed_over", Limit: 10})
	if err != nil || len(got) != 1 || events.Int(got[0].Payload, "things") != 2 || events.Int(got[0].Payload, "notes") != 1 {
		t.Fatalf("handed_over = %+v, %v", got, err)
	}
}
