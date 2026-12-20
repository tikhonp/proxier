// Package auth handles members, roster, passwords, TOTP, passkeys, sessions and lockout.
package auth

import (
	"cmp"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"golang.org/x/crypto/argon2"
)

type Method string

const (
	IdleTimeout                      = 7 * 24 * time.Hour
	AbsoluteTimeout                  = 30 * 24 * time.Hour
	LastSeenEvery                    = time.Minute
	NewIPWindow                      = 30 * 24 * time.Hour
	AttemptRetention                 = 30 * 24 * time.Hour
	PendingTTL                       = 5 * time.Minute
	SetupLinkTTL                     = 24 * time.Hour
	TOTPSetupTTL                     = 15 * time.Minute
	CeremonyTTL                      = 5 * time.Minute
	MaxCodeTries                     = 5
	maxPending                       = 64
	maxCeremonies                    = 64
	MaxPasskeyName                   = 64
	MinPasswordLen                   = 12
	MaxPasswordLen                   = 1024
	FailureFloor                     = time.Second
	totpPeriod                       = 30 * time.Second
	totpDigits                       = 6
	totpSecretLen                    = 20
	saltLen                          = 16
	keyLen                           = 32
	maxMemory                        = 256 * 1024
	maxTime                          = 10
	maxThreads                       = 16
	MethodPassword            Method = "password"
	MethodPasswordCode        Method = "password+code"
	MethodPasskey             Method = "passkey"
	EndSignedOut                     = "signed_out"
	EndSignedOutEverywhere           = "signed_out_everywhere"
	EndPasswordChanged               = "password_changed"
	EndPasswordReset                 = "password_reset"
	EndSecondFactorReset             = "second_factor_reset"
	EndMemberRemoved                 = "member_removed"
	SignedInEvent                    = "auth.signed_in"
	NotificationsChangedEvent        = "member.notifications_changed"
	sessionCols                      = `id, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, user_agent, ended_at, COALESCE(end_reason, '') AS end_reason`
	memberCols                       = `id, username, language, created_at, created_by, password_changed_at, removed_at, telegram_chat_id, telegram_chat_title`
	otherMgrs                        = `FROM members m JOIN member_access a ON a.member_id = m.id WHERE a.area = 'settings' AND a.level = 'manage' AND m.removed_at IS NULL AND m.password_hash IS NOT NULL AND m.id != ?`
)

