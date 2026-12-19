package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

type scripted struct {
	t       *testing.T
	answers []string
	asked   []string
}

func (s *scripted) next(prompt string) (string, error) {
	s.asked = append(s.asked, prompt)
	if len(s.answers) == 0 {
		s.t.Fatalf("asked %q with no answers left", prompt)
	}
	a := s.answers[0]
	s.answers = s.answers[1:]
	return a, nil
}
func (s *scripted) Line(p string) (string, error)     { return s.next(p) }
func (s *scripted) Password(p string) (string, error) { return s.next(p) }

func newAuth(t *testing.T) *auth.Service {
	t.Helper()
	d := dbtest.Open(t)
	v, _ := vault.New(make([]byte, 32))
	ev := events.NewCatalog()
	sitetest.Must(t, ev.Declare(append(auth.Events, settings.ChangedEvent)...))
	st := settings.New(d, v, ev)
	sitetest.Must(t, st.Register(auth.SecuritySection, settings.Section{Name: "general", Module: "platform", Fields: []settings.Field{
		{Key: "general.language", Kind: settings.Enum, Default: "en", Options: []string{"en", "ru"}},
	}}))
	a := auth.New(d, v, ev, st)
	a.Params = auth.Params{Memory: 1024, Time: 1, Threads: 1}
	a.Sleep = func(context.Context, time.Duration) {}
	return a
}

func TestCreateAdmin(t *testing.T) {
	t.Run("asks again for short password", func(t *testing.T) {
		a := newAuth(t)
		var out bytes.Buffer
		sitetest.Must(t, createAdmin(t.Context(), a, &scripted{t: t, answers: []string{"admin", "short-11-ch", "short-11-ch", "long enough password", "long enough password"}}, &out))
		sitetest.MustContain(t, out.String(), "at least 12 characters")
		if m, err := a.MemberByUsername(t.Context(), "admin"); err != nil || m.ID != 1 {
			t.Errorf("first member: %+v, %v", m, err)
		}
	})
	t.Run("gives up after three rounds", func(t *testing.T) {
		a := newAuth(t)
		if err := createAdmin(t.Context(), a, &scripted{t: t, answers: []string{"admin", "a", "b", "a", "b", "a", "b"}}, &bytes.Buffer{}); err == nil {
			t.Fatal("want error after three bad rounds")
		}
		if ok, _ := a.HasMembers(t.Context()); ok {
			t.Error("member created")
		}
	})
	t.Run("refuses when a member exists", func(t *testing.T) {
		a := newAuth(t)
		sitetest.Must(t, a.CreateFirstMember(t.Context(), "admin", "long enough password"))
		p := &scripted{t: t}
		var out bytes.Buffer
		if err := createAdmin(t.Context(), a, p, &out); !errors.Is(err, errMembersExist) || !strings.Contains(out.String(), "A member already exists") || len(p.asked) != 0 {
			t.Fatalf("err=%v out=%q asked=%v", err, out.String(), p.asked)
		}
		if err := a.CreateFirstMember(t.Context(), "other", "long enough password"); !errors.Is(err, auth.ErrMembersExist) {
			t.Errorf("second first member: %v", err)
		}
	})
}

func TestResetCommandsUnknownMemberErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seed   bool
		user   string
		want   string
		second bool
	}{
		{"pw/no members", false, "admin", "use create-admin", false},
		{"pw/unknown", true, "nobody", `There is no member "nobody".`, false},
		{"2fa/no members", false, "admin", "use create-admin", true},
		{"2fa/unknown", true, "nobody", `There is no member "nobody".`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAuth(t)
			if tc.seed {
				sitetest.Must(t, a.CreateFirstMember(t.Context(), "admin", "long enough password"))
			}
			p := &scripted{t: t}
			var out bytes.Buffer
			var err error
			if tc.second {
				err = resetSecondFactor(t.Context(), a, tc.user, &out)
			} else {
				err = resetPassword(t.Context(), a, tc.user, p, &out)
			}
			if !errors.Is(err, auth.ErrNoMember) || !strings.Contains(out.String(), tc.want) || len(p.asked) != 0 {
				t.Fatalf("err=%v out=%q asked=%v", err, out.String(), p.asked)
			}
		})
	}
}

func TestResetPasswordAndSecondFactorEndSessions(t *testing.T) {
	a := newAuth(t)
	sitetest.Must(t, a.CreateFirstMember(t.Context(), "admin", "long enough password"))
	res, err := a.SignIn(t.Context(), "admin", "long enough password", "1.1.1.1", "")
	sitetest.Must(t, err)
	var out bytes.Buffer
	sitetest.Must(t, resetPassword(t.Context(), a, "Admin", &scripted{t: t, answers: []string{"a brand new password", "a brand new password"}}, &out))
	if _, err := a.Authenticate(t.Context(), res.Session.Token, "1.1.1.1"); !errors.Is(err, auth.ErrNoSession) {
		t.Errorf("session survived: %v", err)
	}
	sitetest.MustContain(t, out.String(), "1 session(s) ended")

	res, err = a.SignIn(t.Context(), "admin", "a brand new password", "1.1.1.1", "")
	sitetest.Must(t, err)
	out.Reset()
	sitetest.Must(t, resetSecondFactor(t.Context(), a, "admin", &out))
	if _, err := a.Authenticate(t.Context(), res.Session.Token, "1.1.1.1"); !errors.Is(err, auth.ErrNoSession) {
		t.Errorf("session survived: %v", err)
	}
	sitetest.MustContain(t, out.String(), "Authenticator app was off, 0 passkey(s) removed, 1 session(s) ended.")
}
