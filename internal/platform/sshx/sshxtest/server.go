// Package sshxtest is an in-process SSH/SFTP test server on 127.0.0.1.
package sshxtest

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// Handler is a scripted command: reads stdin, writes stdout/stderr, returns exit code.
type Handler func(stdin io.Reader, stdout, stderr io.Writer) int

// NoExitStatus ends a session without an exit-status request.
const NoExitStatus = -1

// Session is one exec request received by Server.
type Session struct {
	User, Command  string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Freeze         func()
}

type matcher struct {
	match func(user, cmd string) bool
	fn    func(*Session) int
}

// Server is an SSH server on 127.0.0.1.
type Server struct {
	Addr string

	t                                         testing.TB
	ln                                        net.Listener
	dir                                       string
	forwarding, refusing, noGlobal, noUploads atomic.Bool

	mu        sync.Mutex
	keys      map[string][]ssh.PublicKey
	passwords map[string]string
	blocked   map[string]bool
	hostKeys  []ssh.Signer
	handlers  map[string]func(*Session) int
	matchers  []matcher
	onUpload  func(path string)
	thaw      chan struct{}
	closed    chan struct{}
	conns     map[net.Conn]struct{}
	wg        sync.WaitGroup
}

// NewServer starts a server accepting authorized for any user (nil accepts none).
func NewServer(t testing.TB, authorized ssh.PublicKey) *Server {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{
		Addr: ln.Addr().String(), t: t, ln: ln, dir: t.TempDir(),
		keys: map[string][]ssh.PublicKey{}, passwords: map[string]string{}, blocked: map[string]bool{},
		handlers: map[string]func(*Session) int{}, conns: map[net.Conn]struct{}{}, closed: make(chan struct{}),
	}
	if authorized != nil {
		s.AuthorizeKey("*", authorized)
	}
	s.SetHostKeyTypes("ed25519")
	s.wg.Add(1)
	go s.accept()
	t.Cleanup(s.Close)
	return s
}

func (s *Server) lock(fn func()) { s.mu.Lock(); defer s.mu.Unlock(); fn() }

func (s *Server) Dir() string                         { return s.dir }
func (s *Server) AllowForwarding()                    { s.forwarding.Store(true) }
func (s *Server) Refuse(refuse bool)                  { s.refusing.Store(refuse) }
func (s *Server) BreakOnGlobalRequest(on bool)        { s.noGlobal.Store(on) }
func (s *Server) RefuseUploads(refuse bool)           { s.noUploads.Store(refuse) }
func (s *Server) OnUpload(fn func(path string))       { s.lock(func() { s.onUpload = fn }) }
func (s *Server) BlockLogins(user string, block bool) { s.lock(func() { s.blocked[user] = block }) }
func (s *Server) Handle(cmd string, fn func(io.Reader, io.Writer, io.Writer) int) {
	s.lock(func() { s.handlers[cmd] = func(sess *Session) int { return fn(sess.Stdin, sess.Stdout, sess.Stderr) } })
}
func (s *Server) HandleFunc(match func(user, cmd string) bool, fn func(*Session) int) {
	s.lock(func() { s.matchers = append(s.matchers, matcher{match, fn}) })
}
func (s *Server) AuthorizeKey(user string, key ssh.PublicKey) {
	s.lock(func() { s.keys[user] = append(s.keys[user], key) })
}
func (s *Server) AllowPassword(user, password string) {
	s.lock(func() {
		if password == "" {
			delete(s.passwords, user)
		} else {
			s.passwords[user] = password
		}
	})
}

func (s *Server) keyOK(user string, key ssh.PublicKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.blocked[user] || s.blocked["*"] {
		return false
	}
	for _, u := range []string{user, "*"} {
		for _, k := range s.keys[u] {
			if bytes.Equal(k.Marshal(), key.Marshal()) {
				return true
			}
		}
	}
	return false
}

func (s *Server) passwordOK(user, password string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	want, ok := s.passwords[user]
	return ok && !s.blocked[user] && !s.blocked["*"] && subtle.ConstantTimeCompare([]byte(want), []byte(password)) == 1
}

func (s *Server) genHostKey(typ string) ssh.Signer {
	var priv any
	var err error
	switch typ {
	case "ed25519":
		_, priv, err = ed25519.GenerateKey(rand.Reader)
	case "ecdsa":
		priv, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	default:
		s.t.Fatalf("sshxtest: unknown host key type %q", typ)
	}
	if err != nil {
		s.t.Fatal(err)
	}
	sg, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		s.t.Fatal(err)
	}
	return sg
}

func (s *Server) SetHostKeyTypes(types ...string) {
	s.lock(func() { s.hostKeys = nil })
	s.AddHostKeyTypes(types...)
}

func (s *Server) AddHostKeyTypes(types ...string) {
	keys := make([]ssh.Signer, len(types))
	for i, typ := range types {
		keys[i] = s.genHostKey(typ)
	}
	s.lock(func() { s.hostKeys = append(s.hostKeys, keys...) })
}

func (s *Server) RotateHostKey() {
	var types []string
	s.lock(func() {
		for _, k := range s.hostKeys {
			if k.PublicKey().Type() == ssh.KeyAlgoED25519 {
				types = append(types, "ed25519")
			} else {
				types = append(types, "ecdsa")
			}
		}
	})
	s.SetHostKeyTypes(types...)
}

func (s *Server) HostKey() ssh.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostKeys[0].PublicKey()
}

func (s *Server) Freeze(frozen bool) {
	s.lock(func() {
		switch {
		case frozen && s.thaw == nil:
			s.thaw = make(chan struct{})
		case !frozen && s.thaw != nil:
			close(s.thaw)
			s.thaw = nil
		}
	})
}

