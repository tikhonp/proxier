package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

// Method is how a session signed in.
type Method string

const (
	MethodPassword     Method = "password"
	MethodPasswordCode Method = "password+code"
	MethodPasskey      Method = "passkey"

	PendingTTL   = 5 * time.Minute
	MaxCodeTries = 5
	maxPending   = 64
)

// SignInResult is a new session or a pending second-factor token.
type SignInResult struct {
	Session Session
	NewIP   bool
	Pending string
}

type pendingSignIn struct {
	member int64
	ip     string
	tries  int
}

type lockoutRules struct {
	failures         int
	window, duration time.Duration
}

func (s *Service) rules(ctx context.Context) (lockoutRules, error) {
	n, err := s.settings.GetInt(ctx, "security.lockout_failures")
	if err != nil {
		return lockoutRules{}, err
	}
	w, err := s.settings.GetDuration(ctx, "security.lockout_window")
	if err != nil {
		return lockoutRules{}, err
	}
	d, err := s.settings.GetDuration(ctx, "security.lockout_duration")
	return lockoutRules{int(n), w, d}, err
}

func (r lockoutRules) lockedUntil(ctx context.Context, q sqlx.QueryerContext, ip string, now time.Time) (time.Time, error) {
	times, err := db.Select[db.Time](ctx, q, `
		SELECT time FROM sign_in_attempts
		WHERE ip = ? AND success = 0
		  AND time > COALESCE((SELECT MAX(time) FROM sign_in_attempts WHERE ip = ? AND success = 1), '')
		ORDER BY time DESC LIMIT ?`, ip, ip, r.failures)
	if err != nil {
		return time.Time{}, fmt.Errorf("auth: lockout: %w", err)
	}
	if len(times) < r.failures || times[0].Time.Sub(times[len(times)-1].Time) > r.window {
		return time.Time{}, nil
	}
	if until := times[0].Time.Add(r.duration); until.After(now) {
		return until, nil
	}
	return time.Time{}, nil
}

// SignIn verifies credentials and lockout, returning a session or Pending for TOTP.
func (s *Service) SignIn(ctx context.Context, username, password, ip, userAgent string) (SignInResult, error) {
	start := s.Now()
	rules, err := s.gate(ctx, ip, start)
	if err != nil {
		return SignInResult{}, err
	}
	cred, known, err := db.GetOpt[struct {
		ID   int64  `db:"id"`
		Hash string `db:"password_hash"`
	}](ctx, s.db.R, `SELECT id, password_hash FROM members WHERE username = ? AND removed_at IS NULL AND password_hash IS NOT NULL`, username)
	if err != nil {
		return SignInResult{}, err
	}
	phc := cred.Hash
	if !known {
		if phc, err = s.dummyHash(ctx); err != nil {
			return SignInResult{}, err
		}
	}
	ok, err := s.verify(ctx, phc, password)
	if err != nil {
		return SignInResult{}, err
	}
	if !ok || !known {
		if len(username) > 64 {
			username = username[:64]
		}
		if err := s.fail(ctx, rules, start, ip, cred.ID, map[string]any{"username_tried": username}); err != nil {
			return SignInResult{}, err
		}
		return SignInResult{}, ErrWrongCredentials
	}
	if on, err := s.TOTPEnabled(ctx, cred.ID); err != nil {
		return SignInResult{}, err
	} else if on {
		return SignInResult{Pending: s.pending.put(s.Now(), pendingSignIn{member: cred.ID, ip: ip})}, nil
	}
	var res SignInResult
	err = s.db.Write(ctx, func(tx *sqlx.Tx) error {
		res, err = s.createSessionTx(ctx, tx, cred.ID, ip, userAgent, MethodPassword)
		return err
	})
	return res, err
}

