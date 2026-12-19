package proxy_test

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/validate"
	xnet "github.com/xtls/xray-core/common/net"
	"github.com/xtls/xray-core/core"
	"github.com/xtls/xray-core/infra/conf/serial"
)

func wired(t *testing.T) {
	t.Helper()
	validate.XrayConfig, validate.EndpointFields = proxy.ValidateConfig, endpoint.Check
	t.Cleanup(func() { validate.XrayConfig, validate.EndpointFields = nil, nil })
}

func renderSeed(t *testing.T) (map[string][]byte, *render.Rendered, []byte) {
	t.Helper()
	files := seed.Files()
	m, fs := manifest.Parse(files[manifest.Name])
	if m == nil {
		t.Fatalf("seed manifest: %v", fs)
	}
	res, rf := render.Render(m, files, render.SampleContext(m, seed.Slug, nil))
	if len(rf) != 0 {
		t.Fatalf("render findings: %v", rf)
	}
	for _, f := range res.Files {
		if f.Path == "xray-config.json" {
			return files, res, f.Content
		}
	}
	t.Fatal("seed has no xray-config.json")
	return nil, res, nil
}

func TestSeedXrayConfigAccepted(t *testing.T) {
	files, _, xray := renderSeed(t)
	if err := proxy.ValidateConfig(xray); err != nil {
		t.Errorf("xray refuses seed config: %v", err)
	}
	wired(t)
	for _, f := range validate.Validate(t.Context(), validate.Input{Slug: seed.Slug, Files: files}).Findings {
		if f.Check == "xray" || f.Check == "endpoints" {
			t.Errorf("unexpected finding: %s", f)
		}
	}
}

func TestSeedDialsTheNameNotTheAddress(t *testing.T) {
	_, rendered, cfg := renderSeed(t)
	e := rendered.Endpoints[0]
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	inbound := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	cfg = bytes.Replace(cfg, []byte(`"port": 10001`), []byte(`"listen": "127.0.0.1", "port": `+strconv.Itoa(inbound)), 1)
	cfg = bytes.Replace(cfg, []byte(`"loglevel": "warning"`), []byte(`"loglevel": "none"`), 1)
	cfg = bytes.Replace(cfg, []byte(`"protocol": "freedom",`), []byte(`"protocol": "freedom", "settings": {"finalRules": [{"action": "allow", "ip": ["127.0.0.1"]}]},`), 1)
	startXray := func(b []byte) *core.Instance {
		c, err := serial.LoadJSONConfig(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		inst, err := core.New(c)
		if err != nil || inst.Start() != nil {
			t.Fatalf("start xray: %v", err)
		}
		t.Cleanup(func() { _ = inst.Close() })
		return inst
	}
	startXray(cfg)
	client := startXray([]byte(`{"log": {"loglevel": "none"}, "outbounds": [{"protocol": "vless",
		"settings": {"vnext": [{"address": "127.0.0.1", "port": ` + strconv.Itoa(inbound) + `, "users": [{"id": "` + e.Credential + `", "encryption": "none"}]}]},
		"streamSettings": {"network": "xhttp", "security": "none", "xhttpSettings": {"path": "` + e.Params["path"] + `", "mode": "stream-up"}}}]}`))

	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "the site") }))
	defer site.Close()
	port := site.Listener.Addr().(*net.TCPAddr).Port
	conn, err := core.Dial(t.Context(), client, xnet.TCPDestination(xnet.ParseAddress("100::1"), xnet.Port(port)))
	if err != nil {
		t.Fatal(err)
	}
	stop := time.AfterFunc(10*time.Second, func() { _ = conn.Close() })
	defer stop.Stop()
	_, _ = fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: localhost:%d\r\nConnection: close\r\n\r\n", port)
	if got, err := io.ReadAll(conn); !bytes.HasSuffix(got, []byte("the site")) {
		t.Errorf("through seed xray: %q, %v", got, err)
	}
}

func TestXrayRejectsUnknownNetworkAndRefusals(t *testing.T) {
	wired(t)
	files := seed.Files()
	files["xray-config.json"] = bytes.Replace(files["xray-config.json"], []byte(`"network": "xhttp"`), []byte(`"network": "carrier-pigeon"`), 1)
	rep := validate.Validate(t.Context(), validate.Input{Slug: seed.Slug, Files: files})
	var got *finding.Finding
	for i, f := range rep.Findings {
		if f.Check == "xray" {
			got = &rep.Findings[i]
		}
	}
	if got == nil || got.Severity != finding.Error || got.Path != "xray-config.json" || !strings.Contains(strings.ToLower(got.Message), "carrier-pigeon") || rep.OK() {
		t.Fatalf("unexpected xray validation: %v (all: %v)", got, rep.Findings)
	}
	for name, cfg := range map[string]string{
		"not json":   `{"inbounds": [`,
		"not object": `[]`,
		"null":       `null`,
		"bad port":   `{"inbounds":[{"port":"x","protocol":"vless","settings":{"clients":[],"decryption":"none"}}]}`,
	} {
		if err := proxy.ValidateConfig([]byte(cfg)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := proxy.ValidateConfig([]byte(`{"outbounds":[{"protocol":"freedom"}]}`)); err != nil {
		t.Errorf("minimal config: %v", err)
	}
}
