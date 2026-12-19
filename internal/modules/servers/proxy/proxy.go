// Package proxy embeds xray-core: the proxy test connects through an endpoint
// exactly as a real client does, Dialer keeps such a connection open for
// callers that browse through a server, and ValidateConfig asks xray whether
// it accepts a template's config (ADR 0009).
package proxy

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
	_ "github.com/xtls/xray-core/main/distro/all"
)

// Class says why a proxy test failed ("" = it passed).
type Class string

const (
	OK         Class = ""
	TCPTimeout Class = "tcp-timeout"
	TCPRefused Class = "tcp-refused"
	TLSFailed  Class = "tls-failed"
	Stalled    Class = "stalled"
	HTTPError  Class = "http-error"
	Timeout    Class = "timeout"
)

// Options of a proxy test or a dialer.
type Options struct {
	URL                   string
	Timeout, Stall, Probe time.Duration
	// Test-only overrides:
	Resolve map[string]string
	PinCert string
	Dial    func(ctx context.Context, network, addr string) (net.Conn, error)
}

func (o Options) withDefaults() Options {
	o.Timeout = cmp.Or(o.Timeout, 15*time.Second)
	o.Stall = cmp.Or(o.Stall, 5*time.Second)
	o.Probe = cmp.Or(o.Probe, 5*time.Second)
	return o
}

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

// DialFunc opens a TCP connection to addr through the endpoint.
type DialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// Dialer starts an xray client for e and keeps it until the closer is closed.
func Dialer(_ context.Context, e endpoint.Endpoint, o Options) (DialFunc, io.Closer, error) {
	inst, err := instance(e, o)
	if err != nil {
		return nil, nil, err
	}
	return dialThrough(inst), inst, nil
}

func dialThrough(inst *core.Instance) DialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		switch network {
		case "tcp", "tcp4", "tcp6":
		default:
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

// xrayMu serialises core.New, which touches xray's global system dialer.
var xrayMu sync.Mutex

func newInstance(cfg *core.Config) (*core.Instance, error) {
	xrayMu.Lock()
	defer xrayMu.Unlock()
	return core.New(cfg)
}

// ValidateConfig checks whether xray accepts config without starting it or
// letting its log section install a stdout handler.
func ValidateConfig(config []byte) error {
	var top map[string]json.RawMessage
	if err := json.Unmarshal(config, &top); err != nil {
		if _, xerr := serial.LoadJSONConfig(bytes.NewReader(config)); xerr != nil && !json.Valid(config) {
			return trimXray(xerr)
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
		return trimXray(err)
	}
	inst, err := newInstance(cfg)
	if err != nil {
		return trimXray(err)
	}
	return inst.Close()
}

var xrayNoise = strings.NewReplacer("infra/conf/serial: ", "", "infra/conf: ", "", "app/log: ", "")

func trimXray(err error) error { return errors.New(xrayNoise.Replace(err.Error())) }
