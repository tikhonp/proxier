package auth

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

// SetupLinkTTL is how long a new member's setup link works.
const SetupLinkTTL = 24 * time.Hour

var (
	ErrUsernameLength      = errors.New("auth: a username is 1 to 64 characters")
	ErrUsernameTaken       = errors.New("auth: the username is taken")
	ErrOwnAccess           = errors.New("auth: a member can't change their own access")
	ErrLastSettingsManager = errors.New("auth: the last member who manages Settings")
	ErrNotAllowed          = errors.New("auth: needs settings: manage")
	ErrSetupLink           = errors.New("auth: the setup link is unknown, used or expired")
	ErrAlreadySetUp        = errors.New("auth: the member has finished setup")
)

// OverreachError reports areas where a change exceeds the caller's own grant.
type OverreachError struct{ Areas []access.Area }

func (e *OverreachError) Error() string {
	return fmt.Sprintf("auth: a level above your own in %v", e.Areas)
}

// Grant returns a member's levels (empty for removed members).
func (s *Service) Grant(ctx context.Context, memberID int64) (access.Grant, error) {
	return readGrant(ctx, s.db.R, memberID)
}

func applyGrantRow(g access.Grant, area, level string) (access.Grant, error) {
	a, err := access.ParseArea(area)
	if err != nil {
		return access.Grant{}, err
	}
	l, err := access.ParseLevel(a, level)
	if err != nil {
		return access.Grant{}, err
	}
	return g.With(a, l), nil
}

func readGrant(ctx context.Context, q sqlx.QueryerContext, memberID int64) (access.Grant, error) {
	rows, err := db.Select[struct {
		Area  string `db:"area"`
		Level string `db:"level"`
	}](ctx, q, `SELECT area, level FROM member_access WHERE member_id = ?`, memberID)
	if err != nil {
		return access.Grant{}, err
	}
	var g access.Grant
	for _, r := range rows {
		if g, err = applyGrantRow(g, r.Area, r.Level); err != nil {
			return access.Grant{}, err
		}
	}
	return g, nil
}

func writeGrant(ctx context.Context, tx *sqlx.Tx, memberID int64, g access.Grant) error {
	if err := db.Exec(ctx, tx, `DELETE FROM member_access WHERE member_id = ?`, memberID); err != nil {
		return err
	}
	for _, a := range access.Areas() {
		if l := g.Level(a); l != access.LevelNone {
			if err := db.Exec(ctx, tx, `INSERT INTO member_access (member_id, area, level) VALUES (?, ?, ?)`, memberID, string(a), string(l)); err != nil {
				return err
			}
		}
	}
	return nil
}

func grantLabel(g access.Grant) string {
	if p := access.PresetOf(g); p != "" {
		return string(p)
	}
	return g.String()
}

// RosterEntry is one row of Settings → Members.
type RosterEntry struct {
	Member
	Grant        access.Grant
	SetupExpires db.Time
}

// Roster lists every member (including removed) in insertion order.
func (s *Service) Roster(ctx context.Context) ([]RosterEntry, error) {
	members, err := db.Select[Member](ctx, s.db.R, `SELECT `+memberCols+` FROM members ORDER BY id`)
	if err != nil {
		return nil, err
	}
	expires, err := db.SelectMap[int64, db.Time](ctx, s.db.R, `SELECT member_id AS k, expires_at AS v FROM member_setup_links WHERE ended_at IS NULL`)
	if err != nil {
		return nil, err
	}
	rows, err := db.Select[struct {
		MemberID int64  `db:"member_id"`
		Area     string `db:"area"`
		Level    string `db:"level"`
	}](ctx, s.db.R, `SELECT member_id, area, level FROM member_access`)
	if err != nil {
		return nil, err
	}
	grants := make(map[int64]access.Grant, len(members))
	for _, r := range rows {
		if grants[r.MemberID], err = applyGrantRow(grants[r.MemberID], r.Area, r.Level); err != nil {
			return nil, err
		}
	}
	out := make([]RosterEntry, len(members))
	for i, m := range members {
		out[i] = RosterEntry{Member: m, Grant: grants[m.ID], SetupExpires: expires[m.ID]}
	}
	return out, nil
}

