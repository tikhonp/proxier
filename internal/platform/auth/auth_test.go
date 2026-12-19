package auth_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	goodPassword = "correct horse battery"
	ua           = "Mozilla/5.0 Chrome/120 Safari/537 (Macintosh)"
)

type env struct {
	t     *testing.T
	s     *auth.Service
	db    *db.DB
	st    *settings.Store
	now   time.Time
	slept []time.Duration
	ctx   context.Context
}

func (e *env) advance(d time.Duration) { e.now = e.now.Add(d) }
func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}
func (e *env) wantErr(err, want error) {
	e.t.Helper()
	if !errors.Is(err, want) {
		e.t.Fatalf("got err %v, want %v", err, want)
	}
}

func newEnv(t *testing.T) *env {
	t.Helper()
	v, err := vault.New(make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	e := newEnvOn(t, dbtest.Open(t), v)
	e.must(e.s.CreateFirstMember(e.ctx, "admin", goodPassword))
	return e
}

func newEnvOn(t *testing.T, d *db.DB, v *vault.Vault) *env {
	t.Helper()
	ev := events.NewCatalog()
	st := settings.New(d, v, ev)
	e := &env{t: t, db: d, st: st, now: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC), ctx: context.Background()}
	e.must(ev.Declare(append(auth.Events, settings.ChangedEvent)...))
	e.must(st.Register(auth.SecuritySection, settings.Section{Name: "general", Module: "platform", Fields: []settings.Field{
		{Key: "general.language", Kind: settings.Enum, Default: "en", Options: []string{"en", "ru"}},
	}}))
	e.s = auth.New(d, v, ev, st)
	e.s.Params = auth.Params{Memory: 1024, Time: 1, Threads: 1}
	e.s.Now = func() time.Time { return e.now }
	e.s.Sleep = func(_ context.Context, d time.Duration) { e.slept = append(e.slept, d) }
	return e
}

func (e *env) addMember(username string) int64 {
	e.t.Helper()
	phc, err := auth.Hash(e.s.Params, goodPassword)
	e.must(err)
	r, err := e.db.W.ExecContext(e.ctx, `INSERT INTO members (username, password_hash, language, webauthn_user_id, created_at, created_by, password_changed_at)
		VALUES (?, ?, 'en', randomblob(32), '2026-10-01T00:00:00.000Z', 'cli', '2026-10-01T00:00:00.000Z')`, username, phc)
	e.must(err)
	id, _ := r.LastInsertId()
	return id
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	return dbtest.Count(e.t, e.db, q, args...)
}
func (e *env) events(typ string) int {
	return e.count(`SELECT COUNT(*) FROM events WHERE type = ?`, typ)
}
func (e *env) lastPayload(typ string) string {
	e.t.Helper()
	var p string
	e.must(e.db.R.GetContext(e.ctx, &p, `SELECT payload FROM events WHERE type = ? ORDER BY id DESC LIMIT 1`, typ))
	return p
}
func (e *env) fail(ip string) error {
	_, err := e.s.SignIn(e.ctx, "admin", "wrong password!!", ip, "ua")
	return err
}
func (e *env) signIn(ip string) auth.SignInResult {
	e.t.Helper()
	r, err := e.s.SignIn(e.ctx, "admin", goodPassword, ip, ua)
	e.must(err)
	return r
}