var (
	ErrMembersExist        = errors.New("auth: a member already exists")
	ErrNoMember            = errors.New("auth: no such member")
	ErrWrongCredentials    = errors.New("auth: wrong username or password")
	ErrPasswordTooShort    = errors.New("auth: password shorter than 12 characters")
	ErrPasswordTooLong     = errors.New("auth: password too long")
	ErrNoSession           = errors.New("auth: no session")
	ErrSignInExpired       = errors.New("auth: the sign-in ran out; start again")
	ErrUsernameLength      = errors.New("auth: a username is 1 to 64 characters")
	ErrUsernameTaken       = errors.New("auth: the username is taken")
	ErrOwnAccess           = errors.New("auth: a member can't change their own access")
	ErrLastSettingsManager = errors.New("auth: the last member who manages Settings")
	ErrNotAllowed          = errors.New("auth: needs settings: manage")
	ErrSetupLink           = errors.New("auth: the setup link is unknown, used or expired")
	ErrAlreadySetUp        = errors.New("auth: the member has finished setup")
	ErrTOTPOn              = errors.New("auth: the authenticator app is already on")
	ErrTOTPOff             = errors.New("auth: the authenticator app is off")
	ErrWrongCode           = errors.New("auth: wrong code")
	ErrSetupExpired        = errors.New("auth: the authenticator app setup ran out; start again")
	ErrSetupInvalid        = errors.New("auth: the authenticator app setup is not of this session")
	ErrPasskeysOff         = errors.New("auth: passkeys are not set up on this server")
	ErrCeremonyExpired     = errors.New("auth: the passkey request ran out; try again")
	ErrPasskeyRejected     = errors.New("auth: the passkey was not accepted")
	ErrPasskeyName         = errors.New("auth: a passkey name is 1 to 64 characters")
	ErrNoPasskey           = errors.New("auth: no such passkey")
	errBadHash             = errors.New("auth: malformed password hash")
	b32                    = base32.StdEncoding.WithPadding(base32.NoPadding)
	DefaultParams          = Params{Memory: 64 * 1024, Time: 3, Threads: 4}
	Events                 = []events.Type{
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
	SecuritySection = settings.Section{
		Name: "security", Module: "platform",
		Fields: []settings.Field{
			{Key: "security.lockout_failures", Kind: settings.Int, Default: "5", Min: 3, Max: 20},
			{Key: "security.lockout_window", Kind: settings.Duration, Default: "15m0s", Min: int64(time.Minute), Max: int64(24 * time.Hour)},
			{Key: "security.lockout_duration", Kind: settings.Duration, Default: "15m0s", Min: int64(time.Minute), Max: int64(24 * time.Hour)},
		},
	}
)

type LockedError struct {
	Until time.Time
	For   time.Duration
}
type ExpiredError struct{ Reason string }
type OverreachError struct{ Areas []access.Area }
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
type SignInResult struct {
	Session Session
	NewIP   bool
	Pending string
}
type Params struct {
	Memory, Time uint32
	Threads      uint8
}
type Handover struct {
	Member, Heir           int64
	Username, HeirUsername string
}
type SecondFactorReset struct {
	TOTP               bool
	Passkeys, Sessions int
}
type RosterEntry struct {
	Member
	Grant        access.Grant
	SetupExpires db.Time
}
type PendingMember struct {
	MemberID int64   `db:"member_id"`
	Username string  `db:"username"`
	Expires  db.Time `db:"expires_at"`
}
type Removal struct {
	Username string
	Heir     int64
	Sessions int
}
type TOTPSetup struct{ Secret, URI, Token string }
type Passkey struct {
	ID         int64   `db:"id"`
	Name       string  `db:"name"`
	CreatedAt  db.Time `db:"created_at"`
	LastUsedAt db.Time `db:"last_used_at"`
	Synced     bool    `db:"-"`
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
type ceremony struct {
	session int64
	name    string
	data    webauthn.SessionData
}
type webauthnUser struct {
	Member int64  `db:"id"`
	ID     []byte `db:"webauthn_user_id"`
	Name   string `db:"username"`
	creds  []webauthn.Credential
}

func (e *LockedError) Error() string  { return "auth: too many attempts" }
func (e *ExpiredError) Error() string { return "auth: session expired (" + e.Reason + ")" }
func (e *OverreachError) Error() string {
	return fmt.Sprintf("auth: a level above your own in %v", e.Areas)
}
func (m Member) SetUp() bool                                      { return !m.PasswordChangedAt.IsZero() }
func (m Member) Removed() bool                                    { return !m.RemovedAt.IsZero() }
func (u webauthnUser) WebAuthnID() []byte                         { return u.ID }
func (u webauthnUser) WebAuthnName() string                       { return u.Name }
func (u webauthnUser) WebAuthnDisplayName() string                { return u.Name }
func (u webauthnUser) WebAuthnCredentials() []webauthn.Credential { return u.creds }

type Service struct {
	Params     Params
	Now        func() time.Time
	Sleep      func(ctx context.Context, d time.Duration)
	Log        *slog.Logger
	db         *db.DB
	vault      *vault.Vault
	events     *events.Catalog
	settings   *settings.Store
	hashes     chan struct{}
	dummyMu    sync.Mutex
	dummy      string
	pending    ephemeral[pendingSignIn]
	ceremonies ephemeral[ceremony]
	rp         *webauthn.WebAuthn
}

func New(d *db.DB, v *vault.Vault, ev *events.Catalog, st *settings.Store) *Service {
	return &Service{
		Params: DefaultParams, Now: time.Now, Sleep: sleep, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
		db: d, vault: v, events: ev, settings: st, hashes: make(chan struct{}, 2),
		pending:    ephemeral[pendingSignIn]{ttl: PendingTTL, max: maxPending, items: map[string]ephemeralItem[pendingSignIn]{}},
		ceremonies: ephemeral[ceremony]{ttl: CeremonyTTL, max: maxCeremonies, items: map[string]ephemeralItem[ceremony]{}},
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

type txRun struct {
	s   *Service
	ctx context.Context
	tx  *sqlx.Tx
	err error
}

func (s *Service) now() db.Time { return db.At(s.Now()) }
func (s *Service) write(ctx context.Context, fn func(*txRun)) error {
	return s.db.Write(ctx, func(tx *sqlx.Tx) error { x := txRun{s, ctx, tx, nil}; fn(&x); return x.err })
}
func (s *Service) authedWrite(ctx context.Context, member int64, pw string, fn func(*txRun)) error {
	if err := s.checkCurrentPassword(ctx, member, pw); err != nil {
		return err
	}
	return s.write(ctx, fn)
}
func (r *txRun) exec(q string, args ...any) {
	if r.err == nil {
		r.err = db.Exec(r.ctx, r.tx, q, args...)
	}
}
func (r *txRun) do(fn func() error) {
	if r.err == nil {
		r.err = fn()
	}
}
func (r *txRun) insert(q string, args ...any) int64 {
	if r.err != nil {
		return 0
	}
	id, err := db.Insert(r.ctx, r.tx, q, args...)
	r.err = err
	return id
}
func (r *txRun) require(want bool, fail error, q string, args ...any) {
	if r.err != nil {
		return
	}
	if ok, err := db.Exists(r.ctx, r.tx, q, args...); err != nil || ok != want {
		r.err = cmp.Or(err, fail)
	}
}
func (r *txRun) changed(fail error, q string, args ...any) {
	if r.err != nil {
		return
	}
	if ok, err := db.ExecChanged(r.ctx, r.tx, q, args...); err != nil || !ok {
		r.err = cmp.Or(err, fail)
	}
}
func (r *txRun) record(typ, actor string, subj events.Subject, payload map[string]any) {
	r.do(func() error { return r.s.record(r.ctx, r.tx, typ, actor, subj, payload) })
}
func (r *txRun) grant(memberID int64) (g access.Grant) {
	if r.err == nil {
		g, r.err = readGrant(r.ctx, r.tx, memberID)
	}
	return g
}
func txGet[T any](r *txRun, notFound error, q string, args ...any) (v T) {
	if r.err != nil {
		return v
	}
	v, err := db.Get[T](r.ctx, r.tx, q, args...)
	if errors.Is(err, db.ErrNotFound) && notFound != nil {
		err = notFound
	}
	r.err = err
	return v
}

func (s *Service) withHashSlot(ctx context.Context, fn func() error) error {
	select {
	case s.hashes <- struct{}{}:
		defer func() { <-s.hashes }()
		return fn()
	case <-ctx.Done():
		return ctx.Err()
	}
}
func (s *Service) hash(ctx context.Context, pw string) (string, error) {
	var h string
	err := s.withHashSlot(ctx, func() error {
		var err error
		h, err = Hash(s.Params, pw)
		return err
	})
	return h, err
}
func (s *Service) verify(ctx context.Context, phc, pw string) (bool, error) {
	var ok bool
	err := s.withHashSlot(ctx, func() error {
		var err error
		ok, err = Verify(phc, pw)
		return err
	})
	return ok, err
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
func (s *Service) checkCurrentPassword(ctx context.Context, member int64, password string) error {
	phc, err := db.Get[string](ctx, s.db.R, `SELECT password_hash FROM members WHERE id = ? AND removed_at IS NULL AND password_hash IS NOT NULL`, member)
	if err != nil {
		return mapNoMember(err)
	}
	if ok, err := s.verify(ctx, phc, password); err != nil || !ok {
		return cmp.Or(err, ErrWrongCredentials)
	}
	return nil
}

func MemberSubject(id int64) events.Subject {
	return events.Subject{Type: "member", ID: strconv.FormatInt(id, 10)}
}
func SubjectMember(sub events.Subject) int64 {
	if sub.Type == "admin" {
		return 1
	}
	id, _ := strconv.ParseInt(sub.ID, 10, 64)
	return id
}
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
func (s *Service) record(ctx context.Context, tx sqlx.ExtContext, typ, actor string, subj events.Subject, payload map[string]any) error {
	_, err := s.events.Record(ctx, tx, events.Event{Time: s.now(), Type: typ, Actor: actor, Subject: subj, Payload: payload})
	return err
}
func (s *Service) CSRFToken(sessionToken string) string {
	return base64.RawURLEncoding.EncodeToString(s.vault.Lookup("csrf\x00" + sessionToken))
}
func (s *Service) CheckCSRF(sessionToken, got string) bool {
	return sessionToken != "" && got != "" && hmac.Equal([]byte(s.CSRFToken(sessionToken)), []byte(got))
}
func mapNoMember(err error) error {
	if errors.Is(err, db.ErrNotFound) {
		return ErrNoMember
	}
	return err
}
func checkUsername(u string) (string, error) {
	if u = strings.TrimSpace(u); u == "" || utf8.RuneCountInString(u) > 64 {
		return "", ErrUsernameLength
	}
	return u, nil
}
func checkPassword(pw string) error {
	if utf8.RuneCountInString(pw) < MinPasswordLen {
		return ErrPasswordTooShort
	}
	if len(pw) > MaxPasswordLen {
		return ErrPasswordTooLong
	}
	return nil
}

func Hash(p Params, password string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", fmt.Errorf("auth: salt: %w", err)
	}
	key := argon2.IDKey([]byte(password), salt, p.Time, p.Memory, p.Threads, keyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, p.Memory, p.Time, p.Threads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}
func Verify(phc, password string) (bool, error) {
	parts := strings.Split(phc, "$")
	if len(parts) != 6 || parts[0] != "" || parts[1] != "argon2id" {
		return false, errBadHash
	}
	var version int
	var m, t, threads uint32
	_, e1 := fmt.Sscanf(parts[2], "v=%d", &version)
	_, e2 := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &threads)
	salt, e3 := base64.RawStdEncoding.DecodeString(parts[4])
	want, e4 := base64.RawStdEncoding.DecodeString(parts[5])
	if e1 != nil || version != argon2.Version || e2 != nil || e3 != nil || e4 != nil ||
		m == 0 || m > maxMemory || t == 0 || t > maxTime || threads == 0 || threads > maxThreads || len(salt) == 0 || len(want) == 0 {
		return false, errBadHash
	}
	return subtle.ConstantTimeCompare(argon2.IDKey([]byte(password), salt, t, m, uint8(threads), uint32(len(want))), want) == 1, nil
}

func (s *Service) rules(ctx context.Context) (r lockoutRules, err error) {
	var n int64
	if n, err = s.settings.GetInt(ctx, "security.lockout_failures"); err == nil {
		r.failures = int(n)
		if r.window, err = s.settings.GetDuration(ctx, "security.lockout_window"); err == nil {
			r.duration, err = s.settings.GetDuration(ctx, "security.lockout_duration")
		}
	}
	return r, err
}
func (r lockoutRules) lockedUntil(ctx context.Context, q sqlx.QueryerContext, ip string, now time.Time) (time.Time, error) {
	times, err := db.Select[db.Time](ctx, q, `SELECT time FROM sign_in_attempts WHERE ip = ? AND success = 0 AND time > COALESCE((SELECT MAX(time) FROM sign_in_attempts WHERE ip = ? AND success = 1), '') ORDER BY time DESC LIMIT ?`, ip, ip, r.failures)
	if err != nil {
		return time.Time{}, fmt.Errorf("auth: lockout: %w", err)
	}
	if len(times) < r.failures || times[0].Sub(times[len(times)-1].Time) > r.window {
		return time.Time{}, nil
	}
	if until := times[0].Add(r.duration); until.After(now) {
		return until, nil
	}
	return time.Time{}, nil
}
func (s *Service) gate(ctx context.Context, ip string, start time.Time) (lockoutRules, error) {
	rules, err := s.rules(ctx)
	if err != nil {
		return rules, err
	}
	if until, err := rules.lockedUntil(ctx, s.db.R, ip, start); err != nil || !until.IsZero() {
		return rules, cmp.Or(err, error(&LockedError{Until: until, For: until.Sub(start)}))
	}
	return rules, nil
}
func (s *Service) fail(ctx context.Context, rules lockoutRules, start time.Time, ip string, member int64, payload map[string]any) error {
	payload["ip"] = ip
	if err := s.write(ctx, func(x *txRun) {
		now := s.now()
		x.exec(`INSERT INTO sign_in_attempts (ip, time, success, member_id) VALUES (?, ?, 0, ?)`, ip, now, db.Nullable(member))
		x.record("auth.sign_in_failed", "system", events.Subject{}, payload)
		x.do(func() error {
			until, err := rules.lockedUntil(ctx, x.tx, ip, now.Time)
			if err != nil || until.IsZero() {
				return err
			}
			return s.record(ctx, x.tx, "auth.locked", "system", events.Subject{}, map[string]any{"ip": ip, "failures": rules.failures, "minutes": int(rules.duration.Minutes())})
		})
	}); err != nil {
		return err
	}
	if rest := FailureFloor - s.Now().Sub(start); rest > 0 {
		s.Sleep(ctx, rest)
	}
	return nil
}

func (s *Service) SignIn(ctx context.Context, username, password, ip, userAgent string) (res SignInResult, err error) {
	start := s.Now()
	rules, err := s.gate(ctx, ip, start)
	if err != nil {
		return res, err
	}
	cred, known, err := db.GetOpt[struct {
		ID   int64  `db:"id"`
		Hash string `db:"password_hash"`
	}](ctx, s.db.R, `SELECT id, password_hash FROM members WHERE username = ? AND removed_at IS NULL AND password_hash IS NOT NULL`, username)
	if err != nil {
		return res, err
	}
	phc := cred.Hash
	if !known {
		if phc, err = s.dummyHash(ctx); err != nil {
			return res, err
		}
	}
	if ok, err := s.verify(ctx, phc, password); err != nil {
		return res, err
	} else if !ok || !known {
		return res, cmp.Or(s.fail(ctx, rules, start, ip, cred.ID, map[string]any{"username_tried": username[:min(len(username), 64)]}), ErrWrongCredentials)
	}
	if on, err := s.TOTPEnabled(ctx, cred.ID); err != nil {
		return res, err
	} else if on {
		return SignInResult{Pending: s.pending.put(s.Now(), pendingSignIn{member: cred.ID, ip: ip})}, nil
	}
	err = s.write(ctx, func(x *txRun) { res = s.createSessionTx(x, cred.ID, ip, userAgent, MethodPassword) })
	return res, err
}
func (s *Service) SignInCode(ctx context.Context, pending, code, ip, userAgent string) (res SignInResult, err error) {
	start := s.Now()
	rules, err := s.gate(ctx, ip, start)
	if err != nil {
		return res, err
	}
	p, expires, ok := s.pending.take(pending, start)
	if !ok || p.ip != ip {
		return res, ErrSignInExpired
	}
	err = s.write(ctx, func(x *txRun) {
		r, on, err := db.GetOpt[struct {
			Secret []byte `db:"secret"`
			Last   int64  `db:"last_step"`
		}](ctx, x.tx, `SELECT secret, last_step FROM totp WHERE member_id = ?`, p.member)
		if err != nil || !on {
			x.err = cmp.Or(err, ErrSignInExpired)
			return
		}
		secret, err := s.vault.Open(r.Secret, totpAAD(p.member))
		if err != nil {
			x.err = fmt.Errorf("auth: open the authenticator app secret: %w", err)
			return
		}
		step, ok := matchTOTP(secret, code, start, r.Last)
		if !ok {
			x.err = ErrWrongCode
			return
		}
		x.exec(`UPDATE totp SET last_step = ? WHERE member_id = ?`, step, p.member)
		res = s.createSessionTx(x, p.member, ip, userAgent, MethodPasswordCode)
	})
	if !errors.Is(err, ErrWrongCode) {
		return res, err
	}
	if p.tries+1 < MaxCodeTries {
		s.pending.putAt(pending, pendingSignIn{member: p.member, ip: ip, tries: p.tries + 1}, expires, start)
	}
	return SignInResult{}, cmp.Or(s.fail(ctx, rules, start, ip, p.member, map[string]any{"stage": "code"}), ErrWrongCode)
}
func (s *Service) createSessionTx(x *txRun, member int64, ip, userAgent string, m Method) SignInResult {
	if x.err != nil {
		return SignInResult{}
	}
	userAgent = userAgent[:min(len(userAgent), 512)]
	token, now := vault.NewToken(), s.now()
	seen, err := db.Exists(x.ctx, x.tx, `SELECT COUNT(*) FROM sign_in_attempts WHERE ip = ? AND member_id = ? AND success = 1 AND time > ?`, ip, member, db.At(now.Add(-NewIPWindow)))
	exp := db.At(now.Add(AbsoluteTimeout))
	x.err = err
	x.exec(`DELETE FROM sign_in_attempts WHERE time < ?`, db.At(now.Add(-AttemptRetention)))
	x.exec(`INSERT INTO sign_in_attempts (ip, time, success, member_id) VALUES (?, ?, 1, ?)`, ip, now, member)
	id := x.insert(`INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, user_agent) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		s.vault.Lookup(token), member, now, now, exp, ip, ip, userAgent)
	res := SignInResult{NewIP: !seen, Session: Session{ID: id, MemberID: member, CreatedAt: now, LastSeenAt: now, ExpiresAt: exp, CreatedIP: ip, LastIP: ip, UserAgent: userAgent, Token: token, CSRF: s.CSRFToken(token)}}
	x.record(SignedInEvent, events.MemberActor(member), MemberSubject(member), map[string]any{"ip": ip, "user_agent": userAgent, "new_ip": res.NewIP, "method": string(m)})
	return res
}

func expiry(s Session, now time.Time) string {
	switch {
	case !now.Before(s.ExpiresAt.Time):
		return "absolute"
	case !now.Before(s.LastSeenAt.Add(IdleTimeout)):
		return "idle"
	}
	return ""
}
func (s *Service) Authenticate(ctx context.Context, token, ip string) (Session, error) {
	if token == "" {
		return Session{}, ErrNoSession
	}
	out, err := db.Get[Session](ctx, s.db.R, `SELECT `+sessionCols+` FROM sessions WHERE token_hash = ? AND ended_at IS NULL`, s.vault.Lookup(token))
	if err != nil {
		if errors.Is(err, db.ErrNotFound) {
			return Session{}, ErrNoSession
		}
		return Session{}, err
	}
	now := s.Now()
	if why := expiry(out, now); why != "" {
		return Session{}, &ExpiredError{Reason: why}
	}
	if now.Sub(out.LastSeenAt.Time) >= LastSeenEvery {
		if err := s.write(ctx, func(x *txRun) {
			x.exec(`UPDATE sessions SET last_seen_at = ?, last_ip = ? WHERE id = ?`, db.At(now), ip, out.ID)
		}); err != nil {
			s.Log.Warn("session last seen", "error", err)
		} else {
			out.LastSeenAt, out.LastIP = db.At(now), ip
		}
	}
	out.Token, out.CSRF = token, s.CSRFToken(token)
	return out, nil
}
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
func (s *Service) RecentEnded(ctx context.Context, memberID int64, limit int) ([]Session, error) {
	return db.Select[Session](ctx, s.db.R, `SELECT `+sessionCols+` FROM sessions WHERE member_id = ? AND ended_at IS NOT NULL ORDER BY ended_at DESC, id DESC LIMIT ?`, memberID, limit)
}
func (s *Service) SignOut(ctx context.Context, memberID, sessionID int64, by string) error {
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		if ok, err := db.ExecChanged(ctx, tx, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE id = ? AND member_id = ? AND ended_at IS NULL`, s.now(), EndSignedOut, sessionID, memberID); err != nil || !ok {
			return err
		}
		return s.record(ctx, tx, "auth.signed_out", events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"session": sessionID, "by": by})
	})
}
func (s *Service) endLive(x *txRun, memberID int64, reason string, keep int64) (int, error) {
	if x.err != nil {
		return 0, x.err
	}
	now := s.Now()
	n, err := db.ExecAffected(x.ctx, x.tx, `UPDATE sessions SET ended_at = ?, end_reason = ? WHERE member_id = ? AND ended_at IS NULL AND id != ? AND expires_at > ? AND last_seen_at > ?`,
		db.At(now), reason, memberID, keep, db.At(now), db.At(now.Add(-IdleTimeout)))
	x.err = err
	return int(n), err
}
func (s *Service) SignOutEverywhere(ctx context.Context, memberID int64) (int, error) {
	var n int
	err := s.write(ctx, func(x *txRun) {
		if n, _ = s.endLive(x, memberID, EndSignedOutEverywhere, 0); n > 0 {
			x.record("auth.signed_out_everywhere", events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"sessions": n})
		}
	})
	return n, err
}

