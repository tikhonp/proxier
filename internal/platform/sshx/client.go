package sshx

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"golang.org/x/crypto/ssh"
)

const (
	OutputCap              = 1 << 20
	DefaultCommandTimeout  = 5 * time.Minute
	DefaultTransferTimeout = 5 * time.Minute
	keepAliveMisses        = 3
)

// Client is an open connection to a target, optionally through a jump host.
type Client struct {
	ssh        *ssh.Client
	jump       *ssh.Client
	log        *jobs.Logger
	closeGrace time.Duration
	opening    func() // test hook invoked before each session opens

	stop     chan struct{}
	stopOnce sync.Once
	broke    sync.Once
}

// Connect opens a connection to t. Non-retryable errors are wrapped in jobs.Permanent.
func (s *SSH) Connect(ctx context.Context, t Target, log *jobs.Logger) (*Client, error) {
	signer, err := s.signer(ctx)
	if err != nil {
		return nil, jobs.Permanent(err)
	}
	var jump *ssh.Client
	if t.Jump != nil {
		if jump, err = s.dialHop(ctx, *t.Jump, t.Network, nil, t.JumpFirstContact, "", signer, log); err != nil {
			return nil, permanentIfFinal(&HopError{Jump: true, Address: NormalizeAddress(t.Jump.Address), Err: err})
		}
	}
	c, err := s.dialHop(ctx, t.Hop, t.Network, jump, t.FirstContact, t.SameKeyAs, signer, log)
	if err != nil {
		if jump != nil {
			_ = jump.Close()
		}
		return nil, permanentIfFinal(&HopError{Address: NormalizeAddress(t.Address), Err: err})
	}
	cl := &Client{ssh: c, jump: jump, log: log, closeGrace: s.CloseGrace, stop: make(chan struct{})}
	probe := c
	if t.NoGlobalRequests {
		probe = jump
	}
	if probe != nil {
		go s.keepAlive(cl, probe)
	}
	return cl, nil
}

// HopError identifies which hop a connection failed at while unwrapping to Err.
type HopError struct {
	Jump    bool
	Address string
	Err     error
}

func (e *HopError) Error() string { return e.Err.Error() }
func (e *HopError) Unwrap() error { return e.Err }

func permanentIfFinal(err error) error {
	var changed *HostKeyChangedError
	var unknown *UnknownHostError
	var other *OtherHostError
	if errors.As(err, &changed) || errors.As(err, &unknown) || errors.As(err, &other) ||
		errors.Is(err, ErrAuth) || errors.Is(err, tailnet.ErrOff) || errors.Is(err, ErrNoIdentity) {
		return jobs.Permanent(err)
	}
	return err
}

func (s *SSH) dialHop(ctx context.Context, h Hop, network Network, via *ssh.Client, mode FirstContact, sameKeyAs string, signer ssh.Signer, log *jobs.Logger) (*ssh.Client, error) {
	address := NormalizeAddress(h.Address)
	known, err := s.known(ctx, address)
	if err != nil {
		return nil, err
	}
	if known != nil && known.PendingFingerprint != "" {
		return nil, &HostKeyChangedError{Address: address, Old: known.Fingerprint, New: known.PendingFingerprint,
			TypeChanged: known.PendingKeyType != known.KeyType}
	}

	check := &hostCheck{address: address, known: known, mode: mode}
	algos := firstContactAlgorithms
	switch {
	case known != nil:
		algos = hostKeyAlgorithms(known.KeyType)
	case sameKeyAs != "":
		of := NormalizeAddress(sameKeyAs)
		ref, err := s.known(ctx, of)
		if err != nil {
			return nil, err
		}
		if ref == nil {
			return nil, fmt.Errorf("sshx: %s has no pinned key to compare %s with", of, address)
		}
		check.expect, check.expectOf, algos = ref, of, hostKeyAlgorithms(ref.KeyType)
	}
	cfg := &ssh.ClientConfig{
		User: h.User, Auth: authMethods(h, signer),
		HostKeyCallback: check.callback, HostKeyAlgorithms: algos,
	}
	dial := func() (net.Conn, error) { return s.dial(ctx, address, network, via) }
	conn, err := dial()
	if err != nil {
		return nil, err
	}
	client, err := s.handshake(ctx, conn, address, cfg)
	if err != nil {
		return nil, s.explain(ctx, err, check, dial, signer, h.User)
	}

	if known == nil {
		if err := s.Pin(ctx, address, h.Subject, check.key, events.ActorSystem); err != nil {
			_ = client.Close()
			return nil, err
		}
		if log != nil {
			log.Info("Pinned the host key of %s (%s)", address, ssh.FingerprintSHA256(check.key))
		}
	} else {
		s.touch(ctx, address)
	}
	return client, nil
}

