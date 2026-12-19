// Package auth handles members, passwords, TOTP, passkeys, sessions and lockout.
package auth

import (
	"context"
	"crypto/hmac"
	"encoding/base64"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"sync"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	IdleTimeout      = 7 * 24 * time.Hour
	AbsoluteTimeout  = 30 * 24 * time.Hour
	LastSeenEvery    = time.Minute
	NewIPWindow      = 30 * 24 * time.Hour
	AttemptRetention = 30 * 24 * time.Hour
	MinPasswordLen   = 12   // runes
	MaxPasswordLen   = 1024 // bytes
	FailureFloor     = time.Second
)

var (
	ErrMembersExist     = errors.New("auth: a member already exists")
	ErrNoMember         = errors.New("auth: no such member")
	ErrWrongCredentials = errors.New("auth: wrong username or password")
	ErrPasswordTooShort = errors.New("auth: password shorter than 12 characters")
	ErrPasswordTooLong  = errors.New("auth: password too long")
	ErrNoSession        = errors.New("auth: no session")
	ErrSignInExpired    = errors.New("auth: the sign-in ran out; start again")
)

// LockedError indicates the IP is locked out.
type LockedError struct {
	Until time.Time
	For   time.Duration
}

func (e *LockedError) Error() string { return "auth: too many attempts" }

// ExpiredError indicates the session cookie expired ("idle" or "absolute").
type ExpiredError struct{ Reason string }

func (e *ExpiredError) Error() string { return "auth: session expired (" + e.Reason + ")" }

const (
	EndSignedOut              = "signed_out"
	EndSignedOutEverywhere    = "signed_out_everywhere"
	EndPasswordChanged        = "password_changed"
	EndPasswordReset          = "password_reset"
	EndSecondFactorReset      = "second_factor_reset"
	EndMemberRemoved          = "member_removed"
	SignedInEvent             = "auth.signed_in"
	NotificationsChangedEvent = "member.notifications_changed"
)

// Events are the event types auth records.
var Events = []events.Type{
	{Name: "member.added", Module: "platform", Notify: true, Emoji: "👤", Description: "A member was added (the first one from the command line).", Audience: events.AudienceSettings},
	{Name: "member.access_changed", Module: "platform", Notify: true, Emoji: "👤", Description: "A member's access levels changed.", Audience: events.AudienceSettings},
	{Name: "member.removed", Module: "platform", Notify: true, Emoji: "👤", Description: "A member was removed.", Audience: events.AudienceSettings},
	{Name: "member.setup_link_created", Module: "platform", Description: "A setup link was made for a new member.", Audience: events.AudienceSettings},
	{Name: "member.setup_completed", Module: "platform", Description: "A new member chose their password at their setup link.", Audience: events.AudienceSettings},
	{Name: SignedInEvent, Module: "platform", Notify: true, Emoji: "🔐", Description: "Signed in from a new IP.", Audience: events.AudienceSubject,
		NotifyIf: func(p map[string]any) bool { b, _ := p["new_ip"].(bool); return b }},
	{Name: "auth.sign_in_failed", Module: "platform", Description: "A sign-in failed."},
	{Name: "auth.locked", Module: "platform", Notify: true, Emoji: "🔐", Description: "An IP was locked out after failed sign-ins."},
	{Name: "auth.password_changed", Module: "platform", Notify: true, Emoji: "🔐", Description: "A password was changed.", Audience: events.AudienceSubject},
	{Name: "auth.totp_enabled", Module: "platform", Notify: true, Emoji: "🔐", Description: "The authenticator app was turned on.", Audience: events.AudienceSubject},
	{Name: "auth.totp_disabled", Module: "platform", Notify: true, Emoji: "🔐", Description: "The authenticator app was turned off.", Audience: events.AudienceSubject},
	{Name: "auth.passkey_added", Module: "platform", Notify: true, Emoji: "🔐", Description: "A passkey was added.", Audience: events.AudienceSubject},
	{Name: "auth.passkey_removed", Module: "platform", Notify: true, Emoji: "🔐", Description: "A passkey was removed.", Audience: events.AudienceSubject},
	{Name: "auth.second_factor_reset", Module: "platform", Notify: true, Emoji: "🔐", Description: "The authenticator app and passkeys were removed from the command line.", Audience: events.AudienceSubject},
	{Name: "auth.signed_out", Module: "platform", Description: "One session was ended.", Audience: events.AudienceSubject},
	{Name: "auth.signed_out_everywhere", Module: "platform", Description: "Every session was ended.", Audience: events.AudienceSubject},
	{Name: "member.language_changed", Module: "platform", Description: "A member changed the interface language.", Audience: events.AudienceSubject},
	{Name: NotificationsChangedEvent, Module: "platform", Description: "A member changed their Telegram chat or a notification rule.", Audience: events.AudienceSubject},
}

// SecuritySection is Settings → Security's lockout fields.
var SecuritySection = settings.Section{
	Name: "security", Module: "platform",
	Fields: []settings.Field{
		{Key: "security.lockout_failures", Kind: settings.Int, Default: "5", Min: 3, Max: 20},
		{Key: "security.lockout_window", Kind: settings.Duration, Default: "15m0s", Min: int64(time.Minute), Max: int64(24 * time.Hour)},
		{Key: "security.lockout_duration", Kind: settings.Duration, Default: "15m0s", Min: int64(time.Minute), Max: int64(24 * time.Hour)},
	},
}

