package sshx

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"github.com/tikhonp/proxier/internal/platform/testwait"
	"golang.org/x/crypto/ssh"
)

const (
	boundTimeout = 100 * time.Millisecond
	boundGrace   = 100 * time.Millisecond
	importCmd    = "/import file-name=x.rsc"
)

var bg = context.Background()

func errOf[T any](_ T, err error) error { return err }
func must1[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}
func fp(k ssh.PublicKey) string { return ssh.FingerprintSHA256(k) }
func reply(s *sshxtest.Server, cmd, out, errOut string, code int) {
	s.Handle(cmd, func(_ io.Reader, o, e io.Writer) int {
		_, _ = io.WriteString(o, out)
		_, _ = io.WriteString(e, errOut)
		return code
	})
}

type env struct {
	t   *testing.T
	h   *jobstest.Harness
	ssh *SSH
	pub ssh.PublicKey
}

func newEnv(t *testing.T) *env {
	t.Helper()
	h := jobstest.New(t)
	e := &env{t: t, h: h, ssh: New(h.DB, h.Vault, h.Events, h.Settings, nil, dbtest.Discard)}
	e.must(errors.Join(h.Events.Declare(Events...), h.Settings.Register(Section), e.ssh.EnsureIdentity(bg, "Proxier")))
	line, _, err := e.ssh.PublicKey(bg)
	e.must(err)
	e.pub, _, _, _, err = ssh.ParseAuthorizedKey([]byte(line))
	e.must(err)
	return e
}
func (e *env) must(err error) { e.t.Helper(); e.check(err == nil, "%v", err) }
func (e *env) check(ok bool, msg string, args ...any) {
	e.t.Helper()
	if !ok {
		e.t.Fatalf(msg, args...)
	}
}
func (e *env) server() *sshxtest.Server { return sshxtest.NewServer(e.t, e.pub) }
func (e *env) target(s *sshxtest.Server, sub string) Target {
	return Target{Hop: Hop{Address: s.Addr, User: "root", Subject: sub}}
}
func (e *env) jumpTarget(jump, srv *sshxtest.Server) Target {
	jump.AllowForwarding()
	return Target{Hop: Hop{Address: srv.Addr, User: "proxier", Subject: "router:2"}, Jump: &Hop{Address: jump.Addr, User: "pi", Subject: "jump:pi"}}
}
func (e *env) connect(t Target) (*Client, error) { return e.ssh.Connect(bg, t, nil) }
func (e *env) mustConnect(t Target) *Client {
	e.t.Helper()
	c := must1(e.connect(t))(e.t)
	e.t.Cleanup(func() { _ = c.Close() })
	return c
}
func (e *env) events(typ string) []events.Event {
	e.t.Helper()
	return must1(events.List(bg, e.h.DB.R, events.Filter{Type: typ, Limit: 100}))(e.t)
}
func (e *env) hosts() []KnownHost { e.t.Helper(); return must1(e.ssh.KnownHosts(bg))(e.t) }
func (e *env) viaDyingJump(target *sshxtest.Server, noGlobal bool) (*Client, func()) {
	e.t.Helper()
	jump, links := e.server(), sshxtest.NewLinks()
	e.ssh.Dial = links.Dial
	tg := e.jumpTarget(jump, target)
	tg.NoGlobalRequests = noGlobal
	return e.mustConnect(tg), func() { links.Stall(jump.Addr) }
}
func (e *env) longCommand(srv *sshxtest.Server, cmd string) <-chan struct{} {
	ch, rel := make(chan struct{}), make(chan struct{})
	e.t.Cleanup(func() { close(rel) })
	srv.Handle(cmd, func(io.Reader, io.Writer, io.Writer) int { close(ch); <-rel; return 0 })
	return ch
}
func runWithin(t *testing.T, limit time.Duration, fn func() error) (time.Duration, error) {
	t.Helper()
	ch, start := make(chan error, 1), time.Now()
	go func() { ch <- fn() }()
	select {
	case err := <-ch:
		return time.Since(start), err
	case <-time.After(testwait.For(limit)):
		t.Fatalf("did not return within %s", testwait.For(limit))
		return 0, nil
	}
}