func TestSignInAndLockout(t *testing.T) {
	t.Run("credentials, padding, and concurrent unknown users", func(t *testing.T) {
		e := newEnv(t)
		e.wantErr(e.fail("1.1.1.1"), auth.ErrWrongCredentials)
		if e.events("auth.sign_in_failed") != 1 || e.count(`SELECT COUNT(*) FROM sessions`) != 0 {
			t.Fatal("want 1 failure event and 0 sessions")
		}
		_, err := e.s.SignIn(e.ctx, "nobody", goodPassword, "1.1.1.2", "")
		e.wantErr(err, auth.ErrWrongCredentials)
		if len(e.slept) != 2 || e.slept[0] != auth.FailureFloor || e.slept[1] != auth.FailureFloor {
			t.Fatalf("slept %v", e.slept)
		}
		e.s.Sleep = func(context.Context, time.Duration) {}
		var wg sync.WaitGroup
		for range 4 {
			wg.Add(1)
			go func() { defer wg.Done(); _, _ = e.s.SignIn(e.ctx, "ghost", "x", "3.3.3.3", "") }()
		}
		wg.Wait()
	})

	t.Run("lockout threshold, per-IP isolation, expiry, settings, new IP, case", func(t *testing.T) {
		e := newEnv(t)
		for range 4 {
			_ = e.fail("1.1.1.1")
		}
		if !e.signIn("1.1.1.1").NewIP {
			t.Error("first sign-in must be new IP")
		}
		for range 3 {
			_ = e.fail("1.1.1.1")
			_ = e.fail("2.2.2.2")
		}
		e.signIn("1.1.1.1")
		e.signIn("2.2.2.2")

		for range 5 {
			_ = e.fail("4.4.4.4")
		}
		if e.events("auth.locked") != 1 {
			t.Fatal("want 1 auth.locked")
		}
		before := e.count(`SELECT COUNT(*) FROM sign_in_attempts`)
		e.advance(time.Minute)
		var le *auth.LockedError
		if _, err := e.s.SignIn(e.ctx, "admin", goodPassword, "4.4.4.4", ""); !errors.As(err, &le) || !le.Until.After(e.now) {
			t.Fatalf("locked err = %v", err)
		}
		if e.events("auth.locked") != 1 || e.count(`SELECT COUNT(*) FROM sign_in_attempts`) != before {
			t.Fatal("refused attempt recorded or re-locked")
		}
		e.advance(14*time.Minute + 5*time.Second)
		e.signIn("4.4.4.4")

		e.must(e.st.Set(e.ctx, "admin", "security", map[string]string{"security.lockout_failures": "3"}))
		for range 3 {
			_ = e.fail("5.5.5.5")
		}
		if _, err := e.s.SignIn(e.ctx, "admin", goodPassword, "5.5.5.5", ""); !errors.As(err, &le) {
			t.Fatalf("custom lockout = %v", err)
		}

		e.advance(10 * 24 * time.Hour)
		if e.signIn("1.1.1.1").NewIP {
			t.Error("10d later is not new")
		}
		e.advance(40 * 24 * time.Hour)
		if !e.signIn("1.1.1.1").NewIP {
			t.Error("40d later is new")
		}
		if r, err := e.s.SignIn(e.ctx, "ADMIN", goodPassword, "1.1.1.1", ""); err != nil || r.Session.MemberID != 1 {
			t.Fatalf("ADMIN sign-in: %+v %v", r.Session, err)
		}
		if m, err := e.s.MemberByUsername(e.ctx, "Admin"); err != nil || m.ID != 1 {
			t.Fatalf("Admin lookup: %+v %v", m, err)
		}
	})
}

