package sshx

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"github.com/tikhonp/proxier/internal/platform/testwait"
	"golang.org/x/crypto/ssh"
)

const (
	boundTimeout = 100 * time.Millisecond
	boundGrace   = 100 * time.Millisecond
	importCmd    = "/import file-name=x.rsc"
)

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

func (e *env) viaDyingJump(target *sshxtest.Server, noGlobal bool) (*Client, func()) {
	e.t.Helper()
	jump := e.server()
	jump.AllowForwarding()
	links := sshxtest.NewLinks()
	e.ssh.Dial = links.Dial
	c := e.mustConnect(Target{
		Hop: Hop{Address: target.Addr, User: "proxier", Subject: "router:2"}, Jump: &Hop{Address: jump.Addr, User: "pi", Subject: "jump:pi"}, NoGlobalRequests: noGlobal,
	})
	return c, func() { links.Stall(jump.Addr) }
}

func (e *env) longCommand(srv *sshxtest.Server, cmd string) <-chan struct{} {
	ch, rel := make(chan struct{}), make(chan struct{})
	e.t.Cleanup(func() { close(rel) })
	srv.Handle(cmd, func(io.Reader, io.Writer, io.Writer) int { close(ch); <-rel; return 0 })
	return ch
}

func TestBoundedOperationsUnderStallAndCancel(t *testing.T) {
	cases := []struct {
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
	}

	bg := context.Background()
	for _, tc := range cases {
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
				jump.AllowForwarding()
				c = e.mustConnect(Target{Hop: Hop{Address: srv.Addr, User: "proxier", Subject: "router:2"}, Jump: &Hop{Address: jump.Addr, User: "pi", Subject: "jump:pi"}})
			case "dyingJump":
				c, kill = e.viaDyingJump(srv, false)
			}

			ctx, cancel := bg, func() {}
			timeout := boundTimeout
			switch tc.mode {
			case "cancel":
				ctx, cancel = context.WithCancel(bg)
				time.AfterFunc(boundTimeout, cancel)
				timeout = time.Hour
			case "cancelAfterKill":
				ctx, cancel = context.WithCancel(bg)
				timeout = time.Hour
			case "deadline":
				ctx, cancel = context.WithTimeout(bg, boundTimeout)
				timeout = time.Hour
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
					_, err := c.Run(ctx, importCmd, RunOptions{Timeout: timeout})
					return err
				case "put":
					return c.Put(ctx, "x.rsc", []byte("x\n"), TransferOptions{Timeout: timeout})
				case "upload":
					return c.Upload(ctx, filepath.Join(srv.Dir(), "f"), make([]byte, 1<<20), 0o600, TransferOptions{Timeout: timeout})
				default:
					return c.Close()
				}
			})
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("got %v; want %v", err, tc.wantErr)
			}
			if tc.checkTook && took < boundTimeout {
				t.Fatalf("returned early after %s", took)
			}
			if !c.Closed() {
				t.Fatal("connection not closed")
			}
			if _, err := runWithin(t, 2*time.Second, func() error { _, err := c.Run(bg, "echo", RunOptions{Timeout: time.Minute}); return err }); !errors.Is(err, ErrClosed) {
				t.Fatalf("closed connection ran command: %v", err)
			}
		})
	}
}

