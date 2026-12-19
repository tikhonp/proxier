package sshx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"golang.org/x/crypto/ssh"
)

type env struct {
	t   *testing.T
	h   *jobstest.Harness
	ssh *SSH
	pub ssh.PublicKey
}

func newEnv(t *testing.T) *env {
	t.Helper()
	h := jobstest.New(t)
	e := &env{t: t, h: h}
	e.must(h.Events.Declare(Events...))
	e.must(h.Settings.Register(Section))
	e.ssh = New(h.DB, h.Vault, h.Events, h.Settings, nil, dbtest.Discard)
	e.must(e.ssh.EnsureIdentity(context.Background(), "Proxier"))
	line, _, err := e.ssh.PublicKey(context.Background())
	e.must(err)
	e.pub, _, _, _, err = ssh.ParseAuthorizedKey([]byte(line))
	e.must(err)
	return e
}

func (e *env) must(err error) {
	e.t.Helper()
	if err != nil {
		e.t.Fatal(err)
	}
}
func (e *env) server() *sshxtest.Server { return sshxtest.NewServer(e.t, e.pub) }
func (e *env) target(s *sshxtest.Server, sub string) Target {
	return Target{Hop: Hop{Address: s.Addr, User: "root", Subject: sub}}
}
func (e *env) connect(t Target) (*Client, error) { return e.ssh.Connect(context.Background(), t, nil) }
func (e *env) mustConnect(t Target) *Client {
	e.t.Helper()
	c, err := e.connect(t)
	e.must(err)
	e.t.Cleanup(func() { _ = c.Close() })
	return c
}
func (e *env) events(typ string) []events.Event {
	e.t.Helper()
	l, err := events.List(context.Background(), e.h.DB.R, events.Filter{Type: typ, Limit: 100})
	e.must(err)
	return l
}
func (e *env) hosts() []KnownHost {
	e.t.Helper()
	h, err := e.ssh.KnownHosts(context.Background())
	e.must(err)
	return h
}
func fp(k ssh.PublicKey) string { return ssh.FingerprintSHA256(k) }

func TestClientHostKeyAlgosAndJumpHops(t *testing.T) {
	ctx := context.Background()
	t.Run("algorithm pin and type change", func(t *testing.T) {
		e := newEnv(t)
		srv := e.server()
		tg := e.target(srv, "server:1")
		e.mustConnect(tg)
		pinned := fp(srv.HostKey())

		srv.AddHostKeyTypes("ecdsa")
		e.mustConnect(tg)
		if len(e.events("ssh.host_key_changed")) != 0 || e.hosts()[0].Fingerprint != pinned {
			t.Fatal("extra key type looked like a change")
		}
		srv.SetHostKeyTypes("ecdsa")
		_, err := e.connect(tg)
		var changed *HostKeyChangedError
		if !errors.As(err, &changed) || !changed.TypeChanged || changed.Old != pinned || changed.New != fp(srv.HostKey()) ||
			!strings.Contains(err.Error(), "key type changed") || len(e.events("ssh.host_key_changed")) != 1 ||
			e.hosts()[0].PendingFingerprint != fp(srv.HostKey()) {
			t.Fatalf("type change: %v", err)
		}
		e.must(e.ssh.Accept(ctx, e.hosts()[0].ID, "admin"))
		e.mustConnect(tg)
	})

	t.Run("jump host pins both hops, detects change, and per-hop first contact", func(t *testing.T) {
		e := newEnv(t)
		jump, target := e.server(), e.server()
		jump.AllowForwarding()
		target.Handle("hostname", func(_ io.Reader, out, _ io.Writer) int { _, _ = io.WriteString(out, "the-router\n"); return 0 })
		tg := Target{Hop: Hop{Address: target.Addr, User: "admin", Subject: "router:3"}, Jump: &Hop{Address: jump.Addr, User: "jumper", Subject: "jump:parents-pi"}}
		c := e.mustConnect(tg)
		if res, err := c.Run(ctx, "hostname", RunOptions{}); err != nil || res.ExitCode != 0 || string(res.Stdout) != "the-router\n" {
			t.Fatalf("jump run: %+v %v", res, err)
		}
		bySub := map[string]string{}
		for _, h := range e.hosts() {
			bySub[h.Subject] = h.Fingerprint
		}
		if len(bySub) != 2 || bySub["router:3"] != fp(target.HostKey()) || bySub["jump:parents-pi"] != fp(jump.HostKey()) {
			t.Fatalf("pinned: %v", bySub)
		}
		jump.RotateHostKey()
		_, err := e.connect(tg)
		var changed *HostKeyChangedError
		if !errors.As(err, &changed) || changed.Address != jump.Addr || len(e.events("ssh.host_key_changed")) != 1 {
			t.Fatalf("jump key change: %v", err)
		}

		e2 := newEnv(t)
		j2, t2 := e2.server(), e2.server()
		j2.AllowForwarding()
		tg2 := Target{
			Hop: Hop{Address: t2.Addr, User: "proxier", Subject: "router:7"}, Jump: &Hop{Address: j2.Addr, User: "pi", Subject: "jump:pi"},
			FirstContact: PinOnFirstContact, JumpFirstContact: ConfirmFirstContact,
		}
		_, err = e2.connect(tg2)
		var unknown *UnknownHostError
		var he *HopError
		if !errors.As(err, &unknown) || unknown.Address != j2.Addr || !errors.As(err, &he) || !he.Jump || len(e2.hosts()) != 0 {
			t.Fatalf("unconfirmed jump: %v", err)
		}
		e2.must(e2.ssh.Pin(ctx, j2.Addr, "jump:pi", unknown.Key, "admin"))
		e2.mustConnect(tg2)
		if len(e2.hosts()) != 2 {
			t.Fatalf("hosts: %+v", e2.hosts())
		}
	})
}