// SignInCode finishes a pending TOTP sign-in.
func (s *Service) SignInCode(ctx context.Context, pending, code, ip, userAgent string) (SignInResult, error) {
	start := s.Now()
	rules, err := s.gate(ctx, ip, start)
	if err != nil {
		return SignInResult{}, err
	}
	p, expires, ok := s.pending.take(pending, start)
	if !ok || p.ip != ip {
		return SignInResult{}, ErrSignInExpired
	}
	var res SignInResult
	err = s.db.Write(ctx, func(tx *sqlx.Tx) error {
		secret, last, on, err := s.totpSecret(ctx, tx, p.member)
		if err != nil {
			return err
		}
		if !on {
			return ErrSignInExpired
		}
		step, ok := matchTOTP(secret, code, start, last)
		if !ok {
			return ErrWrongCode
		}
		if err := db.Exec(ctx, tx, `UPDATE totp SET last_step = ? WHERE member_id = ?`, step, p.member); err != nil {
			return err
		}
		res, err = s.createSessionTx(ctx, tx, p.member, ip, userAgent, MethodPasswordCode)
		return err
	})
	if !errors.Is(err, ErrWrongCode) {
		return res, err
	}
	if p.tries+1 < MaxCodeTries {
		s.pending.putAt(pending, pendingSignIn{member: p.member, ip: ip, tries: p.tries + 1}, expires, start)
	}
	if err := s.fail(ctx, rules, start, ip, p.member, map[string]any{"stage": "code"}); err != nil {
		return SignInResult{}, err
	}
	return SignInResult{}, ErrWrongCode
}

func (s *Service) fail(ctx context.Context, rules lockoutRules, start time.Time, ip string, member int64, payload map[string]any) error {
	payload["ip"] = ip
	if err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		now := s.now()
		if err := db.Exec(ctx, tx, `INSERT INTO sign_in_attempts (ip, time, success, member_id) VALUES (?, ?, 0, ?)`, ip, now, db.Nullable(member)); err != nil {
			return err
		}
		if err := s.record(ctx, tx, "auth.sign_in_failed", "system", events.Subject{}, payload); err != nil {
			return err
		}
		until, err := rules.lockedUntil(ctx, tx, ip, now.Time)
		if err != nil || until.IsZero() {
			return err
		}
		return s.record(ctx, tx, "auth.locked", "system", events.Subject{}, map[string]any{"ip": ip, "failures": rules.failures, "minutes": int(rules.duration.Minutes())})
	}); err != nil {
		return err
	}
	if rest := FailureFloor - s.Now().Sub(start); rest > 0 {
		s.Sleep(ctx, rest)
	}
	return nil
}

func (s *Service) gate(ctx context.Context, ip string, start time.Time) (lockoutRules, error) {
	rules, err := s.rules(ctx)
	if err != nil {
		return rules, err
	}
	if until, err := rules.lockedUntil(ctx, s.db.R, ip, start); err != nil {
		return rules, err
	} else if !until.IsZero() {
		return rules, &LockedError{Until: until, For: until.Sub(start)}
	}
	return rules, nil
}

func (s *Service) passwordHash(ctx context.Context, member int64) (string, error) {
	phc, err := db.Get[string](ctx, s.db.R, `SELECT password_hash FROM members WHERE id = ? AND removed_at IS NULL AND password_hash IS NOT NULL`, member)
	return phc, mapNoMember(err)
}

func (s *Service) createSessionTx(ctx context.Context, tx *sqlx.Tx, member int64, ip, userAgent string, m Method) (SignInResult, error) {
	if len(userAgent) > 512 {
		userAgent = userAgent[:512]
	}
	token, now := vault.NewToken(), s.now()
	seen, err := db.Exists(ctx, tx, `SELECT COUNT(*) FROM sign_in_attempts WHERE ip = ? AND member_id = ? AND success = 1 AND time > ?`,
		ip, member, db.At(now.Add(-NewIPWindow)))
	if err != nil {
		return SignInResult{}, err
	}
	if err := db.Exec(ctx, tx, `DELETE FROM sign_in_attempts WHERE time < ?`, db.At(now.Add(-AttemptRetention))); err != nil {
		return SignInResult{}, err
	}
	if err := db.Exec(ctx, tx, `INSERT INTO sign_in_attempts (ip, time, success, member_id) VALUES (?, ?, 1, ?)`, ip, now, member); err != nil {
		return SignInResult{}, err
	}
	exp := db.At(now.Add(AbsoluteTimeout))
	id, err := db.Insert(ctx, tx, `
		INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, user_agent)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		s.vault.Lookup(token), member, now, now, exp, ip, ip, userAgent)
	if err != nil {
		return SignInResult{}, err
	}
	res := SignInResult{
		NewIP: !seen,
		Session: Session{ID: id, MemberID: member, CreatedAt: now, LastSeenAt: now, ExpiresAt: exp,
			CreatedIP: ip, LastIP: ip, UserAgent: userAgent, Token: token, CSRF: s.CSRFToken(token)},
	}
	return res, s.record(ctx, tx, "auth.signed_in", events.MemberActor(member), MemberSubject(member),
		map[string]any{"ip": ip, "user_agent": userAgent, "new_ip": res.NewIP, "method": string(m)})
}
