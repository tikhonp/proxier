package auth_test

import (
	"bytes"
	"context"
	"encoding/base32"
	"errors"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/auth/authtest"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	goodPassword = "correct horse battery"
	ua           = "Mozilla/5.0 Chrome/120 Safari/537 (Macintosh)"
	origin       = "https://proxier.example.com"
)

var s1 = auth.Session{ID: 1, MemberID: 1}

func errOf[T any](_ T, err error) error          { return err }
func errOf2[A, B any](_ A, _ B, err error) error { return err }
func must1[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

type env struct {
	t     *testing.T
	s     *auth.Service
	db    *db.DB
	st    *settings.Store
	now   time.Time
	slept []time.Duration
	ctx   context.Context
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := newEnvOn(t, dbtest.Open(t), must1(vault.New(make([]byte, 32)))(t))
	e.must(e.s.CreateFirstMember(e.ctx, "admin", goodPassword))
	return e
}
func newEnvOn(t *testing.T, d *db.DB, v *vault.Vault) *env {
	t.Helper()
	ev := events.NewCatalog()
	st := settings.New(d, v, ev)
	e := &env{t: t, db: d, st: st, now: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC), ctx: context.Background()}
	e.must(errors.Join(ev.Declare(append(auth.Events, settings.ChangedEvent)...), st.Register(auth.SecuritySection, settings.Section{Name: "general", Module: "platform", Fields: []settings.Field{
		{Key: "general.language", Kind: settings.Enum, Default: "en", Options: []string{"en", "ru"}},
	}})))
	e.s = auth.New(d, v, ev, st)
	e.s.Params = auth.Params{Memory: 1024, Time: 1, Threads: 1}
	e.s.Now = func() time.Time { return e.now }
	e.s.Sleep = func(_ context.Context, d time.Duration) { e.slept = append(e.slept, d) }
	return e
}
func (e *env) advance(d time.Duration) { e.now = e.now.Add(d) }
func (e *env) must(err error)          { e.t.Helper(); e.check(err == nil, "%v", err) }
func (e *env) wantErr(err, want error) {
	e.t.Helper()
	e.check(errors.Is(err, want), "got %v, want %v", err, want)
}
func (e *env) check(ok bool, msg string, args ...any) {
	e.t.Helper()
	if !ok {
		e.t.Fatalf(msg, args...)
	}
}
func (e *env) addMember(username string) int64 {
	e.t.Helper()
	phc := must1(auth.Hash(e.s.Params, goodPassword))(e.t)
	r := must1(e.db.W.ExecContext(e.ctx, `INSERT INTO members (username, password_hash, language, webauthn_user_id, created_at, created_by, password_changed_at) VALUES (?, ?, 'en', randomblob(32), '2026-10-01T00:00:00.000Z', 'cli', '2026-10-01T00:00:00.000Z')`, username, phc))(e.t)
	id, _ := r.LastInsertId()
	return id
}
func (e *env) count(q string, a ...any) int { e.t.Helper(); return dbtest.Count(e.t, e.db, q, a...) }
func (e *env) events(typ string) int {
	return e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, typ)
}
func (e *env) str(q string, a ...any) (v string) {
	e.t.Helper()
	e.must(e.db.R.GetContext(e.ctx, &v, q, a...))
	return v
}
func (e *env) lastPayload(typ string) string {
	return e.str(`SELECT payload FROM events WHERE type = ? ORDER BY id DESC LIMIT 1`, typ)
}
func (e *env) signInErr(u, pw, ip string) error { return errOf(e.s.SignIn(e.ctx, u, pw, ip, "ua")) }
func (e *env) failN(ip string, n int) {
	for range n {
		_ = e.signInErr("admin", "wrong password!!", ip)
	}
}
func (e *env) signIn(ip string) auth.SignInResult {
	e.t.Helper()
	return must1(e.s.SignIn(e.ctx, "admin", goodPassword, ip, ua))(e.t)
}
func (e *env) codeErr(p, code, ip string) error { return errOf(e.s.SignInCode(e.ctx, p, code, ip, ua)) }
func (e *env) authErr(tok, ip string) error     { return errOf(e.s.Authenticate(e.ctx, tok, ip)) }
func (e *env) invite(by auth.Session, u string, g access.Grant) (int64, string) {
	e.t.Helper()
	id, tok, err := e.s.AddMember(e.ctx, by, goodPassword, u, g)
	e.must(err)
	return id, tok
}
func (e *env) join(by auth.Session, u string, g access.Grant) (int64, auth.Session) {
	e.t.Helper()
	id, tok := e.invite(by, u, g)
	return id, must1(e.s.CompleteSetup(e.ctx, tok, "their own long password", "ru", "10.0.0.2", "ua"))(e.t).Session
}
func (e *env) enableTOTP() string {
	e.t.Helper()
	setup := must1(e.s.BeginTOTP(e.ctx, s1, goodPassword))(e.t)
	e.must(e.s.EnableTOTP(e.ctx, s1, setup.Token, auth.CodeAt(setup.Secret, e.now)))
	e.advance(30 * time.Second)
	return setup.Secret
}
func (e *env) pending(ip string) string {
	e.t.Helper()
	r := e.signIn(ip)
	e.check(r.Pending != "" && r.Session.Token == "", "want pending, got %+v", r)
	return r.Pending
}
func (e *env) addPasskey(a *authtest.Authenticator, name string) error {
	e.t.Helper()
	opts, tok, err := e.s.BeginPasskey(e.ctx, s1, name, goodPassword)
	e.must(err)
	return e.s.FinishPasskey(e.ctx, s1, tok, a.Create(opts))
}
func (e *env) passkeySignIn(a *authtest.Authenticator, ip string) (auth.SignInResult, error) {
	e.t.Helper()
	opts, tok, err := e.s.BeginPasskeySignIn()
	e.must(err)
	return e.s.FinishPasskeySignIn(e.ctx, tok, a.Get(opts), ip, ua)
}