func TestSessionsAndCSRF(t *testing.T) {
	t.Run("token hash, throttling, sign-out, CSRF, and expiry", func(t *testing.T) {
		e := newEnv(t)
		a, b := e.signIn("1.1.1.1"), e.signIn("2.2.2.2")
		var blob []byte
		_ = e.db.R.GetContext(e.ctx, &blob, `SELECT token_hash FROM sessions WHERE id = ?`, a.Session.ID)
		if len(a.Session.Token) != 43 || strings.Contains(string(blob), a.Session.Token) || len(blob) != 32 {
			t.Fatal("bad token storage")
		}
		if !e.s.CheckCSRF(a.Session.Token, a.Session.CSRF) || e.s.CheckCSRF(a.Session.Token, b.Session.CSRF) || e.s.CheckCSRF(a.Session.Token, "") {
			t.Fatal("CSRF check failed")
		}
		var ip string
		e.advance(30 * time.Second)
		_, err := e.s.Authenticate(e.ctx, a.Session.Token, "9.9.9.9")
		e.must(err)
		_ = e.db.R.GetContext(e.ctx, &ip, `SELECT last_ip FROM sessions WHERE id = ?`, a.Session.ID)
		if ip != "1.1.1.1" {
			t.Fatalf("throttled last_ip updated: %s", ip)
		}
		e.advance(31 * time.Second)
		_, _ = e.s.Authenticate(e.ctx, a.Session.Token, "9.9.9.9")
		_ = e.db.R.GetContext(e.ctx, &ip, `SELECT last_ip FROM sessions WHERE id = ?`, a.Session.ID)
		if ip != "9.9.9.9" {
			t.Fatalf("last_ip not updated: %s", ip)
		}

		e.must(e.s.SignOut(e.ctx, 1, a.Session.ID, "settings"))
		_ = e.s.SignOut(e.ctx, 1, a.Session.ID, "settings")
		_, err = e.s.Authenticate(e.ctx, a.Session.Token, "1.1.1.1")
		e.wantErr(err, auth.ErrNoSession)
		_, err = e.s.Authenticate(e.ctx, b.Session.Token, "2.2.2.2")
		e.must(err)
		if e.events("auth.signed_out") != 1 {
			t.Fatal("want 1 auth.signed_out")
		}
		e.signIn("3.3.3.3")
		if n, err := e.s.SignOutEverywhere(e.ctx, 1); err != nil || n != 2 || e.events("auth.signed_out_everywhere") != 1 {
			t.Fatalf("SignOutEverywhere n=%d err=%v", n, err)
		}
		if got, _ := e.s.Sessions(e.ctx, 1); len(got) != 0 {
			t.Fatal("sessions remain")
		}

		idle, abs := e.signIn("1.1.1.1"), e.signIn("2.2.2.2")
		var xe *auth.ExpiredError
		for day := range 30 {
			e.advance(24 * time.Hour)
			if day == 7 {
				if _, err := e.s.Authenticate(e.ctx, idle.Session.Token, "1.1.1.1"); !errors.As(err, &xe) || xe.Reason != "idle" {
					t.Fatalf("idle: %v", err)
				}
			}
			if day < 29 {
				_, err := e.s.Authenticate(e.ctx, abs.Session.Token, "2.2.2.2")
				e.must(err)
			}
		}
		e.advance(time.Minute)
		if _, err := e.s.Authenticate(e.ctx, abs.Session.Token, "2.2.2.2"); !errors.As(err, &xe) || xe.Reason != "absolute" {
			t.Fatalf("absolute: %v", err)
		}
	})
}

