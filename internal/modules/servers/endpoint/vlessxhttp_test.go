package endpoint_test

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
)

const uuid1 = "6f1c2b7e-0d3a-4c8e-9a51-2f7d8e4b1a90"

func seedEndpoint() endpoint.Endpoint {
	return endpoint.Endpoint{
		Key: "main", Type: endpoint.VlessXHTTPTLS, Host: "nl-1.hosts.proxier.test", Port: 443, Credential: uuid1,
		Params:      map[string]string{"path": "/0123456789abcdef", "sni": "nl-1.hosts.proxier.test", "mode": "stream-up", "fp": "chrome", "alpn": "h2"},
		DisplayName: "🇳🇱 Netherlands 1",
	}
}

func TestVlessXHTTPURIGolden(t *testing.T) {
	typ, ok := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	if !ok {
		t.Fatal("type not registered")
	}
	want := "vless://" + uuid1 + "@nl-1.hosts.proxier.test:443?encryption=none&security=tls" +
		"&sni=nl-1.hosts.proxier.test&fp=chrome&host=nl-1.hosts.proxier.test&alpn=h2&type=xhttp" +
		"&path=%2F0123456789abcdef&mode=stream-up#%F0%9F%87%B3%F0%9F%87%B1%20Netherlands%201"
	if got := typ.URI(seedEndpoint()); got != want {
		t.Errorf("URI\n got %s\nwant %s", got, want)
	}
	e := seedEndpoint()
	e.Params["host"] = "front.example.com"
	if got := typ.URI(e); !strings.Contains(got, "&host=front.example.com&alpn=h2&") {
		t.Errorf("host param not used: %s", got)
	}
	e = seedEndpoint()
	e.DisplayName = ""
	if got := typ.URI(e); strings.Contains(got, "#") {
		t.Errorf("fragment without name: %s", got)
	}
}

func TestVlessXHTTPFieldChecks(t *testing.T) {
	base := func(mut func(*render.RenderedEndpoint)) render.RenderedEndpoint {
		s := seedEndpoint()
		e := render.RenderedEndpoint{Key: s.Key, Type: s.Type, Host: s.Host, Credential: s.Credential, Port: s.Port, Params: maps.Clone(s.Params)}
		if mut != nil {
			mut(&e)
		}
		return e
	}
	if got := endpoint.Check(base(nil)); len(got) != 0 {
		t.Fatalf("seed refused: %v", got)
	}
	for name, c := range map[string]struct {
		mut  func(*render.RenderedEndpoint)
		want string
	}{
		"path without slash": {func(e *render.RenderedEndpoint) { e.Params["path"] = "abc" }, "must start with /"},
		"path with a query":  {func(e *render.RenderedEndpoint) { e.Params["path"] = "/a?b" }, "may only hold"},
		"empty path":         {func(e *render.RenderedEndpoint) { delete(e.Params, "path") }, "params.path is missing"},
		"bad uuid":           {func(e *render.RenderedEndpoint) { e.Credential = "not-a-uuid" }, "must be a UUID"},
		"braced uuid":        {func(e *render.RenderedEndpoint) { e.Credential = "{" + uuid1 + "}" }, "must be a UUID"},
		"unknown mode":       {func(e *render.RenderedEndpoint) { e.Params["mode"] = "turbo" }, `params.mode "turbo"`},
		"unknown fp":         {func(e *render.RenderedEndpoint) { e.Params["fp"] = "unsafe" }, `params.fp "unsafe"`},
		"no sni":             {func(e *render.RenderedEndpoint) { e.Params["sni"] = "" }, "params.sni is missing"},
		"no alpn":            {func(e *render.RenderedEndpoint) { e.Params["alpn"] = " " }, "params.alpn is missing"},
		"no host":            {func(e *render.RenderedEndpoint) { e.Host = "" }, "the host is empty"},
	} {
		if got := endpoint.Check(base(c.mut)); len(got) != 1 || !strings.Contains(got[0], c.want) {
			t.Errorf("%s: got %q, want one message with %q", name, got, c.want)
		}
	}
	if got := endpoint.Check(render.RenderedEndpoint{Type: "wireguard"}); got != nil {
		t.Errorf("unknown type: %v", got)
	}
}

