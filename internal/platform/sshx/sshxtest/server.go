// Package sshxtest is an in-process SSH/SFTP test server on 127.0.0.1.
package sshxtest

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

type Handler func(stdin io.Reader, stdout, stderr io.Writer) int

const NoExitStatus = -1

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
type Server struct {
	Addr                                      string
	t                                         testing.TB
	ln                                        net.Listener
	dir                                       string
	forwarding, refusing, noGlobal, noUploads atomic.Bool
	mu                                        sync.Mutex
	keys                                      map[string][]ssh.PublicKey
	passwords                                 map[string]string
	blocked                                   map[string]bool
	hostKeys                                  []ssh.Signer
	handlers                                  map[string]func(*Session) int
	matchers                                  []matcher
	onUpload                                  func(path string)
	thaw, closed                              chan struct{}
	conns                                     map[net.Conn]struct{}
	wg                                        sync.WaitGroup
}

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
	s.wg.Go(s.accept)
	t.Cleanup(s.Close)
	return s
}

func (s *Server) lock(fn func())                      { s.mu.Lock(); defer s.mu.Unlock(); fn() }
func (s *Server) Dir() string                         { return s.dir }
func (s *Server) AllowForwarding()                    { s.forwarding.Store(true) }
func (s *Server) Refuse(refuse bool)                  { s.refusing.Store(refuse) }
func (s *Server) BreakOnGlobalRequest(on bool)        { s.noGlobal.Store(on) }
func (s *Server) RefuseUploads(refuse bool)           { s.noUploads.Store(refuse) }
func (s *Server) OnUpload(fn func(path string))       { s.lock(func() { s.onUpload = fn }) }
func (s *Server) BlockLogins(user string, block bool) { s.lock(func() { s.blocked[user] = block }) }
func (s *Server) HostKey() ssh.PublicKey {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hostKeys[0].PublicKey()
}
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
func (s *Server) SetHostKeyTypes(types ...string) {
	s.lock(func() { s.hostKeys = nil })
	s.AddHostKeyTypes(types...)
}
func (s *Server) AddHostKeyTypes(types ...string) {
	keys := make([]ssh.Signer, len(types))
	for i, typ := range types {
		var priv any
		var err error
		switch typ {
		case "ed25519", ssh.KeyAlgoED25519:
			_, priv, err = ed25519.GenerateKey(rand.Reader)
		case "ecdsa", ssh.KeyAlgoECDSA256:
			priv, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		default:
			s.t.Fatalf("sshxtest: unknown host key type %q", typ)
		}
		if err == nil {
			keys[i], err = ssh.NewSignerFromKey(priv)
		}
		if err != nil {
			s.t.Fatal(err)
		}
	}
	s.lock(func() { s.hostKeys = append(s.hostKeys, keys...) })
}
func (s *Server) RotateHostKey() {
	var types []string
	s.lock(func() {
		for _, k := range s.hostKeys {
			types = append(types, k.PublicKey().Type())
		}
	})
	s.SetHostKeyTypes(types...)
}
func (s *Server) Freeze(frozen bool) {
	s.lock(func() {
		if frozen && s.thaw == nil {
			s.thaw = make(chan struct{})
		} else if !frozen && s.thaw != nil {
			close(s.thaw)
			s.thaw = nil
		}
	})
}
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
func (s *Server) keyOK(user string, key ssh.PublicKey) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := key.Marshal()
	match := func(k ssh.PublicKey) bool { return bytes.Equal(k.Marshal(), raw) }
	return !s.blocked[user] && !s.blocked["*"] && (slices.ContainsFunc(s.keys[user], match) || slices.ContainsFunc(s.keys["*"], match))
}
func (s *Server) passwordOK(user, password string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	want, ok := s.passwords[user]
	return ok && !s.blocked[user] && !s.blocked["*"] && subtle.ConstantTimeCompare([]byte(want), []byte(password)) == 1
}

type gatedConn struct {
	net.Conn
	s      *Server
	frozen atomic.Bool
}

func (c *gatedConn) gate() {
	var thaw chan struct{}
	c.s.lock(func() { thaw = c.s.thaw })
	if thaw != nil {
		select {
		case <-thaw:
		case <-c.s.closed:
		}
	}
	if c.frozen.Load() {
		<-c.s.closed
	}
}
func (c *gatedConn) Read(p []byte) (int, error)  { n, err := c.Conn.Read(p); c.gate(); return n, err }
func (c *gatedConn) Write(p []byte) (int, error) { c.gate(); return c.Conn.Write(p) }