func TestPasswordsMembersAndUtils(t *testing.T) {
	t.Run("ChangePassword, ResetPassword, isolation, language, Telegram", func(t *testing.T) {
		e := newEnv(t)
		laptop, phone := e.signIn("1.1.1.1"), e.signIn("2.2.2.2")
		e.wantErr(e.s.ChangePassword(e.ctx, laptop.Session, "wrong wrong wrong", "a brand new password"), auth.ErrWrongCredentials)
		e.must(e.s.ChangePassword(e.ctx, laptop.Session, goodPassword, "a brand new password"))
		_, err := e.s.Authenticate(e.ctx, phone.Session.Token, "2.2.2.2")
		e.wantErr(err, auth.ErrNoSession)
		_, err = e.s.Authenticate(e.ctx, laptop.Session.Token, "1.1.1.1")
		e.must(err)

		e.advance(time.Second)
		for range 5 {
			_ = e.fail("1.1.1.1")
		}
		if n, err := e.s.ResetPassword(e.ctx, 1, goodPassword); err != nil || n != 1 {
			t.Fatalf("reset n=%d err=%v", n, err)
		}
		_, err = e.s.Authenticate(e.ctx, laptop.Session.Token, "1.1.1.1")
		e.wantErr(err, auth.ErrNoSession)
		var le *auth.LockedError
		if _, err := e.s.SignIn(e.ctx, "admin", goodPassword, "1.1.1.1", ""); !errors.As(err, &le) {
			t.Fatalf("lockout lost: %v", err)
		}
		_, err = e.s.SignIn(e.ctx, "admin", goodPassword, "3.3.3.3", "")
		e.must(err)

		e.wantErr(e.s.CreateFirstMember(e.ctx, "other", goodPassword), auth.ErrMembersExist)
		if err := e.s.SetLanguage(e.ctx, 1, "en"); err != nil || e.events("member.language_changed") != 0 {
			t.Fatal("same language recorded event")
		}
		e.must(e.s.SetLanguage(e.ctx, 1, "ru"))
		if m, _ := e.s.Member(e.ctx, 1); m.Language != "ru" || e.events("member.language_changed") != 1 {
			t.Fatalf("lang=%s", m.Language)
		}
		e.must(e.s.SetTelegramChat(e.ctx, 1, "12345", "Admin"))
		if r, ok, err := e.s.MemberByTelegramChat(e.ctx, "12345"); err != nil || !ok || r.ID != 1 {
			t.Fatalf("MemberByTelegramChat: %+v %v %v", r, ok, err)
		}
		if _, ok, err := e.s.MemberByTelegramChat(e.ctx, "99999"); err != nil || ok {
			t.Fatalf("unknown chat: %v %v", ok, err)
		}

		anna := e.addMember("anna")
		e.advance(time.Hour)
		mine := e.signIn("1.1.1.1")
		theirs, err := e.s.SignIn(e.ctx, "anna", goodPassword, "1.1.1.1", "")
		if err != nil || theirs.Session.MemberID != anna || !theirs.NewIP {
			t.Fatalf("anna: %+v %v", theirs, err)
		}
		var actor, subject string
		_ = e.db.R.QueryRowContext(e.ctx, `SELECT actor, subject_type || ':' || subject_id FROM events WHERE type = 'auth.signed_in' ORDER BY id DESC LIMIT 1`).Scan(&actor, &subject)
		if actor != events.MemberActor(anna) || subject != "member:2" {
			t.Fatalf("actor=%q subject=%q", actor, subject)
		}
		if got, _ := e.s.Sessions(e.ctx, 1); len(got) != 2 || got[0].ID != mine.Session.ID {
			t.Fatalf("member 1 sessions: %+v", got)
		}
		_ = e.s.SignOut(e.ctx, 1, theirs.Session.ID, "settings")
		if n, _ := e.s.SignOutEverywhere(e.ctx, 1); n != 2 {
			t.Fatalf("ended %d", n)
		}
		_, err = e.s.Authenticate(e.ctx, theirs.Session.Token, "1.1.1.1")
		e.must(err)
		_, _ = e.s.ResetPassword(e.ctx, anna, "another long password")
		_, err = e.s.SignIn(e.ctx, "admin", goodPassword, "1.1.1.1", "")
		e.must(err)
	})

	t.Run("password length, Argon2, BrowserName", func(t *testing.T) {
		e := newEnv(t)
		for _, c := range []struct {
			pw   string
			want error
		}{
			{strings.Repeat("a", 11), auth.ErrPasswordTooShort}, {strings.Repeat("a", 12), nil},
			{strings.Repeat("я", 12), nil}, {strings.Repeat("я", 11), auth.ErrPasswordTooShort},
			{strings.Repeat("a", 1025), auth.ErrPasswordTooLong},
		} {
			_, err := e.s.ResetPassword(e.ctx, 1, c.pw)
			if (c.want == nil) != (err == nil) || (c.want != nil && !errors.Is(err, c.want)) {
				t.Errorf("%d bytes: %v, want %v", len(c.pw), err, c.want)
			}
		}
		h, err := auth.Hash(auth.Params{Memory: 1024, Time: 1, Threads: 1}, "secret")
		if err != nil || !strings.HasPrefix(h, "$argon2id$v=19$m=1024,t=1,p=1$") {
			t.Fatalf("hash %q %v", h, err)
		}
		if ok, _ := auth.Verify(h, "secret"); !ok {
			t.Error("right pw refused")
		}
		if ok, _ := auth.Verify(h, "Secret"); ok {
			t.Error("wrong pw accepted")
		}
		for _, bad := range []string{"", "plain", strings.Replace(h, "argon2id", "argon2i", 1), "$argon2id$v=19$m=999999999,t=1,p=1$AAAA$AAAA", h[:len(h)-3] + "!!!"} {
			if ok, err := auth.Verify(bad, "secret"); ok || err == nil {
				t.Errorf("tampered %q accepted", bad)
			}
		}
		for ua, want := range map[string]string{
			"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 Chrome/120.0 Safari/537.36":                  "Chrome on macOS",
			"Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605 Version/17.0 Mobile/15E148 Safari/604.1": "Safari on iOS",
			"Mozilla/5.0 (X11; Linux x86_64; rv:120.0) Gecko/20100101 Firefox/120.0":                                         "Firefox on Linux",
			"Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/120.0 Safari/537.36 Edg/120.0":                                 "Edge on Windows",
			"": "Unknown browser",
		} {
			if got := auth.BrowserName(ua); got != want {
				t.Errorf("%q = %q, want %q", ua, got, want)
			}
		}
	})
}