func (s *Server) gate() {
	s.mu.Lock()
	thaw := s.thaw
	s.mu.Unlock()
	if thaw != nil {
		select {
		case <-thaw:
		case <-s.closed:
		}
	}
}

type gatedConn struct {
	net.Conn
	s      *Server
	frozen atomic.Bool
}

func (c *gatedConn) gate() {
	c.s.gate()
	if c.frozen.Load() {
		<-c.s.closed
	}
}
func (c *gatedConn) Read(p []byte) (int, error)  { n, err := c.Conn.Read(p); c.gate(); return n, err }
func (c *gatedConn) Write(p []byte) (int, error) { c.gate(); return c.Conn.Write(p) }

func (s *Server) Close() {
	_ = s.ln.Close()
	s.lock(func() {
		select {
		case <-s.closed:
		default:
			close(s.closed)
		}
		for c := range s.conns {
			_ = c.Close()
		}
	})
	s.wg.Wait()
}

func (s *Server) accept() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		if s.refusing.Load() {
			_ = conn.Close()
			continue
		}
		s.lock(func() { s.conns[conn] = struct{}{} })
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serve(&gatedConn{Conn: conn, s: s})
			s.lock(func() { delete(s.conns, conn) })
		}()
	}
}

func authRes(ok bool) (*ssh.Permissions, error) {
	if ok {
		return &ssh.Permissions{}, nil
	}
	return nil, io.ErrUnexpectedEOF
}

func (s *Server) config() *ssh.ServerConfig {
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			return authRes(s.keyOK(c.User(), key))
		},
		PasswordCallback: func(c ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			return authRes(s.passwordOK(c.User(), string(pw)))
		},
		KeyboardInteractiveCallback: func(c ssh.ConnMetadata, ask ssh.KeyboardInteractiveChallenge) (*ssh.Permissions, error) {
			ans, err := ask(c.User(), "", []string{"Password: "}, []bool{false})
			return authRes(err == nil && len(ans) == 1 && s.passwordOK(c.User(), ans[0]))
		},
	}
	s.lock(func() {
		for _, k := range s.hostKeys {
			cfg.AddHostKey(k)
		}
	})
	return cfg
}

func (s *Server) serve(conn *gatedConn) {
	defer func() { _ = conn.Close() }()
	sc, chans, reqs, err := ssh.NewServerConn(conn, s.config())
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()
	go func() {
		for req := range reqs {
			if s.noGlobal.Load() {
				_ = sc.Close()
				go ssh.DiscardRequests(reqs)
				return
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}()
	var wg sync.WaitGroup
	defer wg.Wait()
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			wg.Add(1)
			go func() { defer wg.Done(); s.session(nc, sc.User(), func() { conn.frozen.Store(true) }) }()
		case "direct-tcpip":
			if !s.forwarding.Load() {
				_ = nc.Reject(ssh.Prohibited, "forwarding is off")
				continue
			}
			wg.Add(1)
			go func() { defer wg.Done(); s.forward(nc) }()
		default:
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
		}
	}
}

func (s *Server) lookupHandler(user, cmd string) func(*Session) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if fn := s.handlers[cmd]; fn != nil {
		return fn
	}
	for _, m := range s.matchers {
		if m.match(user, cmd) {
			return m.fn
		}
	}
	return nil
}

func (s *Server) session(nc ssh.NewChannel, user string, freeze func()) {
	ch, reqs, err := nc.Accept()
	if err != nil {
		return
	}
	defer func() { _ = ch.Close() }()
	for req := range reqs {
		switch req.Type {
		case "exec":
			var p struct{ Command string }
			if ssh.Unmarshal(req.Payload, &p) != nil {
				_ = req.Reply(false, nil)
				return
			}
			_ = req.Reply(true, nil)
			code := 127
			if fn := s.lookupHandler(user, p.Command); fn != nil {
				code = fn(&Session{User: user, Command: p.Command, Stdin: ch, Stdout: ch, Stderr: ch.Stderr(), Freeze: freeze})
			} else {
				_, _ = io.WriteString(ch.Stderr(), "sshxtest: no such command: "+p.Command+"\n")
			}
			if code != NoExitStatus {
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
			}
			return
		case "subsystem":
			var p struct{ Name string }
			if ssh.Unmarshal(req.Payload, &p) != nil || p.Name != "sftp" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			onWrite := func(path string) {
				s.mu.Lock()
				fn := s.onUpload
				s.mu.Unlock()
				if fn != nil {
					fn(path)
				}
			}
			_ = sftp.NewRequestServer(ch, (&rootFS{root: s.dir, refuse: s.noUploads.Load, onWrite: onWrite}).handlers()).Serve()
			return
		default:
			_ = req.Reply(false, nil)
		}
	}
}

func (s *Server) forward(nc ssh.NewChannel) {
	var p struct {
		Host     string
		Port     uint32
		OrigAddr string
		OrigPort uint32
	}
	if ssh.Unmarshal(nc.ExtraData(), &p) != nil {
		_ = nc.Reject(ssh.ConnectionFailed, "bad request")
		return
	}
	target, err := net.Dial("tcp", net.JoinHostPort(p.Host, strconv.Itoa(int(p.Port))))
	if err != nil {
		_ = nc.Reject(ssh.ConnectionFailed, err.Error())
		return
	}
	ch, reqs, err := nc.Accept()
	if err != nil {
		_ = target.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(target, ch); _ = target.Close() }()
	go func() { defer wg.Done(); _, _ = io.Copy(ch, target); _ = ch.Close() }()
	wg.Wait()
}
