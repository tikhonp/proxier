package proxy_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy/proxytest"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/validate"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
)

func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func opts(s *proxytest.Server) proxy.Options {
	return proxy.Options{
		URL: s.ObjectURL(), Resolve: s.Resolve(), PinCert: s.CertSHA256,
		Timeout: 10 * time.Second, Stall: 2 * time.Second, Probe: 2 * time.Second,
	}
}

func startXray(t *testing.T, b []byte) *core.Instance {
	t.Helper()
	c, err := serial.LoadJSONConfig(bytes.NewReader(b))
	ok(t, err == nil, "load xray: %v", err)
	inst, err := core.New(c)
	ok(t, err == nil && inst.Start() == nil, "start xray: %v", err)
	t.Cleanup(func() { _ = inst.Close() })
	return inst
}

func TestProxyTestAndDialer(t *testing.T) {
	s := proxytest.New(t)
	reset := func() { s.SetMode(proxytest.OK(256 << 10)) }

	// Outcomes: healthy, small object, stall, HTTP 503, deadline timeout.
	for _, tc := range []struct {
		name  string
		mode  proxytest.Mode
		edit  func(*proxy.Options)
		check func(proxy.Result, time.Duration) bool
	}{
		{"healthy", proxytest.OK(256 << 10), nil, func(r proxy.Result, _ time.Duration) bool {
			return r.OK && r.Class == proxy.OK && r.Error == "" && r.Bytes == 256<<10 &&
				r.ConnectMS >= 1 && r.TLSMS >= 1 && r.FirstByteMS >= 1 && r.ThroughputKbps >= 1 && !r.SmallObject && r.URL == s.ObjectURL()
		}},
		{"32 KB", proxytest.OK(32 << 10), nil, func(r proxy.Result, _ time.Duration) bool { return r.OK && r.SmallObject && r.Bytes == 32<<10 }},
		{"stalled", proxytest.StallAfter(16 << 10), func(o *proxy.Options) { o.Stall = time.Second }, func(r proxy.Result, d time.Duration) bool {
			return !r.OK && r.Class == proxy.Stalled && r.Bytes == 16<<10 && strings.Contains(r.Error, "16 KB") && d <= 6*time.Second
		}},
		{"503", proxytest.Status(503), nil, func(r proxy.Result, _ time.Duration) bool {
			return !r.OK && r.Class == proxy.HTTPError && strings.Contains(r.Error, "503")
		}},
		{"deadline", proxytest.Slow(900*time.Millisecond, 1<<10), func(o *proxy.Options) { o.Timeout, o.Stall = 400*time.Millisecond, 5*time.Second }, func(r proxy.Result, _ time.Duration) bool {
			return !r.OK && r.Class == proxy.Timeout
		}},
	} {
		s.SetMode(tc.mode)
		o := opts(s)
		if tc.edit != nil {
			tc.edit(&o)
		}
		start := time.Now()
		r := proxy.Test(t.Context(), s.Endpoint(), o)
		ok(t, tc.check(r, time.Since(start)), "%s: %+v", tc.name, r)
	}

	// Edges: no URL, cancelled, unknown type, wrong cert, TCP blackhole.
	reset()
	for _, tc := range []struct {
		name  string
		run   func() proxy.Result
		check func(proxy.Result, time.Duration) bool
	}{
		{"no URL", func() proxy.Result { o := opts(s); o.URL = ""; return proxy.Test(t.Context(), s.Endpoint(), o) }, func(r proxy.Result, _ time.Duration) bool { return !r.OK && r.Class == proxy.HTTPError }},
		{"cancelled", func() proxy.Result {
			ctx, c := context.WithCancel(t.Context())
			c()
			return proxy.Test(ctx, s.Endpoint(), opts(s))
		}, func(r proxy.Result, _ time.Duration) bool { return !r.OK && r.Error == "cancelled" }},
		{"unknown type", func() proxy.Result {
			e := s.Endpoint()
			e.Type = "wireguard"
			return proxy.Test(t.Context(), e, opts(s))
		}, func(r proxy.Result, _ time.Duration) bool { return !r.OK }},
		{"wrong cert", func() proxy.Result {
			o := opts(s)
			o.PinCert = strings.Repeat("00", 32)
			return proxy.Test(t.Context(), s.Endpoint(), o)
		}, func(r proxy.Result, _ time.Duration) bool { return !r.OK && r.Class == proxy.TLSFailed }},
		{"blackhole", func() proxy.Result {
			o := opts(s)
			o.Probe = 150 * time.Millisecond
			o.Dial = func(ctx context.Context, _, _ string) (net.Conn, error) { <-ctx.Done(); return nil, ctx.Err() }
			return proxy.Test(t.Context(), s.Endpoint(), o)
		}, func(r proxy.Result, d time.Duration) bool {
			return !r.OK && r.Class == proxy.TCPTimeout && d >= 100*time.Millisecond && d <= 2*time.Second
		}},
	} {
		start := time.Now()
		r := tc.run()
		ok(t, tc.check(r, time.Since(start)), "%s: %+v", tc.name, r)
	}

	// Dialer reuse, protocol/port/endpoint guards.
	dial, closer, err := proxy.Dialer(t.Context(), s.Endpoint(), opts(s))
	ok(t, err == nil, "dialer: %v", err)
	client := &http.Client{Transport: &http.Transport{DialContext: dial, DisableKeepAlives: true}}
	for range 2 {
		resp, err := client.Get(s.ObjectURL())
		ok(t, err == nil, "get: %v", err)
		n, err := io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		ok(t, err == nil && resp.StatusCode == 200 && n == 256<<10, "dialer resp: %d %d %v", resp.StatusCode, n, err)
	}
	_, udpErr := dial(t.Context(), "udp", "127.0.0.1:53")
	_, portErr := dial(t.Context(), "tcp", "no-port")
	badEp := s.Endpoint()
	badEp.Params["mode"] = "turbo"
	_, _, badErr := proxy.Dialer(t.Context(), badEp, opts(s))
	ok(t, closer.Close() == nil && udpErr != nil && portErr != nil && badErr != nil, "dialer guards")

	// Rotation rejects old credential/path; TLS reject & closed TCP.
	o := opts(s)
	o.Stall = time.Second
	for _, rot := range [][2]string{{uuid.NewString(), ""}, {"", "/rotated-path"}} {
		old := s.Endpoint()
		s.Rotate(rot[0], rot[1])
		rOld, rNew := proxy.Test(t.Context(), old, o), proxy.Test(t.Context(), s.Endpoint(), opts(s))
		ok(t, !rOld.OK && rOld.Class != proxy.OK && rOld.Error != "" && rNew.OK, "rotate %v: old=%+v new=%+v", rot, rOld, rNew)
	}
	s.RejectTLS()
	rTLS := proxy.Test(t.Context(), s.Endpoint(), opts(s))
	s.CloseTCP()
	rTCP := proxy.Test(t.Context(), s.Endpoint(), opts(s))
	ok(t, !rTLS.OK && rTLS.Class == proxy.TLSFailed && rTLS.ConnectMS >= 1 && rTLS.TLSMS == 0 &&
		!rTCP.OK && rTCP.Class == proxy.TCPRefused && rTCP.Error != "", "tls=%+v tcp=%+v", rTLS, rTCP)
}

