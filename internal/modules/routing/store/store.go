// Package store holds shared SQL queries, row types, and helpers used across
// multiple routing subpackages (and routing/pages).
package store

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

const (
	PruneBatch                          = 5000
	StateOK, StateWaiting, StateFailing = "ok", "waiting", "failing"

	ServiceCols  = `id, owner_id, tag, source, selector, name, description, origin, last_checked_at, last_error, failures, failing_notified, created_at`
	SharedOr     = `(owner_id = 0 OR ? IN (0, owner_id))`
	SnapshotCols = `id, service_id, status, selector, portal, kind, suffix, exact, skipped, suffix_count, exact_count, hash, added, removed, reason, lost_pct, forced_by, in_round, dismissed_at, fetched_at, accepted_at`
	listCols     = `id, owner_id, name, description, is_default, created_at, (rules_token IS NOT NULL) AS has_rules_token`
)

var ErrNotFound = db.ErrNotFound

type FieldErrors = db.FieldErrors
type ErrMap struct {
	Err error
	Key string
}
type Service struct {
	ID                                       int64
	OwnerID                                  int64 `db:"owner_id"`
	Tag, Source, Selector, Name, Description string
	Origin                                   string
	LastError                                string `db:"last_error"`
	Failures                                 int
	FailingNotified                          bool    `db:"failing_notified"`
	LastCheckedAt                            db.Time `db:"last_checked_at"`
	CreatedAt                                db.Time `db:"created_at"`
}
type Snapshot struct {
	ID                                            int64
	ServiceID                                     int64 `db:"service_id"`
	Status, Selector, Portal, Kind, Suffix, Exact string
	Hash, Reason                                  string
	ForcedBy                                      string `db:"forced_by"`
	Skipped                                       db.JSON[[]snapshot.Skipped]
	SuffixCount                                   int `db:"suffix_count"`
	ExactCount                                    int `db:"exact_count"`
	Added, Removed                                int
	LostPct                                       int     `db:"lost_pct"`
	InRound                                       bool    `db:"in_round"`
	DismissedAt                                   db.Time `db:"dismissed_at"`
	FetchedAt                                     db.Time `db:"fetched_at"`
	AcceptedAt                                    db.Time `db:"accepted_at"`
}
type List struct {
	ID                int64
	OwnerID           int64 `db:"owner_id"`
	Name, Description string
	IsDefault         bool    `db:"is_default"`
	HasRulesToken     bool    `db:"has_rules_token"`
	CreatedAt         db.Time `db:"created_at"`
}

func (s Snapshot) Set() snapshot.Set {
	return snapshot.Set{Suffix: snapshot.Decode(s.Suffix), Exact: snapshot.Decode(s.Exact), Skipped: s.Skipped.V}
}

func NewSnapshot(serviceID int64, sel, portal, kind string, set snapshot.Set, old *snapshot.Set, at time.Time) Snapshot {
	now := db.At(at)
	r := Snapshot{
		ServiceID: serviceID, Status: "accepted", Selector: sel, Portal: portal, Kind: kind,
		Suffix: snapshot.Encode(set.Suffix), Exact: snapshot.Encode(set.Exact), Skipped: db.JSON[[]snapshot.Skipped]{V: set.Skipped},
		SuffixCount: len(set.Suffix), ExactCount: len(set.Exact), Hash: set.Hash(), FetchedAt: now, AcceptedAt: now,
	}
	if old != nil {
		d := snapshot.Compare(*old, set)
		r.Added, r.Removed = d.Added(), d.Removed()
	}
	return r
}

