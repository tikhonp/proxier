package socks_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/discovery/socks"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"golang.org/x/net/proxy"
)

func TestSocksRelayRefuseAndClose(t *testing.T) {
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "hello "+r.Host) }))
	defer site.Close()
	var mu sync.Mutex
	var addrs []string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		addrs = append(addrs, addr)
		mu.Unlock()
		return (&net.Dialer{}).DialContext(ctx, network, addr)
	}
	s, err := socks.Listen(context.Background(), "127.0.0.1:9222", dial)
	sitetest.Must(t, err)
	defer func() { _ = s.Close() }()
	_, port, _ := net.SplitHostPort(strings.TrimPrefix(site.URL, "http://"))
	d, err := proxy.SOCKS5("tcp", strings.TrimPrefix(s.URL(), "socks5://"), nil, proxy.Direct)
	sitetest.Must(t, err)
	c := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: d.(proxy.ContextDialer).DialContext}}
	for _, u := range []string{site.URL, "http://localhost:" + port} {
		resp, err := c.Get(u)
		sitetest.Must(t, err)
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if !strings.HasPrefix(string(b), "hello ") {
			t.Errorf("%s: %q", u, b)
		}
	}
	mu.Lock()
	if !slices.Equal(addrs, []string{"127.0.0.1:" + port, "localhost:" + port}) {
		t.Errorf("dialed %v", addrs)
	}
	mu.Unlock()

	other, err := socks.Listen(context.Background(), "127.0.0.2:9222", dial)
	sitetest.Must(t, err)
	raw, err := net.Dial("tcp", strings.TrimPrefix(other.URL(), "socks5://"))
	sitetest.Must(t, err)
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = raw.Write([]byte{5, 1, 0})
	if n, err := raw.Read(make([]byte, 2)); err == nil || n != 0 {
		t.Errorf("other peer answered: %d %v", n, err)
	}
	_ = raw.Close()
	_ = other.Close()

	echo, err := net.Listen("tcp", "127.0.0.1:0")
	sitetest.Must(t, err)
	defer func() { _ = echo.Close() }()
	go func() {
		for {
			if conn, err := echo.Accept(); err != nil {
				return
			} else {
				go func() { _, _ = io.Copy(conn, conn) }()
			}
		}
	}()
	conn, err := d.Dial("tcp", echo.Addr().String())
	sitetest.Must(t, err)
	defer func() { _ = conn.Close() }()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	buf := make([]byte, 4)
	_, err = conn.Write([]byte("ping"))
	sitetest.Must(t, err)
	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("echo: %q %v", buf, err)
	}
	sitetest.Must(t, s.Close())
	if _, err := conn.Read(buf); err == nil {
		t.Error("relayed conn outlived Close")
	}
}