func TestSignInLockoutSessionsAndPasswords(t *testing.T) {
	t.Run("credentials, padding, lockout, new IP, case", func(t *testing.T) {
		e := newEnv(t)
		e.wantErr(e.signInErr("admin", "wrong password!!", "1.1.1.1"), auth.ErrWrongCredentials)
		e.check(e.events("auth.sign_in_failed") == 1 && e.count(`SELECT COUNT(*) FROM sessions`) == 0, "fail event/sessions")
		e.wantErr(e.signInErr("nobody", goodPassword, "1.1.1.2"), auth.ErrWrongCredentials)
		e.check(len(e.slept) == 2 && e.slept[0] == auth.FailureFloor && e.slept[1] == auth.FailureFloor, "slept %v", e.slept)
		e.s.Sleep = func(context.Context, time.Duration) {}
		var wg sync.WaitGroup
		for range 4 {
			wg.Go(func() { _, _ = e.s.SignIn(e.ctx, "ghost", "x", "3.3.3.3", "") })
		}
		wg.Wait()

		e.failN("1.1.1.1", 3)
		e.check(e.signIn("1.1.1.1").NewIP, "first sign-in must be new IP")
		e.failN("1.1.1.1", 3)
		e.failN("2.2.2.2", 3)
		e.signIn("1.1.1.1")
		e.signIn("2.2.2.2")
		e.failN("4.4.4.4", 5)
		e.check(e.events("auth.locked") == 1, "want 1 auth.locked")
		before := e.count(`SELECT COUNT(*) FROM sign_in_attempts`)
		e.advance(time.Minute)
		var le *auth.LockedError
		err := e.signInErr("admin", goodPassword, "4.4.4.4")
		e.check(errors.As(err, &le) && le.Until.After(e.now) && e.events("auth.locked") == 1 && e.count(`SELECT COUNT(*) FROM sign_in_attempts`) == before, "locked: %v", err)
		e.advance(14*time.Minute + 5*time.Second)
		e.signIn("4.4.4.4")
		e.must(e.st.Set(e.ctx, "admin", "security", map[string]string{"security.lockout_failures": "3"}))
		e.failN("5.5.5.5", 3)
		e.check(errors.As(e.signInErr("admin", goodPassword, "5.5.5.5"), &le), "custom lockout")
		e.failN("6.6.6.6", 2)
		failsBefore := e.events("auth.sign_in_failed")
		e.db.W.MustExec(`CREATE TRIGGER fail_lock BEFORE INSERT ON events WHEN NEW.type = 'auth.locked' BEGIN SELECT RAISE(ABORT, 'audit'); END`)
		err = e.signInErr("admin", "wrong password!!", "6.6.6.6")
		e.db.W.MustExec(`DROP TRIGGER fail_lock`)
		e.check(err != nil && !errors.Is(err, auth.ErrWrongCredentials) && e.events("auth.sign_in_failed") == failsBefore &&
			e.count(`SELECT COUNT(*) FROM sign_in_attempts WHERE ip = '6.6.6.6'`) == 2, "lockout audit rollback: %v", err)

		e.advance(10 * 24 * time.Hour)
		e.check(!e.signIn("1.1.1.1").NewIP, "10d later is not new")
		e.advance(40 * 24 * time.Hour)
		e.check(e.signIn("1.1.1.1").NewIP && must1(e.s.SignIn(e.ctx, "ADMIN", goodPassword, "1.1.1.1", ""))(t).Session.MemberID == 1 &&
			must1(e.s.MemberByUsername(e.ctx, "Admin"))(t).ID == 1, "40d new IP / case")
	})

	t.Run("sessions, CSRF, throttling, sign-out, expiry", func(t *testing.T) {
		e := newEnv(t)
		a, b := e.signIn("1.1.1.1"), e.signIn("2.2.2.2")
		var blob []byte
		_ = e.db.R.GetContext(e.ctx, &blob, `SELECT token_hash FROM sessions WHERE id = ?`, a.Session.ID)
		e.check(len(a.Session.Token) == 43 && !strings.Contains(string(blob), a.Session.Token) && len(blob) == 32 &&
			e.s.CheckCSRF(a.Session.Token, a.Session.CSRF) && !e.s.CheckCSRF(a.Session.Token, b.Session.CSRF) && !e.s.CheckCSRF(a.Session.Token, ""), "token/CSRF")
		e.advance(30 * time.Second)
		e.must(e.authErr(a.Session.Token, "9.9.9.9"))
		e.check(e.str(`SELECT last_ip FROM sessions WHERE id = ?`, a.Session.ID) == "1.1.1.1", "throttled last_ip")
		e.advance(31 * time.Second)
		_ = e.authErr(a.Session.Token, "9.9.9.9")
		e.check(e.str(`SELECT last_ip FROM sessions WHERE id = ?`, a.Session.ID) == "9.9.9.9", "last_ip updated")

		e.must(e.s.SignOut(e.ctx, 1, a.Session.ID, "settings"))
		_ = e.s.SignOut(e.ctx, 1, a.Session.ID, "settings")
		e.wantErr(e.authErr(a.Session.Token, "1.1.1.1"), auth.ErrNoSession)
		e.must(e.authErr(b.Session.Token, "2.2.2.2"))
		e.signIn("3.3.3.3")
		e.check(e.events("auth.signed_out") == 1 && must1(e.s.SignOutEverywhere(e.ctx, 1))(t) == 2 &&
			e.events("auth.signed_out_everywhere") == 1 && len(must1(e.s.Sessions(e.ctx, 1))(t)) == 0, "signout")

		idle, abs := e.signIn("1.1.1.1"), e.signIn("2.2.2.2")
		var xe *auth.ExpiredError
		for day := range 30 {
			e.advance(24 * time.Hour)
			if day == 7 {
				e.check(errors.As(e.authErr(idle.Session.Token, "1.1.1.1"), &xe) && xe.Reason == "idle", "idle")
			}
			if day < 29 {
				e.must(e.authErr(abs.Session.Token, "2.2.2.2"))
			}
		}
		e.advance(time.Minute)
		e.check(errors.As(e.authErr(abs.Session.Token, "2.2.2.2"), &xe) && xe.Reason == "absolute", "absolute")
	})

	t.Run("passwords, isolation, language, Telegram, Argon2, BrowserName", func(t *testing.T) {
		e := newEnv(t)
		laptop, phone := e.signIn("1.1.1.1"), e.signIn("2.2.2.2")
		e.wantErr(e.s.ChangePassword(e.ctx, laptop.Session, "wrong wrong wrong", "a brand new password"), auth.ErrWrongCredentials)
		e.must(e.s.ChangePassword(e.ctx, laptop.Session, goodPassword, "a brand new password"))
		e.wantErr(e.authErr(phone.Session.Token, "2.2.2.2"), auth.ErrNoSession)
		e.must(e.authErr(laptop.Session.Token, "1.1.1.1"))
		e.check(e.events("auth.password_changed") == 1 && strings.Contains(e.lastPayload("auth.password_changed"), `"via":"ui"`), "password_changed")

		e.advance(time.Second)
		e.failN("1.1.1.1", 5)
		e.check(must1(e.s.ResetPassword(e.ctx, 1, goodPassword))(t) == 1 && e.events("auth.password_changed") == 2 && strings.Contains(e.lastPayload("auth.password_changed"), `"via":"cli"`), "reset count/event")
		e.wantErr(e.authErr(laptop.Session.Token, "1.1.1.1"), auth.ErrNoSession)
		var le *auth.LockedError
		e.check(errors.As(e.signInErr("admin", goodPassword, "1.1.1.1"), &le), "lockout lost")
		e.must(e.signInErr("admin", goodPassword, "3.3.3.3"))

		e.wantErr(e.s.CreateFirstMember(e.ctx, "other", goodPassword), auth.ErrMembersExist)
		e.check(e.s.SetLanguage(e.ctx, 1, "en") == nil && e.events("member.language_changed") == 0, "same lang")
		e.must(e.s.SetLanguage(e.ctx, 1, "ru"))
		e.must(e.s.SetTelegramChat(e.ctx, 1, "12345", "Admin"))
		rc, ok, err := e.s.MemberByTelegramChat(e.ctx, "12345")
		_, ok2, err2 := e.s.MemberByTelegramChat(e.ctx, "99999")
		e.check(must1(e.s.Member(e.ctx, 1))(t).Language == "ru" && e.events("member.language_changed") == 1 && err == nil && ok && rc.ID == 1 && err2 == nil && !ok2, "lang/tg")

		anna := e.addMember("anna")
		e.advance(time.Hour)
		mine, theirs := e.signIn("1.1.1.1"), must1(e.s.SignIn(e.ctx, "anna", goodPassword, "1.1.1.1", ""))(t)
		var actor, subject string
		_ = e.db.R.QueryRowContext(e.ctx, `SELECT actor, subject_type || ':' || subject_id FROM events WHERE type = 'auth.signed_in' ORDER BY id DESC LIMIT 1`).Scan(&actor, &subject)
		got := must1(e.s.Sessions(e.ctx, 1))(t)
		e.check(theirs.Session.MemberID == anna && theirs.NewIP && actor == events.MemberActor(anna) && subject == "member:2" && len(got) == 2 && got[0].ID == mine.Session.ID, "isolation")
		_ = e.s.SignOut(e.ctx, 1, theirs.Session.ID, "settings")
		e.check(must1(e.s.SignOutEverywhere(e.ctx, 1))(t) == 2, "SignOutEverywhere isolation")
		e.must(e.authErr(theirs.Session.Token, "1.1.1.1"))
		_, _ = e.s.ResetPassword(e.ctx, anna, "another long password")
		e.must(e.signInErr("admin", goodPassword, "1.1.1.1"))

		for pw, want := range map[string]error{
			strings.Repeat("a", 11): auth.ErrPasswordTooShort, strings.Repeat("a", 12): nil,
			strings.Repeat("я", 12): nil, strings.Repeat("я", 11): auth.ErrPasswordTooShort, strings.Repeat("a", 1025): auth.ErrPasswordTooLong,
		} {
			err := errOf(e.s.ResetPassword(e.ctx, 1, pw))
			e.check((want == nil) == (err == nil) && (want == nil || errors.Is(err, want)), "len=%d: %v want %v", len(pw), err, want)
		}
		h := must1(auth.Hash(auth.Params{Memory: 1024, Time: 1, Threads: 1}, "secret"))(t)
		ok1, _ := auth.Verify(h, "secret")
		ok2, _ = auth.Verify(h, "Secret")
		e.check(strings.HasPrefix(h, "$argon2id$v=19$m=1024,t=1,p=1$") && ok1 && !ok2, "argon2")
		for _, bad := range []string{"", "plain", strings.Replace(h, "argon2id", "argon2i", 1), "$argon2id$v=19$m=999999999,t=1,p=1$AAAA$AAAA", h[:len(h)-3] + "!!!"} {
			ok, err := auth.Verify(bad, "secret")
			e.check(!ok && err != nil, "tampered %q accepted", bad)
		}
		for u, want := range map[string]string{
			"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120.0 Safari/537.36":                  "Chrome on macOS",
			"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605 Version/17.0 Mobile/15E148 Safari/604.1": "Safari on iOS",
			"Mozilla/5.0 (X11; Linux x86_64; rv:120.0) Gecko/20100101 Firefox/120.0":                                         "Firefox on Linux",
			"Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0 Safari/537.36 Edg/120.0":                                 "Edge on Windows",
			"": "Unknown browser",
		} {
			e.check(auth.BrowserName(u) == want, "%q = %q, want %q", u, auth.BrowserName(u), want)
		}
	})
}

