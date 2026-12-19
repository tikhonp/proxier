package sshx

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"golang.org/x/crypto/ssh"
)

func TestIdentityAndPersonalKeys(t *testing.T) {
	ctx := context.Background()
	t.Run("generated once, sealed with AAD, and regenerated", func(t *testing.T) {
		e := newEnv(t)
		line1, fp1, err := e.ssh.PublicKey(ctx)
		if err != nil || !strings.HasPrefix(line1, "ssh-ed25519 ") || !strings.HasSuffix(line1, " proxier@Proxier") {
			t.Fatalf("pubkey: %q %v", line1, err)
		}
		e.must(e.ssh.EnsureIdentity(ctx, "Proxier"))
		if line2, fp2, _ := e.ssh.PublicKey(ctx); line1 != line2 || fp1 != fp2 {
			t.Fatal("EnsureIdentity replaced key")
		}
		if ev := e.events("ssh.key_generated"); len(ev) != 1 || ev[0].Payload["regenerated"] != false || ev[0].Actor != "system" {
			t.Fatalf("events: %+v", ev)
		}
		var blob []byte
		_ = e.h.DB.R.Get(&blob, `SELECT private_key FROM ssh_identity`)
		if strings.Contains(string(blob), "PRIVATE KEY") {
			t.Fatal("private key plaintext")
		}
		if _, err := e.h.Vault.Open(blob, "ssh:identity"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.h.Vault.Open(blob, "setting:ssh.identity"); err == nil {
			t.Fatal("wrong AAD accepted")
		}

		e.must(e.ssh.Regenerate(ctx, "admin"))
		if _, after, _ := e.ssh.PublicKey(ctx); after == fp1 {
			t.Fatal("key not replaced")
		}
		_, err = e.ssh.signer(ctx)
		e.must(err)
		ev := e.events("ssh.key_generated")
		typ, _ := e.h.Events.Lookup("ssh.key_generated")
		if len(ev) != 2 || ev[0].Payload["regenerated"] != true || ev[0].Actor != "admin" ||
			!typ.Notify || !typ.NotifyIf(ev[0].Payload) || typ.NotifyIf(ev[1].Payload) {
			t.Fatalf("regen events: %+v", ev)
		}
	})

	t.Run("personal keys validation", func(t *testing.T) {
		e := newEnv(t)
		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		sp, _ := ssh.NewPublicKey(pub)
		good := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " me@laptop"

		var fe settings.FieldErrors
		if err := e.h.Settings.Set(ctx, "admin", "ssh", map[string]string{PersonalKeysField: good + "\n# a comment\n\nnot a key\n"}); !errors.As(err, &fe) || !strings.Contains(fe[PersonalKeysField], "line 4") {
			t.Fatalf("bad line: %v", err)
		}
		if keys, _ := e.ssh.PersonalKeys(ctx); len(keys) != 0 {
			t.Fatal("refused save stored keys")
		}
		e.must(e.h.Settings.Set(ctx, "admin", "ssh", map[string]string{PersonalKeysField: good + "\n# a comment\n\n"}))
		if keys, err := e.ssh.PersonalKeys(ctx); err != nil || len(keys) != 1 || keys[0] != good {
			t.Fatalf("keys=%q err=%v", keys, err)
		}
	})
}

func TestKnownHostsLifecycle(t *testing.T) {
	ctx := context.Background()
	t.Run("pin, confirm, change, accept, forget", func(t *testing.T) {
		e := newEnv(t)
		srv := e.server()
		tg := e.target(srv, "server:12")
		e.mustConnect(tg)
		old := fp(srv.HostKey())
		if h := e.hosts(); len(h) != 1 || h[0].Address != srv.Addr || h[0].Subject != "server:12" || h[0].Fingerprint != old || h[0].KeyType != "ssh-ed25519" {
			t.Fatalf("pinned: %+v", h)
		}
		e.mustConnect(tg)
		if len(e.events("ssh.host_key_pinned")) != 1 {
			t.Fatal("pinned twice")
		}

		srv2 := e.server()
		tg2 := e.target(srv2, "router:3")
		tg2.FirstContact = ConfirmFirstContact
		_, err := e.connect(tg2)
		var unknown *UnknownHostError
		if !errors.As(err, &unknown) || unknown.Fingerprint != fp(srv2.HostKey()) || len(e.hosts()) != 1 {
			t.Fatalf("confirm: %v", err)
		}
		e.must(e.ssh.Pin(ctx, srv2.Addr, "router:3", unknown.Key, "admin"))
		if err := e.ssh.Pin(ctx, srv2.Addr, "router:3", unknown.Key, "admin"); err != nil || len(e.events("ssh.host_key_pinned")) != 2 {
			t.Fatalf("idempotent pin: %v", err)
		}
		e.mustConnect(tg2)

		srv.RotateHostKey()
		for range 3 {
			_, err := e.connect(tg)
			var changed *HostKeyChangedError
			if !errors.As(err, &changed) || changed.Old != old || changed.New != fp(srv.HostKey()) || changed.TypeChanged || !jobs.IsPermanent(err) {
				t.Fatalf("changed: %v", err)
			}
		}
		if len(e.events("ssh.host_key_changed")) != 1 {
			t.Fatal("want 1 host_key_changed event")
		}
		id := e.hosts()[0].ID
		e.must(e.ssh.Accept(ctx, id, "admin"))
		e.mustConnect(tg)
		if err := e.ssh.Accept(ctx, id, "admin"); !errors.Is(err, ErrNoPending) {
			t.Fatalf("no pending: %v", err)
		}
		if err := e.ssh.Accept(ctx, 9999, "admin"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("missing id: %v", err)
		}

		srv.RotateHostKey()
		e.must(e.ssh.Forget(ctx, id, "admin"))
		if err := e.ssh.Forget(ctx, 9999, "admin"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("forget missing: %v", err)
		}
		e.mustConnect(tg)
		if h, _ := e.ssh.KnownHost(ctx, srv.Addr); h.Fingerprint != fp(srv.HostKey()) {
			t.Fatalf("after forget: %+v", h)
		}
	})

	t.Run("ForgetSubject, NormalizeAddress, and SameKeyAs", func(t *testing.T) {
		e := newEnv(t)
		a, b, other := e.server(), e.server(), e.server()
		e.mustConnect(e.target(a, "server:1"))
		e.mustConnect(e.target(b, "server:1"))
		e.mustConnect(e.target(other, "server:2"))
		if err := e.ssh.ForgetSubject(ctx, "server:1", "system"); err != nil || len(e.hosts()) != 1 || e.hosts()[0].Address != other.Addr || len(e.events("ssh.host_forgotten")) != 2 {
			t.Fatalf("ForgetSubject: %+v", e.hosts())
		}
		if err := e.ssh.ForgetSubject(ctx, "server:99", "system"); err != nil || len(e.events("ssh.host_forgotten")) != 2 {
			t.Fatal("empty ForgetSubject recorded event")
		}
		for in, want := range map[string]string{
			"Example.COM:22": "example.com:22", "example.com": "example.com:22", "[::1]:2222": "[::1]:2222", "[::1]": "[::1]:22",
		} {
			if got := NormalizeAddress(in); got != want {
				t.Errorf("NormalizeAddress(%q) = %q, want %q", in, got, want)
			}
		}

		var routeTo string
		e.ssh.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, _, _ := net.SplitHostPort(addr); host == "192.0.2.10" {
				addr = routeTo
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		srv, stranger := e.server(), e.server()
		e.mustConnect(e.target(srv, "server:4"))
		_, port, _ := net.SplitHostPort(srv.Addr)
		newAddr := net.JoinHostPort("192.0.2.10", port)
		tg := Target{Hop: Hop{Address: newAddr, User: "root", Subject: "server:4"}, SameKeyAs: srv.Addr}

		routeTo = stranger.Addr
		_, err := e.connect(tg)
		var oh *OtherHostError
		if !errors.As(err, &oh) || oh.Want != fp(srv.HostKey()) || oh.Got != fp(stranger.HostKey()) || !jobs.IsPermanent(err) {
			t.Fatalf("different machine: %v", err)
		}
		if _, err := e.ssh.KnownHost(ctx, newAddr); !errors.Is(err, ErrNotFound) {
			t.Fatal("stranger key was pinned")
		}
		routeTo = srv.Addr
		e.mustConnect(tg)
		if h, err := e.ssh.KnownHost(ctx, newAddr); err != nil || h.Fingerprint != fp(srv.HostKey()) || h.Subject != "server:4" {
			t.Fatalf("same machine pin: %+v %v", h, err)
		}
	})
}
