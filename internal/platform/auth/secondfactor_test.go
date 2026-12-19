package auth_test

import (
	"bytes"
	"context"
	"encoding/base32"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/auth/authtest"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

var s1 = auth.Session{ID: 1, MemberID: 1}

func (e *env) enableTOTP() string {
	e.t.Helper()
	setup, err := e.s.BeginTOTP(e.ctx, s1, goodPassword)
	e.must(err)
	e.must(e.s.EnableTOTP(e.ctx, s1, setup.Token, auth.CodeAt(setup.Secret, e.now)))
	e.advance(30 * time.Second)
	return setup.Secret
}

func (e *env) pending(ip string) string {
	e.t.Helper()
	r := e.signIn(ip)
	if r.Pending == "" || r.Session.Token != "" {
		e.t.Fatalf("want pending, got %+v", r)
	}
	return r.Pending
}

func newPasskeyEnv(t *testing.T) *env {
	e := newEnv(t)
	e.must(e.s.EnablePasskeys(&url.URL{Scheme: "https", Host: "proxier.example.com"}))
	return e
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

func TestTOTP(t *testing.T) {
	t.Run("setup, enable, disable, expiry", func(t *testing.T) {
		e := newEnv(t)
		if r := e.signIn("1.1.1.1"); r.Pending != "" || r.Session.Token == "" || !strings.Contains(e.lastPayload("auth.signed_in"), `"method":"password"`) {
			t.Fatal("password-only sign-in failed")
		}
		_, err := e.s.BeginTOTP(e.ctx, s1, "wrong password!!")
		e.wantErr(err, auth.ErrWrongCredentials)
		setup, err := e.s.BeginTOTP(e.ctx, s1, goodPassword)
		if err != nil || !strings.HasPrefix(setup.URI, "otpauth://totp/Proxier:admin?") || !strings.Contains(setup.URI, "secret="+setup.Secret) {
			t.Fatalf("setup=%+v err=%v", setup, err)
		}
		code := auth.CodeAt(setup.Secret, e.now)
		tampered := []byte(setup.Token)
		tampered[5] ^= 1
		e.wantErr(e.s.EnableTOTP(e.ctx, s1, setup.Token, "000000"), auth.ErrWrongCode)
		if e.s.EnableTOTP(e.ctx, auth.Session{ID: 2, MemberID: 1}, setup.Token, code) == nil || e.s.EnableTOTP(e.ctx, s1, string(tampered), code) == nil {
			t.Fatal("bad session or tampered token accepted")
		}
		e.must(e.s.EnableTOTP(e.ctx, s1, setup.Token, code))
		var stored []byte
		_ = e.db.R.GetContext(e.ctx, &stored, `SELECT secret FROM totp`)
		raw, _ := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(setup.Secret)
		if bytes.Contains(stored, raw) {
			t.Fatal("secret stored in plain text")
		}
		_, err = e.s.BeginTOTP(e.ctx, s1, goodPassword)
		e.wantErr(err, auth.ErrTOTPOn)
		e.wantErr(e.s.DisableTOTP(e.ctx, 1, "wrong password!!"), auth.ErrWrongCredentials)
		e.must(e.s.DisableTOTP(e.ctx, 1, goodPassword))
		e.wantErr(e.s.DisableTOTP(e.ctx, 1, goodPassword), auth.ErrTOTPOff)

		setup2, _ := e.s.BeginTOTP(e.ctx, s1, goodPassword)
		e.advance(auth.TOTPSetupTTL + time.Second)
		e.wantErr(e.s.EnableTOTP(e.ctx, s1, setup2.Token, auth.CodeAt(setup2.Secret, e.now)), auth.ErrSetupExpired)
	})

	t.Run("sign-in code, replay, lockout, limits, disable mid-pending", func(t *testing.T) {
		e := newEnv(t)
		secret := e.enableTOTP()
		p := e.pending("1.1.1.1")
		if e.count(`SELECT COUNT(*) FROM sessions`) != 0 || e.count(`SELECT COUNT(*) FROM sign_in_attempts WHERE success = 1`) != 0 {
			t.Fatal("pending created session or success")
		}
		code := auth.CodeAt(secret, e.now)
		r, err := e.s.SignInCode(e.ctx, p, code, "1.1.1.1", ua)
		if err != nil || r.Session.Token == "" || !strings.Contains(e.lastPayload("auth.signed_in"), `"method":"password+code"`) {
			t.Fatalf("code sign-in: %v %+v", err, r)
		}
		_, err = e.s.SignInCode(e.ctx, p, code, "1.1.1.1", ua)
		e.wantErr(err, auth.ErrSignInExpired)
		_, err = e.s.SignInCode(e.ctx, e.pending("1.1.1.1"), code, "1.1.1.1", ua)
		e.wantErr(err, auth.ErrWrongCode)

		e.slept = nil
		_ = e.fail("2.2.2.2")
		_ = e.fail("2.2.2.2")
		p = e.pending("2.2.2.2")
		for range 3 {
			_, _ = e.s.SignInCode(e.ctx, p, "000000", "2.2.2.2", ua)
		}
		if pl := e.lastPayload("auth.sign_in_failed"); !strings.Contains(pl, `"stage":"code"`) || strings.Contains(pl, "000000") || len(e.slept) != 5 {
			t.Fatalf("payload=%s slept=%d", pl, len(e.slept))
		}
		var locked *auth.LockedError
		if _, err := e.s.SignInCode(e.ctx, p, auth.CodeAt(secret, e.now), "2.2.2.2", ua); !errors.As(err, &locked) {
			t.Fatalf("code during lock: %v", err)
		}
		if _, err := e.s.SignIn(e.ctx, "admin", goodPassword, "2.2.2.2", ua); !errors.As(err, &locked) {
			t.Fatalf("pw during lock: %v", err)
		}

		_ = e.st.Set(e.ctx, "admin", "security", map[string]string{"security.lockout_failures": "20"})
		p = e.pending("3.3.3.3")
		for range auth.MaxCodeTries {
			_, _ = e.s.SignInCode(e.ctx, p, "000000", "3.3.3.3", ua)
		}
		_, err = e.s.SignInCode(e.ctx, p, auth.CodeAt(secret, e.now), "3.3.3.3", ua)
		e.wantErr(err, auth.ErrSignInExpired)
		_, err = e.s.SignInCode(e.ctx, e.pending("3.3.3.3"), auth.CodeAt(secret, e.now), "4.4.4.4", ua)
		e.wantErr(err, auth.ErrSignInExpired)
		p = e.pending("3.3.3.3")
		e.advance(auth.PendingTTL)
		_, err = e.s.SignInCode(e.ctx, p, auth.CodeAt(secret, e.now), "3.3.3.3", ua)
		e.wantErr(err, auth.ErrSignInExpired)
		p = e.pending("3.3.3.3")
		e.must(e.s.DisableTOTP(e.ctx, 1, goodPassword))
		_, err = e.s.SignInCode(e.ctx, p, auth.CodeAt(secret, e.now), "3.3.3.3", ua)
		e.wantErr(err, auth.ErrSignInExpired)
	})

	t.Run("ResetSecondFactor and pre-members admin:totp AAD", func(t *testing.T) {
		e := newEnv(t)
		if r, err := e.s.ResetSecondFactor(e.ctx, 1); err != nil || r != (auth.SecondFactorReset{}) || e.events("auth.second_factor_reset") != 0 {
			t.Fatalf("empty reset: %+v %v", r, err)
		}
		secret := e.enableTOTP()
		_, _ = e.s.SignInCode(e.ctx, e.pending("1.1.1.1"), auth.CodeAt(secret, e.now), "1.1.1.1", ua)
		e.db.W.MustExec(`INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (1, x'01', 'Phone', '{}', '')`)
		r, err := e.s.ResetSecondFactor(e.ctx, 1)
		if err != nil || r != (auth.SecondFactorReset{TOTP: true, Passkeys: 1, Sessions: 1}) ||
			e.count(`SELECT COUNT(*) FROM totp`)+e.count(`SELECT COUNT(*) FROM passkeys`) != 0 ||
			e.count(`SELECT COUNT(*) FROM sessions WHERE end_reason = 'second_factor_reset'`) != 1 ||
			!strings.Contains(e.lastPayload("auth.second_factor_reset"), `"via":"cli"`) {
			t.Fatalf("reset: %+v %v", r, err)
		}

		d := dbtest.Open(t)
		dbtest.DownTo(t, d, dbtest.Platform, 6)
		v, _ := vault.New(make([]byte, 32))
		phc, _ := auth.Hash(auth.Params{Memory: 1024, Time: 1, Threads: 1}, goodPassword)
		rawSec := bytes.Repeat([]byte{9}, 20)
		dbtest.MustExec(t, d, `INSERT INTO admin (id, username, password_hash, language, created_at, password_changed_at, webauthn_user_id) VALUES (1, 'admin', ?, 'en', '2026-10-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z', randomblob(32))`, phc)
		dbtest.MustExec(t, d, `INSERT INTO totp (id, secret, created_at) VALUES (1, ?, '2026-10-01T00:00:00.000Z')`, v.Seal(rawSec, "admin:totp"))
		if err := db.MigrateUp(context.Background(), d, dbtest.Discard, dbtest.Platform); err != nil {
			t.Fatal(err)
		}
		e2 := newEnvOn(t, d, v)
		code := auth.CodeAt(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(rawSec), e2.now)
		if res, err := e2.s.SignInCode(e2.ctx, e2.pending("1.1.1.1"), code, "1.1.1.1", ua); err != nil || res.Session.MemberID != 1 {
			t.Fatalf("upgraded totp: %+v %v", res.Session, err)
		}
	})
}

func TestPasskeys(t *testing.T) {
	t.Run("lifecycle, validation, TOTP bypass, removal", func(t *testing.T) {
		e0 := newEnv(t)
		_, _, err := e0.s.BeginPasskeySignIn()
		e0.wantErr(err, auth.ErrPasskeysOff)

		e := newPasskeyEnv(t)
		_, _, err = e.s.BeginPasskey(e.ctx, s1, "Key", "wrong password!!")
		e.wantErr(err, auth.ErrWrongCredentials)
		for _, bad := range []string{"", "   ", strings.Repeat("я", auth.MaxPasskeyName+1)} {
			_, _, err := e.s.BeginPasskey(e.ctx, s1, bad, goodPassword)
			e.wantErr(err, auth.ErrPasskeyName)
		}

		a := authtest.New(t, "https://proxier.example.com")
		e.must(e.addPasskey(a, " MacBook "))
		e.wantErr(e.addPasskey(a, "Dup"), auth.ErrPasskeyRejected)
		e.enableTOTP()
		a.Count = 1
		r, err := e.passkeySignIn(a, "1.1.1.1")
		if err != nil || r.Session.Token == "" || r.Pending != "" || !strings.Contains(e.lastPayload("auth.signed_in"), `"method":"passkey"`) {
			t.Fatalf("sign-in: %v %+v", err, r)
		}
		keys, err := e.s.Passkeys(e.ctx, 1)
		if err != nil || len(keys) != 1 || keys[0].Name != "MacBook" || keys[0].LastUsedAt.IsZero() {
			t.Fatalf("keys: %+v %v", keys, err)
		}
		if on, _ := e.s.HasPasskeys(e.ctx); !on {
			t.Fatal("HasPasskeys false")
		}
		stranger := authtest.New(t, "https://proxier.example.com")
		stranger.User = a.User
		_, err = e.passkeySignIn(stranger, "1.1.1.1")
		e.wantErr(err, auth.ErrPasskeyRejected)
		e.wantErr(e.s.RemovePasskey(e.ctx, 1, keys[0].ID, "wrong password!!"), auth.ErrWrongCredentials)
		e.must(e.s.RemovePasskey(e.ctx, 1, keys[0].ID, goodPassword))
		e.wantErr(e.s.RemovePasskey(e.ctx, 1, keys[0].ID, goodPassword), auth.ErrNoPasskey)
		_, err = e.passkeySignIn(a, "1.1.1.1")
		e.wantErr(err, auth.ErrPasskeyRejected)
	})

	t.Run("security checks, replay, expiry, crossover, lockout, isolation", func(t *testing.T) {
		e := newPasskeyEnv(t)
		a := authtest.New(t, "https://proxier.example.com")
		a.Flags = authtest.FlagUP
		e.wantErr(e.addPasskey(a, "Key"), auth.ErrPasskeyRejected)
		a.Flags, a.Origin = authtest.FlagUP|authtest.FlagUV, "https://proxier.example.com.evil.example"
		e.wantErr(e.addPasskey(a, "Key"), auth.ErrPasskeyRejected)
		a.Origin = "https://proxier.example.com"
		e.must(e.addPasskey(a, "Key"))

		for _, mut := range []func(){
			func() { a.Flags = authtest.FlagUP },
			func() { a.Flags, a.Origin = authtest.FlagUP|authtest.FlagUV, "https://evil.example" },
			func() { a.Origin, a.RPID = "https://proxier.example.com", "evil.example" },
		} {
			mut()
			_, err := e.passkeySignIn(a, "1.1.1.1")
			e.wantErr(err, auth.ErrPasskeyRejected)
		}
		a.RPID, a.Count = "proxier.example.com", 10
		_, err := e.passkeySignIn(a, "2.2.2.2")
		e.must(err)
		a.Count = 3
		_, err = e.passkeySignIn(a, "2.2.2.2")
		e.wantErr(err, auth.ErrPasskeyRejected)
		a.Count = 11

		opts, tok, _ := e.s.BeginPasskeySignIn()
		body := a.Get(opts)
		_, err = e.s.FinishPasskeySignIn(e.ctx, tok, body, "2.2.2.2", ua)
		e.must(err)
		_, err = e.s.FinishPasskeySignIn(e.ctx, tok, body, "2.2.2.2", ua)
		e.wantErr(err, auth.ErrCeremonyExpired)
		_, err = e.s.FinishPasskeySignIn(e.ctx, "nope", body, "2.2.2.2", ua)
		e.wantErr(err, auth.ErrCeremonyExpired)
		opts, tok, _ = e.s.BeginPasskeySignIn()
		e.advance(auth.CeremonyTTL)
		_, err = e.s.FinishPasskeySignIn(e.ctx, tok, a.Get(opts), "2.2.2.2", ua)
		e.wantErr(err, auth.ErrCeremonyExpired)
		opts, tok, _ = e.s.BeginPasskey(e.ctx, s1, "X", goodPassword)
		e.wantErr(e.s.FinishPasskey(e.ctx, auth.Session{ID: 2, MemberID: 1}, tok, a.Create(opts)), auth.ErrCeremonyExpired)
		opts, tok, _ = e.s.BeginPasskey(e.ctx, s1, "X", goodPassword)
		_, err = e.s.FinishPasskeySignIn(e.ctx, tok, a.Get(opts), "2.2.2.2", ua)
		e.wantErr(err, auth.ErrCeremonyExpired)
		opts, tok, _ = e.s.BeginPasskeySignIn()
		e.wantErr(e.s.FinishPasskey(e.ctx, s1, tok, a.Create(opts)), auth.ErrCeremonyExpired)

		for range 5 {
			_ = e.fail("9.9.9.9")
		}
		var locked *auth.LockedError
		if _, err := e.passkeySignIn(a, "9.9.9.9"); !errors.As(err, &locked) {
			t.Fatalf("locked passkey: %v", err)
		}

		anna := e.addMember("anna")
		sess := auth.Session{ID: 2, MemberID: anna}
		b := authtest.New(t, "https://proxier.example.com")
		opts, tok, _ = e.s.BeginPasskey(e.ctx, sess, "Anna's phone", goodPassword)
		e.must(e.s.FinishPasskey(e.ctx, sess, tok, b.Create(opts)))
		b.Count = 1
		if r, err := e.passkeySignIn(b, "3.3.3.3"); err != nil || r.Session.MemberID != anna {
			t.Fatalf("anna passkey: %+v %v", r.Session, err)
		}
		theirs, _ := e.s.Passkeys(e.ctx, anna)
		e.wantErr(e.s.RemovePasskey(e.ctx, 1, theirs[0].ID, goodPassword), auth.ErrNoPasskey)
	})
}