func TestDisplayNames(t *testing.T) {
	for _, tc := range []struct {
		flag, country, key string
		num                int
		many               bool
		want               string
	}{
		{"🇳🇱", "Netherlands", "main", 1, false, "🇳🇱 Netherlands 1"},
		{"🇳🇱", "Netherlands", "backup", 2, true, "🇳🇱 Netherlands 2 · backup"},
		{"", "Home", "main", 3, false, "Home 3"},
	} {
		if got := endpoint.DisplayName(tc.flag, tc.country, tc.num, tc.key, tc.many); got != tc.want {
			t.Errorf("got %q, want %q", got, tc.want)
		}
	}
}

func TestProxyConfigAndMaskedURI(t *testing.T) {
	typ, _ := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	pin := strings.Repeat("ab", 32)
	b, err := typ.ProxyConfig(seedEndpoint(), endpoint.ProxyOptions{Address: "127.0.0.1", Port: 8443, PinCert: pin})
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Log       map[string]string
		Inbounds  []any
		Outbounds []struct {
			Protocol string
			Settings struct {
				Vnext []struct {
					Address string
					Port    int
					Users   []map[string]string
				}
			}
			StreamSettings struct {
				Network, Security string
				TLSSettings       map[string]any
				XHTTPSettings     map[string]string
			}
		}
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	o := cfg.Outbounds[0]
	v := o.Settings.Vnext[0]
	if cfg.Log["loglevel"] != "none" || cfg.Log["access"] != "none" || len(cfg.Inbounds) != 0 ||
		o.Protocol != "vless" || v.Address != "127.0.0.1" || v.Port != 8443 || v.Users[0]["id"] != uuid1 || v.Users[0]["encryption"] != "none" ||
		o.StreamSettings.Network != "xhttp" || o.StreamSettings.Security != "tls" ||
		o.StreamSettings.TLSSettings["serverName"] != "nl-1.hosts.proxier.test" || o.StreamSettings.TLSSettings["fingerprint"] != "chrome" ||
		o.StreamSettings.TLSSettings["pinnedPeerCertSha256"] != pin ||
		o.StreamSettings.XHTTPSettings["path"] != "/0123456789abcdef" || o.StreamSettings.XHTTPSettings["host"] != "nl-1.hosts.proxier.test" {
		t.Errorf("unexpected config: %s", b)
	}
	b, _ = typ.ProxyConfig(seedEndpoint(), endpoint.ProxyOptions{})
	if !strings.Contains(string(b), `"address":"nl-1.hosts.proxier.test","port":443`) || strings.Contains(string(b), "pinnedPeerCertSha256") {
		t.Errorf("defaults: %s", b)
	}
	e := seedEndpoint()
	e.Params["mode"] = "x"
	if _, err := typ.ProxyConfig(e, endpoint.ProxyOptions{}); err == nil {
		t.Error("broken endpoint built config")
	}

	e = seedEndpoint()
	full, err := endpoint.URI(e)
	if err != nil {
		t.Fatal(err)
	}
	got, err := endpoint.MaskedURI(e)
	if err != nil {
		t.Fatal(err)
	}
	want := strings.NewReplacer(uuid1, "••••••••", "%2F0123456789abcdef", "%2F••••••••").Replace(full)
	if got != want || strings.Contains(got, uuid1) || strings.Contains(got, "0123456789abcdef") {
		t.Errorf("masked:\n got %s\nwant %s", got, want)
	}
	if e.Credential != uuid1 || e.Params["path"] != "/0123456789abcdef" {
		t.Errorf("endpoint mutated: %+v", e)
	}
	e.Type = "wireguard"
	if _, err := endpoint.URI(e); err == nil {
		t.Error("unknown type has URI")
	}
	if _, err := endpoint.MaskedURI(e); err == nil {
		t.Error("unknown type has masked URI")
	}
}
