// Package store holds shared SQL queries, row types, and helpers used across
// multiple routing subpackages (and routing/pages).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	PruneBatch   = 5000
	StateOK      = "ok"
	StateWaiting = "waiting"
	StateFailing = "failing"

	ServiceCols  = `id, owner_id, tag, source, selector, name, description, origin, last_checked_at, last_error, failures, failing_notified, created_at`
	SharedOr     = `(owner_id = 0 OR ? IN (0, owner_id))`
	SnapshotCols = `id, service_id, status, selector, portal, kind, suffix, exact, skipped, suffix_count, exact_count, hash, added, removed, reason, lost_pct, forced_by, in_round, dismissed_at, fetched_at, accepted_at`
	listCols     = `id, owner_id, name, description, is_default, created_at`
)

var (
	ErrNotFound = db.ErrNotFound
	Unique      = db.Unique
)

type FieldErrors = db.FieldErrors

type Service struct {
	ID              int64   `db:"id"`
	OwnerID         int64   `db:"owner_id"`
	Tag             string  `db:"tag"`
	Source          string  `db:"source"`
	Selector        string  `db:"selector"`
	Name            string  `db:"name"`
	Description     string  `db:"description"`
	Origin          string  `db:"origin"`
	LastCheckedAt   db.Time `db:"last_checked_at"`
	LastError       string  `db:"last_error"`
	Failures        int     `db:"failures"`
	FailingNotified bool    `db:"failing_notified"`
	CreatedAt       db.Time `db:"created_at"`
}

type Snapshot struct {
	ID          int64                       `db:"id"`
	ServiceID   int64                       `db:"service_id"`
	Status      string                      `db:"status"`
	Selector    string                      `db:"selector"`
	Portal      string                      `db:"portal"`
	Kind        string                      `db:"kind"`
	Suffix      string                      `db:"suffix"`
	Exact       string                      `db:"exact"`
	Skipped     db.JSON[[]snapshot.Skipped] `db:"skipped"`
	SuffixCount int                         `db:"suffix_count"`
	ExactCount  int                         `db:"exact_count"`
	Hash        string                      `db:"hash"`
	Added       int                         `db:"added"`
	Removed     int                         `db:"removed"`
	Reason      string                      `db:"reason"`
	LostPct     int                         `db:"lost_pct"`
	ForcedBy    string                      `db:"forced_by"`
	InRound     bool                        `db:"in_round"`
	DismissedAt db.Time                     `db:"dismissed_at"`
	FetchedAt   db.Time                     `db:"fetched_at"`
	AcceptedAt  db.Time                     `db:"accepted_at"`
}

func (s Snapshot) Set() snapshot.Set {
	return snapshot.Set{Suffix: snapshot.Decode(s.Suffix), Exact: snapshot.Decode(s.Exact), Skipped: s.Skipped.V}
}

type List struct {
	ID          int64   `db:"id"`
	OwnerID     int64   `db:"owner_id"`
	Name        string  `db:"name"`
	Description string  `db:"description"`
	IsDefault   bool    `db:"is_default"`
	CreatedAt   db.Time `db:"created_at"`
}