func TestClientAuthTailnetAndKeepAlive(t *testing.T) {
	ctx := context.Background()
	t.Run("refused key, password login, and tailnet off", func(t *testing.T) {
		e, other := newEnv(t), newEnv(t)
		srv := sshxtest.NewServer(t, other.pub)
		if _, err := e.connect(e.target(srv, "server:1")); !errors.Is(err, ErrAuth) || !jobs.IsPermanent(err) || len(e.hosts()) != 0 {
			t.Fatalf("refused key: %v", err)
		}
		off := tailnet.New(&config.Config{DataDir: t.TempDir()}, dbtest.Discard)
		sOff := New(e.h.DB, e.h.Vault, e.h.Events, e.h.Settings, off.Dial, dbtest.Discard)
		tg := e.target(srv, "router:1")
		tg.Network = Tailnet
		if _, err := sOff.Connect(ctx, tg, nil); !errors.Is(err, tailnet.ErrOff) || !jobs.IsPermanent(err) {
			t.Fatalf("tailnet off: %v", err)
		}
		if _, err := e.ssh.Connect(ctx, tg, nil); !errors.Is(err, tailnet.ErrOff) {
			t.Fatalf("nil tailnet: %v", err)
		}

		pwSrv := sshxtest.NewServer(t, nil)
		pwSrv.AllowPassword("root", "s3cret-root-pw")
		pwSrv.Handle("whoami", func(_ io.Reader, out, _ io.Writer) int { _, _ = io.WriteString(out, "root\n"); return 0 })
		pwTg := Target{Hop: Hop{Address: pwSrv.Addr, User: "root", Subject: "server:7", Password: "s3cret-root-pw"}}
		if res, err := e.mustConnect(pwTg).Run(ctx, "whoami", RunOptions{}); err != nil || string(res.Stdout) != "root\n" {
			t.Fatalf("whoami: %+v %v", res, err)
		}
		bad := pwTg
		bad.Password = "not-the-password"
		if _, err := e.connect(bad); !errors.Is(err, ErrAuth) || !jobs.IsPermanent(err) ||
			strings.Contains(err.Error(), "not-the-password") || strings.Contains(err.Error(), "s3cret-root-pw") {
			t.Fatalf("bad password: %v", err)
		}
		for _, ev := range e.events("ssh.host_key_pinned") {
			if b, _ := json.Marshal(ev.Payload); strings.Contains(string(b), "s3cret-root-pw") {
				t.Fatal("password leaked into event")
			}
		}
		pwSrv.AllowPassword("root", "")
		pwSrv.AuthorizeKey("root", e.pub)
		if _, err := e.connect(pwTg); !errors.Is(err, ErrAuth) {
			t.Fatalf("disabled password worked: %v", err)
		}
		pwTg.Password = ""
		e.mustConnect(pwTg)
	})

	t.Run("keepalive closes dead connection", func(t *testing.T) {
		e := newEnv(t)
		srv := e.server()
		e.ssh.KeepAlive = 20 * time.Millisecond
		c := e.mustConnect(e.target(srv, "server:1"))
		srv.Close()
		dbtest.WaitFor(t, 3*time.Second, "dead connection closed", func() bool {
			_, err := c.Run(ctx, "x", RunOptions{Timeout: 100 * time.Millisecond})
			return err != nil
		})
	})
}

