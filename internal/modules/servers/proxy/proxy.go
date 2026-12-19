// Package proxy embeds xray-core: the proxy test connects through an endpoint
// exactly as a real client does, Dialer keeps such a connection open for
// callers that browse through a server, and ValidateConfig asks xray whether
// it accepts a template's config (ADR 0009).
package proxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	utls "github.com/refraction-networking/utls"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
	_ "github.com/xtls/xray-core/main/distro/all"
	xtls "github.com/xtls/xray-core/transport/internet/tls"
)

const (
	OK         Class = ""
	TCPTimeout Class = "tcp-timeout"
	TCPRefused Class = "tcp-refused"
	TLSFailed  Class = "tls-failed"
	Stalled    Class = "stalled"
	HTTPError  Class = "http-error"
	Timeout    Class = "timeout"

	smallObject = 64 << 10
)

type (
	Class    string
	DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)
	Options  struct {
		URL, PinCert          string
		Timeout, Stall, Probe time.Duration
		Resolve               map[string]string
		Dial                  func(ctx context.Context, network, addr string) (net.Conn, error)
	}
	Result struct {
		OK, SmallObject               bool
		Class                         Class
		Error, URL                    string
		ConnectMS, TLSMS, FirstByteMS int
		Bytes                         int64
		ThroughputKbps                int
	}
	stallConn struct {
		net.Conn
		timer *time.Timer
		every time.Duration
	}
)

var (
	xrayMu      sync.Mutex // serialises core.New, which touches xray's global system dialer
	xrayNoise   = strings.NewReplacer("infra/conf/serial: ", "", "infra/conf: ", "", "app/log: ", "")
	errStalled  = errors.New("stalled")
	errDeadline = errors.New("deadline")
)

func (o Options) target(e endpoint.Endpoint) (string, int) {
	if to, ok := o.Resolve[net.JoinHostPort(e.Host, strconv.Itoa(e.Port))]; ok {
		if h, p, err := net.SplitHostPort(to); err == nil {
			if n, err := strconv.Atoi(p); err == nil {
				return h, n
			}
		}
	}
	return e.Host, e.Port
}

func Dialer(_ context.Context, e endpoint.Endpoint, o Options) (DialFunc, io.Closer, error) {
	inst, err := instance(e, o)
	if err != nil {
		return nil, nil, err
	}
	return dialThrough(inst), inst, nil
}

func dialThrough(inst *core.Instance) DialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		if network != "tcp" && network != "tcp4" && network != "tcp6" {
			return nil, fmt.Errorf("proxy: %s connections are not supported through an endpoint", network)
		}
		host, portStr, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("proxy: bad port in %q", addr)
		}
		// Keep the xray link alive past a single http.Transport request context.
		return core.Dial(context.WithoutCancel(ctx), inst, xnet.TCPDestination(xnet.ParseAddress(host), xnet.Port(port)))
	}
}

func newInstance(cfg *core.Config) (*core.Instance, error) {
	xrayMu.Lock()
	defer xrayMu.Unlock()
	return core.New(cfg)
}

func instance(e endpoint.Endpoint, o Options) (*core.Instance, error) {
	t, ok := endpoint.Lookup(e.Type)
	if !ok {
		return nil, fmt.Errorf("proxy: unknown endpoint type %q", e.Type)
	}
	host, port := o.target(e)
	cfgJSON, err := t.ProxyConfig(e, endpoint.ProxyOptions{Address: host, Port: port, PinCert: o.PinCert})
	if err != nil {
		return nil, err
	}
	cfg, err := serial.LoadJSONConfig(bytes.NewReader(cfgJSON))
	if err != nil {
		return nil, fmt.Errorf("proxy: xray refused the client config: %w", err)
	}
	inst, err := newInstance(cfg)
	if err != nil {
		return nil, fmt.Errorf("proxy: xray could not build the client: %w", err)
	}
	if err := inst.Start(); err != nil {
		_ = inst.Close()
		return nil, fmt.Errorf("proxy: xray could not start the client: %w", err)
	}
	return inst, nil
}

