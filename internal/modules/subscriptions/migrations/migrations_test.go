package migrations_test

import (
	"context"
	"database/sql"
	"slices"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/migrations"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const (
	now        = "2026-10-07T00:00:00.000Z"
	insertLink = `INSERT INTO subs_links (subscription_id, name, token, token_lookup, state, language, created_at, deleted_at) VALUES (?, ?, ?, ?, ?, 'ru', '` + now + `', ?)`
)

func TestSubscriptionsMigrationsAndConstraints(t *testing.T) {
	ctx, src, d0 := context.Background(), dbtest.Source("subscriptions", migrations.FS), dbtest.OpenEmpty(t)
	srcs := []db.MigrationSource{dbtest.Platform, src}
	count := func() int {
		return dbtest.Count(t, d0, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'subs\_%' ESCAPE '\'`)
	}
	sitetest.Must(t, db.MigrateUp(ctx, d0, dbtest.Discard, srcs...))
	if n := count(); n != 7 {
		t.Fatalf("up: %d", n)
	}
	for range 4 {
		sitetest.Must(t, db.MigrateDown(ctx, d0, dbtest.Discard, src))
	}
	if n := count(); n != 0 {
		t.Fatalf("down: %d", n)
	}
	sitetest.Must(t, db.MigrateUp(ctx, d0, dbtest.Discard, srcs...))

	// Migration 00004: backfill default formats without clobbering custom subsets, and clean down/up round-trip.
	dbtest.DownTo(t, d0, src, 3)
	dbtest.MustExec(t, d0, `INSERT INTO subs_subscriptions (id, name, title, formats, default_format, created_at) VALUES (1, 'Default', 'Default', 'uri-plain,uri-base64', 'uri-plain', ?)`, now)
	dbtest.MustExec(t, d0, `INSERT INTO subs_subscriptions (id, name, title, formats, default_format, created_at) VALUES (2, 'DefaultB64', 'DefaultB64', 'uri-plain,uri-base64', 'uri-base64', ?)`, now)
	dbtest.MustExec(t, d0, `INSERT INTO subs_subscriptions (id, name, title, formats, default_format, created_at) VALUES (3, 'PlainOnly', 'PlainOnly', 'uri-plain', 'uri-plain', ?)`, now)
	dbtest.MustExec(t, d0, `INSERT INTO subs_subscriptions (id, name, title, formats, default_format, created_at) VALUES (4, 'B64Only', 'B64Only', 'uri-base64', 'uri-base64', ?)`, now)
	sitetest.Must(t, db.MigrateUp(ctx, d0, dbtest.Discard, src))
	type subFmt struct {
		Name, Formats, DefaultFormat string
	}
	wantFmts := func(want []subFmt) {
		t.Helper()
		got, err := db.Select[subFmt](ctx, d0.R, `SELECT name, formats, default_format AS defaultformat FROM subs_subscriptions ORDER BY id`)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("formats: got %+v (err %v), want %+v", got, err, want)
		}
	}
	wantFmts([]subFmt{
		{"Default", "uri-plain,uri-base64,mihomo", "uri-plain"},
		{"DefaultB64", "uri-plain,uri-base64,mihomo", "uri-base64"},
		{"PlainOnly", "uri-plain", "uri-plain"},
		{"B64Only", "uri-base64", "uri-base64"},
	})
	dbtest.MustExec(t, d0, `UPDATE subs_subscriptions SET default_format = 'mihomo' WHERE id = 1`)
	dbtest.MustExec(t, d0, `INSERT INTO subs_subscriptions (id, name, title, formats, default_format, created_at) VALUES (5, 'MihomoOnly', 'MihomoOnly', 'mihomo', 'mihomo', ?)`, now)
	dbtest.MustExec(t, d0, `INSERT INTO subs_subscriptions (id, name, title, formats, default_format, created_at) VALUES (6, 'PlainMihomo', 'PlainMihomo', 'uri-plain,mihomo', 'mihomo', ?)`, now)
	dbtest.MustExec(t, d0, `INSERT INTO subs_subscriptions (id, name, title, formats, default_format, created_at) VALUES (7, 'B64Mihomo', 'B64Mihomo', 'uri-base64,mihomo', 'mihomo', ?)`, now)
	dbtest.MustExec(t, d0, `INSERT INTO subs_links (subscription_id, name, token, token_lookup, state, language, format, created_at) VALUES (1, 'MihomoLink', ?, ?, 'active', 'en', 'mihomo', ?)`, []byte("m"), []byte("lm"), now)
	dbtest.MustExec(t, d0, `INSERT INTO subs_links (subscription_id, name, token, token_lookup, state, language, format, created_at) VALUES (2, 'B64Link', ?, ?, 'active', 'en', 'uri-base64', ?)`, []byte("b"), []byte("lb"), now)
	dbtest.DownTo(t, d0, src, 3)
	wantFmts([]subFmt{
		{"Default", "uri-plain,uri-base64", "uri-plain"},
		{"DefaultB64", "uri-plain,uri-base64", "uri-base64"},
		{"PlainOnly", "uri-plain", "uri-plain"},
		{"B64Only", "uri-base64", "uri-base64"},
		{"MihomoOnly", "uri-plain", "uri-plain"},
		{"PlainMihomo", "uri-plain", "uri-plain"},
		{"B64Mihomo", "uri-base64", "uri-base64"},
	})
	if mFmt, err := db.Get[sql.NullString](ctx, d0.R, `SELECT format FROM subs_links WHERE name = 'MihomoLink'`); err != nil || mFmt.Valid {
		t.Fatalf("mihomo link format after down: %+v %v", mFmt, err)
	}
	if bFmt, err := db.Get[sql.NullString](ctx, d0.R, `SELECT format FROM subs_links WHERE name = 'B64Link'`); err != nil || !bFmt.Valid || bFmt.String != "uri-base64" {
		t.Fatalf("b64 link format after down: %+v %v", bFmt, err)
	}
	sitetest.Must(t, db.MigrateUp(ctx, d0, dbtest.Discard, src))
	wantFmts([]subFmt{
		{"Default", "uri-plain,uri-base64,mihomo", "uri-plain"},
		{"DefaultB64", "uri-plain,uri-base64,mihomo", "uri-base64"},
		{"PlainOnly", "uri-plain", "uri-plain"},
		{"B64Only", "uri-base64", "uri-base64"},
		{"MihomoOnly", "uri-plain", "uri-plain"},
		{"PlainMihomo", "uri-plain", "uri-plain"},
		{"B64Mihomo", "uri-base64", "uri-base64"},
	})

	d := dbtest.Open(t, src)
	dbtest.MustExec(t, d, `INSERT INTO subs_subscriptions (id, name, title, created_at) VALUES (1, 'Family', 'Семья', ?)`, now)
	dbtest.MustExec(t, d, insertLink, 1, "Mom", []byte("a"), []byte("la"), "active", nil)
	dbtest.DownTo(t, d, src, 1)
	dbtest.MustExec(t, d, insertLink, 1, "Dad", []byte("b"), []byte("lb"), "active", nil)
	sitetest.Must(t, db.MigrateUp(ctx, d, dbtest.Discard, src))
	if owners, err := db.Select[int64](ctx, d.R, `SELECT owner_id FROM subs_subscriptions UNION ALL SELECT owner_id FROM subs_links`); err != nil || !slices.Equal(owners, []int64{1, 1, 1}) {
		t.Fatalf("owners: %v %v", owners, err)
	}
	for what, q := range map[string]string{
		"link owner 0": `UPDATE subs_links SET owner_id = 0`, "sub owner -1": `UPDATE subs_subscriptions SET owner_id = -1`,
		"auto_add without since": `UPDATE subs_subscriptions SET auto_add = 1`, "since without auto_add": `UPDATE subs_subscriptions SET auto_add_since = '` + now + `'`,
		"update_hours 0": `UPDATE subs_subscriptions SET update_hours = 0`, "grace > week": `UPDATE subs_subscriptions SET hide_grace_min = 10081`,
	} {
		dbtest.MustFail(t, d, what, q)
	}
	dbtest.MustExec(t, d, `UPDATE subs_subscriptions SET auto_add = 1, auto_add_since = ?`, now)
	dbtest.MustExec(t, d, `INSERT INTO subs_cutoffs (id, link_id, created_at, created_by) VALUES (1, 1, ?, 'admin')`, now)
	item := `INSERT INTO subs_cutoff_items (cutoff_id, position, server_id, server_name, state) VALUES (1, ?, ?, ?, ?)`
	dbtest.MustExec(t, d, item, 1, 1, "nl-1", "running")
	dbtest.MustFail(t, d, "second running item", item, 2, 2, "de-1", "running")
	dbtest.MustExec(t, d, item, 2, 2, "de-1", "waiting")
	dbtest.MustFail(t, d, "unknown item state", item, 3, 3, "x", "paused")

	dbtest.MustExec(t, d, `DELETE FROM subs_cutoffs; DELETE FROM subs_links`)
	dbtest.MustExec(t, d, insertLink, 1, "Mom", []byte("a"), []byte("la"), "active", nil)
	dbtest.MustFail(t, d, "dup live name", insertLink, 1, "Mom", []byte("b"), []byte("lb"), "disabled", nil)
	dbtest.MustExec(t, d, `UPDATE subs_links SET state = 'deleted', deleted_at = ? WHERE name = 'Mom'`, now)
	for _, args := range [][]any{{1, "Mom", []byte("b"), []byte("lb"), "active", nil}, {1, "Mom", []byte("c"), []byte("lc"), "deleted", now},
		{nil, "Old", nil, nil, "deleted", now}, {1, "Gone", nil, nil, "deleted", now}, {1, "Empty", []byte{}, []byte("le"), "active", nil},
		{1, "C", nil, nil, "deleted", now}, {1, "D", nil, nil, "deleted", now}, {1, "E", nil, nil, "deleted", now}} {
		dbtest.MustExec(t, d, insertLink, args...)
	}
	for what, args := range map[string][]any{
		"live without sub": {nil, "X", []byte("x"), []byte("lx"), "active", nil}, "deleted without deleted_at": {1, "X", []byte("x"), []byte("lx"), "deleted", nil},
		"live with deleted_at": {1, "X", []byte("x"), []byte("lx"), "active", now}, "token without lookup": {1, "X", []byte("x"), nil, "active", nil},
		"lookup without token": {1, "X", nil, []byte("lx"), "active", nil}, "repeated lookup": {1, "Dup", []byte("d"), []byte("lb"), "active", nil},
	} {
		dbtest.MustFail(t, d, what, insertLink, args...)
	}
	dbtest.MustFail(t, d, "delete sub with live link", `DELETE FROM subs_subscriptions WHERE id = 1`)
	dbtest.MustExec(t, d, `DELETE FROM subs_links WHERE state <> 'deleted'`)
	dbtest.MustExec(t, d, `DELETE FROM subs_subscriptions WHERE id = 1`)
	if sub, err := db.Get[sql.NullInt64](ctx, d.R, `SELECT subscription_id FROM subs_links WHERE name = 'Gone'`); err != nil || sub.Valid {
		t.Fatalf("deleted link sub: %v %v", sub, err)
	}
}
