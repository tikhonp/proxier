package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	CeremonyTTL    = 5 * time.Minute
	maxCeremonies  = 64
	MaxPasskeyName = 64
)

var (
	ErrPasskeysOff     = errors.New("auth: passkeys are not set up on this server")
	ErrCeremonyExpired = errors.New("auth: the passkey request ran out; try again")
	ErrPasskeyRejected = errors.New("auth: the passkey was not accepted")
	ErrPasskeyName     = errors.New("auth: a passkey name is 1 to 64 characters")
	ErrNoPasskey       = errors.New("auth: no such passkey")
)

type ceremony struct {
	session int64 // >0 when registering; 0 when signing in
	name    string
	data    webauthn.SessionData
}

// Passkey is a stored WebAuthn credential.
type Passkey struct {
	ID         int64   `db:"id"`
	Name       string  `db:"name"`
	CreatedAt  db.Time `db:"created_at"`
	LastUsedAt db.Time `db:"last_used_at"`
	Synced     bool    `db:"-"`
}

// EnablePasskeys configures base as the WebAuthn relying party.
func (s *Service) EnablePasskeys(base *url.URL) error {
	rp, err := webauthn.New(&webauthn.Config{
		RPID: base.Hostname(), RPDisplayName: "Proxier",
		RPOrigins: []string{base.Scheme + "://" + base.Host},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		},
	})
	if err != nil {
		return fmt.Errorf("auth: passkeys: %w", err)
	}
	s.rp = rp
	return nil
}

// PasskeysOn reports whether passkeys are enabled.
func (s *Service) PasskeysOn() bool { return s.rp != nil }

type webauthnUser struct {
	member int64
	id     []byte
	name   string
	creds  []webauthn.Credential
}

