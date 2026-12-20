// Package proxytest is an in-process VLESS XHTTP server over TLS (a real xray
// server instance on 127.0.0.1 with a self-signed certificate) and a test
// object server behind it, so the proxy test runs without a network.
package proxytest

import (
	"bytes"
	"cmp"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
	_ "github.com/xtls/xray-core/main/distro/all"
)

const Host = "proxy.test"

type (
	Mode   func(w http.ResponseWriter, r *http.Request)
	Server struct {
		t                      *testing.T
		UUID, Path, CertSHA256 string
		Port                   int
		certPEM, keyPEM        []string
		mu                     sync.Mutex
		inst                   *core.Instance
		plain                  net.Listener
		objects                *httptest.Server
		mode                   Mode
	}
)

func (s *Server) must(err error) {
	s.t.Helper()
	if err != nil {
		s.t.Fatalf("proxytest: %v", err)
	}
}

func New(t *testing.T) *Server {
	t.Helper()
	s := &Server{t: t, UUID: uuid.NewString(), Path: "/" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16], mode: OK(256 << 10)}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	s.must(err)
	tpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: Host}, DNSNames: []string{Host},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &key.PublicKey, key)
	s.must(err)
	kb, err := x509.MarshalECPrivateKey(key)
	s.must(err)
	sum := sha256.Sum256(der)
	s.CertSHA256 = hex.EncodeToString(sum[:])
	lines := func(typ string, b []byte) []string {
		return strings.Split(strings.TrimSpace(string(pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: b}))), "\n")
	}
	s.certPEM, s.keyPEM = lines("CERTIFICATE", der), lines("EC PRIVATE KEY", kb)
	s.objects = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		m := s.mode
		s.mu.Unlock()
		m(w, r)
	}))
	t.Cleanup(func() { s.objects.CloseClientConnections(); s.objects.Close() })
	l, err := net.Listen("tcp", "127.0.0.1:0")
	s.must(err)
	s.Port = l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	s.startProxy()
	t.Cleanup(s.stop)
	return s
}

func (s *Server) startProxy() {
	b, err := json.Marshal(map[string]any{
		"log": map[string]any{"loglevel": "none", "access": "none"},
		"inbounds": []any{map[string]any{
			"listen": "127.0.0.1", "port": s.Port, "protocol": "vless",
			"settings": map[string]any{"clients": []any{map[string]any{"id": s.UUID}}, "decryption": "none"},
			"streamSettings": map[string]any{
				"network": "xhttp", "security": "tls",
				"tlsSettings":   map[string]any{"alpn": []string{"h2"}, "certificates": []any{map[string]any{"certificate": s.certPEM, "key": s.keyPEM}}},
				"xhttpSettings": map[string]any{"path": s.Path, "mode": "auto"},
			},
		}},
		"outbounds": []any{map[string]any{"protocol": "freedom", "settings": map[string]any{"finalRules": []any{map[string]any{"action": "allow"}}}}},
	})
	s.must(err)
	cfg, err := serial.LoadJSONConfig(bytes.NewReader(b))
	s.must(err)
	inst, err := core.New(cfg)
	s.must(err)
	s.must(inst.Start())
	s.mu.Lock()
	s.inst = inst
	s.mu.Unlock()
}

func (s *Server) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inst != nil {
		_ = s.inst.Close()
		s.inst = nil
	}
	if s.plain != nil {
		_ = s.plain.Close()
		s.plain = nil
	}
}

func (s *Server) Rotate(uuid, path string) {
	s.stop()
	s.UUID, s.Path = cmp.Or(uuid, s.UUID), cmp.Or(path, s.Path)
	s.startProxy()
}
func (s *Server) CloseTCP()         { s.stop() }
func (s *Server) ObjectURL() string { return s.objects.URL + "/object" }
func (s *Server) SetMode(m Mode)    { s.mu.Lock(); s.mode = m; s.mu.Unlock() }

func (s *Server) RejectTLS() {
	s.stop()
	var l net.Listener
	var err error
	for range 50 {
		if l, err = net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(s.Port)); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.must(err)
	s.mu.Lock()
	s.plain = l
	s.mu.Unlock()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
}

func (s *Server) Endpoint() endpoint.Endpoint {
	return endpoint.Endpoint{
		Key: "main", Type: endpoint.VlessXHTTPTLS, Host: Host, Port: s.Port, Credential: s.UUID,
		Params: map[string]string{"path": s.Path, "sni": Host, "mode": "stream-up", "fp": "chrome", "alpn": "h2"}, DisplayName: "Test endpoint",
	}
}

func (s *Server) Resolve() map[string]string {
	p := strconv.Itoa(s.Port)
	return map[string]string{net.JoinHostPort(Host, p): net.JoinHostPort("127.0.0.1", p)}
}

func OK(n int) Mode {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(n))
		_, _ = w.Write(make([]byte, n))
	}
}

func StallAfter(n int) Mode {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(n*16))
		_, _ = w.Write(make([]byte, n))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}
}

func Status(code int) Mode {
	return func(w http.ResponseWriter, _ *http.Request) { http.Error(w, fmt.Sprintf("status %d", code), code) }
}

func Slow(firstByte time.Duration, n int) Mode {
	ok := OK(n)
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(firstByte):
			ok(w, r)
		case <-r.Context().Done():
		}
	}
}
