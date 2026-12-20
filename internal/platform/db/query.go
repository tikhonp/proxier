package db

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/jmoiron/sqlx"
)

// ErrNotFound is returned when a query finds no matching row.
var ErrNotFound = errors.New("not found")

// NotFound maps sql.ErrNoRows to ErrNotFound.
func NotFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// Unique reports whether err is a SQLite UNIQUE violation mentioning col
// (or any UNIQUE violation when col is empty).
func Unique(err error, col string) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "UNIQUE constraint failed") && (col == "" || strings.Contains(s, col))
}

// FieldErrors maps form or field names to validation errors (message keys or
// translated messages).
type FieldErrors map[string]string

func (fe FieldErrors) Error() string {
	keys := slices.Sorted(maps.Keys(fe))
	parts := make([]string, len(keys))
	for i, k := range keys {
		parts[i] = k + ": " + fe[k]
	}
	return strings.Join(parts, "; ")
}

// Nullable returns nil when v is its zero value, otherwise v.
func Nullable[T comparable](v T) any {
	var zero T
	if v == zero {
		return nil
	}
	return v
}

// NullInt64 stores 0 as SQL NULL and scans SQL NULL as 0.
type NullInt64 int64

func (n NullInt64) Value() (driver.Value, error) {
	if n == 0 {
		return nil, nil
	}
	return int64(n), nil
}

func (n *NullInt64) Scan(src any) error {
	if src == nil {
		*n = 0
		return nil
	}
	var v sql.NullInt64
	if err := v.Scan(src); err != nil {
		return err
	}
	*n = NullInt64(v.Int64)
	return nil
}

// JSON stores a Go value as a JSON text column.
type JSON[T any] struct{ V T }

func (j JSON[T]) Value() (driver.Value, error) {
	b, err := json.Marshal(j.V)
	if err != nil {
		return nil, err
	}
	return string(b), nil
}

func (j *JSON[T]) Scan(src any) error {
	var zero T
	j.V = zero
	switch v := src.(type) {
	case nil:
		return nil
	case string:
		if v == "" {
			return nil
		}
		return json.Unmarshal([]byte(v), &j.V)
	case []byte:
		if len(v) == 0 {
			return nil
		}
		return json.Unmarshal(v, &j.V)
	default:
		return fmt.Errorf("db.JSON: cannot scan %T", src)
	}
}

// CSV stores a string slice as a comma-joined text column.
type CSV []string

func (c CSV) Value() (driver.Value, error) { return strings.Join(c, ","), nil }

func (c *CSV) Scan(src any) error {
	*c = nil
	var s string
	switch v := src.(type) {
	case nil:
		return nil
	case string:
		s = v
	case []byte:
		s = string(v)
	default:
		return fmt.Errorf("db.CSV: cannot scan %T", src)
	}
	if s == "" {
		return nil
	}
	*c = strings.Split(s, ",")
	return nil
}

// Get reads one row, mapping sql.ErrNoRows to ErrNotFound.
func Get[T any](ctx context.Context, q sqlx.QueryerContext, query string, args ...any) (T, error) {
	var out T
	err := sqlx.GetContext(ctx, q, &out, query, args...)
	return out, NotFound(err)
}

// GetOpt reads one row, returning ok=false when no row matches.
func GetOpt[T any](ctx context.Context, q sqlx.QueryerContext, query string, args ...any) (T, bool, error) {
	var out T
	err := sqlx.GetContext(ctx, q, &out, query, args...)
	if errors.Is(err, sql.ErrNoRows) {
		return out, false, nil
	}
	return out, err == nil, err
}

// Select reads all matching rows.
func Select[T any](ctx context.Context, q sqlx.QueryerContext, query string, args ...any) ([]T, error) {
	var out []T
	err := sqlx.SelectContext(ctx, q, &out, query, args...)
	return out, err
}

// SelectIn expands IN (?) clauses with sqlx.In and reads all matching rows.
func SelectIn[T any](ctx context.Context, q sqlx.QueryerContext, query string, args ...any) ([]T, error) {
	bound, bargs, err := sqlx.In(query, args...)
	if err != nil {
		return nil, err
	}
	return Select[T](ctx, q, sqlx.Rebind(sqlx.QUESTION, bound), bargs...)
}

type kvRow[K comparable, V any] struct {
	K K `db:"k"`
	V V `db:"v"`
}

// SelectMap reads rows with columns aliased as k and v into a map.
func SelectMap[K comparable, V any](ctx context.Context, q sqlx.QueryerContext, query string, args ...any) (map[K]V, error) {
	rows, err := Select[kvRow[K, V]](ctx, q, query, args...)
	if err != nil {
		return nil, err
	}
	out := make(map[K]V, len(rows))
	for _, r := range rows {
		out[r.K] = r.V
	}
	return out, nil
}

// Count runs a single-int query (such as SELECT count(*)).
func Count(ctx context.Context, q sqlx.QueryerContext, query string, args ...any) (int, error) {
	var n int
	err := sqlx.GetContext(ctx, q, &n, query, args...)
	return n, err
}

// Exists reports whether a single-int count query returns more than zero.
func Exists(ctx context.Context, q sqlx.QueryerContext, query string, args ...any) (bool, error) {
	n, err := Count(ctx, q, query, args...)
	return n > 0, err
}

// Exec runs a write statement ignoring the result counts.
func Exec(ctx context.Context, x sqlx.ExtContext, query string, args ...any) error {
	_, err := x.ExecContext(ctx, query, args...)
	return err
}

// ExecIn expands IN (?) clauses with sqlx.In and runs a write statement.
func ExecIn(ctx context.Context, x sqlx.ExtContext, query string, args ...any) error {
	bound, bargs, err := sqlx.In(query, args...)
	if err != nil {
		return err
	}
	return Exec(ctx, x, sqlx.Rebind(sqlx.QUESTION, bound), bargs...)
}

// Insert runs an INSERT statement and returns LastInsertId.
func Insert(ctx context.Context, x sqlx.ExtContext, query string, args ...any) (int64, error) {
	res, err := x.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// ExecAffected runs a write statement and returns RowsAffected.
func ExecAffected(ctx context.Context, x sqlx.ExtContext, query string, args ...any) (int64, error) {
	res, err := x.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// ExecChanged runs a write statement and reports whether any row was affected.
func ExecChanged(ctx context.Context, x sqlx.ExtContext, query string, args ...any) (bool, error) {
	n, err := ExecAffected(ctx, x, query, args...)
	return n > 0, err
}

// PruneBatches repeats a batched DELETE in separate write transactions until
// fewer than batchSize rows are removed. The query must bind batchSize as its
// last argument (e.g. LIMIT ?).
func PruneBatches(ctx context.Context, d *DB, batchSize int, query string, args ...any) (int64, error) {
	if batchSize <= 0 {
		return 0, fmt.Errorf("db: invalid batch size %d", batchSize)
	}
	allArgs := append(slices.Clone(args), batchSize)
	var total int64
	for {
		var n int64
		err := d.Write(ctx, func(tx *sqlx.Tx) error {
			var err error
			n, err = ExecAffected(ctx, tx, query, allArgs...)
			return err
		})
		if err != nil {
			return total, err
		}
		total += n
		if n == 0 || n < int64(batchSize) {
			return total, nil
		}
	}
}