func TestClientHostKeysJumpAuthAndTransfers(t *testing.T) {
	t.Run("algorithm pin, type change, jump host, per-hop confirm", func(t *testing.T) {
		e := newEnv(t)
		srv := e.server()
		tg := e.target(srv, "server:1")
		e.mustConnect(tg)
		pinned := fp(srv.HostKey())
		srv.AddHostKeyTypes("ecdsa")
		e.mustConnect(tg)
		e.check(len(e.events("ssh.host_key_changed")) == 0 && e.hosts()[0].Fingerprint == pinned, "extra key type")
		srv.SetHostKeyTypes("ecdsa")
		err := errOf(e.connect(tg))
		var changed *HostKeyChangedError
		e.check(errors.As(err, &changed) && changed.TypeChanged && changed.Old == pinned && changed.New == fp(srv.HostKey()) &&
			strings.Contains(err.Error(), "key type changed") && len(e.events("ssh.host_key_changed")) == 1 && e.hosts()[0].PendingFingerprint == fp(srv.HostKey()), "type change: %v", err)
		e.must(e.ssh.Accept(bg, e.hosts()[0].ID, "admin"))
		e.mustConnect(tg)

		e2 := newEnv(t)
		jump, target := e2.server(), e2.server()
		jump.AllowForwarding()
		reply(target, "hostname", "the-router\n", "", 0)
		jtg := Target{Hop: Hop{Address: target.Addr, User: "admin", Subject: "router:3"}, Jump: &Hop{Address: jump.Addr, User: "jumper", Subject: "jump:parents-pi"}}
		res := must1(e2.mustConnect(jtg).Run(bg, "hostname", RunOptions{}))(t)
		bySub := map[string]string{}
		for _, h := range e2.hosts() {
			bySub[h.Subject] = h.Fingerprint
		}
		e2.check(res.ExitCode == 0 && string(res.Stdout) == "the-router\n" && len(bySub) == 2 &&
			bySub["router:3"] == fp(target.HostKey()) && bySub["jump:parents-pi"] == fp(jump.HostKey()), "jump: %+v %v", res, bySub)
		jump.RotateHostKey()
		err = errOf(e2.connect(jtg))
		e2.check(errors.As(err, &changed) && changed.Address == jump.Addr && len(e2.events("ssh.host_key_changed")) == 1, "jump change: %v", err)

		e3 := newEnv(t)
		j3, t3 := e3.server(), e3.server()
		tg3 := e3.jumpTarget(j3, t3)
		tg3.FirstContact, tg3.JumpFirstContact = PinOnFirstContact, ConfirmFirstContact
		err = errOf(e3.connect(tg3))
		var unknown *UnknownHostError
		var he *HopError
		e3.check(errors.As(err, &unknown) && unknown.Address == j3.Addr && errors.As(err, &he) && he.Jump && len(e3.hosts()) == 0, "unconfirmed jump: %v", err)
		e3.must(e3.ssh.Pin(bg, j3.Addr, "jump:pi", unknown.Key, "admin"))
		e3.mustConnect(tg3)
		e3.check(len(e3.hosts()) == 2, "hosts: %+v", e3.hosts())
	})

	t.Run("auth, password, tailnet off, keepalive", func(t *testing.T) {
		e, other := newEnv(t), newEnv(t)
		srv := sshxtest.NewServer(t, other.pub)
		err := errOf(e.connect(e.target(srv, "server:1")))
		e.check(errors.Is(err, ErrAuth) && jobs.IsPermanent(err) && len(e.hosts()) == 0, "refused key: %v", err)
		off := tailnet.New(&config.Config{DataDir: t.TempDir()}, dbtest.Discard)
		sOff := New(e.h.DB, e.h.Vault, e.h.Events, e.h.Settings, off.Dial, dbtest.Discard)
		tg := e.target(srv, "router:1")
		tg.Network = Tailnet
		e1, e2 := errOf(sOff.Connect(bg, tg, nil)), errOf(e.ssh.Connect(bg, tg, nil))
		e.check(errors.Is(e1, tailnet.ErrOff) && jobs.IsPermanent(e1) && errors.Is(e2, tailnet.ErrOff), "tailnet off: %v %v", e1, e2)

		pwSrv := sshxtest.NewServer(t, nil)
		pwSrv.AllowPassword("root", "s3cret-root-pw")
		reply(pwSrv, "whoami", "root\n", "", 0)
		pwTg := Target{Hop: Hop{Address: pwSrv.Addr, User: "root", Subject: "server:7", Password: "s3cret-root-pw"}}
		e.check(string(must1(e.mustConnect(pwTg).Run(bg, "whoami", RunOptions{}))(t).Stdout) == "root\n", "whoami")
		bad := pwTg
		bad.Password = "not-the-password"
		err = errOf(e.connect(bad))
		e.check(errors.Is(err, ErrAuth) && jobs.IsPermanent(err) && !strings.Contains(err.Error(), "not-the-password") && !strings.Contains(err.Error(), "s3cret-root-pw"), "bad pw: %v", err)
		for _, ev := range e.events("ssh.host_key_pinned") {
			b, _ := json.Marshal(ev.Payload)
			e.check(!strings.Contains(string(b), "s3cret-root-pw"), "password leaked")
		}
		pwSrv.AllowPassword("root", "")
		pwSrv.AuthorizeKey("root", e.pub)
		e.check(errors.Is(errOf(e.connect(pwTg)), ErrAuth), "disabled pw worked")
		pwTg.Password = ""
		e.mustConnect(pwTg)

		e3 := newEnv(t)
		s3 := e3.server()
		e3.ssh.KeepAlive = 20 * time.Millisecond
		c := e3.mustConnect(e3.target(s3, "server:1"))
		s3.Close()
		dbtest.WaitFor(t, 3*time.Second, "dead connection closed", func() bool {
			return errOf(c.Run(bg, "x", RunOptions{Timeout: 100 * time.Millisecond})) != nil
		})
	})

	t.Run("Run, redacted log stream, Upload, Put, SetSubject", func(t *testing.T) {
		e := newEnv(t)
		srv := e.server()
		rel := make(chan struct{})
		t.Cleanup(func() { close(rel) })
		reply(srv, "fail", "", "boom\n", 3)
		reply(srv, "echo", "ok", "", 0)
		reply(srv, "deploy", "token=hunter2\nplain line\nlast line without newline hunter2", "warning: hunter2 leaked\n", 0)
		srv.Handle("cat", func(in io.Reader, out, _ io.Writer) int { _, _ = io.Copy(out, in); return 0 })
		srv.Handle("big", func(_ io.Reader, out, _ io.Writer) int {
			_, _ = out.Write(bytes.Repeat([]byte("x"), OutputCap+4096))
			return 0
		})
		srv.Handle("sleep", func(io.Reader, io.Writer, io.Writer) int { <-rel; return 0 })
		c := e.mustConnect(e.target(srv, "router:new"))

		r1, r2, r3, r4 := must1(c.Run(bg, "fail", RunOptions{}))(t), must1(c.Run(bg, "nonsense", RunOptions{}))(t),
			must1(c.Run(bg, "cat", RunOptions{Stdin: strings.NewReader("from stdin")}))(t), must1(c.Run(bg, "big", RunOptions{}))(t)
		start := time.Now()
		r5, err5 := c.Run(bg, "sleep", RunOptions{Timeout: 50 * time.Millisecond})
		r6 := must1(c.Run(bg, "echo", RunOptions{}))(t)
		e.check(r1.ExitCode == 3 && string(r1.Stderr) == "boom\n" && r2.ExitCode == 127 && string(r3.Stdout) == "from stdin" &&
			len(r4.Stdout) == OutputCap && errors.Is(err5, ErrTimeout) && r5.ExitCode == -1 && time.Since(start) <= 3*time.Second && string(r6.Stdout) == "ok", "Run checks")

		tg := e.target(srv, "router:new")
		var stdout, stderr []byte
		e.must(e.h.Sys.Register("platform", jobs.Type{
			Name: "platform.sshtest", Queue: jobs.Maintenance, MaxAttempts: 1,
			Steps: []jobs.Step{{Name: "run", Run: func(ctx context.Context, r *jobs.Run) error {
				r.Log().Redact("hunter2")
				cl, err := e.ssh.Connect(ctx, tg, r.Log())
				if err != nil {
					return err
				}
				defer func() { _ = cl.Close() }()
				res, err := cl.Run(ctx, "deploy", RunOptions{Log: r.Log()})
				stdout, stderr = res.Stdout, res.Stderr
				return err
			}}},
		}))
		e.h.Start(e.h.Sys)
		enq := must1(e.h.Sys.EnqueueNow(bg, jobs.Request{Type: "platform.sshtest", CreatedBy: "admin"}))(t)
		e.h.Drain()
		e.check(e.h.State(enq.ID) == jobs.Succeeded && bytes.Contains(stdout, []byte("hunter2")) && bytes.Contains(stderr, []byte("hunter2")), "stream")
		lines, _ := e.h.Sys.LogTail(bg, enq.ID, 100)
		got := map[string]string{}
		for _, l := range lines {
			e.check(!strings.Contains(l.Text, "hunter2"), "leaked: %q", l.Text)
			got[l.Text] = l.Level
		}
		for text, lvl := range map[string]string{"token=•••": "info", "plain line": "info", "last line without newline •••": "info", "warning: ••• leaked": "warn"} {
			e.check(got[text] == lvl, "%q = %q want %q", text, got[text], lvl)
		}

		p := filepath.Join(srv.Dir(), "config.yaml")
		_ = os.WriteFile(p, []byte("old"), 0o600)
		e.must(c.Upload(bg, p, []byte("new content"), 0o640, TransferOptions{}))
		b, _ := os.ReadFile(p)
		fi, _ := os.Stat(p)
		_, tmpErr := os.Stat(p + ".proxier-tmp")
		e.check(string(b) == "new content" && fi.Mode().Perm() == 0o640 && os.IsNotExist(tmpErr), "upload")
		e.must(c.Upload(bg, filepath.Join(srv.Dir(), "fresh"), []byte("x"), 0o600, TransferOptions{}))
		e.check(c.Upload(bg, filepath.Join(srv.Dir(), "missing", "dir", "f"), []byte("x"), 0o600, TransferOptions{}) != nil, "missing dir")
		e.must(c.Put(bg, "sync.rsc", []byte("first\n"), TransferOptions{}))
		e.must(c.Put(bg, "sync.rsc", []byte("second\n"), TransferOptions{}))
		b2, _ := os.ReadFile(filepath.Join(srv.Dir(), "sync.rsc"))
		e.check(string(b2) == "second\n", "put %q", b2)
		srv.RefuseUploads(true)
		e.check(c.Put(bg, "x.rsc", []byte("x"), TransferOptions{}) != nil, "refused write")

		e.must(e.ssh.SetSubject(bg, srv.Addr, "router:3"))
		e.check(len(e.hosts()) == 1 && e.hosts()[0].Subject == "router:3" && len(e.events("ssh.host_key_pinned")) == 1 &&
			errors.Is(e.ssh.SetSubject(bg, "10.9.9.9:22", "router:4"), ErrNotFound) && must1(e.ssh.KnownHost(bg, srv.Addr))(t).Fingerprint == fp(srv.HostKey()), "SetSubject/KnownHost")
	})
}