func TestRosterSetupAccessAndRemoval(t *testing.T) {
	t.Run("invites, setup links, expiry, replacement", func(t *testing.T) {
		e := newEnv(t)
		me := e.signIn("10.0.0.1").Session
		e.check(must1(e.s.Grant(e.ctx, 1))(t) == access.PresetOwner.Grant() && e.count(`SELECT COUNT(*) FROM events WHERE type = 'member.added' AND actor = 'cli' AND json_extract(payload, '$.access') = 'owner'`) == 1, "first member")
		e.wantErr(errOf2(e.s.AddMember(e.ctx, me, "wrong password!!", "anna", access.PresetViewer.Grant())), auth.ErrWrongCredentials)
		id, token := e.invite(me, "anna", access.PresetViewer.Grant())
		e.wantErr(e.signInErr("anna", "", "10.0.0.3"), auth.ErrWrongCredentials)
		inv, roster := must1(e.s.SetupLink(e.ctx, token))(t), must1(e.s.Roster(e.ctx))(t)
		shown, _, ok, err2 := e.s.SetupLinkToken(e.ctx, id)
		e.check(must1(e.s.Grant(e.ctx, id))(t) == access.PresetViewer.Grant() && e.events("member.added") == 2 && e.events("member.setup_link_created") == 1 &&
			e.count(`SELECT COUNT(*) FROM member_setup_links WHERE token_lookup = ? OR token = ?`, token, token) == 0 &&
			err2 == nil && ok && inv.MemberID == id && inv.Username == "anna" && shown == token &&
			len(roster) == 2 && roster[0].Grant == access.PresetOwner.Grant() && roster[1].Grant == access.PresetViewer.Grant() && !roster[1].SetupExpires.IsZero(), "setup/roster")
		e.wantErr(errOf(e.s.CompleteSetup(e.ctx, token, "short", "ru", "10.0.0.2", "ua")), auth.ErrPasswordTooShort)
		res := must1(e.s.CompleteSetup(e.ctx, token, "their own long password", "ru", "10.0.0.2", "ua"))(t)
		m := must1(e.s.Member(e.ctx, id))(t)
		e.check(res.Session.MemberID == id && m.SetUp() && m.Language == "ru" && e.events("member.setup_completed") == 1 && e.count(`SELECT COUNT(*) FROM member_setup_links WHERE token IS NOT NULL`) == 0, "after setup")
		e.wantErr(errOf(e.s.CompleteSetup(e.ctx, token, "another long password", "en", "10.0.0.2", "ua")), auth.ErrSetupLink)
		e.must(e.signInErr("Anna", "their own long password", "10.0.0.2"))

		id2, tok2 := e.invite(me, "boris", access.PresetViewer.Grant())
		e.advance(auth.SetupLinkTTL)
		e.wantErr(errOf(e.s.SetupLink(e.ctx, tok2)), auth.ErrSetupLink)
		_, _, ok, _ = e.s.SetupLinkToken(e.ctx, id2)
		e.check(!ok, "expired link offered")
		e.wantErr(errOf(e.s.NewSetupLink(e.ctx, me, "wrong password!!", id2)), auth.ErrWrongCredentials)
		fresh := must1(e.s.NewSetupLink(e.ctx, me, goodPassword, id2))(t)
		e.advance(-auth.SetupLinkTTL)
		e.wantErr(errOf(e.s.SetupLink(e.ctx, tok2)), auth.ErrSetupLink)
		e.advance(auth.SetupLinkTTL)
		e.must(errOf(e.s.CompleteSetup(e.ctx, fresh, "their own long password", "en", "1.2.3.4", "")))
		e.wantErr(errOf(e.s.NewSetupLink(e.ctx, me, goodPassword, id2)), auth.ErrAlreadySetUp)
	})

	t.Run("permissions, overreach, removal, last settings manager", func(t *testing.T) {
		e := newEnv(t)
		me := e.signIn("10.0.0.1").Session
		e.wantErr(e.s.SetAccess(e.ctx, 1, 1, access.PresetViewer.Grant()), auth.ErrOwnAccess)
		viewerID, viewer := e.join(me, "viewer", access.PresetViewer.Grant())
		e.check(e.s.SetAccess(e.ctx, 1, viewerID, access.PresetViewer.Grant()) == nil && e.events("member.access_changed") == 0, "same levels")
		for _, err := range []error{errOf2(e.s.AddMember(e.ctx, viewer, "their own long password", "x", access.Grant{})), errOf(e.s.RemoveMember(e.ctx, viewerID, 1)), e.s.SetAccess(e.ctx, viewerID, 1, access.Grant{})} {
			e.wantErr(err, auth.ErrNotAllowed)
		}

		_, lim := e.join(me, "lim", access.Grant{}.With(access.Settings, access.LevelManage).With(access.Servers, access.LevelView))
		var over *auth.OverreachError
		err := errOf2(e.s.AddMember(e.ctx, lim, "their own long password", "x", access.PresetOperator.Grant()))
		e.check(errors.As(err, &over) && slices.Contains(over.Areas, access.Servers), "add overreach: %v", err)
		high, _ := e.join(me, "high", access.PresetOperator.Grant())
		lower := access.PresetOperator.Grant().With(access.Routing, access.LevelOwn)
		e.must(e.s.SetAccess(e.ctx, lim.MemberID, high, lower))
		e.check(errors.As(e.s.SetAccess(e.ctx, lim.MemberID, high, lower.With(access.Routing, access.LevelViewAll)), &over) && e.events("member.access_changed") == 1, "raise overreach")

		e2 := newEnv(t)
		me2 := e2.signIn("10.0.0.1").Session
		e2.wantErr(errOf(e2.s.RemoveMember(e2.ctx, 1, 1)), auth.ErrLastSettingsManager)
		pending, ptok := e2.invite(me2, "pending", access.PresetOwner.Grant())
		e2.wantErr(errOf(e2.s.RemoveMember(e2.ctx, 1, 1)), auth.ErrLastSettingsManager)
		e2.must(errOf(e2.s.RemoveMember(e2.ctx, 1, pending)))
		e2.check(errors.Is(errOf(e2.s.SetupLink(e2.ctx, ptok)), auth.ErrSetupLink) && e2.count(`SELECT COUNT(*) FROM member_setup_links WHERE end_reason = 'removed' AND token IS NULL`) == 1, "pending link")

		id, sess := e2.join(me2, "anna", access.PresetOperator.Grant())
		e2.wantErr(errOf2(e2.s.AddMember(e2.ctx, me2, goodPassword, " ANNA ", access.Grant{})), auth.ErrUsernameTaken)
		e2.wantErr(errOf2(e2.s.AddMember(e2.ctx, me2, goodPassword, "", access.Grant{})), auth.ErrUsernameLength)
		_, _ = e2.db.W.ExecContext(e2.ctx, `INSERT INTO totp (member_id, secret, created_at) VALUES (?, x'01', '2026-10-01T00:00:00.000Z')`, id)
		_, _ = e2.db.W.ExecContext(e2.ctx, `INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (?, x'c1', 'Phone', '{}', '2026-10-01T00:00:00.000Z')`, id)

		r := must1(e2.s.RemoveMember(e2.ctx, 1, id))(t)
		e2.check(r.Heir == 1 && r.Sessions == 1, "remove: %+v", r)
		e2.wantErr(e2.authErr(sess.Token, "10.0.0.2"), auth.ErrNoSession)
		e2.wantErr(e2.signInErr("anna", "their own long password", "10.0.0.2"), auth.ErrWrongCredentials)
		e2.wantErr(errOf(e2.s.RemoveMember(e2.ctx, 1, id)), auth.ErrNoMember)
		e2.wantErr(e2.s.SetAccess(e2.ctx, 1, id, access.Grant{}), auth.ErrNoMember)
		for q, want := range map[string]int{
			`SELECT COUNT(*) FROM sessions WHERE member_id = ? AND end_reason = 'member_removed'`: 1, `SELECT COUNT(*) FROM totp WHERE member_id = ?`: 0,
			`SELECT COUNT(*) FROM passkeys WHERE member_id = ?`: 0, `SELECT COUNT(*) FROM member_access WHERE member_id = ?`: 0,
			`SELECT COUNT(*) FROM members WHERE id = ? AND removed_by = 'member:1'`: 1,
		} {
			e2.check(e2.count(q, id) == want, "%s = %d want %d", q, e2.count(q, id), want)
		}
		again, _ := e2.invite(me2, "anna", access.PresetViewer.Grant())
		names := must1(e2.s.Usernames(e2.ctx))(t)
		other, _ := e2.join(me2, "other", access.PresetOwner.Grant())
		e2.check(again != id && names[id] == "anna" && names[again] == "anna" && must1(e2.s.RemoveMember(e2.ctx, 1, 1))(t).Heir == other, "reuse/self-remove")
	})
}