func TestSessionLifecycleAndKeepAlive(t *testing.T) {
	bg := context.Background()
	t.Run("Put in time and non-zero exit keep connection", func(t *testing.T) {
		e := newEnv(t)
		e.ssh.CloseGrace, e.ssh.KeepAlive = boundGrace, time.Hour
		s := e.server()
		s.Handle("false", func(io.Reader, io.Writer, io.Writer) int { return 1 })
		c := e.mustConnect(e.target(s, "router:1"))
		e.must(c.Put(bg, "x.rsc", []byte("x\n"), TransferOptions{Timeout: time.Minute}))
		if b, err := os.ReadFile(filepath.Join(s.Dir(), "x.rsc")); err != nil || string(b) != "x\n" {
			t.Fatalf("uploaded %q %v", b, err)
		}
		if res, err := c.Run(bg, "false", RunOptions{Timeout: time.Minute}); err != nil || res.ExitCode != 1 || c.Closed() {
			t.Fatalf("false: %+v %v closed=%v", res, err, c.Closed())
		}
	})

	t.Run("lost session behind jump host closes connection", func(t *testing.T) {
		e := newEnv(t)
		e.ssh.CloseGrace, e.ssh.KeepAlive = boundGrace, time.Hour
		j, tg := e.server(), e.server()
		j.AllowForwarding()
		tg.Handle(importCmd, func(io.Reader, io.Writer, io.Writer) int { return sshxtest.NoExitStatus })
		c := e.mustConnect(Target{Hop: Hop{Address: tg.Addr, User: "proxier", Subject: "router:2"}, Jump: &Hop{Address: j.Addr, User: "pi", Subject: "jump:pi"}})
		_, err := runWithin(t, 3*time.Second, func() error { _, err := c.Run(bg, importCmd, RunOptions{Timeout: time.Minute}); return err })
		var missing *ssh.ExitMissingError
		if !errors.As(err, &missing) || !c.Closed() {
			t.Fatalf("want ExitMissingError+closed, got %v closed=%v", err, c.Closed())
		}
		if _, err := c.Run(bg, "/file/remove x.rsc", RunOptions{Timeout: time.Minute}); !errors.Is(err, ErrClosed) {
			t.Fatalf("Run after lost: %v", err)
		}
		if err := c.Put(bg, "x.rsc", []byte("x\n"), TransferOptions{}); !errors.Is(err, ErrClosed) {
			t.Fatalf("Put after lost: %v", err)
		}
	})

	for name, noGlobal := range map[string]bool{"target": false, "jump": true} {
		t.Run("keepalive/dyingJump/"+name, func(t *testing.T) {
			e := newEnv(t)
			e.ssh.CloseGrace, e.ssh.KeepAlive = boundGrace, 20*time.Millisecond
			tg := e.server()
			started := e.longCommand(tg, importCmd)
			c, kill := e.viaDyingJump(tg, noGlobal)
			go func() { <-started; kill() }()
			if _, err := runWithin(t, 3*time.Second, func() error { _, err := c.Run(bg, importCmd, RunOptions{Timeout: time.Hour}); return err }); err == nil || errors.Is(err, ErrTimeout) || !c.Closed() {
				t.Fatalf("keepalive: %v closed=%v", err, c.Closed())
			}
		})
	}

	t.Run("keepalive/failedProbeCloses", func(t *testing.T) {
		e := newEnv(t)
		e.ssh.KeepAlive = 300 * time.Millisecond
		s := e.server()
		c := e.mustConnect(e.target(s, "router:1"))
		s.Close()
		dbtest.WaitFor(t, 500*time.Millisecond, "closed after failed probe", c.Closed)
	})

	for _, tc := range []struct {
		name                   string
		noGlobal, jump, wantOK bool
	}{
		{"direct", true, false, true}, {"behindJump", true, true, true}, {"flaggedOff", false, false, false},
	} {
		t.Run("RouterOS/"+tc.name, func(t *testing.T) {
			e := newEnv(t)
			e.ssh.KeepAlive = 20 * time.Millisecond
			s := e.server()
			s.BreakOnGlobalRequest(true)
			s.Handle(importCmd, func(io.Reader, io.Writer, io.Writer) int { time.Sleep(100 * time.Millisecond); return 0 })
			tg := e.target(s, "router:1")
			tg.NoGlobalRequests = tc.noGlobal
			if tc.jump {
				j := e.server()
				j.AllowForwarding()
				tg.Jump = &Hop{Address: j.Addr, User: "pi", Subject: "jump:pi"}
			}
			c := e.mustConnect(tg)
			var res Result
			_, err := runWithin(t, 3*time.Second, func() error { var e error; res, e = c.Run(bg, importCmd, RunOptions{Timeout: time.Minute}); return e })
			if (tc.wantOK && (err != nil || res.ExitCode != 0 || c.Closed())) || (!tc.wantOK && (err == nil || !c.Closed())) {
				t.Fatalf("wantOK=%v got %+v %v closed=%v", tc.wantOK, res, err, c.Closed())
			}
		})
	}
}