func ValidateConfig(config []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(config, &top); err != nil {
		if _, xerr := serial.LoadJSONConfig(bytes.NewReader(config)); xerr != nil && !json.Valid(config) {
			return errors.New(xrayNoise.Replace(xerr.Error()))
		}
		return fmt.Errorf("not a JSON object: %w", err)
	}
	if top == nil {
		return errors.New("not a JSON object")
	}
	top["log"] = json.RawMessage(`{"loglevel":"none","access":"none"}`)
	quiet, err := json.Marshal(top)
	if err != nil {
		return err
	}
	cfg, err := serial.LoadJSONConfig(bytes.NewReader(quiet))
	if err != nil {
		return errors.New(xrayNoise.Replace(err.Error()))
	}
	inst, err := newInstance(cfg)
	if err != nil {
		return errors.New(xrayNoise.Replace(err.Error()))
	}
	return inst.Close()
}

// Test runs: (1) direct TCP probe, (2) direct utls handshake probe, (3) HTTP
// download of o.URL through an embedded xray client.
func Test(ctx context.Context, e endpoint.Endpoint, o Options) Result {
	o.Timeout, o.Stall, o.Probe = cmp.Or(o.Timeout, 15*time.Second), cmp.Or(o.Stall, 5*time.Second), cmp.Or(o.Probe, 5*time.Second)
	res := Result{URL: o.URL}
	fail := func(c Class, format string, args ...any) Result {
		res.Class, res.Error = c, fmt.Sprintf(format, args...)
		return res
	}
	if o.URL == "" {
		return fail(HTTPError, "no test URL")
	}
	host, port := o.target(e)
	probe, cancelProbe := context.WithTimeout(ctx, o.Probe)
	start, dial := time.Now(), o.Dial
	if dial == nil {
		dial = (&net.Dialer{}).DialContext
	}
	conn, err := dial(probe, "tcp", net.JoinHostPort(host, strconv.Itoa(port)))
	cancelProbe()
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return fail(Timeout, "cancelled")
		case errors.Is(err, syscall.ECONNREFUSED):
			return fail(TCPRefused, "connection to %s:%d refused", e.Host, e.Port)
		default:
			return fail(TCPTimeout, "no TCP connection to %s:%d: %s", e.Host, e.Port, shortNetErr(err))
		}
	}
	res.ConnectMS, start = ms(time.Since(start)), time.Now()
	err = handshake(ctx, conn, e, o)
	_ = conn.Close()
	if err != nil {
		if ctx.Err() != nil {
			return fail(Timeout, "cancelled")
		}
		return fail(TLSFailed, "TLS handshake with %s failed: %s", e.Host, shortNetErr(err))
	}
	res.TLSMS = ms(time.Since(start))

	inst, err := instance(e, o)
	if err != nil {
		return fail(HTTPError, "%v", err)
	}
	defer func() { _ = inst.Close() }()

	rctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer time.AfterFunc(o.Timeout, func() { cancel(errDeadline) }).Stop()
	stall := time.AfterFunc(o.Stall, func() { cancel(errStalled) })
	defer stall.Stop()

	dialX := dialThrough(inst)
	tr := &http.Transport{
		DialContext: func(c context.Context, network, a string) (net.Conn, error) {
			cn, err := dialX(c, network, a)
			if err != nil {
				return nil, err
			}
			return &stallConn{Conn: cn, timer: stall, every: o.Stall}, nil
		},
		DisableKeepAlives: true, TLSHandshakeTimeout: o.Timeout,
	}
	defer tr.CloseIdleConnections()

	req, err := http.NewRequestWithContext(rctx, http.MethodGet, o.URL, nil)
	if err != nil {
		return fail(HTTPError, "bad test URL: %v", err)
	}
	var firstByte time.Time
	t0 := time.Now()
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{GotFirstResponseByte: func() { firstByte = time.Now() }}))
	finish := func(err error, got int64) Result {
		res.Bytes = got
		switch cause := context.Cause(rctx); {
		case errors.Is(cause, errStalled):
			return fail(Stalled, "no data for %s after %s received", o.Stall, formatBytes(got))
		case errors.Is(cause, errDeadline):
			return fail(Timeout, "not finished in %s (%s received)", o.Timeout, formatBytes(got))
		case ctx.Err() != nil:
			return fail(Timeout, "cancelled")
		}
		return fail(HTTPError, "%s", shortNetErr(err))
	}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		return finish(err, 0)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode/100 != 2 {
		return fail(HTTPError, "the test object answered HTTP %d", resp.StatusCode)
	}
	if firstByte.IsZero() {
		firstByte = time.Now()
	}
	res.FirstByteMS = ms(firstByte.Sub(t0))
	n, err := io.Copy(io.Discard, resp.Body)
	if err != nil {
		return finish(err, n)
	}
	res.Bytes, res.ThroughputKbps = n, int(float64(n)*8/1000/max(time.Since(firstByte), time.Millisecond).Seconds())
	res.SmallObject, res.OK = n < smallObject, true
	return res
}