func (s *Service) HasMembers(ctx context.Context) (bool, error) {
	return db.Exists(ctx, s.db.R, `SELECT COUNT(*) FROM members`)
}
func (s *Service) Member(ctx context.Context, id int64) (Member, error) {
	m, err := db.Get[Member](ctx, s.db.R, `SELECT `+memberCols+` FROM members WHERE id = ?`, id)
	return m, mapNoMember(err)
}
func (s *Service) MemberByUsername(ctx context.Context, username string) (Member, error) {
	m, err := db.Get[Member](ctx, s.db.R, `SELECT `+memberCols+` FROM members WHERE username = ? AND removed_at IS NULL`, username)
	return m, mapNoMember(err)
}
func (s *Service) Usernames(ctx context.Context) (map[int64]string, error) {
	return db.SelectMap[int64, string](ctx, s.db.R, `SELECT id AS k, username AS v FROM members`)
}
func (s *Service) Grant(ctx context.Context, memberID int64) (access.Grant, error) {
	return readGrant(ctx, s.db.R, memberID)
}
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

func (s *Service) CreateFirstMember(ctx context.Context, username, password string) error {
	username, err := checkUsername(username)
	if err != nil {
		return err
	}
	if err := checkPassword(password); err != nil {
		return err
	}
	if ok, err := s.HasMembers(ctx); err != nil || ok {
		return cmp.Or(err, ErrMembersExist)
	}
	lang, err := s.settings.Get(ctx, "general.language")
	if err != nil {
		return err
	}
	phc, err := s.hash(ctx, password)
	if err != nil {
		return err
	}
	return s.write(ctx, func(x *txRun) {
		x.require(false, ErrMembersExist, `SELECT COUNT(*) FROM members`)
		now, owner := s.now(), access.PresetOwner.Grant()
		id := x.insert(`INSERT INTO members (username, password_hash, language, webauthn_user_id, created_at, created_by, password_changed_at) VALUES (?, ?, ?, randomblob(32), ?, ?, ?)`,
			username, phc, lang, now, events.ActorCLI, now)
		writeGrant(x, id, owner)
		x.record("member.added", events.ActorCLI, MemberSubject(id), map[string]any{"username": username, "access": grantLabel(owner)})
	})
}
func (s *Service) updatePassword(ctx context.Context, memberID int64, password, endReason string, keepSession int64, actor, via string) (int, error) {
	if err := checkPassword(password); err != nil {
		return 0, err
	}
	phc, err := s.hash(ctx, password)
	if err != nil {
		return 0, err
	}
	var ended int
	err = s.write(ctx, func(x *txRun) {
		x.exec(`UPDATE members SET password_hash = ?, password_changed_at = ? WHERE id = ?`, phc, s.now(), memberID)
		ended, _ = s.endLive(x, memberID, endReason, keepSession)
		x.record("auth.password_changed", actor, MemberSubject(memberID), map[string]any{"via": via})
	})
	return ended, err
}
func (s *Service) ResetPassword(ctx context.Context, memberID int64, password string) (int, error) {
	if _, err := s.Member(ctx, memberID); err != nil {
		return 0, err
	}
	return s.updatePassword(ctx, memberID, password, EndPasswordReset, 0, events.ActorCLI, "cli")
}
func (s *Service) ChangePassword(ctx context.Context, sess Session, old, new string) error {
	if err := s.checkCurrentPassword(ctx, sess.MemberID, old); err != nil {
		return err
	}
	_, err := s.updatePassword(ctx, sess.MemberID, new, EndPasswordChanged, sess.ID, events.MemberActor(sess.MemberID), "ui")
	return err
}
func (s *Service) ResetSecondFactor(ctx context.Context, memberID int64) (SecondFactorReset, error) {
	var r SecondFactorReset
	if _, err := s.Member(ctx, memberID); err != nil {
		return r, err
	}
	err := s.write(ctx, func(x *txRun) {
		x.do(func() error {
			var err error
			r.TOTP, err = db.ExecChanged(ctx, x.tx, `DELETE FROM totp WHERE member_id = ?`, memberID)
			return err
		})
		x.do(func() error {
			n, err := db.ExecAffected(ctx, x.tx, `DELETE FROM passkeys WHERE member_id = ?`, memberID)
			r.Passkeys = int(n)
			return err
		})
		if r.Sessions, _ = s.endLive(x, memberID, EndSecondFactorReset, 0); r != (SecondFactorReset{}) {
			x.record("auth.second_factor_reset", events.ActorCLI, MemberSubject(memberID), map[string]any{"via": "cli", "totp": r.TOTP, "passkeys": r.Passkeys, "sessions": r.Sessions})
		}
	})
	return r, err
}
func (s *Service) SetLanguage(ctx context.Context, memberID int64, l i18n.Lang) error {
	if !l.Valid() {
		return errors.New("auth: unsupported language")
	}
	return s.write(ctx, func(x *txRun) {
		if from := txGet[string](x, ErrNoMember, `SELECT language FROM members WHERE id = ?`, memberID); x.err == nil && from != string(l) {
			x.exec(`UPDATE members SET language = ? WHERE id = ?`, string(l), memberID)
			x.record("member.language_changed", events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"from": from, "to": string(l)})
		}
	})
}
func (s *Service) SetTelegramChat(ctx context.Context, memberID int64, chatID, title string) error {
	if len(chatID) > 64 || len(title) > 128 {
		return errors.New("auth: a chat ID is at most 64 bytes and its title 128")
	}
	if chatID == "" {
		title = ""
	}
	return s.write(ctx, func(x *txRun) {
		cur := txGet[struct {
			ID    string `db:"telegram_chat_id"`
			Title string `db:"telegram_chat_title"`
		}](x, ErrNoMember, `SELECT telegram_chat_id, telegram_chat_title FROM members WHERE id = ? AND removed_at IS NULL`, memberID)
		if x.err == nil && (cur.ID != chatID || cur.Title != title) {
			x.exec(`UPDATE members SET telegram_chat_id = ?, telegram_chat_title = ? WHERE id = ?`, chatID, title, memberID)
			x.record(NotificationsChangedEvent, events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"keys": "telegram.chat"})
		}
	})
}