func TestIdentityPersonalKeysAndKnownHosts(t *testing.T) {
	t.Run("identity seal/regen and personal keys", func(t *testing.T) {
		e := newEnv(t)
		line1, fp1, err := e.ssh.PublicKey(bg)
		e.check(err == nil && strings.HasPrefix(line1, "ssh-ed25519 ") && strings.HasSuffix(line1, " proxier@Proxier"), "pubkey: %q %v", line1, err)
		e.must(e.ssh.EnsureIdentity(bg, "Proxier"))
		line2, fp2, _ := e.ssh.PublicKey(bg)
		ev := e.events("ssh.key_generated")
		e.check(line1 == line2 && fp1 == fp2 && len(ev) == 1 && ev[0].Payload["regenerated"] == false && ev[0].Actor == "system", "idempotent identity")
		var blob []byte
		_ = e.h.DB.R.Get(&blob, `SELECT private_key FROM ssh_identity`)
		e.check(!strings.Contains(string(blob), "PRIVATE KEY") && errOf(e.h.Vault.Open(blob, "ssh:identity")) == nil && errOf(e.h.Vault.Open(blob, "setting:ssh.identity")) != nil, "AAD seal")

		e.must(e.ssh.Regenerate(bg, "admin"))
		_, after, _ := e.ssh.PublicKey(bg)
		ev = e.events("ssh.key_generated")
		typ, _ := e.h.Events.Lookup("ssh.key_generated")
		e.check(after != fp1 && errOf(e.ssh.signer(bg)) == nil && len(ev) == 2 && ev[0].Payload["regenerated"] == true && ev[0].Actor == "admin" &&
			typ.Notify && typ.NotifyIf(ev[0].Payload) && !typ.NotifyIf(ev[1].Payload), "regen")

		pub, _, _ := ed25519.GenerateKey(rand.Reader)
		sp, _ := ssh.NewPublicKey(pub)
		good := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sp))) + " me@laptop"
		var fe settings.FieldErrors
		err = e.h.Settings.Set(bg, "admin", "ssh", map[string]string{PersonalKeysField: good + "\n# a comment\n\nnot a key\n"})
		e.check(errors.As(err, &fe) && strings.Contains(fe[PersonalKeysField], "line 4") && len(must1(e.ssh.PersonalKeys(bg))(t)) == 0, "bad personal key: %v", err)
		e.must(e.h.Settings.Set(bg, "admin", "ssh", map[string]string{PersonalKeysField: good + "\n# a comment\n\n"}))
		keys := must1(e.ssh.PersonalKeys(bg))(t)
		e.check(len(keys) == 1 && keys[0] == good, "keys=%q", keys)
	})

	t.Run("known hosts lifecycle, ForgetSubject, NormalizeAddress, SameKeyAs", func(t *testing.T) {
		e := newEnv(t)
		srv, srv2 := e.server(), e.server()
		tg := e.target(srv, "server:12")
		e.mustConnect(tg)
		old := fp(srv.HostKey())
		e.mustConnect(tg)
		pinned := e.events("ssh.host_key_pinned")
		e.check(len(e.hosts()) == 1 && e.hosts()[0].Address == srv.Addr && e.hosts()[0].Subject == "server:12" && e.hosts()[0].Fingerprint == old &&
			e.hosts()[0].KeyType == "ssh-ed25519" && len(pinned) == 1 && pinned[0].Payload["address"] == srv.Addr && pinned[0].Payload["fingerprint"] == old, "pinned")

		tg2 := e.target(srv2, "router:3")
		tg2.FirstContact = ConfirmFirstContact
		err := errOf(e.connect(tg2))
		var unknown *UnknownHostError
		e.check(errors.As(err, &unknown) && unknown.Fingerprint == fp(srv2.HostKey()) && len(e.hosts()) == 1, "confirm: %v", err)
		e.must(e.ssh.Pin(bg, srv2.Addr, "router:3", unknown.Key, "admin"))
		e.must(e.ssh.Pin(bg, srv2.Addr, "router:3", unknown.Key, "admin"))
		pinned = e.events("ssh.host_key_pinned")
		e.check(len(pinned) == 2 && pinned[0].Actor == "admin", "idempotent pin")
		e.mustConnect(tg2)

		srv.RotateHostKey()
		for range 3 {
			err := errOf(e.connect(tg))
			var changed *HostKeyChangedError
			e.check(errors.As(err, &changed) && changed.Old == old && changed.New == fp(srv.HostKey()) && !changed.TypeChanged && jobs.IsPermanent(err), "changed: %v", err)
		}
		changedEv := e.events("ssh.host_key_changed")
		e.check(len(changedEv) == 1 && changedEv[0].Payload["old"] == old && changedEv[0].Payload["new"] == fp(srv.HostKey()), "host_key_changed")
		id := e.hosts()[0].ID
		e.must(e.ssh.Accept(bg, id, "admin"))
		e.mustConnect(tg)
		e.check(errors.Is(e.ssh.Accept(bg, id, "admin"), ErrNoPending) && errors.Is(e.ssh.Accept(bg, 9999, "admin"), ErrNotFound), "accept errors")
		srv.RotateHostKey()
		e.must(e.ssh.Forget(bg, id, "admin"))
		forgotten := e.events("ssh.host_forgotten")
		e.check(len(forgotten) == 1 && forgotten[0].Payload["address"] == srv.Addr && errors.Is(e.ssh.Forget(bg, 9999, "admin"), ErrNotFound), "forget: %+v", forgotten)
		e.mustConnect(tg)
		e.check(must1(e.ssh.KnownHost(bg, srv.Addr))(t).Fingerprint == fp(srv.HostKey()), "after forget")

		e2 := newEnv(t)
		a, b, other := e2.server(), e2.server(), e2.server()
		e2.mustConnect(e2.target(a, "server:1"))
		e2.mustConnect(e2.target(b, "server:1"))
		e2.mustConnect(e2.target(other, "server:2"))
		e2.must(e2.ssh.ForgetSubject(bg, "server:1", "system"))
		e2.must(e2.ssh.ForgetSubject(bg, "server:99", "system"))
		e2.check(len(e2.hosts()) == 1 && e2.hosts()[0].Address == other.Addr && len(e2.events("ssh.host_forgotten")) == 2, "ForgetSubject")
		for in, want := range map[string]string{"Example.COM:22": "example.com:22", "example.com": "example.com:22", "[::1]:2222": "[::1]:2222", "[::1]": "[::1]:22"} {
			e2.check(NormalizeAddress(in) == want, "NormalizeAddress(%q) = %q", in, NormalizeAddress(in))
		}

		var routeTo string
		e2.ssh.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
			if host, _, _ := net.SplitHostPort(addr); host == "192.0.2.10" {
				addr = routeTo
			}
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		}
		s1, stranger := e2.server(), e2.server()
		e2.mustConnect(e2.target(s1, "server:4"))
		_, port, _ := net.SplitHostPort(s1.Addr)
		newAddr := net.JoinHostPort("192.0.2.10", port)
		stg := Target{Hop: Hop{Address: newAddr, User: "root", Subject: "server:4"}, SameKeyAs: s1.Addr}
		routeTo = stranger.Addr
		err = errOf(e2.connect(stg))
		var oh *OtherHostError
		e2.check(errors.As(err, &oh) && oh.Want == fp(s1.HostKey()) && oh.Got == fp(stranger.HostKey()) && jobs.IsPermanent(err) && errors.Is(errOf(e2.ssh.KnownHost(bg, newAddr)), ErrNotFound), "stranger: %v", err)
		routeTo = s1.Addr
		e2.mustConnect(stg)
		kh := must1(e2.ssh.KnownHost(bg, newAddr))(t)
		e2.check(kh.Fingerprint == fp(s1.HostKey()) && kh.Subject == "server:4", "same machine: %+v", kh)
	})
}