func authMethods(h Hop, signer ssh.Signer) []ssh.AuthMethod {
	if h.Password == "" {
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}
	}
	return []ssh.AuthMethod{
		ssh.Password(h.Password),
		ssh.KeyboardInteractive(func(_, _ string, qs []string, _ []bool) ([]string, error) {
			ans := make([]string, len(qs))
			for i := range ans {
				ans[i] = h.Password
			}
			return ans, nil
		}),
	}
}

func (s *SSH) explain(ctx context.Context, err error, check *hostCheck, dial func() (net.Conn, error), signer ssh.Signer, user string) error {
	recordChanged := func(key ssh.PublicKey, typeChanged bool) error {
		old, werr := s.recordChange(ctx, check.address, key)
		if werr != nil {
			return errors.Join(werr, err)
		}
		return &HostKeyChangedError{Address: check.address, Old: old, New: ssh.FingerprintSHA256(key), TypeChanged: typeChanged}
	}
	switch {
	case check.unknown != nil:
		return check.unknown
	case check.other != nil:
		return check.other
	case check.changed:
		return recordChanged(check.key, check.key.Type() != check.known.KeyType)
	}
	var neg *ssh.AlgorithmNegotiationError
	if check.known != nil && check.key == nil && errors.As(err, &neg) && neg.What == "host key" {
		if key := s.probe(ctx, dial, signer, user); key != nil {
			return recordChanged(key, true)
		}
	}
	if strings.Contains(err.Error(), "unable to authenticate") {
		return fmt.Errorf("%w: %v", ErrAuth, err)
	}
	return err
}

var errProbed = errors.New("sshx: probed")

func (s *SSH) probe(ctx context.Context, dial func() (net.Conn, error), signer ssh.Signer, user string) ssh.PublicKey {
	conn, err := dial()
	if err != nil {
		return nil
	}
	var got ssh.PublicKey
	cfg := &ssh.ClientConfig{
		User: user, Auth: []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error { got = key; return errProbed },
	}
	if c, err := s.handshake(ctx, conn, "probe", cfg); err == nil {
		_ = c.Close()
	}
	return got
}

func (s *SSH) dial(ctx context.Context, address string, network Network, via *ssh.Client) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, s.DialTimeout)
	defer cancel()
	switch {
	case via != nil:
		return dialVia(ctx, via, address)
	case network == Tailnet:
		if s.tailnet == nil {
			return nil, tailnet.ErrOff
		}
		return s.tailnet(ctx, "tcp", address)
	case s.Dial != nil:
		return s.Dial(ctx, "tcp", address)
	default:
		return (&net.Dialer{}).DialContext(ctx, "tcp", address)
	}
}

func dialVia(ctx context.Context, via *ssh.Client, address string) (net.Conn, error) {
	type res struct {
		c   net.Conn
		err error
	}
	ch := make(chan res, 1)
	go func() { c, err := via.Dial("tcp", address); ch <- res{c, err} }()
	select {
	case r := <-ch:
		return r.c, r.err
	case <-ctx.Done():
		go func() {
			if r := <-ch; r.c != nil {
				_ = r.c.Close()
			}
		}()
		return nil, ctx.Err()
	}
}