func loadGrants(ctx context.Context, q sqlx.QueryerContext, where string, args ...any) (map[int64]access.Grant, error) {
	rows, err := db.Select[struct {
		MemberID int64  `db:"member_id"`
		Area     string `db:"area"`
		Level    string `db:"level"`
	}](ctx, q, `SELECT member_id, area, level FROM member_access `+where, args...)
	if err != nil {
		return nil, err
	}
	out := map[int64]access.Grant{}
	for _, r := range rows {
		a, err := access.ParseArea(r.Area)
		if err != nil {
			return nil, err
		}
		l, err := access.ParseLevel(a, r.Level)
		if err != nil {
			return nil, err
		}
		out[r.MemberID] = out[r.MemberID].With(a, l)
	}
	return out, nil
}
func readGrant(ctx context.Context, q sqlx.QueryerContext, memberID int64) (access.Grant, error) {
	m, err := loadGrants(ctx, q, `WHERE member_id = ?`, memberID)
	return m[memberID], err
}
func writeGrant(x *txRun, memberID int64, g access.Grant) {
	x.exec(`DELETE FROM member_access WHERE member_id = ?`, memberID)
	for _, a := range access.Areas() {
		if l := g.Level(a); l != access.LevelNone {
			x.exec(`INSERT INTO member_access (member_id, area, level) VALUES (?, ?, ?)`, memberID, string(a), string(l))
		}
	}
}
func grantLabel(g access.Grant) string { return cmp.Or(string(access.PresetOf(g)), g.String()) }