func TestTOTPAndPasskeys(t *testing.T) {
	t.Run("TOTP setup, sign-in, replay, lockout, limits, reset, pre-members AAD", func(t *testing.T) {
		e := newEnv(t)
		r := e.signIn("1.1.1.1")
		e.check(r.Pending == "" && r.Session.Token != "" && strings.Contains(e.lastPayload("auth.signed_in"), `"method":"password"`), "password-only")
		e.wantErr(errOf(e.s.BeginTOTP(e.ctx, s1, "wrong password!!")), auth.ErrWrongCredentials)
		setup := must1(e.s.BeginTOTP(e.ctx, s1, goodPassword))(t)
		code, tampered := auth.CodeAt(setup.Secret, e.now), []byte(setup.Token)
		tampered[5] ^= 1
		e.check(strings.HasPrefix(setup.URI, "otpauth://totp/Proxier:admin?") && strings.Contains(setup.URI, "secret="+setup.Secret) &&
			errors.Is(e.s.EnableTOTP(e.ctx, s1, setup.Token, "000000"), auth.ErrWrongCode) &&
			e.s.EnableTOTP(e.ctx, auth.Session{ID: 2, MemberID: 1}, setup.Token, code) != nil && e.s.EnableTOTP(e.ctx, s1, string(tampered), code) != nil &&
			!must1(e.s.TOTPEnabled(e.ctx, 1))(t) && e.events("auth.totp_enabled") == 0, "setup checks")
		e.must(e.s.EnableTOTP(e.ctx, s1, setup.Token, code))
		var stored []byte
		err := e.db.R.GetContext(e.ctx, &stored, `SELECT secret FROM totp`)
		raw, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(setup.Secret)
		e.check(err == nil && must1(e.s.TOTPEnabled(e.ctx, 1))(t) && e.events("auth.totp_enabled") == 1 && !bytes.Contains(stored, raw), "totp enabled/sealed: %v", err)
		e.wantErr(errOf(e.s.BeginTOTP(e.ctx, s1, goodPassword)), auth.ErrTOTPOn)
		e.wantErr(e.s.DisableTOTP(e.ctx, 1, "wrong password!!"), auth.ErrWrongCredentials)
		e.must(e.s.DisableTOTP(e.ctx, 1, goodPassword))
		e.wantErr(e.s.DisableTOTP(e.ctx, 1, goodPassword), auth.ErrTOTPOff)
		e.check(e.events("auth.totp_disabled") == 1 && e.signIn("1.1.1.1").Session.Token != "", "disable totp")
		setup2 := must1(e.s.BeginTOTP(e.ctx, s1, goodPassword))(t)
		e.advance(auth.TOTPSetupTTL + time.Second)
		e.wantErr(e.s.EnableTOTP(e.ctx, s1, setup2.Token, auth.CodeAt(setup2.Secret, e.now)), auth.ErrSetupExpired)

		e2 := newEnv(t)
		secret := e2.enableTOTP()
		p := e2.pending("1.1.1.1")
		e2.check(e2.count(`SELECT COUNT(*) FROM sessions`)+e2.count(`SELECT COUNT(*) FROM sign_in_attempts WHERE success = 1`) == 0, "pending session")
		code = auth.CodeAt(secret, e2.now)
		r = must1(e2.s.SignInCode(e2.ctx, p, code, "1.1.1.1", ua))(t)
		e2.check(r.Session.Token != "" && strings.Contains(e2.lastPayload("auth.signed_in"), `"method":"password+code"`), "code sign-in")
		e2.wantErr(e2.codeErr(p, code, "1.1.1.1"), auth.ErrSignInExpired)
		e2.wantErr(e2.codeErr(e2.pending("1.1.1.1"), code, "1.1.1.1"), auth.ErrWrongCode)

		e2.slept = nil
		e2.failN("2.2.2.2", 2)
		p = e2.pending("2.2.2.2")
		for range 3 {
			e2.wantErr(e2.codeErr(p, "000000", "2.2.2.2"), auth.ErrWrongCode)
		}
		pl := e2.lastPayload("auth.sign_in_failed")
		var locked *auth.LockedError
		e2.check(strings.Contains(pl, `"stage":"code"`) && !strings.Contains(pl, "000000") && slices.Equal(e2.slept, slices.Repeat([]time.Duration{auth.FailureFloor}, 5)) && e2.events("auth.locked") == 1 &&
			errors.As(e2.codeErr(p, auth.CodeAt(secret, e2.now), "2.2.2.2"), &locked) && errors.As(e2.signInErr("admin", goodPassword, "2.2.2.2"), &locked), "shared lockout")

		_ = e2.st.Set(e2.ctx, "admin", "security", map[string]string{"security.lockout_failures": "20"})
		p = e2.pending("3.3.3.3")
		for range auth.MaxCodeTries {
			e2.wantErr(e2.codeErr(p, "000000", "3.3.3.3"), auth.ErrWrongCode)
		}
		e2.wantErr(e2.codeErr(p, auth.CodeAt(secret, e2.now), "3.3.3.3"), auth.ErrSignInExpired)
		e2.wantErr(e2.codeErr(e2.pending("3.3.3.3"), auth.CodeAt(secret, e2.now), "4.4.4.4"), auth.ErrSignInExpired)
		p = e2.pending("3.3.3.3")
		e2.advance(auth.PendingTTL)
		e2.wantErr(e2.codeErr(p, auth.CodeAt(secret, e2.now), "3.3.3.3"), auth.ErrSignInExpired)
		p = e2.pending("3.3.3.3")
		e2.must(e2.s.DisableTOTP(e2.ctx, 1, goodPassword))
		e2.wantErr(e2.codeErr(p, auth.CodeAt(secret, e2.now), "3.3.3.3"), auth.ErrSignInExpired)

		er := newEnv(t)
		er.check(must1(er.s.ResetSecondFactor(er.ctx, 1))(t) == (auth.SecondFactorReset{}) && er.events("auth.second_factor_reset") == 0, "empty reset")
		sec := er.enableTOTP()
		_ = er.codeErr(er.pending("1.1.1.1"), auth.CodeAt(sec, er.now), "1.1.1.1")
		er.db.W.MustExec(`INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (1, x'01', 'Phone', '{}', '')`)
		rr := must1(er.s.ResetSecondFactor(er.ctx, 1))(t)
		er.check(rr == (auth.SecondFactorReset{TOTP: true, Passkeys: 1, Sessions: 1}) && er.count(`SELECT COUNT(*) FROM totp`)+er.count(`SELECT COUNT(*) FROM passkeys`) == 0 &&
			er.count(`SELECT COUNT(*) FROM sessions WHERE end_reason = 'second_factor_reset'`) == 1 && strings.Contains(er.lastPayload("auth.second_factor_reset"), `"via":"cli"`), "reset: %+v", rr)

		d, v, rawSec := dbtest.Open(t), must1(vault.New(make([]byte, 32)))(t), bytes.Repeat([]byte{9}, 20)
		dbtest.DownTo(t, d, dbtest.Platform, 6)
		phc := must1(auth.Hash(auth.Params{Memory: 1024, Time: 1, Threads: 1}, goodPassword))(t)
		dbtest.MustExec(t, d, `INSERT INTO admin (id, username, password_hash, language, created_at, password_changed_at, webauthn_user_id) VALUES (1, 'admin', ?, 'en', '2026-10-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z', randomblob(32))`, phc)
		dbtest.MustExec(t, d, `INSERT INTO totp (id, secret, created_at) VALUES (1, ?, '2026-10-01T00:00:00.000Z')`, v.Seal(rawSec, "admin:totp"))
		er.must(db.MigrateUp(context.Background(), d, dbtest.Discard, dbtest.Platform))
		eu := newEnvOn(t, d, v)
		eu.check(must1(eu.s.SignInCode(eu.ctx, eu.pending("1.1.1.1"), auth.CodeAt(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rawSec), eu.now), "1.1.1.1", ua))(t).Session.MemberID == 1, "upgraded totp")
	})

	t.Run("Passkeys lifecycle, security checks, ceremonies, lockout, isolation", func(t *testing.T) {
		e := newEnv(t)
		e.wantErr(errOf2(e.s.BeginPasskeySignIn()), auth.ErrPasskeysOff)
		e.must(e.s.EnablePasskeys(&url.URL{Scheme: "https", Host: "proxier.example.com"}))
		e.wantErr(errOf2(e.s.BeginPasskey(e.ctx, s1, "Key", "wrong password!!")), auth.ErrWrongCredentials)
		for _, bad := range []string{"", "   ", strings.Repeat("я", auth.MaxPasskeyName+1)} {
			e.wantErr(errOf2(e.s.BeginPasskey(e.ctx, s1, bad, goodPassword)), auth.ErrPasskeyName)
		}
		a := authtest.New(t, origin)
		a.Flags = authtest.FlagUP
		e.wantErr(e.addPasskey(a, "Key"), auth.ErrPasskeyRejected)
		a.Flags, a.Origin = authtest.FlagUP|authtest.FlagUV, origin+".evil.example"
		e.wantErr(e.addPasskey(a, "Key"), auth.ErrPasskeyRejected)
		a.Origin = origin
		e.must(e.addPasskey(a, " MacBook "))
		e.check(strings.Contains(e.lastPayload("auth.passkey_added"), `"name":"MacBook"`), "passkey added payload")
		e.wantErr(e.addPasskey(a, "Dup"), auth.ErrPasskeyRejected)

		e.enableTOTP()
		a.Count = 1
		r := must1(e.passkeySignIn(a, "1.1.1.1"))(t)
		keys := must1(e.s.Passkeys(e.ctx, 1))(t)
		e.check(r.Session.Token != "" && r.Pending == "" && strings.Contains(e.lastPayload("auth.signed_in"), `"method":"passkey"`) &&
			len(keys) == 1 && keys[0].Name == "MacBook" && !keys[0].LastUsedAt.IsZero() && must1(e.s.HasPasskeys(e.ctx))(t), "passkey sign-in")

		a.Count = 2
		for _, mut := range []func(){func() { a.Flags = authtest.FlagUP }, func() { a.Flags, a.Origin = authtest.FlagUP|authtest.FlagUV, "https://evil.example" }, func() { a.Origin, a.RPID = origin, "evil.example" }} {
			mut()
			e.wantErr(errOf(e.passkeySignIn(a, "1.1.1.1")), auth.ErrPasskeyRejected)
		}
		a.RPID, a.Count = "proxier.example.com", 10
		e.must(errOf(e.passkeySignIn(a, "2.2.2.2")))
		a.Count = 3
		e.wantErr(errOf(e.passkeySignIn(a, "2.2.2.2")), auth.ErrPasskeyRejected)
		a.Count = 11

		opts, tok, _ := e.s.BeginPasskeySignIn()
		body := a.Get(opts)
		e.must(errOf(e.s.FinishPasskeySignIn(e.ctx, tok, body, "2.2.2.2", ua)))
		for _, tok2 := range []string{tok, "nope"} {
			e.wantErr(errOf(e.s.FinishPasskeySignIn(e.ctx, tok2, body, "2.2.2.2", ua)), auth.ErrCeremonyExpired)
		}
		opts, tok, _ = e.s.BeginPasskeySignIn()
		e.advance(auth.CeremonyTTL)
		e.wantErr(errOf(e.s.FinishPasskeySignIn(e.ctx, tok, a.Get(opts), "2.2.2.2", ua)), auth.ErrCeremonyExpired)
		tmp := authtest.New(t, origin)
		opts, tok, _ = e.s.BeginPasskey(e.ctx, s1, "X", goodPassword)
		e.wantErr(e.s.FinishPasskey(e.ctx, auth.Session{ID: 2, MemberID: 1}, tok, tmp.Create(opts)), auth.ErrCeremonyExpired)
		opts, tok, _ = e.s.BeginPasskey(e.ctx, s1, "X", goodPassword)
		e.wantErr(errOf(e.s.FinishPasskeySignIn(e.ctx, tok, a.Get(opts), "2.2.2.2", ua)), auth.ErrCeremonyExpired)
		opts, tok, _ = e.s.BeginPasskeySignIn()
		e.wantErr(e.s.FinishPasskey(e.ctx, s1, tok, tmp.Create(opts)), auth.ErrCeremonyExpired)

		stranger := authtest.New(t, origin)
		stranger.User = a.User
		failed := e.events("auth.sign_in_failed")
		e.wantErr(errOf(e.passkeySignIn(stranger, "1.1.1.1")), auth.ErrPasskeyRejected)
		e.check(e.events("auth.sign_in_failed") == failed+1 && strings.Contains(e.lastPayload("auth.sign_in_failed"), `"stage":"passkey"`), "unknown passkey audit")
		e.failN("9.9.9.9", 5)
		var locked *auth.LockedError
		e.check(errors.As(errOf(e.passkeySignIn(a, "9.9.9.9")), &locked), "locked passkey")
		a.Count = 12
		e.must(errOf(e.passkeySignIn(a, "8.8.8.8")))

		e.wantErr(e.s.RemovePasskey(e.ctx, 1, keys[0].ID, "wrong password!!"), auth.ErrWrongCredentials)
		e.must(e.s.RemovePasskey(e.ctx, 1, keys[0].ID, goodPassword))
		e.check(strings.Contains(e.lastPayload("auth.passkey_removed"), `"name":"MacBook"`), "passkey removed payload")
		e.wantErr(e.s.RemovePasskey(e.ctx, 1, keys[0].ID, goodPassword), auth.ErrNoPasskey)
		failed = e.events("auth.sign_in_failed")
		e.wantErr(errOf(e.passkeySignIn(a, "2.2.2.2")), auth.ErrPasskeyRejected)
		e.check(e.events("auth.sign_in_failed") == failed+1 && strings.Contains(e.lastPayload("auth.sign_in_failed"), `"stage":"passkey"`), "removed passkey audit")

		anna := e.addMember("anna")
		sess, b := auth.Session{ID: 2, MemberID: anna}, authtest.New(t, origin)
		opts, tok, _ = e.s.BeginPasskey(e.ctx, sess, "Anna's phone", goodPassword)
		e.must(e.s.FinishPasskey(e.ctx, sess, tok, b.Create(opts)))
		b.Count = 1
		r = must1(e.passkeySignIn(b, "3.3.3.3"))(t)
		theirs := must1(e.s.Passkeys(e.ctx, anna))(t)
		e.check(r.Session.MemberID == anna && len(must1(e.s.Passkeys(e.ctx, 1))(t)) == 0 && len(theirs) == 1, "anna passkey")
		e.wantErr(e.s.RemovePasskey(e.ctx, 1, theirs[0].ID, goodPassword), auth.ErrNoPasskey)
	})
}