func TestWithRetry(ctx context.Context, attempts int, gap time.Duration, label string, log interface {
	Info(string, ...any)
	Warn(string, ...any)
}, fn func() Result) (last Result, err error) {
	attempts = max(attempts, 1)
	for attempt := 1; attempt <= attempts; attempt++ {
		log.Info("Proxy test through %s, attempt %d of %d", label, attempt, attempts)
		if last = fn(); last.OK {
			log.Info("Proxy test passed: first byte after %d ms, %d kbit/s", last.FirstByteMS, last.ThroughputKbps)
			return last, nil
		}
		log.Warn("Proxy test failed (%s): %s", last.Class, last.Error)
		if attempt < attempts {
			t := time.NewTimer(gap)
			select {
			case <-ctx.Done():
				t.Stop()
				return last, ctx.Err()
			case <-t.C:
			}
		}
	}
	return last, nil
}

func (c *stallConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.timer.Reset(c.every)
	}
	return n, err
}

func handshake(ctx context.Context, conn net.Conn, e endpoint.Endpoint, o Options) error {
	ctx, cancel := context.WithTimeout(ctx, o.Probe)
	defer cancel()
	sni := cmp.Or(e.Params["sni"], e.Host)
	var alpn []string
	for _, a := range strings.Split(e.Params["alpn"], ",") {
		if a = strings.TrimSpace(a); a != "" {
			alpn = append(alpn, a)
		}
	}
	id := utls.HelloChrome_Auto
	if fp := xtls.GetFingerprint(e.Params["fp"]); fp != nil {
		id = *fp
	}
	return utls.UClient(conn, &utls.Config{
		ServerName: sni, NextProtos: alpn, InsecureSkipVerify: true,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("the server sent no certificate")
			}
			if o.PinCert != "" {
				sum := sha256.Sum256(raw[0])
				if !strings.EqualFold(hex.EncodeToString(sum[:]), o.PinCert) {
					return errors.New("the certificate is not the pinned one")
				}
				return nil
			}
			leaf, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			inter := x509.NewCertPool()
			for _, r := range raw[1:] {
				if c, err := x509.ParseCertificate(r); err == nil {
					inter.AddCert(c)
				}
			}
			_, err = leaf.Verify(x509.VerifyOptions{DNSName: sni, Intermediates: inter})
			return err
		},
	}, id).HandshakeContext(ctx)
}

func ms(d time.Duration) int {
	if d <= 0 {
		return 0
	}
	return max(int(d.Milliseconds()), 1)
}
func formatBytes(n int64) string {
	if n < 1024 {
		return strconv.FormatInt(n, 10) + " B"
	}
	return strconv.FormatInt(n/1024, 10) + " KB"
}
func shortNetErr(err error) string {
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		return op.Err.Error()
	}
	return err.Error()
}
