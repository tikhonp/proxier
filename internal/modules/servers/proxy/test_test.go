package proxy_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy/proxytest"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
)

func opts(s *proxytest.Server) proxy.Options {
	return proxy.Options{
		URL: s.ObjectURL(), Resolve: s.Resolve(), PinCert: s.CertSHA256,
		Timeout: 10 * time.Second, Stall: 2 * time.Second, Probe: 2 * time.Second,
	}
}

func TestProxyTestAndDialer(t *testing.T) {
	s := proxytest.New(t)
	reset := func() { s.SetMode(proxytest.OK(256 << 10)) }

	t.Run("passes", func(t *testing.T) {
		reset()
		r := proxy.Test(t.Context(), s.Endpoint(), opts(s))
		if !r.OK || r.Class != proxy.OK || r.Error != "" || r.Bytes != 256<<10 ||
			r.ConnectMS < 1 || r.TLSMS < 1 || r.FirstByteMS < 1 || r.ThroughputKbps < 1 || r.SmallObject || r.URL != s.ObjectURL() {
			t.Fatalf("healthy failed: %+v", r)
		}
	})

	t.Run("small object warns", func(t *testing.T) {
		s.SetMode(proxytest.OK(32 << 10))
		if r := proxy.Test(t.Context(), s.Endpoint(), opts(s)); !r.OK || !r.SmallObject || r.Bytes != 32<<10 {
			t.Errorf("32 KB: %+v", r)
		}
	})

	t.Run("stalled", func(t *testing.T) {
		s.SetMode(proxytest.StallAfter(16 << 10))
		o := opts(s)
		o.Stall = time.Second
		start := time.Now()
		r := proxy.Test(t.Context(), s.Endpoint(), o)
		if r.OK || r.Class != proxy.Stalled || r.Bytes != 16<<10 || !strings.Contains(r.Error, "16 KB") {
			t.Fatalf("stalled: %+v", r)
		}
		if d := time.Since(start); d > 6*time.Second {
			t.Errorf("stall took %s", d)
		}
	})

	t.Run("http error", func(t *testing.T) {
		s.SetMode(proxytest.Status(503))
		if r := proxy.Test(t.Context(), s.Endpoint(), opts(s)); r.OK || r.Class != proxy.HTTPError || !strings.Contains(r.Error, "503") {
			t.Errorf("503: %+v", r)
		}
	})

	t.Run("timeout", func(t *testing.T) {
		s.SetMode(proxytest.Slow(900*time.Millisecond, 1<<10))
		o := opts(s)
		o.Timeout, o.Stall = 400*time.Millisecond, 5*time.Second
		if r := proxy.Test(t.Context(), s.Endpoint(), o); r.OK || r.Class != proxy.Timeout {
			t.Errorf("deadline: %+v", r)
		}
	})

	t.Run("edges", func(t *testing.T) {
		reset()
		o := opts(s)
		o.URL = ""
		if r := proxy.Test(t.Context(), s.Endpoint(), o); r.OK || r.Class != proxy.HTTPError {
			t.Errorf("no URL: %+v", r)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if r := proxy.Test(ctx, s.Endpoint(), opts(s)); r.OK || r.Error != "cancelled" {
			t.Errorf("cancelled: %+v", r)
		}
		e := s.Endpoint()
		e.Type = "wireguard"
		if r := proxy.Test(t.Context(), e, opts(s)); r.OK {
			t.Errorf("unknown type: %+v", r)
		}
		o = opts(s)
		o.PinCert = strings.Repeat("00", 32)
		if r := proxy.Test(t.Context(), s.Endpoint(), o); r.OK || r.Class != proxy.TLSFailed {
			t.Errorf("wrong cert: %+v", r)
		}
		o = opts(s)
		o.Probe = 150 * time.Millisecond
		o.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
		start := time.Now()
		if r := proxy.Test(t.Context(), s.Endpoint(), o); r.OK || r.Class != proxy.TCPTimeout {
			t.Errorf("blackhole: %+v", r)
		}
		if d := time.Since(start); d < 100*time.Millisecond || d > 2*time.Second {
			t.Errorf("probe took %s", d)
		}
	})

	t.Run("dialer", func(t *testing.T) {
		reset()
		dial, closer, err := proxy.Dialer(t.Context(), s.Endpoint(), opts(s))
		if err != nil {
			t.Fatal(err)
		}
		client := &http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
		for range 2 {
			resp, err := client.Get(s.ObjectURL())
			if err != nil {
				t.Fatal(err)
			}
			n, err := io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			if err != nil || resp.StatusCode != 200 || n != 256<<10 {
				t.Fatalf("dialer: %d, %d bytes, %v", resp.StatusCode, n, err)
			}
		}
		if err := closer.Close(); err != nil {
			t.Errorf("close: %v", err)
		}
		if _, err := dial(t.Context(), "udp", "127.0.0.1:53"); err == nil {
			t.Error("udp accepted")
		}
		if _, err := dial(t.Context(), "tcp", "no-port"); err == nil {
			t.Error("no-port accepted")
		}
		e := s.Endpoint()
		e.Params["mode"] = "turbo"
		if _, _, err := proxy.Dialer(t.Context(), e, opts(s)); err == nil {
			t.Error("broken endpoint gave dialer")
		}
	})

	t.Run("rotation rejects old credential and path", func(t *testing.T) {
		reset()
		o := opts(s)
		o.Stall = time.Second
		old := s.Endpoint()
		s.Rotate(uuid.NewString(), "")
		if r := proxy.Test(t.Context(), old, o); r.OK || r.Class == proxy.OK || r.Error == "" {
			t.Errorf("old credential passed: %+v", r)
		}
		if r := proxy.Test(t.Context(), s.Endpoint(), opts(s)); !r.OK {
			t.Errorf("new credential failed: %+v", r)
		}
		old = s.Endpoint()
		s.Rotate("", "/rotated-path")
		if r := proxy.Test(t.Context(), old, o); r.OK {
			t.Errorf("old path passed: %+v", r)
		}
		if r := proxy.Test(t.Context(), s.Endpoint(), opts(s)); !r.OK {
			t.Errorf("new path failed: %+v", r)
		}
	})

	t.Run("reject tls and close tcp", func(t *testing.T) {
		s.RejectTLS()
		if r := proxy.Test(t.Context(), s.Endpoint(), opts(s)); r.OK || r.Class != proxy.TLSFailed || r.ConnectMS < 1 || r.TLSMS != 0 {
			t.Errorf("TLS rejected: %+v", r)
		}
		s.CloseTCP()
		if r := proxy.Test(t.Context(), s.Endpoint(), opts(s)); r.OK || r.Class != proxy.TCPRefused || r.Error == "" {
			t.Errorf("closed port: %+v", r)
		}
	})
}

func withStdoutPipe(t *testing.T, fn func(r *os.File)) {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig; _ = w.Close(); _ = r.Close() }()
	fn(r)
}

