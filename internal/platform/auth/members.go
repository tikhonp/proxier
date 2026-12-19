package auth

import (
	"context"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

const memberCols = `id, username, language, created_at, created_by, password_changed_at, removed_at, telegram_chat_id, telegram_chat_title`

// HasMembers reports whether any member exists.
func (s *Service) HasMembers(ctx context.Context) (bool, error) {
	return db.Exists(ctx, s.db.R, `SELECT COUNT(*) FROM members`)
}

// CreateFirstMember creates the initial Owner member; refuses once any exists.
func (s *Service) CreateFirstMember(ctx context.Context, username, password string) error {
	username, err := checkUsername(username)
	if err != nil {
		return err
	}
	if err := checkPassword(password); err != nil {
		return err
	}
	if ok, err := s.HasMembers(ctx); err != nil || ok {
		if ok {
			return ErrMembersExist
		}
		return err
	}
	lang, err := s.settings.Get(ctx, "general.language")
	if err != nil {
		return err
	}
	phc, err := s.hash(ctx, password)
	if err != nil {
		return err
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if ok, err := db.Exists(ctx, tx, `SELECT COUNT(*) FROM members`); err != nil {
			return err
		} else if ok {
			return ErrMembersExist
		}
		now := s.now()
		id, err := db.Insert(ctx, tx, `
			INSERT INTO members (username, password_hash, language, webauthn_user_id, created_at, created_by, password_changed_at)
			VALUES (?, ?, ?, randomblob(32), ?, ?, ?)`,
			username, phc, lang, now, events.ActorCLI, now)
		if err != nil {
			return err
		}
		owner := access.PresetOwner.Grant()
		if err := writeGrant(ctx, tx, id, owner); err != nil {
			return err
		}
		return s.record(ctx, tx, "member.added", events.ActorCLI, MemberSubject(id), map[string]any{"username": username, "access": grantLabel(owner)})
	})
}

func checkUsername(u string) (string, error) {
	u = strings.TrimSpace(u)
	if n := utf8.RuneCountInString(u); n == 0 || n > 64 {
		return "", ErrUsernameLength
	}
	return u, nil
}

func (s *Service) updatePassword(ctx context.Context, memberID int64, password, endReason string, keepSession int64, actor, via string) (ended int, err error) {
	if err := checkPassword(password); err != nil {
		return 0, err
	}
	phc, err := s.hash(ctx, password)
	if err != nil {
		return 0, err
	}
	err = s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if err := db.Exec(ctx, tx, `UPDATE members SET password_hash = ?, password_changed_at = ? WHERE id = ?`, phc, s.now(), memberID); err != nil {
			return err
		}
		if ended, err = s.endLive(ctx, tx, memberID, endReason, keepSession); err != nil {
			return err
		}
		return s.record(ctx, tx, "auth.password_changed", actor, MemberSubject(memberID), map[string]any{"via": via})
	})
	return ended, err
}

// ResetPassword sets a new password and ends every session of memberID.
func (s *Service) ResetPassword(ctx context.Context, memberID int64, password string) (int, error) {
	if _, err := s.Member(ctx, memberID); err != nil {
		return 0, err
	}
	return s.updatePassword(ctx, memberID, password, EndPasswordReset, 0, events.ActorCLI, "cli")
}

// ChangePassword verifies old, sets new, and ends every other session.
func (s *Service) ChangePassword(ctx context.Context, sess Session, old, new string) error {
	if err := s.checkCurrentPassword(ctx, sess.MemberID, old); err != nil {
		return err
	}
	_, err := s.updatePassword(ctx, sess.MemberID, new, EndPasswordChanged, sess.ID, events.MemberActor(sess.MemberID), "ui")
	return err
}

// SecondFactorReset reports what ResetSecondFactor removed and ended.
type SecondFactorReset struct {
	TOTP     bool
	Passkeys int
	Sessions int
}

