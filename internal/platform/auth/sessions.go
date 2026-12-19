package auth

import (
	"context"
	"errors"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const sessionCols = `id, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, user_agent, ended_at, COALESCE(end_reason, '') AS end_reason`

// expiry says why a session has run out, "" when it is live.
func expiry(s Session, now time.Time) string {
	switch {
	case !now.Before(s.ExpiresAt.Time):
		return "absolute"
	case !now.Before(s.LastSeenAt.Add(IdleTimeout)):
		return "idle"
	}
	return ""
}

// Authenticate finds the open session for a cookie token and refreshes its
// last-seen time (at most once a minute). ErrNoSession or *ExpiredError.
func (s *Service) Authenticate(ctx context.Context, token, ip string) (Session, error) {
	if token == "" {
		return Session{}, ErrNoSession
	}
	out, err := db.Get[Session](ctx, s.db.R, `SELECT `+sessionCols+` FROM sessions WHERE token_hash = ? AND ended_at IS NULL`, s.vault.Lookup(token))
	if errors.Is(err, db.ErrNotFound) {
		return Session{}, ErrNoSession
	}
	if err != nil {
		return Session{}, err
	}
	now := s.Now()
	if why := expiry(out, now); why != "" {
		return Session{}, &ExpiredError{Reason: why}
	}
	if now.Sub(out.LastSeenAt.Time) >= LastSeenEvery {
		// Bookkeeping only: a failure must not fail the request.
		err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
			return db.Exec(ctx, tx, `UPDATE sessions SET last_seen_at = ?, last_ip = ? WHERE id = ?`, db.At(now), ip, out.ID)
		})
		if err != nil {
			s.Log.Warn("session last seen", "error", err)
		} else {
			out.LastSeenAt, out.LastIP = db.At(now), ip
		}
	}
	out.Token, out.CSRF = token, s.CSRFToken(token)
	return out, nil
}

// Sessions lists a member's open, unexpired sessions, newest first.
func (s *Service) Sessions(ctx context.Context, memberID int64) ([]Session, error) {
	rows, err := db.Select[Session](ctx, s.db.R, `SELECT `+sessionCols+` FROM sessions WHERE member_id = ? AND ended_at IS NULL ORDER BY created_at DESC, id DESC`, memberID)
	if err != nil {
		return nil, err
	}
	now := s.Now()
	var out []Session
	for _, r := range rows {
		if expiry(r, now) == "" {
			out = append(out, r)
		}
	}
	return out, nil
}

// RecentEnded lists a member's sessions that were ended on purpose, newest
// end first.
func (s *Service) RecentEnded(ctx context.Context, memberID int64, limit int) ([]Session, error) {
	return db.Select[Session](ctx, s.db.R, `SELECT `+sessionCols+` FROM sessions WHERE member_id = ? AND ended_at IS NOT NULL ORDER BY ended_at DESC, id DESC LIMIT ?`, memberID, limit)
}

// SignOut ends one session of the member; by is "self" or "settings". Ending
// a session that is already over, or another member's, records nothing.
func (s *Service) SignOut(ctx context.Context, memberID, sessionID int64, by string) error {
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		ok, err := db.ExecChanged(ctx, tx, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ? AND member_id = ? AND ended_at IS NULL`,
			s.now(), EndSignedOut, sessionID, memberID)
		if err != nil || !ok {
			return err
		}
		return s.record(ctx, tx, "auth.signed_out", events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"session": sessionID, "by": by})
	})
}

// endLive ends every open session of the member but keep (0 keeps none) and
// returns how many.
func (s *Service) endLive(ctx context.Context, tx *sqlx.Tx, memberID int64, reason string, keep int64) (int, error) {
	now := s.Now()
	n, err := db.ExecAffected(ctx, tx, `
		UPDATE sessions SET ended_at = ?, end_reason = ?
		WHERE member_id = ? AND ended_at IS NULL AND id != ? AND expires_at > ? AND last_seen_at > ?`,
		db.At(now), reason, memberID, keep, db.At(now), db.At(now.Add(-IdleTimeout)))
	return int(n), err
}

// SignOutEverywhere ends every session of the member, this one too.
func (s *Service) SignOutEverywhere(ctx context.Context, memberID int64) (int, error) {
	var n int
	err := s.db.Write(ctx, func(tx *sqlx.Tx) (err error) {
		if n, err = s.endLive(ctx, tx, memberID, EndSignedOutEverywhere, 0); err != nil || n == 0 {
			return err
		}
		return s.record(ctx, tx, "auth.signed_out_everywhere", events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"sessions": n})
	})
	return n, err
}