func (s *Service) asSettingsManager(ctx context.Context, by int64, fn func(tx *sqlx.Tx, mine access.Grant) error) error {
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		in, err := db.Exists(ctx, tx, `SELECT COUNT(*) FROM members WHERE id = ? AND removed_at IS NULL AND password_hash IS NOT NULL`, by)
		if err != nil {
			return err
		}
		mine, err := readGrant(ctx, tx, by)
		if err != nil {
			return err
		}
		if !in || !mine.Can(access.Settings, access.LevelManage) {
			return ErrNotAllowed
		}
		return fn(tx, mine)
	})
}

func activeMemberTx(ctx context.Context, tx *sqlx.Tx, id int64) (Member, error) {
	m, err := db.Get[Member](ctx, tx, `SELECT `+memberCols+` FROM members WHERE id = ?`, id)
	if err != nil {
		return Member{}, mapNoMember(err)
	}
	if m.Removed() {
		return Member{}, ErrNoMember
	}
	return m, nil
}

const otherSettingsManagersWhere = `FROM members m JOIN member_access a ON a.member_id = m.id
	WHERE a.area = 'settings' AND a.level = 'manage' AND m.removed_at IS NULL AND m.password_hash IS NOT NULL AND m.id != ?`

func requireOtherSettingsManager(ctx context.Context, tx *sqlx.Tx, except int64) error {
	ok, err := db.Exists(ctx, tx, `SELECT COUNT(*) `+otherSettingsManagersWhere, except)
	if err == nil && !ok {
		return ErrLastSettingsManager
	}
	return err
}

// AddMember creates a member with grant g and returns their ID and setup token.
func (s *Service) AddMember(ctx context.Context, by Session, password, username string, g access.Grant) (id int64, token string, err error) {
	if username, err = checkUsername(username); err != nil {
		return 0, "", err
	}
	if err = s.checkCurrentPassword(ctx, by.MemberID, password); err != nil {
		return 0, "", err
	}
	lang, err := s.settings.Get(ctx, "general.language")
	if err != nil {
		return 0, "", err
	}
	err = s.asSettingsManager(ctx, by.MemberID, func(tx *sqlx.Tx, mine access.Grant) error {
		if over := access.Overreach(mine, access.Grant{}, g); len(over) > 0 {
			return &OverreachError{Areas: over}
		}
		if taken, err := db.Exists(ctx, tx, `SELECT COUNT(*) FROM members WHERE username = ? AND removed_at IS NULL`, username); err != nil {
			return err
		} else if taken {
			return ErrUsernameTaken
		}
		actor := events.MemberActor(by.MemberID)
		if id, err = db.Insert(ctx, tx, `
			INSERT INTO members (username, language, webauthn_user_id, created_at, created_by)
			VALUES (?, ?, randomblob(32), ?, ?)`, username, lang, s.now(), actor); err != nil {
			return err
		}
		if err := writeGrant(ctx, tx, id, g); err != nil {
			return err
		}
		if err := s.record(ctx, tx, "member.added", actor, MemberSubject(id), map[string]any{"username": username, "access": grantLabel(g)}); err != nil {
			return err
		}
		token, err = s.newSetupLink(ctx, tx, id, username, actor)
		return err
	})
	return id, token, err
}

// NewSetupLink replaces a pending member's setup link and returns the new token.
func (s *Service) NewSetupLink(ctx context.Context, by Session, password string, memberID int64) (token string, err error) {
	if err = s.checkCurrentPassword(ctx, by.MemberID, password); err != nil {
		return "", err
	}
	err = s.asSettingsManager(ctx, by.MemberID, func(tx *sqlx.Tx, _ access.Grant) error {
		m, err := activeMemberTx(ctx, tx, memberID)
		if err != nil {
			return err
		}
		if m.SetUp() {
			return ErrAlreadySetUp
		}
		if err := s.endSetupLinks(ctx, tx, memberID, "replaced"); err != nil {
			return err
		}
		token, err = s.newSetupLink(ctx, tx, memberID, m.Username, events.MemberActor(by.MemberID))
		return err
	})
	return token, err
}

func setupLookup(v *vault.Vault, token string) []byte { return v.Lookup("setup\x00" + token) }
func setupLinkAAD(id int64) string                    { return "setup_link:" + strconv.FormatInt(id, 10) + ":token" }