func (u webauthnUser) WebAuthnID() []byte                         { return u.id }
func (u webauthnUser) WebAuthnName() string                       { return u.name }
func (u webauthnUser) WebAuthnDisplayName() string                { return u.name }
func (u webauthnUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

func (s *Service) webauthnUser(ctx context.Context, col string, key any) (webauthnUser, error) {
	a, err := db.Get[struct {
		Member   int64  `db:"id"`
		Username string `db:"username"`
		ID       []byte `db:"webauthn_user_id"`
	}](ctx, s.db.R, `SELECT id, username, webauthn_user_id FROM members WHERE `+col+` = ? AND removed_at IS NULL`, key)
	if err != nil {
		return webauthnUser{}, mapNoMember(err)
	}
	rows, err := db.Select[string](ctx, s.db.R, `SELECT credential FROM passkeys WHERE member_id = ? ORDER BY id`, a.Member)
	if err != nil {
		return webauthnUser{}, err
	}
	u := webauthnUser{member: a.Member, id: a.ID, name: a.Username, creds: make([]webauthn.Credential, len(rows))}
	for i, r := range rows {
		if err := json.Unmarshal([]byte(r), &u.creds[i]); err != nil {
			return webauthnUser{}, fmt.Errorf("auth: passkey %d: %w", i, err)
		}
	}
	return u, nil
}

// BeginPasskey verifies password and starts a registration ceremony for sess.
func (s *Service) BeginPasskey(ctx context.Context, sess Session, name, password string) (options []byte, token string, err error) {
	if s.rp == nil {
		return nil, "", ErrPasskeysOff
	}
	if name = strings.TrimSpace(name); name == "" || utf8.RuneCountInString(name) > MaxPasskeyName {
		return nil, "", ErrPasskeyName
	}
	if err := s.checkCurrentPassword(ctx, sess.MemberID, password); err != nil {
		return nil, "", err
	}
	user, err := s.webauthnUser(ctx, "id", sess.MemberID)
	if err != nil {
		return nil, "", err
	}
	exclude := make([]protocol.CredentialDescriptor, len(user.creds))
	for i, c := range user.creds {
		exclude[i] = c.Descriptor()
	}
	creation, data, err := s.rp.BeginRegistration(user, webauthn.WithExclusions(exclude),
		webauthn.WithAuthenticatorSelection(s.rp.Config.AuthenticatorSelection))
	if err != nil {
		return nil, "", fmt.Errorf("auth: passkey options: %w", err)
	}
	if options, err = json.Marshal(creation); err != nil {
		return nil, "", err
	}
	return options, s.ceremonies.put(s.Now(), ceremony{session: sess.ID, name: name, data: *data}), nil
}

// FinishPasskey verifies the browser's registration response and saves the passkey.
func (s *Service) FinishPasskey(ctx context.Context, sess Session, token string, body []byte) error {
	if s.rp == nil {
		return ErrPasskeysOff
	}
	c, _, ok := s.ceremonies.take(token, s.Now())
	if !ok || c.session == 0 || c.session != sess.ID {
		return ErrCeremonyExpired
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(body)
	if err != nil {
		return s.rejected("add", err)
	}
	user, err := s.webauthnUser(ctx, "id", sess.MemberID)
	if err != nil {
		return err
	}
	cred, err := s.rp.CreateCredential(user, c.data, parsed)
	if err != nil {
		return s.rejected("add", err)
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if dup, err := db.Exists(ctx, tx, `SELECT COUNT(*) FROM passkeys WHERE credential_id = ?`, cred.ID); err != nil {
			return err
		} else if dup {
			return s.rejected("add", errors.New("already added"))
		}
		if err := db.Exec(ctx, tx, `INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (?, ?, ?, ?, ?)`,
			sess.MemberID, cred.ID, c.name, string(raw), s.now()); err != nil {
			return err
		}
		return s.record(ctx, tx, "auth.passkey_added", events.MemberActor(sess.MemberID), MemberSubject(sess.MemberID), map[string]any{"name": c.name})
	})
}

// BeginPasskeySignIn starts a discoverable passkey sign-in ceremony.
func (s *Service) BeginPasskeySignIn() (options []byte, token string, err error) {
	if s.rp == nil {
		return nil, "", ErrPasskeysOff
	}
	assertion, data, err := s.rp.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	if err != nil {
		return nil, "", fmt.Errorf("auth: passkey options: %w", err)
	}
	if options, err = json.Marshal(assertion); err != nil {
		return nil, "", err
	}
	return options, s.ceremonies.put(s.Now(), ceremony{data: *data}), nil
}

// FinishPasskeySignIn validates the passkey assertion, checks lockout, and creates a session.
func (s *Service) FinishPasskeySignIn(ctx context.Context, token string, body []byte, ip, userAgent string) (SignInResult, error) {
	if s.rp == nil {
		return SignInResult{}, ErrPasskeysOff
	}
	start := s.Now()
	rules, err := s.gate(ctx, ip, start)
	if err != nil {
		return SignInResult{}, err
	}
	c, _, ok := s.ceremonies.take(token, start)
	if !ok || c.session != 0 {
		return SignInResult{}, ErrCeremonyExpired
	}
	var user webauthnUser
	reject := func(cause error) (SignInResult, error) {
		s.Log.Info("passkey sign-in refused", "ip", ip, "error", cause)
		if err := s.fail(ctx, rules, start, ip, user.member, map[string]any{"stage": "passkey"}); err != nil {
			return SignInResult{}, err
		}
		return SignInResult{}, ErrPasskeyRejected
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(body)
	if err != nil {
		return reject(err)
	}
	_, cred, err := s.rp.ValidatePasskeyLogin(func(_, handle []byte) (webauthn.User, error) {
		u, err := s.webauthnUser(ctx, "webauthn_user_id", handle)
		if err == nil {
			user = u
		}
		return u, err
	}, c.data, parsed)
	if err != nil {
		return reject(err)
	}
	if cred.Authenticator.CloneWarning {
		return reject(errors.New("signature counter went back"))
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return SignInResult{}, err
	}
	errRemoved := errors.New("passkey removed")
	var res SignInResult
	err = s.db.Write(ctx, func(tx *sqlx.Tx) error {
		ok, err := db.ExecChanged(ctx, tx, `UPDATE passkeys SET credential = ?, last_used_at = ? WHERE credential_id = ? AND member_id = ?`, string(raw), s.now(), cred.ID, user.member)
		if err != nil {
			return err
		}
		if !ok {
			return errRemoved
		}
		res, err = s.createSessionTx(ctx, tx, user.member, ip, userAgent, MethodPasskey)
		return err
	})
	if errors.Is(err, errRemoved) {
		return reject(err)
	}
	return res, err
}

func (s *Service) rejected(what string, cause error) error {
	s.Log.Info("passkey refused", "ceremony", what, "error", cause)
	return ErrPasskeyRejected
}

// Passkeys lists a member's passkeys, oldest first.
func (s *Service) Passkeys(ctx context.Context, memberID int64) ([]Passkey, error) {
	rows, err := db.Select[struct {
		Passkey
		Credential string `db:"credential"`
	}](ctx, s.db.R, `SELECT id, name, credential, created_at, last_used_at FROM passkeys WHERE member_id = ? ORDER BY id`, memberID)
	if err != nil {
		return nil, err
	}
	out := make([]Passkey, len(rows))
	for i, r := range rows {
		var c webauthn.Credential
		if err := json.Unmarshal([]byte(r.Credential), &c); err != nil {
			return nil, fmt.Errorf("auth: passkey %d: %w", r.ID, err)
		}
		r.Passkey.Synced = c.Flags.BackupState
		out[i] = r.Passkey
	}
	return out, nil
}

// HasPasskeys reports whether any member has a passkey.
func (s *Service) HasPasskeys(ctx context.Context) (bool, error) {
	return db.Exists(ctx, s.db.R, `SELECT COUNT(*) FROM passkeys`)
}

// RemovePasskey deletes a passkey after verifying the member's password.
func (s *Service) RemovePasskey(ctx context.Context, memberID, id int64, password string) error {
	if err := s.checkCurrentPassword(ctx, memberID, password); err != nil {
		return err
	}
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		name, err := db.Get[string](ctx, tx, `SELECT name FROM passkeys WHERE id = ? AND member_id = ?`, id, memberID)
		if errors.Is(err, db.ErrNotFound) {
			return ErrNoPasskey
		}
		if err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `DELETE FROM passkeys WHERE id = ?`, id); err != nil {
			return err
		}
		return s.record(ctx, tx, "auth.passkey_removed", events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"name": name})
	})
}