func GetService(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (Service, error) {
	return db.Get[Service](ctx, q, `SELECT `+ServiceCols+` FROM routing_services WHERE id = ? AND `+SharedOr, id, scope)
}
func ServiceByTag(ctx context.Context, q sqlx.QueryerContext, tag string, scope access.Scope) (Service, error) {
	return db.Get[Service](ctx, q, `SELECT `+ServiceCols+` FROM routing_services WHERE tag = ? AND `+SharedOr, tag, scope)
}
func InsertSnapshot(ctx context.Context, x sqlx.ExtContext, s Snapshot) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO routing_snapshots (service_id, status, selector, portal, kind, suffix, exact, skipped, suffix_count, exact_count, hash, added, removed, reason, lost_pct, forced_by, in_round, dismissed_at, fetched_at, accepted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ServiceID, s.Status, s.Selector, s.Portal, s.Kind, s.Suffix, s.Exact, JSON(s.Skipped.V, "[]"), s.SuffixCount, s.ExactCount,
		s.Hash, s.Added, s.Removed, s.Reason, s.LostPct, s.ForcedBy, s.InRound, s.DismissedAt, s.FetchedAt, s.AcceptedAt)
}
func Accept(ctx context.Context, x sqlx.ExtContext, s Snapshot) (int64, error) {
	if err := db.Exec(ctx, x, `UPDATE routing_snapshots SET status = 'superseded' WHERE service_id = ? AND status = 'accepted'`, s.ServiceID); err != nil {
		return 0, err
	}
	s.Status = "accepted"
	return InsertSnapshot(ctx, x, s)
}
func AcceptedSnapshot(ctx context.Context, q sqlx.QueryerContext, serviceID int64) (Snapshot, error) {
	return db.Get[Snapshot](ctx, q, `SELECT `+SnapshotCols+` FROM routing_snapshots WHERE service_id = ? AND status = 'accepted'`, serviceID)
}
func Waiting(ctx context.Context, q sqlx.QueryerContext, serviceID int64) (Snapshot, bool, error) {
	s, ok, err := db.GetOpt[Snapshot](ctx, q, `SELECT `+SnapshotCols+` FROM routing_snapshots r
		WHERE r.service_id = ? AND r.status = 'rejected' AND r.id > coalesce((SELECT a.id FROM routing_snapshots a WHERE a.service_id = r.service_id AND a.status = 'accepted'), 0)
		ORDER BY r.id DESC LIMIT 1`, serviceID)
	return s, ok && s.DismissedAt.IsZero(), err
}
func States(ctx context.Context, q sqlx.QueryerContext) (map[int64]string, error) {
	return db.SelectMap[int64, string](ctx, q, `SELECT s.id AS k, CASE
		WHEN coalesce((SELECT r.dismissed_at IS NULL FROM routing_snapshots r WHERE r.service_id = s.id AND r.status = 'rejected'
			AND r.id > coalesce((SELECT a.id FROM routing_snapshots a WHERE a.service_id = r.service_id AND a.status = 'accepted'), 0) ORDER BY r.id DESC LIMIT 1), 0) THEN '`+StateWaiting+`'
		WHEN s.failures > 0 THEN '`+StateFailing+`' ELSE '`+StateOK+`' END AS v FROM routing_services s`)
}
func Lists(ctx context.Context, q sqlx.QueryerContext, scope access.Scope) ([]List, error) {
	return db.Select[List](ctx, q, `SELECT `+listCols+` FROM routing_lists WHERE ? IN (0, owner_id) ORDER BY is_default DESC, name`, scope)
}
func GetList(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (List, error) {
	return db.Get[List](ctx, q, `SELECT `+listCols+` FROM routing_lists WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
}
func DefaultList(ctx context.Context, q sqlx.QueryerContext) (List, error) {
	return db.Get[List](ctx, q, `SELECT `+listCols+` FROM routing_lists WHERE is_default = 1`)
}
func ServicesInList(ctx context.Context, q sqlx.QueryerContext, listID int64) (map[int64]bool, error) {
	return db.SelectMap[int64, bool](ctx, q, `SELECT service_id AS k, 1 AS v FROM routing_list_services WHERE list_id = ?`, listID)
}

func Taken(ctx context.Context, q sqlx.QueryerContext, table, col, val string, except int64) (bool, error) {
	return db.Exists(ctx, q, `SELECT count(*) FROM `+table+` WHERE `+col+` = ? AND id <> ?`, val, except)
}
func DeleteByID(ctx context.Context, x sqlx.ExtContext, table string, id int64) error {
	return db.Exec(ctx, x, `DELETE FROM `+table+` WHERE id = ?`, id)
}
func SetCol(ctx context.Context, x sqlx.ExtContext, table, col string, val any, id int64) error {
	return db.Exec(ctx, x, `UPDATE `+table+` SET `+col+` = ? WHERE id = ?`, val, id)
}
func WriteExec(ctx context.Context, d *db.DB, query string, args ...any) error {
	return d.Write(ctx, func(tx *sqlx.Tx) error { return db.Exec(ctx, tx, query, args...) })
}
func Map[A, B any](in []A, fn func(A) B) []B {
	out := make([]B, len(in))
	for i, v := range in {
		out[i] = fn(v)
	}
	return out
}
func MapErr[A, B any](in []A, fn func(A) (B, error)) ([]B, error) {
	out := make([]B, len(in))
	var err error
	for i, v := range in {
		if out[i], err = fn(v); err != nil {
			return nil, err
		}
	}
	return out, nil
}
func NotFound[T any](v T, err, target error) (T, error) {
	if errors.Is(err, ErrNotFound) {
		var zero T
		return zero, target
	}
	return v, err
}
func Record(ctx context.Context, tx *sqlx.Tx, ev *events.Catalog, now func() time.Time, typ string, sub events.Subject, actor string, payload map[string]any) error {
	_, err := ev.Record(ctx, tx, events.Event{Time: db.At(now()), Type: typ, Subject: sub, Actor: actor, Payload: payload})
	return err
}
func JSON(v any, empty string) string {
	b, err := json.Marshal(v)
	if err != nil || string(b) == "null" {
		return empty
	}
	return string(b)
}