func Get[T any](ctx context.Context, q sqlx.QueryerContext, nf error, query string, args ...any) (T, error) {
	v, err := db.Get[T](ctx, q, query, args...)
	return NotFound(v, err, nf)
}
func GetService(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (Service, error) {
	return db.Get[Service](ctx, q, `SELECT `+ServiceCols+` FROM routing_services WHERE id = ? AND `+SharedOr, id, scope)
}
func ServiceByTag(ctx context.Context, q sqlx.QueryerContext, tag string, scope access.Scope) (Service, error) {
	return db.Get[Service](ctx, q, `SELECT `+ServiceCols+` FROM routing_services WHERE tag = ? AND `+SharedOr, tag, scope)
}
func InsertSnapshot(ctx context.Context, x sqlx.ExtContext, s Snapshot) error {
	_, err := db.Insert(ctx, x, `INSERT INTO routing_snapshots (service_id, status, selector, portal, kind, suffix, exact, skipped, suffix_count, exact_count, hash, added, removed, reason, lost_pct, forced_by, in_round, dismissed_at, fetched_at, accepted_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		s.ServiceID, s.Status, s.Selector, s.Portal, s.Kind, s.Suffix, s.Exact, JSON(s.Skipped.V, "[]"), s.SuffixCount, s.ExactCount,
		s.Hash, s.Added, s.Removed, s.Reason, s.LostPct, s.ForcedBy, s.InRound, s.DismissedAt, s.FetchedAt, s.AcceptedAt)
	return err
}
func Accept(ctx context.Context, x sqlx.ExtContext, s Snapshot) error {
	if err := db.Exec(ctx, x, `UPDATE routing_snapshots SET status = 'superseded' WHERE service_id = ? AND status = 'accepted'`, s.ServiceID); err != nil {
		return err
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
func WriteExec(ctx context.Context, d *db.DB, query string, args ...any) error {
	return d.Write(ctx, func(tx *sqlx.Tx) error { return db.Exec(ctx, tx, query, args...) })
}

// Tx accumulates the first error across sequential writes in one transaction.
type Tx struct {
	Ctx context.Context
	Tx  *sqlx.Tx
	Err error
}

func Write(ctx context.Context, d *db.DB, fn func(w *Tx)) error {
	return d.Write(ctx, func(tx *sqlx.Tx) error { w := Tx{Ctx: ctx, Tx: tx}; fn(&w); return w.Err })
}
func WriteOwned[T any](ctx context.Context, d *db.DB, scope access.Scope, load func(sqlx.QueryerContext) (T, int64, error), fn func(*Tx, T)) error {
	return Write(ctx, d, func(w *Tx) {
		v, owner, err := load(w.Tx)
		if err == nil {
			err = CanWrite(scope, owner)
		}
		if !w.Fail(err) {
			fn(w, v)
		}
	})
}
func Load[T any](err *error, fn func() (T, error)) (v T) {
	if *err == nil {
		v, *err = fn()
	}
	return v
}
func JobStep[P, R any](load func(context.Context, P) (R, error), notFound error, fn func(context.Context, *jobs.Run, R) error) func(context.Context, *jobs.Run) error {
	return func(ctx context.Context, r *jobs.Run) error {
		p, err := Payload[P](r)
		if err != nil {
			return err
		}
		rec, err := load(ctx, p)
		if notFound != nil && errors.Is(err, notFound) {
			return jobs.Permanent(err)
		}
		if err != nil {
			return err
		}
		return fn(ctx, r, rec)
	}
}
func ErrKey(err error, fallback string, table ...ErrMap) string {
	for _, m := range table {
		if errors.Is(err, m.Err) {
			return m.Key
		}
	}
	return fallback
}
func (w *Tx) Fail(err error) bool {
	if w.Err == nil {
		w.Err = err
	}
	return w.Err != nil
}
func (w *Tx) Do(fn func() error) {
	if w.Err == nil {
		w.Err = fn()
	}
}
func (w *Tx) Exec(query string, args ...any) {
	w.Do(func() error { return db.Exec(w.Ctx, w.Tx, query, args...) })
}
func (w *Tx) SetCol(table, col string, val any, id int64) {
	w.Exec(`UPDATE `+table+` SET `+col+` = ? WHERE id = ?`, val, id)
}
func (w *Tx) DeleteByID(table string, id int64) { w.Exec(`DELETE FROM `+table+` WHERE id = ?`, id) }
func (w *Tx) Mark(m change.Marker, c change.Change) {
	w.Do(func() error { return m.Mark(w.Ctx, w.Tx, c) })
}
func (w *Tx) Insert(query string, args ...any) (id int64) {
	w.Do(func() error { var err error; id, err = db.Insert(w.Ctx, w.Tx, query, args...); return err })
	return id
}
func (w *Tx) Enq(j *jobs.System, req jobs.Request) (e jobs.Enqueued) {
	w.Do(func() error { var err error; e, err = j.Enqueue(w.Ctx, w.Tx, req); return err })
	return e
}
func (w *Tx) Record(ev *events.Catalog, now func() time.Time, typ string, sub events.Subject, actor string, payload map[string]any) {
	w.Do(func() error { return Record(w.Ctx, w.Tx, ev, now, typ, sub, actor, payload) })
}

func InsertBatch[T any](ctx context.Context, x sqlx.ExtContext, query string, rows []T, batch int) error {
	for i := 0; i < len(rows); i += batch {
		if _, err := sqlx.NamedExecContext(ctx, x, query, rows[i:min(i+batch, len(rows))]); err != nil {
			return err
		}
	}
	return nil
}
func Payload[T any](r *jobs.Run) (p T, err error) {
	if err = r.Payload(&p); err != nil {
		return p, jobs.Permanent(err)
	}
	return p, nil
}
func CanWrite(scope access.Scope, ownerID int64) error {
	return Pick[error](scope.Writes(ownerID), nil, access.Forbidden(access.Routing))
}
func Pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func FieldErr(fe FieldErrors, err error) error {
	if err != nil {
		return err
	}
	return Pick[error](len(fe) > 0, fe, nil)
}
func Rank(cond bool) int { return Pick(cond, 0, 1) }
func CheckName(ctx context.Context, q sqlx.QueryerContext, table, col, val string, except int64, maxLen int, fe FieldErrors, field, lenErr, takenErr string) error {
	if n := utf8.RuneCountInString(val); n < 1 || n > maxLen {
		fe[field] = lenErr
		return nil
	}
	taken, err := Taken(ctx, q, table, col, val, except)
	if taken {
		fe[field] = takenErr
	}
	return err
}
func CheckList(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope, fe FieldErrors, field, errKey string) (List, error) {
	l, err := GetList(ctx, q, id, scope.Writable())
	if errors.Is(err, ErrNotFound) {
		fe[field], err = errKey, nil
	}
	return l, err
}
func IsHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}
func LineCount(s string) int {
	return strings.Count(s, "\n") + Pick(s != "" && !strings.HasSuffix(s, "\n"), 1, 0)
}
func InitDeps(now *func() time.Time, log **slog.Logger, marker *change.Marker) {
	if now != nil && *now == nil {
		*now = time.Now
	}
	if log != nil && *log == nil {
		*log = slog.Default()
	}
	if marker != nil && *marker == nil {
		*marker = change.None{}
	}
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
	return Pick(err != nil || string(b) == "null", empty, string(b))
}
