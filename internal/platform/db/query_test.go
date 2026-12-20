package db_test

import (
	"context"
	"errors"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

func TestQueryHelpersAndColumnTypes(t *testing.T) {
	ctx := context.Background()
	d := dbtest.OpenEmpty(t)
	dbtest.MustExec(t, d, `CREATE TABLE items (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		name TEXT NOT NULL UNIQUE,
		parent_id INTEGER,
		meta TEXT NOT NULL DEFAULT '{}',
		tags TEXT NOT NULL DEFAULT ''
	) STRICT`)

	type meta struct{ K string }
	type item struct {
		ID     int64         `db:"id"`
		Name   string        `db:"name"`
		Parent db.NullInt64  `db:"parent_id"`
		Meta   db.JSON[meta] `db:"meta"`
		Tags   db.CSV        `db:"tags"`
	}

	var id1, id2 int64
	err := d.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id1, err = db.Insert(ctx, tx, `INSERT INTO items (name, parent_id, meta, tags) VALUES (?, ?, ?, ?)`,
			"alpha", db.NullInt64(0), db.JSON[meta]{V: meta{K: "v1"}}, db.CSV{"a", "b"})
		if err != nil {
			return err
		}
		id2, err = db.Insert(ctx, tx, `INSERT INTO items (name, parent_id, meta, tags) VALUES (?, ?, ?, ?)`,
			"beta", db.NullInt64(id1), db.JSON[meta]{V: meta{K: "v2"}}, db.CSV(nil))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := d.Write(ctx, func(tx *sqlx.Tx) error {
		return db.Exec(ctx, tx, `INSERT INTO items (name) VALUES ('alpha')`)
	}); !db.Unique(err, "items.name") {
		t.Fatalf("Unique check failed: %v", err)
	}

	got, err := db.Get[item](ctx, d.R, `SELECT id, name, parent_id, meta, tags FROM items WHERE id = ?`, id1)
	if err != nil || got.Parent != 0 || got.Meta.V.K != "v1" || len(got.Tags) != 2 || got.Tags[1] != "b" {
		t.Fatalf("Get = %+v, %v", got, err)
	}
	if _, err := db.Get[item](ctx, d.R, `SELECT id, name, parent_id, meta, tags FROM items WHERE id = 999`); !errors.Is(err, db.ErrNotFound) {
		t.Fatalf("missing Get = %v", err)
	}
	if _, ok, err := db.GetOpt[item](ctx, d.R, `SELECT id, name, parent_id, meta, tags FROM items WHERE id = 999`); err != nil || ok {
		t.Fatalf("GetOpt missing = %v, %v", ok, err)
	}
	all, err := db.SelectIn[item](ctx, d.R, `SELECT id, name, parent_id, meta, tags FROM items WHERE id IN (?) ORDER BY id`, []int64{id1, id2})
	if err != nil || len(all) != 2 || all[1].Parent != db.NullInt64(id1) || len(all[1].Tags) != 0 {
		t.Fatalf("SelectIn = %+v, %v", all, err)
	}
	m, err := db.SelectMap[int64, string](ctx, d.R, `SELECT id AS k, name AS v FROM items`)
	if err != nil || m[id1] != "alpha" || m[id2] != "beta" {
		t.Fatalf("SelectMap = %v, %v", m, err)
	}
	if ok, err := db.Exists(ctx, d.R, `SELECT count(*) FROM items WHERE name = ?`, "alpha"); err != nil || !ok {
		t.Fatalf("Exists = %v, %v", ok, err)
	}
	if _, err := db.PruneBatches(ctx, d, 0, `DELETE FROM items LIMIT ?`); err == nil {
		t.Fatal("PruneBatches accepted batchSize=0")
	}
	if n, err := db.PruneBatches(ctx, d, 1, `DELETE FROM items WHERE id IN (SELECT id FROM items ORDER BY id LIMIT ?)`); err != nil || n != 2 {
		t.Fatalf("PruneBatches = %d, %v", n, err)
	}
	fe := db.FieldErrors{"b": "bad b", "a": "bad a"}
	if fe.Error() != "a: bad a; b: bad b" {
		t.Fatalf("FieldErrors = %q", fe.Error())
	}
}