func withStdoutPipe(t *testing.T, fn func(r *os.File)) {
	t.Helper()
	r, w, err := os.Pipe()
	ok(t, err == nil, "pipe: %v", err)
	orig := os.Stdout
	os.Stdout = w
	defer func() { os.Stdout = orig; _ = w.Close(); _ = r.Close() }()
	fn(r)
}

func TestConcurrentProxyTestsStayQuiet(t *testing.T) {
	heard := false
	withStdoutPipe(t, func(r *os.File) {
		startXray(t, []byte(`{"log":{"loglevel":"debug"},"outbounds":[{"protocol":"freedom"}]}`))
		_ = r.SetReadDeadline(time.Now().Add(10 * time.Second))
		n, _ := r.Read(make([]byte, 512))
		heard = n > 0
	})
	ok(t, heard, "control instance wrote nothing to stdout")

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
		ok(t, proxy.ValidateConfig([]byte(`{"log":{"loglevel":"debug"},"outbounds":[{"protocol":"freedom"}]}`)) == nil, "validate")
		time.Sleep(300 * time.Millisecond)
		_ = w.Close()
		<-done
		out = string(b)
	})
	for i, res := range results {
		ok(t, res.OK, "test %d: %+v", i, res)
	}
	ok(t, out == "", "xray stdout:\n%s", out)
}