func (s *SSH) handshake(ctx context.Context, conn net.Conn, address string, cfg *ssh.ClientConfig) (*ssh.Client, error) {
	_ = conn.SetDeadline(time.Now().Add(s.HandshakeTimeout))
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	c, chans, reqs, err := ssh.NewClientConn(conn, address, cfg)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(c, chans, reqs), nil
}

func (s *SSH) keepAlive(c *Client, probe *ssh.Client) {
	t := time.NewTicker(s.KeepAlive)
	defer t.Stop()
	for misses := 0; ; {
		select {
		case <-c.stop:
			return
		case <-t.C:
		}
		done := make(chan error, 1)
		go func() { _, _, err := probe.SendRequest("keepalive@openssh.com", true, nil); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				misses = 0
				continue
			}
			c.drop()
			return
		case <-time.After(s.KeepAlive):
		case <-c.stop:
			return
		}
		if misses++; misses >= keepAliveMisses {
			_ = c.Close()
			return
		}
	}
}

// RunOptions tune one command.
type RunOptions struct {
	Timeout time.Duration // 0: DefaultCommandTimeout
	Stdin   io.Reader
	Log     *jobs.Logger
}

// Result is what a command printed and how it ended.
type Result struct {
	ExitCode       int
	Stdout, Stderr []byte
}

func (c *Client) runBounded(ctx context.Context, timeout, defaultTimeout time.Duration, fn func(onOpen func(func())) error) (waitErr, ending error) {
	abortCh, done := make(chan func(), 1), make(chan error, 1)
	go func() {
		if c.opening != nil {
			c.opening()
		}
		done <- fn(func(abort func()) { abortCh <- abort })
	}()
	if timeout <= 0 {
		timeout = defaultTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case waitErr = <-done:
		return waitErr, nil
	case <-timer.C:
		ending = ErrTimeout
	case <-ctx.Done():
		ending = ctx.Err()
	}
	select {
	case abort := <-abortCh:
		go abort()
		if waitEnd(done, c.closeGrace) {
			return nil, ending
		}
	default:
	}
	_ = c.Close()
	waitEnd(done, c.closeGrace)
	return nil, ending
}

func waitEnd(done <-chan error, d time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(d):
		return false
	}
}

// Run executes cmd bounded by o.Timeout and ctx, streaming output to o.Log.
func (c *Client) Run(ctx context.Context, cmd string, o RunOptions) (Result, error) {
	if c.Closed() {
		return Result{ExitCode: -1}, ErrClosed
	}
	out, errOut := &capWriter{max: OutputCap}, &capWriter{max: OutputCap}
	var stdout, stderr io.Writer = out, errOut
	var closers []io.Closer
	if o.Log != nil {
		lo, le := o.Log.Writer("info"), o.Log.Writer("warn")
		stdout, stderr = io.MultiWriter(out, lo), io.MultiWriter(errOut, le)
		closers = append(closers, lo, le)
	}
	gOut, gErr := &gate{w: stdout}, &gate{w: stderr}

	waitErr, ending := c.runBounded(ctx, o.Timeout, DefaultCommandTimeout, func(onOpen func(func())) error {
		sess, err := c.ssh.NewSession()
		if err != nil {
			return err
		}
		defer func() { _ = sess.Close() }()
		sess.Stdout, sess.Stderr, sess.Stdin = gOut, gErr, o.Stdin
		onOpen(func() { _ = sess.Signal(ssh.SIGKILL); _ = sess.Close() })
		if err := sess.Start(cmd); err != nil {
			return err
		}
		return sess.Wait()
	})
	gOut.shut()
	gErr.shut()
	for _, cl := range closers {
		_ = cl.Close()
	}
	res := Result{ExitCode: -1, Stdout: out.buf, Stderr: errOut.buf}
	if ending != nil {
		return res, ending
	}
	var exit *ssh.ExitError
	switch {
	case waitErr == nil:
		res.ExitCode = 0
	case errors.As(waitErr, &exit):
		res.ExitCode = exit.ExitStatus()
	default:
		if lost(waitErr) {
			c.drop()
		}
		return res, waitErr
	}
	return res, nil
}