// ResetSecondFactor disables TOTP, deletes passkeys, and ends all sessions.
func (s *Service) ResetSecondFactor(ctx context.Context, memberID int64) (SecondFactorReset, error) {
	if _, err := s.Member(ctx, memberID); err != nil {
		return SecondFactorReset{}, err
	}
	var r SecondFactorReset
	err := s.db.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		if r.TOTP, err = db.ExecChanged(ctx, tx, `DELETE FROM totp WHERE member_id = ?`, memberID); err != nil {
			return err
		}
		n, err := db.ExecAffected(ctx, tx, `DELETE FROM passkeys WHERE member_id = ?`, memberID)
		if err != nil {
			return err
		}
		r.Passkeys = int(n)
		if r.Sessions, err = s.endLive(ctx, tx, memberID, EndSecondFactorReset, 0); err != nil || r == (SecondFactorReset{}) {
			return err
		}
		return s.record(ctx, tx, "auth.second_factor_reset", events.ActorCLI, MemberSubject(memberID),
			map[string]any{"via": "cli", "totp": r.TOTP, "passkeys": r.Passkeys, "sessions": r.Sessions})
	})
	return r, err
}

func mapNoMember(err error) error {
	if errors.Is(err, db.ErrNotFound) {
		return ErrNoMember
	}
	return err
}

// Member returns one member, or ErrNoMember.
func (s *Service) Member(ctx context.Context, id int64) (Member, error) {
	m, err := db.Get[Member](ctx, s.db.R, `SELECT `+memberCols+` FROM members WHERE id = ?`, id)
	return m, mapNoMember(err)
}

// MemberByUsername finds an active member by case-insensitive username.
func (s *Service) MemberByUsername(ctx context.Context, username string) (Member, error) {
	m, err := db.Get[Member](ctx, s.db.R, `SELECT `+memberCols+` FROM members WHERE username = ? AND removed_at IS NULL`, username)
	return m, mapNoMember(err)
}

// MemberByTelegramChat finds the active, set-up member for chatID with their grant.
func (s *Service) MemberByTelegramChat(ctx context.Context, chatID string) (RosterEntry, bool, error) {
	if chatID == "" {
		return RosterEntry{}, false, nil
	}
	m, ok, err := db.GetOpt[Member](ctx, s.db.R, `SELECT `+memberCols+` FROM members WHERE telegram_chat_id = ? AND removed_at IS NULL AND password_hash IS NOT NULL ORDER BY id LIMIT 1`, chatID)
	if err != nil || !ok {
		return RosterEntry{}, false, err
	}
	g, err := readGrant(ctx, s.db.R, m.ID)
	return RosterEntry{Member: m, Grant: g}, err == nil, err
}

// Usernames maps every member ID (including removed) to their username.
func (s *Service) Usernames(ctx context.Context) (map[int64]string, error) {
	return db.SelectMap[int64, string](ctx, s.db.R, `SELECT id AS k, username AS v FROM members`)
}

// SetLanguage changes a member's language; unchanged values record nothing.
func (s *Service) SetLanguage(ctx context.Context, memberID int64, l i18n.Lang) error {
	if !l.Valid() {
		return errors.New("auth: unsupported language")
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		from, err := db.Get[string](ctx, tx, `SELECT language FROM members WHERE id = ?`, memberID)
		if err != nil {
			return mapNoMember(err)
		}
		if from == string(l) {
			return nil
		}
		if err := db.Exec(ctx, tx, `UPDATE members SET language = ? WHERE id = ?`, string(l), memberID); err != nil {
			return err
		}
		return s.record(ctx, tx, "member.language_changed", events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"from": from, "to": string(l)})
	})
}

// SetTelegramChat updates a member's notification chat; unchanged values record nothing.
func (s *Service) SetTelegramChat(ctx context.Context, memberID int64, chatID, title string) error {
	if len(chatID) > 64 || len(title) > 128 {
		return errors.New("auth: a chat ID is at most 64 bytes and its title 128")
	}
	if chatID == "" {
		title = ""
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		cur, err := db.Get[struct {
			ID    string `db:"telegram_chat_id"`
			Title string `db:"telegram_chat_title"`
		}](ctx, tx, `SELECT telegram_chat_id, telegram_chat_title FROM members WHERE id = ? AND removed_at IS NULL`, memberID)
		if err != nil {
			return mapNoMember(err)
		}
		if cur.ID == chatID && cur.Title == title {
			return nil
		}
		if err := db.Exec(ctx, tx, `UPDATE members SET telegram_chat_id = ?, telegram_chat_title = ? WHERE id = ?`, chatID, title, memberID); err != nil {
			return err
		}
		return s.record(ctx, tx, NotificationsChangedEvent, events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"keys": "telegram.chat"})
	})
}
