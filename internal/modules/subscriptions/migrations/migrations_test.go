package migrations_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/migrations"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

const (
	now        = "2026-10-07T00:00:00.000Z"
	insertLink = `INSERT INTO subs_links (subscription_id, name, token, token_lookup, state, language, created_at, deleted_at) VALUES (?, ?, ?, ?, ?, 'ru', '` + now + `', ?)`
)

var src = dbtest.Source("subscriptions", migrations.FS)

func open(t *testing.T) *db.DB {
	t.Helper()
	d := dbtest.Open(t, src)
	dbtest.MustExec(t, d, `INSERT INTO subs_subscriptions (id, name, title, created_at) VALUES (1, 'Family', 'Семья', ?)`, now)
	return d
}

func TestSubscriptionsMigrationsAndConstraints(t *testing.T) {
	// Up -> down (all 3 versions) -> up round-trip.
	ctx, d0 := context.Background(), dbtest.OpenEmpty(t)
	srcs := []db.MigrationSource{dbtest.Platform, src}
	count := func() int {
		return dbtest.Count(t, d0, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'subs\_%' ESCAPE '\'`)
	}
	if err := db.MigrateUp(ctx, d0, dbtest.Discard, srcs...); err != nil || count() != 7 {
		t.Fatalf("up: %d %v", count(), err)
	}
	for range 3 {
		if err := db.MigrateDown(ctx, d0, dbtest.Discard, src); err != nil {
			t.Fatalf("down: %v", err)
		}
	}
	if count() != 0 {
		t.Fatalf("after down: %d tables", count())
	}
	if err := db.MigrateUp(ctx, d0, dbtest.Discard, srcs...); err != nil {
		t.Fatalf("up again: %v", err)
	}

	// Pre-member rows backfill owner_id = 1; owner_id <= 0 rejected.
	d1 := open(t)
	dbtest.MustExec(t, d1, insertLink, 1, "Mom", []byte("a"), []byte("la"), "active", nil)
	dbtest.DownTo(t, d1, src, 1)
	dbtest.MustExec(t, d1, insertLink, 1, "Dad", []byte("b"), []byte("lb"), "active", nil)
	if err := db.MigrateUp(ctx, d1, dbtest.Discard, src); err != nil {
		t.Fatal(err)
	}
	var owners []int64
	if err := d1.R.Select(&owners, `SELECT owner_id FROM subs_subscriptions UNION ALL SELECT owner_id FROM subs_links`); err != nil || !slices.Equal(owners, []int64{1, 1, 1}) {
		t.Fatalf("owners: %v %v", owners, err)
	}
	dbtest.MustFail(t, d1, "link owner 0", `UPDATE subs_links SET owner_id = 0`)
	dbtest.MustFail(t, d1, "sub owner -1", `UPDATE subs_subscriptions SET owner_id = -1`)

	// Link uniqueness, token/state/sub constraints, and subscription/cutoff checks.
	d := open(t)
	dbtest.MustExec(t, d, insertLink, 1, "Mom", []byte("a"), []byte("la"), "active", nil)
	dbtest.MustFail(t, d, "dup live name", insertLink, 1, "Mom", []byte("b"), []byte("lb"), "disabled", nil)
	dbtest.MustExec(t, d, `UPDATE subs_links SET state = 'deleted', deleted_at = ? WHERE name = 'Mom'`, now)
	dbtest.MustExec(t, d, insertLink, 1, "Mom", []byte("b"), []byte("lb"), "active", nil)
	dbtest.MustExec(t, d, insertLink, 1, "Mom", []byte("c"), []byte("lc"), "deleted", now)
	for what, args := range map[string][]any{
		"live without sub": {nil, "X", []byte("x"), []byte("lx"), "active", nil}, "deleted without deleted_at": {1, "X", []byte("x"), []byte("lx"), "deleted", nil},
		"live with deleted_at": {1, "X", []byte("x"), []byte("lx"), "active", now}, "token without lookup": {1, "X", []byte("x"), nil, "active", nil},
		"lookup without token": {1, "X", nil, []byte("lx"), "active", nil}, "repeated lookup": {1, "Dup", []byte("d"), []byte("lb"), "active", nil},
	} {
		dbtest.MustFail(t, d, what, insertLink, args...)
	}
	dbtest.MustExec(t, d, insertLink, nil, "Old", nil, nil, "deleted", now)
	dbtest.MustExec(t, d, insertLink, 1, "Gone", nil, nil, "deleted", now)
	dbtest.MustExec(t, d, insertLink, 1, "Empty", []byte{}, []byte("le"), "active", nil)
	for _, n := range []string{"C", "D", "E"} {
		dbtest.MustExec(t, d, insertLink, 1, n, nil, nil, "deleted", now)
	}
	dbtest.MustFail(t, d, "delete sub with live link", `DELETE FROM subs_subscriptions WHERE id = 1`)
	dbtest.MustExec(t, d, `DELETE FROM subs_links WHERE state <> 'deleted'`)
	dbtest.MustExec(t, d, `DELETE FROM subs_subscriptions WHERE id = 1`)
	var sub sql.NullInt64
	if err := d.R.Get(&sub, `SELECT subscription_id FROM subs_links WHERE name = 'Gone'`); err != nil || sub.Valid {
		t.Fatalf("deleted link sub: %v %v", sub, err)
	}

	d2 := open(t)
	for _, c := range []struct {
		what, q string
		args    []any
	}{
		{"auto_add without since", `UPDATE subs_subscriptions SET auto_add = 1`, nil},
		{"since without auto_add", `UPDATE subs_subscriptions SET auto_add_since = ?`, []any{now}},
		{"update_hours 0", `UPDATE subs_subscriptions SET update_hours = 0`, nil},
		{"grace > week", `UPDATE subs_subscriptions SET hide_grace_min = 10081`, nil},
	} {
		dbtest.MustFail(t, d2, c.what, c.q, c.args...)
	}
	dbtest.MustExec(t, d2, `UPDATE subs_subscriptions SET auto_add = 1, auto_add_since = ?`, now)
	dbtest.MustExec(t, d2, insertLink, 1, "Mom", []byte("a"), []byte("la"), "active", nil)
	dbtest.MustExec(t, d2, `INSERT INTO subs_cutoffs (id, link_id, created_at, created_by) VALUES (1, 1, ?, 'admin')`, now)
	item := `INSERT INTO subs_cutoff_items (cutoff_id, position, server_id, server_name, state) VALUES (1, ?, ?, ?, ?)`
	dbtest.MustExec(t, d2, item, 1, 1, "nl-1", "running")
	dbtest.MustFail(t, d2, "second running item", item, 2, 2, "de-1", "running")
	dbtest.MustExec(t, d2, item, 2, 2, "de-1", "waiting")
	dbtest.MustFail(t, d2, "unknown item state", item, 3, 3, "x", "paused")
}