func (s *Service) Roster(ctx context.Context) ([]RosterEntry, error) {
	members, err := db.Select[Member](ctx, s.db.R, `SELECT `+memberCols+` FROM members ORDER BY id`)
	if err != nil {
		return nil, err
	}
	expires, err := db.SelectMap[int64, db.Time](ctx, s.db.R, `SELECT member_id AS k, expires_at AS v FROM member_setup_links WHERE ended_at IS NULL`)
	if err != nil {
		return nil, err
	}
	grants, err := loadGrants(ctx, s.db.R, "")
	if err != nil {
		return nil, err
	}
	out := make([]RosterEntry, len(members))
	for i, m := range members {
		out[i] = RosterEntry{Member: m, Grant: grants[m.ID], SetupExpires: expires[m.ID]}
	}
	return out, nil
}
func (s *Service) asSettingsManager(ctx context.Context, by int64, fn func(x *txRun, mine access.Grant)) error {
	return s.write(ctx, func(x *txRun) {
		x.require(true, ErrNotAllowed, `SELECT COUNT(*) FROM members WHERE id = ? AND removed_at IS NULL AND password_hash IS NOT NULL`, by)
		mine := x.grant(by)
		if x.err == nil && !mine.Can(access.Settings, access.LevelManage) {
			x.err = ErrNotAllowed
		}
		if x.err == nil {
			fn(x, mine)
		}
	})
}
func (s *Service) AddMember(ctx context.Context, by Session, password, username string, g access.Grant) (int64, string, error) {
	var err error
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
	var id int64
	var token string
	err = s.asSettingsManager(ctx, by.MemberID, func(x *txRun, mine access.Grant) {
		if over := access.Overreach(mine, access.Grant{}, g); len(over) > 0 {
			x.err = &OverreachError{Areas: over}
			return
		}
		x.require(false, ErrUsernameTaken, `SELECT COUNT(*) FROM members WHERE username = ? AND removed_at IS NULL`, username)
		actor := events.MemberActor(by.MemberID)
		id = x.insert(`INSERT INTO members (username, language, webauthn_user_id, created_at, created_by) VALUES (?, ?, randomblob(32), ?, ?)`, username, lang, s.now(), actor)
		writeGrant(x, id, g)
		x.record("member.added", actor, MemberSubject(id), map[string]any{"username": username, "access": grantLabel(g)})
		token = s.newSetupLink(x, id, username, actor)
	})
	return id, token, err
}
func (s *Service) NewSetupLink(ctx context.Context, by Session, password string, memberID int64) (string, error) {
	if err := s.checkCurrentPassword(ctx, by.MemberID, password); err != nil {
		return "", err
	}
	var token string
	err := s.asSettingsManager(ctx, by.MemberID, func(x *txRun, _ access.Grant) {
		m := txGet[Member](x, ErrNoMember, `SELECT `+memberCols+` FROM members WHERE id = ? AND removed_at IS NULL`, memberID)
		if x.err == nil && m.SetUp() {
			x.err = ErrAlreadySetUp
		}
		x.exec(`UPDATE member_setup_links SET ended_at = ?, end_reason = 'replaced', token = NULL WHERE member_id = ? AND ended_at IS NULL`, s.now(), memberID)
		token = s.newSetupLink(x, memberID, m.Username, events.MemberActor(by.MemberID))
	})
	return token, err
}