func (s *Service) newSetupLink(ctx context.Context, tx *sqlx.Tx, memberID int64, username, actor string) (string, error) {
	token, now := vault.NewToken(), s.Now()
	expires := db.At(now.Add(SetupLinkTTL))
	id, err := db.Insert(ctx, tx, `
		INSERT INTO member_setup_links (member_id, token_lookup, created_at, created_by, expires_at)
		VALUES (?, ?, ?, ?, ?)`, memberID, setupLookup(s.vault, token), db.At(now), actor, expires)
	if err != nil {
		return "", err
	}
	if err := db.Exec(ctx, tx, `UPDATE member_setup_links SET token = ? WHERE id = ?`, s.vault.SealString(token, setupLinkAAD(id)), id); err != nil {
		return "", err
	}
	return token, s.record(ctx, tx, "member.setup_link_created", actor, MemberSubject(memberID), map[string]any{"username": username, "expires": expires.Format(db.TimeLayout)})
}

func (s *Service) endSetupLinks(ctx context.Context, tx *sqlx.Tx, memberID int64, why string) error {
	return db.Exec(ctx, tx, `UPDATE member_setup_links SET ended_at = ?, end_reason = ?, token = NULL WHERE member_id = ? AND ended_at IS NULL`,
		s.now(), why, memberID)
}

// SetupLinkToken returns a member's active setup link token while still valid.
func (s *Service) SetupLinkToken(ctx context.Context, memberID int64) (token string, expires db.Time, ok bool, err error) {
	r, found, err := db.GetOpt[struct {
		ID      int64   `db:"id"`
		Token   []byte  `db:"token"`
		Expires db.Time `db:"expires_at"`
	}](ctx, s.db.R, `SELECT id, token, expires_at FROM member_setup_links WHERE member_id = ? AND ended_at IS NULL`, memberID)
	if err != nil || !found || !s.Now().Before(r.Expires.Time) || r.Token == nil {
		return "", r.Expires, false, err
	}
	token, err = s.vault.OpenString(r.Token, setupLinkAAD(r.ID))
	return token, r.Expires, err == nil, err
}

// PendingMember describes an active setup link.
type PendingMember struct {
	MemberID int64   `db:"member_id"`
	Username string  `db:"username"`
	Expires  db.Time `db:"expires_at"`
}

func (s *Service) setupLinkTx(ctx context.Context, q sqlx.QueryerContext, token string) (PendingMember, int64, error) {
	r, ok, err := db.GetOpt[struct {
		ID int64 `db:"id"`
		PendingMember
	}](ctx, q, `
		SELECT l.id, l.member_id, m.username, l.expires_at FROM member_setup_links l JOIN members m ON m.id = l.member_id
		WHERE l.token_lookup = ? AND l.ended_at IS NULL AND m.removed_at IS NULL AND m.password_hash IS NULL`, setupLookup(s.vault, token))
	if err != nil {
		return PendingMember{}, 0, err
	}
	if !ok || !s.Now().Before(r.Expires.Time) {
		return PendingMember{}, 0, ErrSetupLink
	}
	return r.PendingMember, r.ID, nil
}

// SetupLink validates a setup link token or returns ErrSetupLink.
func (s *Service) SetupLink(ctx context.Context, token string) (PendingMember, error) {
	if token == "" {
		return PendingMember{}, ErrSetupLink
	}
	inv, _, err := s.setupLinkTx(ctx, s.db.R, token)
	return inv, err
}

