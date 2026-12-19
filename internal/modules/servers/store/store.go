// Package store holds SQL statements for the servers module.
package store

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

var ErrNotFound = db.ErrNotFound

type FieldErrors = db.FieldErrors

type Store struct {
	DB     *db.DB
	Events *events.Catalog
}

func New(d *db.DB, ev *events.Catalog) *Store { return &Store{DB: d, Events: ev} }

func mustTime(s string) time.Time {
	t, err := time.Parse(db.TimeLayout, s)
	if err != nil {
		panic(err)
	}
	return t
}

func MetaGet(ctx context.Context, q sqlx.QueryerContext, key string) (string, bool, error) {
	return db.GetOpt[string](ctx, q, `SELECT value FROM servers_meta WHERE key = ?`, key)
}
func MetaSet(ctx context.Context, tx sqlx.ExtContext, key, value string) error {
	return db.Exec(ctx, tx, `INSERT INTO servers_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, key, value)
}