type Member struct {
	ID                int64     `db:"id"`
	Username          string    `db:"username"`
	Language          i18n.Lang `db:"language"`
	CreatedAt         db.Time   `db:"created_at"`
	CreatedBy         string    `db:"created_by"`
	PasswordChangedAt db.Time   `db:"password_changed_at"`
	RemovedAt         db.Time   `db:"removed_at"`
	TelegramChatID    string    `db:"telegram_chat_id"`
	TelegramChatTitle string    `db:"telegram_chat_title"`
}

func (m Member) SetUp() bool   { return !m.PasswordChangedAt.IsZero() }
func (m Member) Removed() bool { return !m.RemovedAt.IsZero() }

type Session struct {
	ID         int64   `db:"id"`
	MemberID   int64   `db:"member_id"`
	CreatedAt  db.Time `db:"created_at"`
	LastSeenAt db.Time `db:"last_seen_at"`
	ExpiresAt  db.Time `db:"expires_at"`
	CreatedIP  string  `db:"created_ip"`
	LastIP     string  `db:"last_ip"`
	UserAgent  string  `db:"user_agent"`
	EndedAt    db.Time `db:"ended_at"`
	EndReason  string  `db:"end_reason"`
	Token      string  `db:"-"`
	CSRF       string  `db:"-"`
}

// Service manages member accounts, credentials, and sessions.
type Service struct {
	Params Params
	Now    func() time.Time
	Sleep  func(ctx context.Context, d time.Duration)
	Log    *slog.Logger

	db       *db.DB
	vault    *vault.Vault
	events   *events.Catalog
	settings *settings.Store

	hashes     chan struct{} // caps concurrent Argon2 calls to 2
	dummyMu    sync.Mutex
	dummy      string
	pending    *ephemeral[pendingSignIn]
	ceremonies *ephemeral[ceremony]
	rp         *webauthn.WebAuthn
}

func New(d *db.DB, v *vault.Vault, ev *events.Catalog, st *settings.Store) *Service {
	return &Service{
		Params: DefaultParams, Now: time.Now, Sleep: sleep,
		Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		db:  d, vault: v, events: ev, settings: st, hashes: make(chan struct{}, 2),
		pending:    newEphemeral[pendingSignIn](PendingTTL, maxPending),
		ceremonies: newEphemeral[ceremony](CeremonyTTL, maxCeremonies),
	}
}

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func (s *Service) now() db.Time { return db.At(s.Now()) }

func (s *Service) acquire(ctx context.Context) error {
	select {
	case s.hashes <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) hash(ctx context.Context, pw string) (string, error) {
	if err := s.acquire(ctx); err != nil {
		return "", err
	}
	defer func() { <-s.hashes }()
	return Hash(s.Params, pw)
}

func (s *Service) verify(ctx context.Context, phc, pw string) (bool, error) {
	if err := s.acquire(ctx); err != nil {
		return false, err
	}
	defer func() { <-s.hashes }()
	return Verify(phc, pw)
}

func (s *Service) dummyHash(ctx context.Context) (string, error) {
	s.dummyMu.Lock()
	defer s.dummyMu.Unlock()
	if s.dummy == "" {
		h, err := s.hash(ctx, "proxier dummy password")
		if err != nil {
			return "", err
		}
		s.dummy = h
	}
	return s.dummy, nil
}

// MemberSubject returns the event subject "member:<id>".
func MemberSubject(id int64) events.Subject {
	return events.Subject{Type: "member", ID: strconv.FormatInt(id, 10)}
}

// Handover describes a member removal's ownership transfer to Heir.
type Handover struct {
	Member, Heir           int64
	Username, HeirUsername string
}

// HandoverOf extracts a Handover from a member.removed event.
func HandoverOf(e events.Event) (Handover, bool) {
	if e.Type != "member.removed" || e.Subject.Type != "member" {
		return Handover{}, false
	}
	h := Handover{Member: SubjectMember(e.Subject)}
	switch heir := e.Payload["heir"].(type) {
	case float64:
		h.Heir = int64(heir)
	case int64:
		h.Heir = heir
	}
	h.Username, _ = e.Payload["username"].(string)
	h.HeirUsername, _ = e.Payload["heir_username"].(string)
	return h, h.Member > 0 && h.Heir > 0 && h.Heir != h.Member
}

// SubjectMember parses a member or legacy admin subject ID.
func SubjectMember(sub events.Subject) int64 {
	if sub.Type == "admin" {
		return 1
	}
	id, _ := strconv.ParseInt(sub.ID, 10, 64)
	return id
}

func (s *Service) record(ctx context.Context, tx sqlx.ExtContext, typ, actor string, subj events.Subject, payload map[string]any) error {
	_, err := s.events.Record(ctx, tx, events.Event{Time: s.now(), Type: typ, Actor: actor, Subject: subj, Payload: payload})
	return err
}

// CSRFToken derives a stateless CSRF token from sessionToken.
func (s *Service) CSRFToken(sessionToken string) string {
	return base64.RawURLEncoding.EncodeToString(s.vault.Lookup("csrf\x00" + sessionToken))
}

// CheckCSRF compares got with the session's token in constant time.
func (s *Service) CheckCSRF(sessionToken, got string) bool {
	return sessionToken != "" && got != "" && hmac.Equal([]byte(s.CSRFToken(sessionToken)), []byte(got))
}
