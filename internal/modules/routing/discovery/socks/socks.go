// Package socks is discovery's per-run SOCKS5 listener relaying Chromium connections
// through a server dialer while allowing only the Chromium peer IP.
package socks

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"time"
)

const (
	handshakeTimeout = 10 * time.Second
	repOK            = 0
	repFailure       = 1
	repRefused       = 5
	repCommand       = 7
	repAddressType   = 8
)

type Server struct {
	ln     net.Listener
	allow  netip.Addr
	dial   func(ctx context.Context, network, addr string) (net.Conn, error)
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	conns  map[net.Conn]bool
	wg     sync.WaitGroup
	once   sync.Once
}

func Listen(ctx context.Context, peer string, dial func(ctx context.Context, network, addr string) (net.Conn, error)) (*Server, error) {
	host, port, err := net.SplitHostPort(peer)
	if err != nil {
		return nil, fmt.Errorf("socks: peer %q: %w", peer, err)
	}
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(ips) == 0 {
		return nil, fmt.Errorf("socks: resolve %s: %w", host, err)
	}
	allow := ips[0].Unmap()
	probe, err := net.Dial("udp", net.JoinHostPort(allow.String(), port))
	if err != nil {
		return nil, fmt.Errorf("socks: no route to %s: %w", peer, err)
	}
	local := probe.LocalAddr().(*net.UDPAddr).IP
	_ = probe.Close()
	ln, err := net.Listen("tcp", net.JoinHostPort(local.String(), "0"))
	if err != nil {
		return nil, fmt.Errorf("socks: listen: %w", err)
	}
	sctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	s := &Server{ln: ln, allow: allow, dial: dial, ctx: sctx, cancel: cancel, conns: map[net.Conn]bool{}}
	s.wg.Go(s.serve)
	return s, nil
}

func (s *Server) URL() string { return "socks5://" + s.ln.Addr().String() }

func (s *Server) Close() error {
	var err error
	s.once.Do(func() {
		s.cancel()
		err = s.ln.Close()
		s.mu.Lock()
		for c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
		s.wg.Wait()
	})
	return err
}

func (s *Server) track(c net.Conn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		_ = c.Close()
		return false
	}
	s.conns[c] = true
	return true
}

func (s *Server) untrack(c net.Conn) {
	s.mu.Lock()
	delete(s.conns, c)
	s.mu.Unlock()
	_ = c.Close()
}

func (s *Server) serve() {
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		if ap, err := netip.ParseAddrPort(c.RemoteAddr().String()); err != nil || ap.Addr().Unmap() != s.allow || !s.track(c) {
			_ = c.Close()
			continue
		}
		s.wg.Go(func() { defer s.untrack(c); s.handle(c) })
	}
}

func (s *Server) handle(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(handshakeTimeout))
	addr, err := request(c)
	if err != nil {
		if re, ok := errors.AsType[replyError](err); ok {
			_ = reply(c, byte(re))
		}
		return
	}
	up, err := s.dial(s.ctx, "tcp", addr)
	if err != nil {
		_ = reply(c, repRefused)
		return
	}
	if !s.track(up) {
		return
	}
	defer s.untrack(up)
	if reply(c, repOK) != nil {
		return
	}
	_ = c.SetDeadline(time.Time{})
	var wg sync.WaitGroup
	pipe := func(dst, src net.Conn) {
		_, _ = io.Copy(dst, src)
		if cw, ok := dst.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}
	wg.Go(func() { pipe(up, c) })
	wg.Go(func() { pipe(c, up) })
	wg.Wait()
}

type replyError byte

func (e replyError) Error() string { return "socks: reply " + strconv.Itoa(int(e)) }

func readBytes(c net.Conn, n int) ([]byte, error) {
	b := make([]byte, n)
	_, err := io.ReadFull(c, b)
	return b, err
}

func request(c net.Conn) (string, error) {
	hdr, err := readBytes(c, 2)
	if err != nil {
		return "", err
	}
	if hdr[0] != 5 {
		return "", errors.New("socks: not SOCKS5")
	}
	methods, err := readBytes(c, int(hdr[1]))
	if err != nil {
		return "", err
	}
	if !slices.Contains(methods, 0) {
		_, _ = c.Write([]byte{5, 0xff})
		return "", errors.New("socks: client needs authentication")
	}
	if _, err := c.Write([]byte{5, 0}); err != nil {
		return "", err
	}
	req, err := readBytes(c, 4)
	if err != nil {
		return "", err
	}
	if req[0] != 5 {
		return "", errors.New("socks: not SOCKS5")
	}
	var host string
	switch req[3] {
	case 1, 4:
		n := 4
		if req[3] == 4 {
			n = 16
		}
		b, err := readBytes(c, n)
		if err != nil {
			return "", err
		}
		a, _ := netip.AddrFromSlice(b)
		host = a.String()
	case 3:
		ln, err := readBytes(c, 1)
		if err != nil {
			return "", err
		}
		b, err := readBytes(c, int(ln[0]))
		if err != nil {
			return "", err
		}
		host = string(b)
	default:
		return "", replyError(repAddressType)
	}
	p, err := readBytes(c, 2)
	if err != nil {
		return "", err
	}
	if req[1] != 1 {
		return "", replyError(repCommand)
	}
	if host == "" {
		return "", replyError(repFailure)
	}
	return net.JoinHostPort(host, strconv.Itoa(int(binary.BigEndian.Uint16(p)))), nil
}

func reply(c net.Conn, code byte) error {
	_, err := c.Write([]byte{5, code, 0, 1, 0, 0, 0, 0, 0, 0})
	return err
}