func TestBoundedOperationsAndKeepAlive(t *testing.T) {
	for _, tc := range []struct {
		name, op, via, stall, mode string
		wantErr                    error
		checkTook                  bool
	}{
		{"Run/silent/Timeout", "run", "direct", "silent", "timeout", ErrTimeout, true},
		{"Run/freezeBeforeOpen/Timeout", "run", "direct", "freeze", "timeout", ErrTimeout, false},
		{"Run/silent/Cancel", "run", "direct", "silent", "cancel", context.Canceled, false},
		{"Run/behindJumpSilent/Timeout", "run", "jump", "silent", "timeout", ErrTimeout, false},
		{"Run/jumpFreeze/Timeout", "run", "jump", "jumpFreeze", "timeout", ErrTimeout, false},
		{"Run/dyingJump/Timeout", "run", "dyingJump", "killRunning", "timeout", ErrTimeout, true},
		{"Run/dyingJump/Cancel", "run", "dyingJump", "killRunning", "cancelAfterKill", context.Canceled, false},
		{"Close/dyingJump", "close", "dyingJump", "kill", "timeout", nil, false},
		{"Put/dyingJump/Cancel", "put", "dyingJump", "kill", "deadline", context.DeadlineExceeded, false},
		{"Put/dyingJump/Timeout", "put", "dyingJump", "kill", "timeout", ErrTimeout, true},
		{"Upload/dyingJumpMidTransfer/Timeout", "upload", "dyingJump", "killAfterUpload", "timeout", ErrTimeout, false},
		{"Run/neverOpens/Timeout", "run", "direct", "neverOpen", "timeout", ErrTimeout, false},
		{"Put/neverOpens/Timeout", "put", "direct", "neverOpen", "timeout", ErrTimeout, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.ssh.CloseGrace, e.ssh.KeepAlive = boundGrace, time.Hour
			srv := e.server()
			var started <-chan struct{}
			switch tc.stall {
			case "silent":
				srv.Handle(importCmd, func(io.Reader, io.Writer, io.Writer) int { srv.Freeze(true); return 0 })
			case "killRunning":
				started = e.longCommand(srv, importCmd)
			}
			var c *Client
			var jump *sshxtest.Server
			var kill func()
			switch tc.via {
			case "direct":
				c = e.mustConnect(e.target(srv, "router:1"))
			case "jump":
				jump = e.server()
				c = e.mustConnect(e.jumpTarget(jump, srv))
			default:
				c, kill = e.viaDyingJump(srv, false)
			}
			ctx, cancel, timeout := bg, func() {}, boundTimeout
			if tc.mode != "timeout" {
				timeout = time.Hour
				if tc.mode == "deadline" {
					ctx, cancel = context.WithTimeout(bg, boundTimeout)
				} else {
					ctx, cancel = context.WithCancel(bg)
					if tc.mode == "cancel" {
						time.AfterFunc(boundTimeout, cancel)
					}
				}
			}
			t.Cleanup(cancel)
			switch tc.stall {
			case "freeze":
				srv.Freeze(true)
			case "jumpFreeze":
				jump.Freeze(true)
			case "kill":
				kill()
			case "killAfterUpload":
				e.must(c.Upload(bg, filepath.Join(srv.Dir(), "before"), []byte("x"), 0o600, TransferOptions{}))
				kill()
			case "killRunning":
				go func() {
					<-started
					kill()
					if tc.mode == "cancelAfterKill" {
						time.Sleep(boundTimeout)
						cancel()
					}
				}()
			case "neverOpen":
				rel := make(chan struct{})
				t.Cleanup(func() { close(rel) })
				c.opening = func() { <-rel }
			}
			took, err := runWithin(t, 3*time.Second, func() error {
				switch tc.op {
				case "run":
					return errOf(c.Run(ctx, importCmd, RunOptions{Timeout: timeout}))
				case "put":
					return c.Put(ctx, "x.rsc", []byte("x\n"), TransferOptions{Timeout: timeout})
				case "upload":
					return c.Upload(ctx, filepath.Join(srv.Dir(), "f"), make([]byte, 1<<20), 0o600, TransferOptions{Timeout: timeout})
				}
				return c.Close()
			})
			e.check((tc.wantErr == nil || errors.Is(err, tc.wantErr)) && (!tc.checkTook || took >= boundTimeout) && c.Closed(), "err=%v took=%s closed=%v", err, took, c.Closed())
			_, afterErr := runWithin(t, 2*time.Second, func() error { return errOf(c.Run(bg, "echo", RunOptions{Timeout: time.Minute})) })
			e.check(errors.Is(afterErr, ErrClosed), "closed connection ran: %v", afterErr)
		})
	}

	t.Run("lifecycle, lost session, keepalive, RouterOS", func(t *testing.T) {
		e := newEnv(t)
		e.ssh.CloseGrace, e.ssh.KeepAlive = boundGrace, time.Hour
		s := e.server()
		reply(s, "false", "", "", 1)
		c := e.mustConnect(e.target(s, "router:1"))
		e.must(c.Put(bg, "x.rsc", []byte("x\n"), TransferOptions{Timeout: time.Minute}))
		e.check(string(must1(os.ReadFile(filepath.Join(s.Dir(), "x.rsc")))(t)) == "x\n" &&
			must1(c.Run(bg, "false", RunOptions{Timeout: time.Minute}))(t).ExitCode == 1 && !c.Closed(), "put/false")

		j, tg := e.server(), e.server()
		reply(tg, importCmd, "", "", sshxtest.NoExitStatus)
		c2 := e.mustConnect(e.jumpTarget(j, tg))
		_, err := runWithin(t, 3*time.Second, func() error { return errOf(c2.Run(bg, importCmd, RunOptions{Timeout: time.Minute})) })
		var missing *ssh.ExitMissingError
		e.check(errors.As(err, &missing) && c2.Closed() && errors.Is(errOf(c2.Run(bg, "/file/remove x.rsc", RunOptions{Timeout: time.Minute})), ErrClosed) &&
			errors.Is(c2.Put(bg, "x.rsc", []byte("x\n"), TransferOptions{}), ErrClosed), "lost: %v", err)

		for _, noGlobal := range []bool{false, true} {
			e := newEnv(t)
			e.ssh.CloseGrace, e.ssh.KeepAlive = boundGrace, 20*time.Millisecond
			tg := e.server()
			started := e.longCommand(tg, importCmd)
			c, kill := e.viaDyingJump(tg, noGlobal)
			go func() { <-started; kill() }()
			_, err := runWithin(t, 3*time.Second, func() error { return errOf(c.Run(bg, importCmd, RunOptions{Timeout: time.Hour})) })
			e.check(err != nil && !errors.Is(err, ErrTimeout) && c.Closed(), "keepalive noGlobal=%v: %v", noGlobal, err)
		}

		e3 := newEnv(t)
		e3.ssh.KeepAlive = 300 * time.Millisecond
		s3 := e3.server()
		c3 := e3.mustConnect(e3.target(s3, "router:1"))
		s3.Close()
		dbtest.WaitFor(t, 500*time.Millisecond, "closed after failed probe", c3.Closed)

		for _, tc := range []struct{ noGlobal, jump, wantOK bool }{{true, false, true}, {true, true, true}, {false, false, false}} {
			e := newEnv(t)
			e.ssh.KeepAlive = 20 * time.Millisecond
			s := e.server()
			s.BreakOnGlobalRequest(true)
			s.Handle(importCmd, func(io.Reader, io.Writer, io.Writer) int { time.Sleep(100 * time.Millisecond); return 0 })
			tg := e.target(s, "router:1")
			if tc.jump {
				tg = e.jumpTarget(e.server(), s)
			}
			tg.NoGlobalRequests = tc.noGlobal
			c := e.mustConnect(tg)
			var res Result
			_, err := runWithin(t, 3*time.Second, func() error {
				var er error
				res, er = c.Run(bg, importCmd, RunOptions{Timeout: time.Minute})
				return er
			})
			e.check((tc.wantOK && err == nil && res.ExitCode == 0 && !c.Closed()) || (!tc.wantOK && err != nil && c.Closed()), "%+v got %+v %v", tc, res, err)
		}
	})
}