func TestClientRunAndTransfers(t *testing.T) {
	ctx := context.Background()
	t.Run("exit codes, stdin, output cap, timeout", func(t *testing.T) {
		e := newEnv(t)
		srv := e.server()
		rel := make(chan struct{})
		t.Cleanup(func() { close(rel) })
		srv.Handle("fail", func(_ io.Reader, _, errOut io.Writer) int { _, _ = io.WriteString(errOut, "boom\n"); return 3 })
		srv.Handle("cat", func(in io.Reader, out, _ io.Writer) int { _, _ = io.Copy(out, in); return 0 })
		srv.Handle("big", func(_ io.Reader, out, _ io.Writer) int {
			_, _ = out.Write(bytes.Repeat([]byte("x"), OutputCap+4096))
			return 0
		})
		srv.Handle("sleep", func(io.Reader, io.Writer, io.Writer) int { <-rel; return 0 })
		srv.Handle("echo", func(_ io.Reader, out, _ io.Writer) int { _, _ = io.WriteString(out, "ok"); return 0 })
		c := e.mustConnect(e.target(srv, "server:1"))

		if r, err := c.Run(ctx, "fail", RunOptions{}); err != nil || r.ExitCode != 3 || string(r.Stderr) != "boom\n" {
			t.Fatalf("fail: %+v %v", r, err)
		}
		if r, err := c.Run(ctx, "nonsense", RunOptions{}); err != nil || r.ExitCode != 127 {
			t.Fatalf("unknown: %+v %v", r, err)
		}
		if r, err := c.Run(ctx, "cat", RunOptions{Stdin: strings.NewReader("from stdin")}); err != nil || string(r.Stdout) != "from stdin" {
			t.Fatalf("stdin: %+v %v", r, err)
		}
		if r, err := c.Run(ctx, "big", RunOptions{}); err != nil || len(r.Stdout) != OutputCap {
			t.Fatalf("cap: %d %v", len(r.Stdout), err)
		}
		start := time.Now()
		if r, err := c.Run(ctx, "sleep", RunOptions{Timeout: 50 * time.Millisecond}); !errors.Is(err, ErrTimeout) || r.ExitCode != -1 || time.Since(start) > 3*time.Second {
			t.Fatalf("timeout: %+v %v", r, err)
		}
		if r, err := c.Run(ctx, "echo", RunOptions{}); err != nil || string(r.Stdout) != "ok" {
			t.Fatalf("after timeout: %+v %v", r, err)
		}
	})

	t.Run("streams redacted output into job log", func(t *testing.T) {
		e := newEnv(t)
		srv := e.server()
		srv.Handle("deploy", func(_ io.Reader, out, errOut io.Writer) int {
			_, _ = io.WriteString(out, "token=hunter2\nplain line\nlast line without newline hunter2")
			_, _ = io.WriteString(errOut, "warning: hunter2 leaked\n")
			return 0
		})
		tg := e.target(srv, "server:1")
		var stdout, stderr []byte
		e.must(e.h.Sys.Register("platform", jobs.Type{
			Name: "platform.sshtest", Queue: jobs.Maintenance, MaxAttempts: 1,
			Steps: []jobs.Step{{Name: "run", Run: func(ctx context.Context, r *jobs.Run) error {
				r.Log().Redact("hunter2")
				c, err := e.ssh.Connect(ctx, tg, r.Log())
				if err != nil {
					return err
				}
				defer func() { _ = c.Close() }()
				res, err := c.Run(ctx, "deploy", RunOptions{Log: r.Log()})
				stdout, stderr = res.Stdout, res.Stderr
				return err
			}}},
		}))
		e.h.Start(e.h.Sys)
		enq, err := e.h.Sys.EnqueueNow(ctx, jobs.Request{Type: "platform.sshtest", CreatedBy: "admin"})
		e.must(err)
		e.h.Drain()
		if e.h.State(enq.ID) != jobs.Succeeded || !bytes.Contains(stdout, []byte("hunter2")) || !bytes.Contains(stderr, []byte("hunter2")) {
			t.Fatalf("state=%s stdout=%q stderr=%q", e.h.State(enq.ID), stdout, stderr)
		}
		lines, _ := e.h.Sys.LogTail(ctx, enq.ID, 100)
		got := map[string]string{}
		for _, l := range lines {
			if strings.Contains(l.Text, "hunter2") {
				t.Fatalf("leaked: %q", l.Text)
			}
			got[l.Text] = l.Level
		}
		for text, lvl := range map[string]string{
			"token=•••": "info", "plain line": "info", "last line without newline •••": "info", "warning: ••• leaked": "warn",
		} {
			if got[text] != lvl {
				t.Errorf("%q = %q, want %q", text, got[text], lvl)
			}
		}
	})

	t.Run("Upload, Put, and SetSubject", func(t *testing.T) {
		e := newEnv(t)
		srv := e.server()
		c := e.mustConnect(e.target(srv, "router:new"))

		p := filepath.Join(srv.Dir(), "config.yaml")
		_ = os.WriteFile(p, []byte("old"), 0o600)
		e.must(c.Upload(ctx, p, []byte("new content"), 0o640, TransferOptions{}))
		if b, _ := os.ReadFile(p); string(b) != "new content" {
			t.Fatalf("content %q", b)
		}
		if fi, _ := os.Stat(p); fi.Mode().Perm() != 0o640 {
			t.Fatalf("mode %v", fi.Mode())
		}
		if _, err := os.Stat(p + ".proxier-tmp"); !os.IsNotExist(err) {
			t.Fatal("temp file left behind")
		}
		e.must(c.Upload(ctx, filepath.Join(srv.Dir(), "fresh"), []byte("x"), 0o600, TransferOptions{}))
		if err := c.Upload(ctx, filepath.Join(srv.Dir(), "missing", "dir", "f"), []byte("x"), 0o600, TransferOptions{}); err == nil {
			t.Fatal("missing dir must fail")
		}

		e.must(c.Put(ctx, "sync.rsc", []byte("first\n"), TransferOptions{}))
		e.must(c.Put(ctx, "sync.rsc", []byte("second\n"), TransferOptions{}))
		if b, _ := os.ReadFile(filepath.Join(srv.Dir(), "sync.rsc")); string(b) != "second\n" {
			t.Fatalf("put %q", b)
		}
		srv.RefuseUploads(true)
		if err := c.Put(ctx, "x.rsc", []byte("x"), TransferOptions{}); err == nil {
			t.Fatal("refused write must fail")
		}

		e.must(e.ssh.SetSubject(ctx, srv.Addr, "router:3"))
		if h := e.hosts(); len(h) != 1 || h[0].Subject != "router:3" || len(e.events("ssh.host_key_pinned")) != 1 {
			t.Fatalf("SetSubject: %+v", h)
		}
		if err := e.ssh.SetSubject(ctx, "10.9.9.9:22", "router:4"); !errors.Is(err, ErrNotFound) {
			t.Fatalf("unknown addr: %v", err)
		}
		if k, err := e.ssh.KnownHost(ctx, srv.Addr); err != nil || k.Fingerprint != fp(srv.HostKey()) {
			t.Fatalf("KnownHost: %+v %v", k, err)
		}
	})
}