func lost(err error) bool {
	var missing *ssh.ExitMissingError
	return errors.As(err, &missing) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, sftp.ErrSSHFxConnectionLost)
}

func (c *Client) drop() {
	_ = c.Close()
	why := make(chan error, 1)
	go func() {
		err := c.ssh.Wait()
		if lost(err) && c.jump != nil {
			err = c.jump.Wait()
		}
		why <- err
	}()
	select {
	case err := <-why:
		if err != nil && !lost(err) && c.log != nil {
			c.broke.Do(func() { c.log.Warn("The connection broke: %v.", err) })
		}
	case <-time.After(c.closeGrace):
	}
}

type gate struct {
	mu     sync.Mutex
	w      io.Writer
	closed bool
}

func (g *gate) Write(p []byte) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return len(p), nil
	}
	return g.w.Write(p)
}
func (g *gate) shut() { g.mu.Lock(); g.closed = true; g.mu.Unlock() }

// TransferOptions tune one upload.
type TransferOptions struct {
	Timeout time.Duration // 0: DefaultTransferTimeout
}

func (c *Client) writeSFTP(ctx context.Context, path string, data []byte, mode fs.FileMode, atomic bool, timeout time.Duration) error {
	if c.Closed() {
		return ErrClosed
	}
	waitErr, ending := c.runBounded(ctx, timeout, DefaultTransferTimeout, func(onOpen func(func())) error {
		sc, err := sftp.NewClient(c.ssh)
		if err != nil {
			return fmt.Errorf("sshx: start SFTP: %w", err)
		}
		defer func() { _ = sc.Close() }()
		onOpen(func() { _ = sc.Close() })

		dst := path
		if atomic {
			dst = path + ".proxier-tmp"
		}
		f, err := sc.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
		if err != nil {
			return fmt.Errorf("sshx: create %s: %w", dst, err)
		}
		fail := func(op string, err error) error {
			_ = f.Close()
			if atomic {
				_ = sc.Remove(dst)
			}
			return fmt.Errorf("sshx: %s %s: %w", op, dst, err)
		}
		if _, err := f.Write(data); err != nil {
			return fail("write", err)
		}
		if atomic {
			if err := sc.Chmod(dst, mode); err != nil {
				return fail("chmod", err)
			}
			_ = f.Sync()
		}
		if err := f.Close(); err != nil {
			return fail("close", err)
		}
		if atomic {
			if err := sc.PosixRename(dst, path); err != nil {
				_ = sc.Remove(path)
				if err := sc.Rename(dst, path); err != nil {
					_ = sc.Remove(dst)
					return fmt.Errorf("sshx: rename %s: %w", dst, err)
				}
			}
		}
		return nil
	})
	if ending != nil {
		return ending
	}
	if waitErr != nil && lost(waitErr) {
		c.drop()
	}
	return waitErr
}

// Upload writes data atomically to path over SFTP via <path>.proxier-tmp.
func (c *Client) Upload(ctx context.Context, path string, data []byte, mode fs.FileMode, o TransferOptions) error {
	return c.writeSFTP(ctx, path, data, mode, true, o.Timeout)
}

// Put writes data to path over SFTP in place (for minimal servers like RouterOS).
func (c *Client) Put(ctx context.Context, path string, data []byte, o TransferOptions) error {
	return c.writeSFTP(ctx, path, data, 0, false, o.Timeout)
}

// Closed reports whether the connection has been closed.
func (c *Client) Closed() bool {
	select {
	case <-c.stop:
		return true
	default:
		return false
	}
}

// Close ends the connection, closing any jump host first so dead links fail fast.
func (c *Client) Close() error {
	var err error
	c.stopOnce.Do(func() {
		close(c.stop)
		if c.jump != nil {
			err = c.jump.Close()
			_ = c.ssh.Close()
			return
		}
		err = c.ssh.Close()
	})
	return err
}
