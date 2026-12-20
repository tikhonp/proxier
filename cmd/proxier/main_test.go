package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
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

func TestRunUsageAndHealthcheck(t *testing.T) {
	for args, want := range map[string]int{"": 2, "nope": 2, "help": 0, "version": 0} {
		if got := run(strings.Fields(args), &bytes.Buffer{}, &bytes.Buffer{}); got != want {
			t.Errorf("run(%q) = %d, want %d", args, got, want)
		}
	}
	status := http.StatusOK
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(status)
	}))
	defer srv.Close()
	listen := srv.Listener.Addr().String()
	for _, tc := range []struct {
		name, listen string
		status, want int
		closeSrv     bool
	}{
		{"healthy", listen, 200, 0, false}, {":port form", ":" + listen[strings.LastIndex(listen, ":")+1:], 200, 0, false},
		{"unhealthy", listen, 503, 1, false}, {"bad addr", "not an address", 200, 1, false}, {"closed", listen, 200, 1, true},
	} {
		status = tc.status
		if tc.closeSrv {
			srv.Close()
		}
		env := func(k string) string { return map[string]string{"PROXIER_LISTEN": tc.listen}[k] }
		if got := healthcheck(env, &bytes.Buffer{}); got != tc.want {
			t.Errorf("%s: exit %d, want %d", tc.name, got, tc.want)
		}
	}
}

func TestEveryCancelLinkTakesEsc(t *testing.T) {
	cancelLink, sharedCancel, seen := regexp.MustCompile(`<a [^>]*>\{ (?:i18n\.T|T|tr)\(ctx, "ui\.cancel"\) \}</a>`), regexp.MustCompile(`@(?:ui\.)?(?:CancelLink|FormActions|DeletePage)\(`), 0
	sitetest.Must(t, filepath.WalkDir("../../internal", func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".templ") {
			return err
		}
		b, err := os.ReadFile(path)
		if err == nil {
			for _, a := range cancelLink.FindAllString(string(b), -1) {
				if seen++; !strings.Contains(a, "data-cancel") && !strings.Contains(a, "data-dialog-close") {
					t.Errorf("%s: a Cancel esc doesn't reach: %s", path, a)
				}
			}
			seen += len(sharedCancel.FindAllString(string(b), -1))
		}
		return err
	}))
	if seen < 40 {
		t.Fatalf("found %d Cancel links, want >= 40", seen)
	}
}

func TestEverySidebarPageHasItsOwnGoKey(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: modules()})
	side := sitetest.Between(s.SignIn("").MustGet("/"), `<nav class="side pc-side"`, "</nav>")
	links := regexp.MustCompile(`<a href="([^"]+)" data-goto="([^"]*)"`).FindAllStringSubmatch(side, -1)
	if side == "" || len(links) < 15 {
		t.Fatalf("sidebar has %d pages, want >= 15", len(links))
	}
	taken := map[string]string{}
	for _, l := range links {
		switch href, key := l[1], l[2]; {
		case key == "" || key == "g":
			t.Errorf("%s has invalid g key %q", href, key)
		case taken[key] != "":
			t.Errorf("%s and %s both take g %s", taken[key], href, key)
		default:
			taken[key] = href
		}
	}
}

type scripted struct {
	t              *testing.T
	answers, asked []string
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
	d, ev := dbtest.Open(t), events.NewCatalog()
	v, _ := vault.New(make([]byte, 32))
	sitetest.Must(t, ev.Declare(append(auth.Events, settings.ChangedEvent)...))
	st := settings.New(d, v, ev)
	sitetest.Must(t, st.Register(auth.SecuritySection, settings.Section{Name: "general", Module: "platform", Fields: []settings.Field{
		{Key: "general.language", Kind: settings.Enum, Default: "en", Options: []string{"en", "ru"}},
	}}))
	a := auth.New(d, v, ev, st)
	a.Params, a.Sleep = auth.Params{Memory: 1024, Time: 1, Threads: 1}, func(context.Context, time.Duration) {}
	return a
}

func TestCreateAdminAndResetCommands(t *testing.T) {
	a, out := newAuth(t), bytes.Buffer{}
	sitetest.Must(t, createAdmin(t.Context(), a, &scripted{t: t, answers: []string{"admin", "short-11-ch", "short-11-ch", "long enough password", "long enough password"}}, &out))
	sitetest.MustContain(t, out.String(), "at least 12 characters")
	if m, err := a.MemberByUsername(t.Context(), "admin"); err != nil || m.ID != 1 {
		t.Fatalf("first member: %+v, %v", m, err)
	}
	a2 := newAuth(t)
	if createAdmin(t.Context(), a2, &scripted{t: t, answers: []string{"admin", "a", "b", "a", "b", "a", "b"}}, &bytes.Buffer{}) == nil {
		t.Fatal("want error after three bad rounds")
	}
	if ok, _ := a2.HasMembers(t.Context()); ok {
		t.Error("member created")
	}
	p := &scripted{t: t}
	out.Reset()
	if err := createAdmin(t.Context(), a, p, &out); !errors.Is(err, errMembersExist) || !strings.Contains(out.String(), "A member already exists") || len(p.asked) != 0 {
		t.Fatalf("err=%v out=%q asked=%v", err, out.String(), p.asked)
	}
	if err := a.CreateFirstMember(t.Context(), "other", "long enough password"); !errors.Is(err, auth.ErrMembersExist) {
		t.Errorf("second first member: %v", err)
	}

	for _, tc := range []struct {
		name, user, want string
		seed, second     bool
	}{
		{"pw/no members", "admin", "use create-admin", false, false}, {"pw/unknown", "nobody", `There is no member "nobody".`, true, false},
		{"2fa/no members", "admin", "use create-admin", false, true}, {"2fa/unknown", "nobody", `There is no member "nobody".`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, p, out := newAuth(t), &scripted{t: t}, bytes.Buffer{}
			if tc.seed {
				sitetest.Must(t, a.CreateFirstMember(t.Context(), "admin", "long enough password"))
			}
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

	checkReset := func(pw string, fn func() error, want string) {
		res, err := a.SignIn(t.Context(), "admin", pw, "1.1.1.1", "")
		sitetest.Must(t, err)
		out.Reset()
		sitetest.Must(t, fn())
		if _, err := a.Authenticate(t.Context(), res.Session.Token, "1.1.1.1"); !errors.Is(err, auth.ErrNoSession) {
			t.Errorf("session survived: %v", err)
		}
		sitetest.MustContain(t, out.String(), want)
	}
	checkReset("long enough password", func() error {
		return resetPassword(t.Context(), a, "Admin", &scripted{t: t, answers: []string{"a brand new password", "a brand new password"}}, &out)
	}, "1 session(s) ended")
	checkReset("a brand new password", func() error { return resetSecondFactor(t.Context(), a, "admin", &out) },
		"Authenticator app was off, 0 passkey(s) removed, 1 session(s) ended.")
}