// CompleteSetup sets password/language through a setup link and signs in.
func (s *Service) CompleteSetup(ctx context.Context, token, password string, lang i18n.Lang, ip, userAgent string) (res SignInResult, err error) {
	if err = checkPassword(password); err != nil {
		return SignInResult{}, err
	}
	if !lang.Valid() {
		lang = i18n.EN
	}
	if _, err = s.SetupLink(ctx, token); err != nil {
		return SignInResult{}, err
	}
	phc, err := s.hash(ctx, password)
	if err != nil {
		return SignInResult{}, err
	}
	err = s.db.Write(ctx, func(tx *sqlx.Tx) error {
		inv, linkID, err := s.setupLinkTx(ctx, tx, token)
		if err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE members SET password_hash = ?, password_changed_at = ?, language = ? WHERE id = ?`, phc, s.now(), string(lang), inv.MemberID); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE member_setup_links SET ended_at = ?, end_reason = 'used', token = NULL WHERE id = ?`, s.now(), linkID); err != nil {
			return err
		}
		if err := s.record(ctx, tx, "member.setup_completed", events.MemberActor(inv.MemberID), MemberSubject(inv.MemberID), map[string]any{"username": inv.Username}); err != nil {
			return err
		}
		res, err = s.createSessionTx(ctx, tx, inv.MemberID, ip, userAgent, MethodPassword)
		return err
	})
	return res, err
}

// SetAccess updates another member's grant without overreaching or losing the last Settings manager.
func (s *Service) SetAccess(ctx context.Context, by, memberID int64, g access.Grant) error {
	if by == memberID {
		return ErrOwnAccess
	}
	return s.asSettingsManager(ctx, by, func(tx *sqlx.Tx, mine access.Grant) error {
		m, err := activeMemberTx(ctx, tx, memberID)
		if err != nil {
			return err
		}
		from, err := readGrant(ctx, tx, memberID)
		if err != nil || from == g {
			return err
		}
		if over := access.Overreach(mine, from, g); len(over) > 0 {
			return &OverreachError{Areas: over}
		}
		if m.SetUp() && from.Can(access.Settings, access.LevelManage) && !g.Can(access.Settings, access.LevelManage) {
			if err := requireOtherSettingsManager(ctx, tx, memberID); err != nil {
				return err
			}
		}
		if err := writeGrant(ctx, tx, memberID, g); err != nil {
			return err
		}
		return s.record(ctx, tx, "member.access_changed", events.MemberActor(by), MemberSubject(memberID),
			map[string]any{"username": m.Username, "changes": strings.Join(access.Changes(from, g), ", "), "access": grantLabel(g)})
	})
}

// Removal describes the outcome of RemoveMember.
type Removal struct {
	Username string
	Heir     int64
	Sessions int
}

// RemoveMember removes a member, clears credentials/access, ends sessions, and assigns an heir.
func (s *Service) RemoveMember(ctx context.Context, by, memberID int64) (r Removal, err error) {
	err = s.asSettingsManager(ctx, by, func(tx *sqlx.Tx, _ access.Grant) error {
		m, err := activeMemberTx(ctx, tx, memberID)
		if err != nil {
			return err
		}
		r.Username = m.Username
		g, err := readGrant(ctx, tx, memberID)
		if err != nil {
			return err
		}
		if m.SetUp() && g.Can(access.Settings, access.LevelManage) {
			if err := requireOtherSettingsManager(ctx, tx, memberID); err != nil {
				return err
			}
		}
		r.Heir = by
		if by == memberID {
			if r.Heir, err = db.Get[int64](ctx, tx, `SELECT m.id `+otherSettingsManagersWhere+` ORDER BY m.id LIMIT 1`, memberID); err != nil {
				return err
			}
		}
		heir, err := db.Get[Member](ctx, tx, `SELECT `+memberCols+` FROM members WHERE id = ?`, r.Heir)
		if err != nil {
			return mapNoMember(err)
		}
		actor := events.MemberActor(by)
		if err := db.Exec(ctx, tx, `UPDATE members SET removed_at = ?, removed_by = ? WHERE id = ?`, s.now(), actor, memberID); err != nil {
			return err
		}
		for _, tbl := range []string{"member_access", "totp", "passkeys"} {
			if err := db.Exec(ctx, tx, `DELETE FROM `+tbl+` WHERE member_id = ?`, memberID); err != nil {
				return err
			}
		}
		if err := s.endSetupLinks(ctx, tx, memberID, "removed"); err != nil {
			return err
		}
		if r.Sessions, err = s.endLive(ctx, tx, memberID, EndMemberRemoved, 0); err != nil {
			return err
		}
		return s.record(ctx, tx, "member.removed", actor, MemberSubject(memberID),
			map[string]any{"username": m.Username, "heir": r.Heir, "heir_username": heir.Username, "sessions": r.Sessions})
	})
	return r, err
}
