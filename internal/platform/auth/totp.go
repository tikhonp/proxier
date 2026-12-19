package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	totpPeriod    = 30 * time.Second
	totpDigits    = 6
	totpSecretLen = 20
	TOTPSetupTTL  = 15 * time.Minute
)

var (
	ErrTOTPOn       = errors.New("auth: the authenticator app is already on")
	ErrTOTPOff      = errors.New("auth: the authenticator app is off")
	ErrWrongCode    = errors.New("auth: wrong code")
	ErrSetupExpired = errors.New("auth: the authenticator app setup ran out; start again")
	ErrSetupInvalid = errors.New("auth: the authenticator app setup is not of this session")
	b32             = base32.StdEncoding.WithPadding(base32.NoPadding)
)

func hotp(secret []byte, counter uint64, digits int) string {
	m := hmac.New(sha1.New, secret)
	_ = binary.Write(m, binary.BigEndian, counter)
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	bin := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	mod := uint32(1)
	for range digits {
		mod *= 10
	}
	return fmt.Sprintf("%0*d", digits, bin%mod)
}

func totpStep(t time.Time) int64 { return t.Unix() / int64(totpPeriod/time.Second) }

func matchTOTP(secret []byte, code string, now time.Time, last int64) (int64, bool) {
	if code = strings.ReplaceAll(code, " ", ""); len(code) != totpDigits {
		return 0, false
	}
	cur := totpStep(now)
	for step := cur - 1; step <= cur+1; step++ {
		if step > last && step >= 0 && subtle.ConstantTimeCompare([]byte(hotp(secret, uint64(step), totpDigits)), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}

// TOTPSetup holds the secret, otpauth URI, and sealed session token.
type TOTPSetup struct{ Secret, URI, Token string }

func totpAAD(member int64) string {
	if member == 1 {
		return "admin:totp" // preserved from pre-members schema
	}
	return "member:" + strconv.FormatInt(member, 10) + ":totp"
}

func setupAAD(sessionID int64) string { return "totp-setup:" + strconv.FormatInt(sessionID, 10) }

func (s *Service) totpForMember(ctx context.Context, memberID int64, secret []byte, token string) (TOTPSetup, error) {
	m, err := s.Member(ctx, memberID)
	if err != nil {
		return TOTPSetup{}, err
	}
	sec := b32.EncodeToString(secret)
	q := url.Values{"secret": {sec}, "issuer": {"Proxier"}}
	return TOTPSetup{Secret: sec, URI: "otpauth://totp/" + url.PathEscape("Proxier:"+m.Username) + "?" + q.Encode(), Token: token}, nil
}

// BeginTOTP verifies password and generates a new sealed TOTP setup for sess.
func (s *Service) BeginTOTP(ctx context.Context, sess Session, password string) (TOTPSetup, error) {
	if on, err := s.TOTPEnabled(ctx, sess.MemberID); err != nil {
		return TOTPSetup{}, err
	} else if on {
		return TOTPSetup{}, ErrTOTPOn
	}
	if err := s.checkCurrentPassword(ctx, sess.MemberID, password); err != nil {
		return TOTPSetup{}, err
	}
	secret := make([]byte, totpSecretLen)
	_, _ = rand.Read(secret)
	plain := binary.BigEndian.AppendUint64(append([]byte(nil), secret...), uint64(s.Now().Unix()))
	return s.totpForMember(ctx, sess.MemberID, secret, base64.RawURLEncoding.EncodeToString(s.vault.Seal(plain, setupAAD(sess.ID))))
}

func (s *Service) openSetup(sessionID int64, token string) ([]byte, error) {
	blob, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return nil, ErrSetupInvalid
	}
	plain, err := s.vault.Open(blob, setupAAD(sessionID))
	if err != nil || len(plain) != totpSecretLen+8 {
		return nil, ErrSetupInvalid
	}
	if s.Now().Sub(time.Unix(int64(binary.BigEndian.Uint64(plain[totpSecretLen:])), 0)) > TOTPSetupTTL {
		return nil, ErrSetupExpired
	}
	return plain[:totpSecretLen], nil
}

func (s *Service) ResumeTOTP(ctx context.Context, sess Session, token string) (TOTPSetup, error) {
	secret, err := s.openSetup(sess.ID, token)
	if err != nil {
		return TOTPSetup{}, err
	}
	return s.totpForMember(ctx, sess.MemberID, secret, token)
}

func (s *Service) EnableTOTP(ctx context.Context, sess Session, token, code string) error {
	secret, err := s.openSetup(sess.ID, token)
	if err != nil {
		return err
	}
	step, ok := matchTOTP(secret, code, s.Now(), 0)
	if !ok {
		return ErrWrongCode
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if on, err := db.Exists(ctx, tx, `SELECT COUNT(*) FROM totp WHERE member_id = ?`, sess.MemberID); err != nil {
			return err
		} else if on {
			return ErrTOTPOn
		}
		if err := db.Exec(ctx, tx, `INSERT INTO totp (member_id, secret, created_at, last_step) VALUES (?, ?, ?, ?)`,
			sess.MemberID, s.vault.Seal(secret, totpAAD(sess.MemberID)), s.now(), step); err != nil {
			return err
		}
		return s.record(ctx, tx, "auth.totp_enabled", events.MemberActor(sess.MemberID), MemberSubject(sess.MemberID), nil)
	})
}

func (s *Service) DisableTOTP(ctx context.Context, memberID int64, password string) error {
	if err := s.checkCurrentPassword(ctx, memberID, password); err != nil {
		return err
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		ok, err := db.ExecChanged(ctx, tx, `DELETE FROM totp WHERE member_id = ?`, memberID)
		if err != nil {
			return err
		}
		if !ok {
			return ErrTOTPOff
		}
		return s.record(ctx, tx, "auth.totp_disabled", events.MemberActor(memberID), MemberSubject(memberID), nil)
	})
}

func (s *Service) TOTPEnabled(ctx context.Context, memberID int64) (bool, error) {
	return db.Exists(ctx, s.db.R, `SELECT COUNT(*) FROM totp WHERE member_id = ?`, memberID)
}

func (s *Service) totpSecret(ctx context.Context, tx sqlx.QueryerContext, member int64) ([]byte, int64, bool, error) {
	r, ok, err := db.GetOpt[struct {
		Secret []byte `db:"secret"`
		Last   int64  `db:"last_step"`
	}](ctx, tx, `SELECT secret, last_step FROM totp WHERE member_id = ?`, member)
	if err != nil || !ok {
		return nil, 0, false, err
	}
	secret, err := s.vault.Open(r.Secret, totpAAD(member))
	if err != nil {
		return nil, 0, false, fmt.Errorf("auth: open the authenticator app secret: %w", err)
	}
	return secret, r.Last, true, nil
}

func (s *Service) checkCurrentPassword(ctx context.Context, member int64, password string) error {
	phc, err := s.passwordHash(ctx, member)
	if err != nil {
		return err
	}
	ok, err := s.verify(ctx, phc, password)
	if err == nil && !ok {
		return ErrWrongCredentials
	}
	return err
}
