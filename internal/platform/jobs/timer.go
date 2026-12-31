package jobs

import (
	"context"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

// WithdrawTimer removes an unused fallback queued by another job. The caller
// must reserve the type and coalescing key for this timer. Only quiet timers
// without cancellation hooks qualify. A member's cancellation, a retry or a
// timer that already started keeps its history. Call the returned function,
// if any, after the transaction commits to wake watchers.
func (s *System) WithdrawTimer(ctx context.Context, tx *sqlx.Tx, typ, key string) (func(), error) {
	t, ok := s.TypeInfo(typ)
	if !ok || !t.Quiet || t.OnCancelled != nil {
		return nil, nil
	}
	id, found, err := db.GetOpt[int64](ctx, tx, `DELETE FROM jobs
		WHERE type = ? AND coalescing_key = ? AND coalescing_key != ''
		AND quiet = 1 AND state = 'queued' AND attempt = 0 AND started_at IS NULL
		AND created_by GLOB 'job:*' AND retry_of IS NULL AND log_lines = 0 AND merged = 0
		RETURNING id`, typ, key)
	if !found {
		return nil, err
	}
	return func() { s.notify(id) }, nil
}