func (s *Server) accept() {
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
		s.wg.Go(func() { s.serve(&gatedConn{Conn: conn, s: s}); s.lock(func() { delete(s.conns, conn) }) })
	}
}
func authRes(ok bool) (*ssh.Permissions, error) {
	if ok {
		return &ssh.Permissions{}, nil
	}
	return nil, io.ErrUnexpectedEOF
}
func (s *Server) serve(conn *gatedConn) {
	defer func() { _ = conn.Close() }()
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
	sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		return
	}
	defer func() { _ = sc.Close() }()
	go func() {
		for req := range reqs {
			if s.noGlobal.Load() {
				_ = sc.Close()
				ssh.DiscardRequests(reqs)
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
			wg.Go(func() { s.session(nc, sc.User(), func() { conn.frozen.Store(true) }) })
		case "direct-tcpip":
			if !s.forwarding.Load() {
				_ = nc.Reject(ssh.Prohibited, "forwarding is off")
			} else {
				wg.Go(func() { s.forward(nc) })
			}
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
		var p struct{ Val string }
		switch req.Type {
		case "exec":
			if ssh.Unmarshal(req.Payload, &p) != nil {
				_ = req.Reply(false, nil)
				return
			}
			_ = req.Reply(true, nil)
			code := 127
			if fn := s.lookupHandler(user, p.Val); fn != nil {
				code = fn(&Session{User: user, Command: p.Val, Stdin: ch, Stdout: ch, Stderr: ch.Stderr(), Freeze: freeze})
			} else {
				_, _ = io.WriteString(ch.Stderr(), "sshxtest: no such command: "+p.Val+"\n")
			}
			if code != NoExitStatus {
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{uint32(code)}))
			}
			return
		case "subsystem":
			if ssh.Unmarshal(req.Payload, &p) != nil || p.Val != "sftp" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			fs := &rootFS{s: s}
			_ = sftp.NewRequestServer(ch, sftp.Handlers{FileGet: fs, FilePut: fs, FileCmd: fs, FileList: fs}).Serve()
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
	wg.Go(func() { _, _ = io.Copy(target, ch); _ = target.Close() })
	wg.Go(func() { _, _ = io.Copy(ch, target); _ = ch.Close() })
	wg.Wait()
}

type rootFS struct{ s *Server }

func (r *rootFS) real(p string) string {
	if p == r.s.dir || strings.HasPrefix(p, r.s.dir+"/") {
		return filepath.Clean(p)
	}
	return filepath.Join(r.s.dir, filepath.FromSlash(path.Clean("/"+p)))
}
func (r *rootFS) Fileread(req *sftp.Request) (io.ReaderAt, error) {
	return os.Open(r.real(req.Filepath))
}
func (r *rootFS) Filewrite(req *sftp.Request) (io.WriterAt, error) {
	if r.s.noUploads.Load() {
		return nil, os.ErrPermission
	}
	var fn func(string)
	r.s.lock(func() { fn = r.s.onUpload })
	if fn != nil {
		fn(req.Filepath)
	}
	fl, flags := req.Pflags(), os.O_WRONLY
	if fl.Creat {
		flags |= os.O_CREATE
	}
	if fl.Trunc {
		flags |= os.O_TRUNC
	}
	if fl.Excl {
		flags |= os.O_EXCL
	}
	return os.OpenFile(r.real(req.Filepath), flags, 0o600)
}
func (r *rootFS) Filecmd(req *sftp.Request) error {
	p := r.real(req.Filepath)
	switch req.Method {
	case "Setstat":
		if req.AttrFlags().Permissions {
			return os.Chmod(p, req.Attributes().FileMode().Perm())
		}
		return nil
	case "Rename":
		target := r.real(req.Target)
		if _, err := os.Lstat(target); err == nil {
			return syscall.EEXIST
		}
		return os.Rename(p, target)
	case "PosixRename":
		return os.Rename(p, r.real(req.Target))
	case "Remove":
		if st, err := os.Lstat(p); err == nil && st.IsDir() {
			return syscall.EISDIR
		}
		return os.Remove(p)
	case "Rmdir":
		return os.Remove(p)
	case "Mkdir":
		return os.Mkdir(p, 0o755)
	}
	return sftp.ErrSSHFxOpUnsupported
}

type lister []fs.FileInfo

func (l lister) ListAt(out []fs.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	if n := copy(out, l[offset:]); n < len(out) {
		return n, io.EOF
	} else {
		return n, nil
	}
}
func (r *rootFS) Filelist(req *sftp.Request) (sftp.ListerAt, error) {
	p := r.real(req.Filepath)
	switch req.Method {
	case "List":
		entries, err := os.ReadDir(p)
		if err != nil {
			return nil, err
		}
		out := make(lister, 0, len(entries))
		for _, e := range entries {
			if info, err := e.Info(); err == nil {
				out = append(out, info)
			}
		}
		return out, nil
	case "Stat", "Lstat":
		info, err := os.Stat(p)
		return lister{info}, err
	}
	return nil, errors.New("sshxtest: unsupported listing " + req.Method)
}

type Links struct {
	mu    sync.Mutex
	conns map[string][]*stallConn
}

func NewLinks() *Links { return &Links{conns: map[string][]*stallConn{}} }
func (l *Links) Dial(ctx context.Context, network, addr string) (net.Conn, error) {
	c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
	if err != nil {
		return nil, err
	}
	sc := &stallConn{Conn: c, closed: make(chan struct{})}
	l.mu.Lock()
	l.conns[addr] = append(l.conns[addr], sc)
	l.mu.Unlock()
	return sc, nil
}
func (l *Links) Stall(addr string) {
	l.mu.Lock()
	cs := l.conns[addr]
	delete(l.conns, addr)
	l.mu.Unlock()
	for _, c := range cs {
		c.stalled.Store(true)
	}
}

type stallConn struct {
	net.Conn
	stalled   atomic.Bool
	closed    chan struct{}
	closeOnce sync.Once
}

func (c *stallConn) waitClosed() (int, error) { <-c.closed; return 0, net.ErrClosed }
func (c *stallConn) Read(p []byte) (int, error) {
	if !c.stalled.Load() {
		if n, err := c.Conn.Read(p); !c.stalled.Load() {
			return n, err
		}
	}
	return c.waitClosed()
}
func (c *stallConn) Write(p []byte) (int, error) {
	if c.stalled.Load() {
		return c.waitClosed()
	}
	return c.Conn.Write(p)
}
func (c *stallConn) Close() error { c.closeOnce.Do(func() { close(c.closed) }); return c.Conn.Close() }