// TestConcurrentProxyTestsStayQuiet verifies 8 parallel proxy tests and
// ValidateConfig write nothing to stdout.
func TestConcurrentProxyTestsStayQuiet(t *testing.T) {
	// Control: an instance with logging enabled writes to stdout.
	heard := false
	withStdoutPipe(t, func(r *os.File) {
		cfg, err := serial.LoadJSONConfig(strings.NewReader(`{"log":{"loglevel":"debug"},"outbounds":[{"protocol":"freedom"}]}`))
		if err != nil {
			t.Fatal(err)
		}
		inst, err := core.New(cfg)
		if err != nil || inst.Start() != nil {
			t.Fatalf("control start: %v", err)
		}
		defer func() { _ = inst.Close() }()
		_ = r.SetReadDeadline(time.Now().Add(10 * time.Second))
		n, _ := r.Read(make([]byte, 512))
		heard = n > 0
	})
	if !heard {
		t.Fatal("control instance wrote nothing to stdout")
	}

	results := make([]proxy.Result, 8)
	var out string
	withStdoutPipe(t, func(r *os.File) {
		w := os.Stdout
		var b []byte
		done := make(chan struct{})
		go func() { b, _ = io.ReadAll(r); close(done) }()
		s := proxytest.New(t)
		var wg sync.WaitGroup
		for i := range results {
			wg.Add(1)
			go func() { defer wg.Done(); results[i] = proxy.Test(t.Context(), s.Endpoint(), opts(s)) }()
		}
		wg.Wait()
		if err := proxy.ValidateConfig([]byte(`{"log":{"loglevel":"debug"},"outbounds":[{"protocol":"freedom"}]}`)); err != nil {
			t.Errorf("validate: %v", err)
		}
		time.Sleep(300 * time.Millisecond)
		_ = w.Close()
		<-done
		out = string(b)
	})
	for i, res := range results {
		if !res.OK {
			t.Errorf("test %d failed: %+v", i, res)
		}
	}
	if out != "" {
		t.Errorf("xray wrote to stdout:\n%s", out)
	}
}