func setupLookup(v *vault.Vault, token string) []byte { return v.Lookup("setup\x00" + token) }
func setupLinkAAD(id int64) string                    { return "setup_link:" + strconv.FormatInt(id, 10) + ":token" }
func (s *Service) newSetupLink(x *txRun, memberID int64, username, actor string) string {
	if x.err != nil {
		return ""
	}
	token, now := vault.NewToken(), s.Now()
	expires := db.At(now.Add(SetupLinkTTL))
	id := x.insert(`INSERT INTO member_setup_links (member_id, token_lookup, created_at, created_by, expires_at) VALUES (?, ?, ?, ?, ?)`,
		memberID, setupLookup(s.vault, token), db.At(now), actor, expires)
	if x.err != nil {
		return ""
	}
	x.exec(`UPDATE member_setup_links SET token = ? WHERE id = ?`, s.vault.SealString(token, setupLinkAAD(id)), id)
	x.record("member.setup_link_created", actor, MemberSubject(memberID), map[string]any{"username": username, "expires": expires.Format(db.TimeLayout)})
	if x.err != nil {
		return ""
	}
	return token
}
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
func (s *Service) setupLinkTx(ctx context.Context, q sqlx.QueryerContext, token string) (PendingMember, int64, error) {
	r, ok, err := db.GetOpt[struct {
		ID int64 `db:"id"`
		PendingMember
	}](ctx, q, `SELECT l.id, l.member_id, m.username, l.expires_at FROM member_setup_links l JOIN members m ON m.id = l.member_id
		WHERE l.token_lookup = ? AND l.ended_at IS NULL AND m.removed_at IS NULL AND m.password_hash IS NULL`, setupLookup(s.vault, token))
	if err != nil || !ok || !s.Now().Before(r.Expires.Time) {
		return PendingMember{}, 0, cmp.Or(err, ErrSetupLink)
	}
	return r.PendingMember, r.ID, nil
}
func (s *Service) SetupLink(ctx context.Context, token string) (PendingMember, error) {
	if token == "" {
		return PendingMember{}, ErrSetupLink
	}
	inv, _, err := s.setupLinkTx(ctx, s.db.R, token)
	return inv, err
}
func (s *Service) CompleteSetup(ctx context.Context, token, password string, lang i18n.Lang, ip, userAgent string) (res SignInResult, err error) {
	if err = checkPassword(password); err != nil {
		return res, err
	}
	if !lang.Valid() {
		lang = i18n.EN
	}
	if _, err = s.SetupLink(ctx, token); err != nil {
		return res, err
	}
	phc, err := s.hash(ctx, password)
	if err != nil {
		return res, err
	}
	err = s.write(ctx, func(x *txRun) {
		inv, linkID, err := s.setupLinkTx(ctx, x.tx, token)
		x.err = err
		x.exec(`UPDATE members SET password_hash = ?, password_changed_at = ?, language = ? WHERE id = ?`, phc, s.now(), string(lang), inv.MemberID)
		x.exec(`UPDATE member_setup_links SET ended_at = ?, end_reason = 'used', token = NULL WHERE id = ?`, s.now(), linkID)
		x.record("member.setup_completed", events.MemberActor(inv.MemberID), MemberSubject(inv.MemberID), map[string]any{"username": inv.Username})
		res = s.createSessionTx(x, inv.MemberID, ip, userAgent, MethodPassword)
	})
	return res, err
}
func (s *Service) SetAccess(ctx context.Context, by, memberID int64, g access.Grant) error {
	if by == memberID {
		return ErrOwnAccess
	}
	return s.asSettingsManager(ctx, by, func(x *txRun, mine access.Grant) {
		m := txGet[Member](x, ErrNoMember, `SELECT `+memberCols+` FROM members WHERE id = ? AND removed_at IS NULL`, memberID)
		from := x.grant(memberID)
		if x.err != nil || from == g {
			return
		}
		if over := access.Overreach(mine, from, g); len(over) > 0 {
			x.err = &OverreachError{Areas: over}
			return
		}
		if m.SetUp() && from.Can(access.Settings, access.LevelManage) && !g.Can(access.Settings, access.LevelManage) {
			x.require(true, ErrLastSettingsManager, `SELECT COUNT(*) `+otherMgrs, memberID)
		}
		writeGrant(x, memberID, g)
		x.record("member.access_changed", events.MemberActor(by), MemberSubject(memberID),
			map[string]any{"username": m.Username, "changes": strings.Join(access.Changes(from, g), ", "), "access": grantLabel(g)})
	})
}
func (s *Service) RemoveMember(ctx context.Context, by, memberID int64) (Removal, error) {
	var r Removal
	err := s.asSettingsManager(ctx, by, func(x *txRun, _ access.Grant) {
		m := txGet[Member](x, ErrNoMember, `SELECT `+memberCols+` FROM members WHERE id = ? AND removed_at IS NULL`, memberID)
		r.Username = m.Username
		if g := x.grant(memberID); x.err == nil && m.SetUp() && g.Can(access.Settings, access.LevelManage) {
			x.require(true, ErrLastSettingsManager, `SELECT COUNT(*) `+otherMgrs, memberID)
		}
		r.Heir = by
		if by == memberID {
			r.Heir = txGet[int64](x, nil, `SELECT m.id `+otherMgrs+` ORDER BY m.id LIMIT 1`, memberID)
		}
		heir := txGet[Member](x, ErrNoMember, `SELECT `+memberCols+` FROM members WHERE id = ?`, r.Heir)
		actor := events.MemberActor(by)
		x.exec(`UPDATE members SET removed_at = ?, removed_by = ? WHERE id = ?`, s.now(), actor, memberID)
		for _, tbl := range []string{"member_access", "totp", "passkeys"} {
			x.exec(`DELETE FROM `+tbl+` WHERE member_id = ?`, memberID)
		}
		x.exec(`UPDATE member_setup_links SET ended_at = ?, end_reason = 'removed', token = NULL WHERE member_id = ? AND ended_at IS NULL`, s.now(), memberID)
		r.Sessions, _ = s.endLive(x, memberID, EndMemberRemoved, 0)
		x.record("member.removed", actor, MemberSubject(memberID),
			map[string]any{"username": m.Username, "heir": r.Heir, "heir_username": heir.Username, "sessions": r.Sessions})
	})
	return r, err
}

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
func (s *Service) BeginTOTP(ctx context.Context, sess Session, password string) (TOTPSetup, error) {
	if on, err := s.TOTPEnabled(ctx, sess.MemberID); err != nil || on {
		return TOTPSetup{}, cmp.Or(err, ErrTOTPOn)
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
	return s.write(ctx, func(x *txRun) {
		x.require(false, ErrTOTPOn, `SELECT COUNT(*) FROM totp WHERE member_id = ?`, sess.MemberID)
		x.exec(`INSERT INTO totp (member_id, secret, created_at, last_step) VALUES (?, ?, ?, ?)`, sess.MemberID, s.vault.Seal(secret, totpAAD(sess.MemberID)), s.now(), step)
		x.record("auth.totp_enabled", events.MemberActor(sess.MemberID), MemberSubject(sess.MemberID), nil)
	})
}
func (s *Service) DisableTOTP(ctx context.Context, memberID int64, password string) error {
	return s.authedWrite(ctx, memberID, password, func(x *txRun) {
		x.changed(ErrTOTPOff, `DELETE FROM totp WHERE member_id = ?`, memberID)
		x.record("auth.totp_disabled", events.MemberActor(memberID), MemberSubject(memberID), nil)
	})
}
func (s *Service) TOTPEnabled(ctx context.Context, memberID int64) (bool, error) {
	return db.Exists(ctx, s.db.R, `SELECT COUNT(*) FROM totp WHERE member_id = ?`, memberID)
}

func (s *Service) PasskeysOn() bool { return s.rp != nil }
func (s *Service) HasPasskeys(ctx context.Context) (bool, error) {
	return db.Exists(ctx, s.db.R, `SELECT COUNT(*) FROM passkeys`)
}
func (s *Service) EnablePasskeys(base *url.URL) error {
	rp, err := webauthn.New(&webauthn.Config{
		RPID: base.Hostname(), RPDisplayName: "Proxier", RPOrigins: []string{base.Scheme + "://" + base.Host},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey: protocol.ResidentKeyRequirementRequired, RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification: protocol.VerificationRequired,
		},
	})
	if err != nil {
		return fmt.Errorf("auth: passkeys: %w", err)
	}
	s.rp = rp
	return nil
}
func (s *Service) webauthnUser(ctx context.Context, col string, key any) (webauthnUser, error) {
	u, err := db.Get[webauthnUser](ctx, s.db.R, `SELECT id, username, webauthn_user_id FROM members WHERE `+col+` = ? AND removed_at IS NULL`, key)
	if err != nil {
		return webauthnUser{}, mapNoMember(err)
	}
	rows, err := db.Select[string](ctx, s.db.R, `SELECT credential FROM passkeys WHERE member_id = ? ORDER BY id`, u.Member)
	if err != nil {
		return webauthnUser{}, err
	}
	u.creds = make([]webauthn.Credential, len(rows))
	for i, r := range rows {
		if err := json.Unmarshal([]byte(r), &u.creds[i]); err != nil {
			return webauthnUser{}, fmt.Errorf("auth: passkey %d: %w", i, err)
		}
	}
	return u, nil
}
func (s *Service) startCeremony(session int64, name string, pub any, data *webauthn.SessionData, err error) ([]byte, string, error) {
	if err != nil {
		return nil, "", fmt.Errorf("auth: passkey options: %w", err)
	}
	options, err := json.Marshal(pub)
	if err != nil {
		return nil, "", err
	}
	return options, s.ceremonies.put(s.Now(), ceremony{session: session, name: name, data: *data}), nil
}
func (s *Service) BeginPasskey(ctx context.Context, sess Session, name, password string) ([]byte, string, error) {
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
	pub, data, err := s.rp.BeginRegistration(user, webauthn.WithExclusions(exclude), webauthn.WithAuthenticatorSelection(s.rp.Config.AuthenticatorSelection))
	return s.startCeremony(sess.ID, name, pub, data, err)
}
func (s *Service) FinishPasskey(ctx context.Context, sess Session, token string, body []byte) error {
	if s.rp == nil {
		return ErrPasskeysOff
	}
	c, _, ok := s.ceremonies.take(token, s.Now())
	if !ok || c.session == 0 || c.session != sess.ID {
		return ErrCeremonyExpired
	}
	reject := func(cause error) error {
		s.Log.Info("passkey refused", "ceremony", "add", "error", cause)
		return ErrPasskeyRejected
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(body)
	if err != nil {
		return reject(err)
	}
	user, err := s.webauthnUser(ctx, "id", sess.MemberID)
	if err != nil {
		return err
	}
	cred, err := s.rp.CreateCredential(user, c.data, parsed)
	if err != nil {
		return reject(err)
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	return s.write(ctx, func(x *txRun) {
		x.require(false, ErrPasskeyRejected, `SELECT COUNT(*) FROM passkeys WHERE credential_id = ?`, cred.ID)
		if errors.Is(x.err, ErrPasskeyRejected) {
			s.Log.Info("passkey refused", "ceremony", "add", "error", "already added")
		}
		x.exec(`INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (?, ?, ?, ?, ?)`, sess.MemberID, cred.ID, c.name, string(raw), s.now())
		x.record("auth.passkey_added", events.MemberActor(sess.MemberID), MemberSubject(sess.MemberID), map[string]any{"name": c.name})
	})
}
func (s *Service) BeginPasskeySignIn() ([]byte, string, error) {
	if s.rp == nil {
		return nil, "", ErrPasskeysOff
	}
	pub, data, err := s.rp.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	return s.startCeremony(0, "", pub, data, err)
}
func (s *Service) FinishPasskeySignIn(ctx context.Context, token string, body []byte, ip, userAgent string) (res SignInResult, err error) {
	if s.rp == nil {
		return res, ErrPasskeysOff
	}
	start := s.Now()
	rules, err := s.gate(ctx, ip, start)
	if err != nil {
		return res, err
	}
	c, _, ok := s.ceremonies.take(token, start)
	if !ok || c.session != 0 {
		return res, ErrCeremonyExpired
	}
	var user webauthnUser
	reject := func(cause error) (SignInResult, error) {
		s.Log.Info("passkey sign-in refused", "ip", ip, "error", cause)
		return SignInResult{}, cmp.Or(s.fail(ctx, rules, start, ip, user.Member, map[string]any{"stage": "passkey"}), ErrPasskeyRejected)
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
	if err != nil || cred.Authenticator.CloneWarning {
		return reject(cmp.Or(err, errors.New("signature counter went back")))
	}
	raw, err := json.Marshal(cred)
	if err != nil {
		return res, err
	}
	errRemoved := errors.New("passkey removed")
	err = s.write(ctx, func(x *txRun) {
		x.changed(errRemoved, `UPDATE passkeys SET credential = ?, last_used_at = ? WHERE credential_id = ? AND member_id = ?`, string(raw), s.now(), cred.ID, user.Member)
		res = s.createSessionTx(x, user.Member, ip, userAgent, MethodPasskey)
	})
	if errors.Is(err, errRemoved) {
		return reject(err)
	}
	return res, err
}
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
		r.Synced = c.Flags.BackupState
		out[i] = r.Passkey
	}
	return out, nil
}
func (s *Service) RemovePasskey(ctx context.Context, memberID, id int64, password string) error {
	return s.authedWrite(ctx, memberID, password, func(x *txRun) {
		name := txGet[string](x, ErrNoPasskey, `SELECT name FROM passkeys WHERE id = ? AND member_id = ?`, id, memberID)
		x.exec(`DELETE FROM passkeys WHERE id = ?`, id)
		x.record("auth.passkey_removed", events.MemberActor(memberID), MemberSubject(memberID), map[string]any{"name": name})
	})
}

type ephemeralItem[T any] struct {
	v       T
	expires time.Time
}
type ephemeral[T any] struct {
	ttl   time.Duration
	max   int
	mu    sync.Mutex
	items map[string]ephemeralItem[T]
}

func (e *ephemeral[T]) put(now time.Time, v T) string {
	tok := vault.NewToken()
	e.putAt(tok, v, now.Add(e.ttl), now)
	return tok
}
func (e *ephemeral[T]) putAt(token string, v T, expires, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for k, it := range e.items {
		if !now.Before(it.expires) {
			delete(e.items, k)
		}
	}
	for len(e.items) >= e.max {
		oldest := ""
		for k, it := range e.items {
			if oldest == "" || it.expires.Before(e.items[oldest].expires) {
				oldest = k
			}
		}
		delete(e.items, oldest)
	}
	e.items[token] = ephemeralItem[T]{v, expires}
}
func (e *ephemeral[T]) take(token string, now time.Time) (v T, expires time.Time, ok bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	it, found := e.items[token]
	delete(e.items, token)
	if !found || !now.Before(it.expires) {
		return v, time.Time{}, false
	}
	return it.v, it.expires, true
}

func matchUA(ua string, rules [][2]string) string {
	for _, r := range rules {
		for tok := range strings.SplitSeq(r[1], "|") {
			if strings.Contains(ua, tok) {
				return r[0]
			}
		}
	}
	return ""
}
func BrowserName(ua string) string {
	browser := matchUA(ua, [][2]string{{"Edge", "Edg/|EdgA/|EdgiOS/"}, {"Opera", "OPR/|Opera"}, {"Firefox", "Firefox/|FxiOS/"}, {"Chrome", "Chrome/|CriOS/"}})
	if browser == "" {
		switch {
		case strings.Contains(ua, "Safari/") && strings.Contains(ua, "Version/"):
			browser = "Safari"
		case strings.HasPrefix(ua, "curl/"):
			browser = "curl"
		default:
			browser = "Unknown browser"
		}
	}
	if sys := matchUA(ua, [][2]string{{"iOS", "iPhone|iPad"}, {"Android", "Android"}, {"Windows", "Windows"}, {"macOS", "Mac OS X|Macintosh"}, {"ChromeOS", "CrOS"}, {"Linux", "Linux|X11"}}); sys != "" {
		return browser + " on " + sys
	}
	return browser
}
