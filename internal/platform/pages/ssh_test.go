package pages_test

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"golang.org/x/crypto/ssh"
)

func pinnedThenChanged(t *testing.T) (s *sitetest.Site, l *sitetest.Login, srv *sshxtest.Server, old, now string, id int64) {
	t.Helper()
	s = sitetest.New(t, sitetest.Options{})
	l = s.SignIn("")
	line, _, err := s.App.SSH.PublicKey(context.Background())
	sitetest.Must(t, err)
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	sitetest.Must(t, err)
	srv = sshxtest.NewServer(t, pub)
	tg := sshx.Target{Hop: sshx.Hop{Address: srv.Addr, User: "root", Subject: "server:1"}}
	c, err := s.App.SSH.Connect(context.Background(), tg, nil)
	sitetest.Must(t, err)
	_ = c.Close()
	old = ssh.FingerprintSHA256(srv.HostKey())
	srv.RotateHostKey()
	now = ssh.FingerprintSHA256(srv.HostKey())
	var changed *sshx.HostKeyChangedError
	if _, err := s.App.SSH.Connect(context.Background(), tg, nil); !errors.As(err, &changed) {
		t.Fatalf("want a changed key, got %v", err)
	}
	hosts, _ := s.App.SSH.KnownHosts(context.Background())
	return s, l, srv, old, now, hosts[0].ID
}

func TestKnownHostActions(t *testing.T) {
	s, l, srv, old, now, id := pinnedThenChanged(t)
	idStr := "/settings/ssh/hosts/" + strconv.FormatInt(id, 10)
	sitetest.MustContain(t, l.MustGet("/settings/general"), `href="/settings/ssh"`)

	line, fp, _ := s.App.SSH.PublicKey(context.Background())
	sitetest.MustContain(t, l.MustGet("/settings/ssh"), srv.Addr, old, now, "Accept new key", "server:1", line, fp, "Regenerate")

	for _, act := range []string{"/accept", "/forget"} {
		sitetest.ExpectCode(t, s.Do(sitetest.Req{Method: "POST", Path: idStr + act, Cookies: []*http.Cookie{l.Cookie}, Form: url.Values{}}), 403)
	}
	if hosts, _ := s.App.SSH.KnownHosts(context.Background()); len(hosts) != 1 || hosts[0].PendingFingerprint != now {
		t.Fatal("a refused request changed the host")
	}

	l.MustRedirect(idStr+"/accept", nil, "")
	if ev := s.Events("ssh.host_key_accepted"); len(ev) != 1 || ev[0].Actor != events.MemberActor(1) || ev[0].Payload["old"] != old || ev[0].Payload["new"] != now {
		t.Fatalf("events: %+v", ev)
	}
	page := l.MustGet("/settings/ssh")
	sitetest.MustContain(t, page, now)
	sitetest.MustNotContain(t, page, "Accept new key")

	l.MustRedirect(idStr+"/accept", nil, "")
	if len(s.Events("ssh.host_key_accepted")) != 1 {
		t.Fatal("second accept recorded an event")
	}

	l.MustRedirect(idStr+"/forget", nil, "")
	if hosts, _ := s.App.SSH.KnownHosts(context.Background()); len(hosts) != 0 {
		t.Fatal("the host is still pinned")
	}
	l.MustPost(idStr+"/forget", nil, 404)
	l.MustPost("/settings/ssh/hosts/nope/accept", nil, 404)
}

func TestRegenerateAndPersonalKeysPages(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	_, before, _ := s.App.SSH.PublicKey(context.Background())

	l.MustRedirect("/settings/ssh/regenerate", nil, "/settings/ssh?saved=regenerated")
	if _, after, _ := s.App.SSH.PublicKey(context.Background()); after == before {
		t.Fatal("the key was not replaced")
	}
	if got := s.Events("ssh.key_generated"); len(got) != 2 || got[1].Payload["regenerated"] != true {
		t.Fatalf("events: %+v", got)
	}

	sitetest.MustContain(t, l.MustPost("/settings/ssh/personal-keys", url.Values{"keys": {"# mine\nnot a key\r\n"}}, 422),
		"line 2 is not a public key", "not a key")
	good := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl me@laptop"
	l.MustRedirect("/settings/ssh/personal-keys", url.Values{"keys": {good + "\r\n\r\n"}}, "")
	sitetest.MustContain(t, l.MustGet("/settings/ssh?saved=keys"), good, "Personal keys saved.")
}