func TestSeedConfigValidationAndSniffDial(t *testing.T) {
	validate.XrayConfig, validate.EndpointFields = proxy.ValidateConfig, endpoint.Check
	t.Cleanup(func() { validate.XrayConfig, validate.EndpointFields = nil, nil })

	files := seed.Files()
	m, fs := manifest.Parse(files[manifest.Name])
	ok(t, m != nil, "seed manifest: %v", fs)
	res, rf := render.Render(m, files, render.SampleContext(m, seed.Slug, nil))
	ok(t, len(rf) == 0, "render findings: %v", rf)
	var cfg []byte
	for _, f := range res.Files {
		if f.Path == "xray-config.json" {
			cfg = f.Content
		}
	}
	ok(t, proxy.ValidateConfig(cfg) == nil, "seed config refused")
	for _, f := range validate.Validate(t.Context(), validate.Input{Slug: seed.Slug, Files: files}).Findings {
		ok(t, f.Check != "xray" && f.Check != "endpoints", "finding: %s", f)
	}

	// Seed dials the sniffed hostname, not the dummy destination IP.
	e := res.Endpoints[0]
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	ok(t, err == nil, "listen: %v", err)
	inbound := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	cfg = bytes.Replace(cfg, []byte(`"port": 10001`), []byte(`"listen": "127.0.0.1", "port": `+strconv.Itoa(inbound)), 1)
	cfg = bytes.Replace(cfg, []byte(`"loglevel": "warning"`), []byte(`"loglevel": "none"`), 1)
	cfg = bytes.Replace(cfg, []byte(`"protocol": "freedom",`), []byte(`"protocol": "freedom", "settings": {"finalRules": [{"action": "allow", "ip": ["127.0.0.1"]}]},`), 1)
	startXray(t, cfg)
	client := startXray(t, []byte(`{"log": {"loglevel": "none"}, "outbounds": [{"protocol": "vless",
		"settings": {"vnext": [{"address": "127.0.0.1", "port": `+strconv.Itoa(inbound)+`, "users": [{"id": "`+e.Credential+`", "encryption": "none"}]}]},
		"streamSettings": {"network": "xhttp", "security": "none", "xhttpSettings": {"path": "`+e.Params["path"]+`", "mode": "stream-up"}}}]}`))
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "the site") }))
	defer site.Close()
	port := site.Listener.Addr().(*net.TCPAddr).Port
	conn, err := core.Dial(t.Context(), client, xnet.TCPDestination(xnet.ParseAddress("100::1"), xnet.Port(port)))
	ok(t, err == nil, "dial: %v", err)
	stop := time.AfterFunc(10*time.Second, func() { _ = conn.Close() })
	defer stop.Stop()
	_, _ = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: localhost:%d\r\nConnection: close\r\n\r\n", port)
	gotBody, err := io.ReadAll(conn)
	ok(t, bytes.HasSuffix(gotBody, []byte("the site")), "through seed xray: %q %v", gotBody, err)

	// Unknown network & invalid JSON/object refusals.
	files["xray-config.json"] = bytes.Replace(files["xray-config.json"], []byte(`"network": "xhttp"`), []byte(`"network": "carrier-pigeon"`), 1)
	rep := validate.Validate(t.Context(), validate.Input{Slug: seed.Slug, Files: files})
	var got *finding.Finding
	for i, f := range rep.Findings {
		if f.Check == "xray" {
			got = &rep.Findings[i]
		}
	}
	ok(t, got != nil && got.Severity == finding.Error && got.Path == "xray-config.json" && strings.Contains(strings.ToLower(got.Message), "carrier-pigeon") && !rep.OK(), "xray validation: %v", rep.Findings)
	for _, bad := range []string{`{"inbounds": [`, `[]`, `null`, `{"inbounds":[{"port":"x","protocol":"vless","settings":{"clients":[],"decryption":"none"}}]}`} {
		ok(t, proxy.ValidateConfig([]byte(bad)) != nil, "accepted %s", bad)
	}
	ok(t, proxy.ValidateConfig([]byte(`{"outbounds":[{"protocol":"freedom"}]}`)) == nil, "minimal")
}
