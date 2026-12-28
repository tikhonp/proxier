package endpoint_test

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"go.yaml.in/yaml/v3"
)

const uuid1 = "6f1c2b7e-0d3a-4c8e-9a51-2f7d8e4b1a90"

func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func seed() endpoint.Endpoint {
	return endpoint.Endpoint{
		Key: "main", Type: endpoint.VlessXHTTPTLS, Host: "nl-1.hosts.proxier.test", Port: 443, Credential: uuid1,
		Params:      map[string]string{"path": "/0123456789abcdef", "sni": "nl-1.hosts.proxier.test", "mode": "stream-up", "fp": "chrome", "alpn": "h2"},
		DisplayName: "🇳🇱 Netherlands 1",
	}
}

func TestVlessXHTTPURICheckConfigAndMasking(t *testing.T) {
	typ, found := endpoint.Lookup(endpoint.VlessXHTTPTLS)
	ok(t, found, "type not registered")
	wantURI := "vless://" + uuid1 + "@nl-1.hosts.proxier.test:443?encryption=none&security=tls" +
		"&sni=nl-1.hosts.proxier.test&fp=chrome&host=nl-1.hosts.proxier.test&alpn=h2&type=xhttp" +
		"&path=%2F0123456789abcdef&mode=stream-up#%F0%9F%87%B3%F0%9F%87%B1%20Netherlands%201"
	eHost, eNoName := seed(), seed()
	eHost.Params["host"], eNoName.DisplayName = "front.example.com", ""
	ok(t, typ.URI(seed()) == wantURI &&
		strings.Contains(typ.URI(eHost), "&host=front.example.com&alpn=h2&") &&
		!strings.Contains(typ.URI(eNoName), "#"), "URIs")
	for _, tc := range []struct {
		flag, country, key, want string
		num                      int
		many                     bool
	}{
		{"🇳🇱", "Netherlands", "main", "🇳🇱 Netherlands 1", 1, false},
		{"🇳🇱", "Netherlands", "backup", "🇳🇱 Netherlands 2 · backup", 2, true},
		{"", "Home", "main", "Home 3", 3, false},
	} {
		ok(t, endpoint.DisplayName(tc.flag, tc.country, tc.num, tc.key, tc.many) == tc.want, "display %q", tc.want)
	}

	// Field checks.
	base := func(mut func(*render.RenderedEndpoint)) render.RenderedEndpoint {
		s := seed()
		e := render.RenderedEndpoint{Key: s.Key, Type: s.Type, Host: s.Host, Credential: s.Credential, Port: s.Port, Params: maps.Clone(s.Params)}
		if mut != nil {
			mut(&e)
		}
		return e
	}
	ok(t, len(endpoint.Check(base(nil))) == 0 && endpoint.Check(render.RenderedEndpoint{Type: "wireguard"}) == nil, "base/unknown check")
	for _, c := range []struct {
		want string
		mut  func(*render.RenderedEndpoint)
	}{
		{"must start with /", func(e *render.RenderedEndpoint) { e.Params["path"] = "abc" }},
		{"may only hold", func(e *render.RenderedEndpoint) { e.Params["path"] = "/a?b" }},
		{"params.path is missing", func(e *render.RenderedEndpoint) { delete(e.Params, "path") }},
		{"must be a UUID", func(e *render.RenderedEndpoint) { e.Credential = "not-a-uuid" }},
		{"must be a UUID", func(e *render.RenderedEndpoint) { e.Credential = "{" + uuid1 + "}" }},
		{`params.mode "turbo"`, func(e *render.RenderedEndpoint) { e.Params["mode"] = "turbo" }},
		{`params.fp "unsafe"`, func(e *render.RenderedEndpoint) { e.Params["fp"] = "unsafe" }},
		{"params.sni is missing", func(e *render.RenderedEndpoint) { e.Params["sni"] = "" }},
		{"params.alpn is missing", func(e *render.RenderedEndpoint) { e.Params["alpn"] = " " }},
		{"the host is empty", func(e *render.RenderedEndpoint) { e.Host = "" }},
	} {
		got := endpoint.Check(base(c.mut))
		ok(t, len(got) == 1 && strings.Contains(got[0], c.want), "got %q, want %q", got, c.want)
	}

	// ProxyConfig + MaskedURI.
	pin := strings.Repeat("ab", 32)
	b, err := typ.ProxyConfig(seed(), endpoint.ProxyOptions{Address: "127.0.0.1", Port: 8443, PinCert: pin})
	ok(t, err == nil && !strings.Contains(string(b), `"inbounds"`), "cfg: %v", err)
	for _, w := range []string{
		`"loglevel":"none"`, `"access":"none"`, `"protocol":"vless"`, `"address":"127.0.0.1"`, `"port":8443`,
		`"id":"` + uuid1 + `"`, `"encryption":"none"`, `"network":"xhttp"`, `"security":"tls"`,
		`"serverName":"nl-1.hosts.proxier.test"`, `"fingerprint":"chrome"`, `"pinnedPeerCertSha256":"` + pin + `"`,
		`"path":"/0123456789abcdef"`, `"host":"nl-1.hosts.proxier.test"`,
	} {
		ok(t, strings.Contains(string(b), w), "missing %s", w)
	}
	defCfg, err := typ.ProxyConfig(seed(), endpoint.ProxyOptions{})
	ok(t, err == nil, "default config: %v", err)
	var cfg struct {
		Outbounds []struct {
			Settings struct {
				Address, ID, Encryption string
				Port                    int
			}
		}
	}
	err = json.Unmarshal(defCfg, &cfg)
	ok(t, err == nil && len(cfg.Outbounds) == 1, "expected one outbound: %v", err)
	settings := cfg.Outbounds[0].Settings
	ok(t, settings.Address == seed().Host && settings.Port == 443 && settings.ID == uuid1 && settings.Encryption == "none", "default VLESS settings")
	ok(t, !strings.Contains(string(defCfg), "pinnedPeerCertSha256"), "unexpected default certificate pin")
	bad := seed()
	bad.Params["mode"] = "x"
	_, badErr := typ.ProxyConfig(bad, endpoint.ProxyOptions{})
	ok(t, badErr != nil, "expected an invalid mode error")

	e := seed()
	full, err1 := endpoint.URI(e)
	masked, err2 := endpoint.MaskedURI(e)
	wantMasked := strings.NewReplacer(uuid1, endpoint.Masked, "%2F0123456789abcdef", "%2F"+endpoint.Masked).Replace(full)
	e.Type = "wireguard"
	_, uErr := endpoint.URI(e)
	_, mErr := endpoint.MaskedURI(e)
	ok(t, err1 == nil && err2 == nil && masked == wantMasked && !strings.Contains(masked, uuid1) && !strings.Contains(masked, "0123456789abcdef") &&
		e.Credential == uuid1 && e.Params["path"] == "/0123456789abcdef" && uErr != nil && mErr != nil, "masked")
}

func TestVlessXHTTPMihomo(t *testing.T) {
	marshalMap := func(v any) (string, map[string]any) {
		raw, err := yaml.Marshal(v)
		ok(t, err == nil, "marshal: %v", err)
		var m map[string]any
		ok(t, yaml.Unmarshal(raw, &m) == nil, "unmarshal: %s", raw)
		return string(raw), m
	}

	// Full vless-xhttp-tls endpoint: exact struct and YAML fields.
	e := seed()
	node, err := endpoint.Mihomo(e)
	ok(t, err == nil, "mihomo: %v", err)
	p, isProxy := node.(endpoint.MihomoProxy)
	ok(t, isProxy && p.Name == "🇳🇱 Netherlands 1" && p.Type == "vless" && p.Server == "nl-1.hosts.proxier.test" && p.Port == 443 &&
		p.UUID == uuid1 && p.TLS && p.UDP && p.ServerName == "nl-1.hosts.proxier.test" && p.ClientFingerprint == "chrome" &&
		slices.Equal(p.ALPN, []string{"h2"}) && p.Network == "xhttp" && p.XHTTPOpts != nil &&
		p.XHTTPOpts.Path == "/0123456789abcdef" && p.XHTTPOpts.Host == "nl-1.hosts.proxier.test" && p.XHTTPOpts.Mode == "stream-up", "struct: %+v", p)

	_, m := marshalMap(node)
	opts, _ := m["xhttp-opts"].(map[string]any)
	alpn, _ := m["alpn"].([]any)
	ok(t, m["name"] == "🇳🇱 Netherlands 1" && m["type"] == "vless" && m["server"] == "nl-1.hosts.proxier.test" && m["port"] == 443 &&
		m["uuid"] == uuid1 && m["tls"] == true && m["udp"] == true && m["servername"] == "nl-1.hosts.proxier.test" &&
		m["client-fingerprint"] == "chrome" && len(alpn) == 1 && alpn[0] == "h2" && m["network"] == "xhttp" &&
		opts["path"] == "/0123456789abcdef" && opts["host"] == "nl-1.hosts.proxier.test" && opts["mode"] == "stream-up", "yaml: %#v", m)

	// Explicit host, multi-value ALPN with whitespace, and fallback name when DisplayName is empty.
	eCustom := seed()
	eCustom.DisplayName = ""
	eCustom.Params["host"] = "front.example.com"
	eCustom.Params["alpn"] = "h2, http/1.1, "
	nodeCustom, err := endpoint.Mihomo(eCustom)
	ok(t, err == nil, "custom: %v", err)
	pc := nodeCustom.(endpoint.MihomoProxy)
	ok(t, pc.Name == "nl-1.hosts.proxier.test" && slices.Equal(pc.ALPN, []string{"h2", "http/1.1"}) && pc.XHTTPOpts.Host == "front.example.com", "custom: %+v", pc)

	// Optional fields omitted from YAML when empty.
	eMin := endpoint.Endpoint{
		Key: "min", Type: endpoint.VlessXHTTPTLS, Host: "nl-1.hosts.proxier.test", Port: 443, Credential: uuid1,
		Params: map[string]string{"path": "/p", "sni": "", "alpn": " , ", "fp": "", "mode": ""}, DisplayName: "Minimal",
	}
	nodeMin, err := endpoint.Mihomo(eMin)
	ok(t, err == nil, "min: %v", err)
	_, mMin := marshalMap(nodeMin)
	for _, omitted := range []string{"servername", "alpn", "client-fingerprint"} {
		_, present := mMin[omitted]
		ok(t, !present, "expected %q omitted, got %#v", omitted, mMin)
	}
	optsMin, _ := mMin["xhttp-opts"].(map[string]any)
	_, hasMode := optsMin["mode"]
	ok(t, optsMin["path"] == "/p" && optsMin["host"] == "nl-1.hosts.proxier.test" && !hasMode, "min opts: %#v", optsMin)

	// When both Host and Params["host"] are empty, xhttp-opts.host is also omitted.
	eNoHost := endpoint.Endpoint{Key: "nohost", Type: endpoint.VlessXHTTPTLS, Port: 443, Credential: uuid1, Params: map[string]string{"path": "/p"}, DisplayName: "NoHost"}
	nodeNoHost, err := endpoint.Mihomo(eNoHost)
	ok(t, err == nil, "nohost: %v", err)
	_, mNoHost := marshalMap(nodeNoHost)
	optsNoHost, _ := mNoHost["xhttp-opts"].(map[string]any)
	_, hasHost := optsNoHost["host"]
	_, hasModeNoHost := optsNoHost["mode"]
	ok(t, !hasHost && !hasModeNoHost && optsNoHost["path"] == "/p", "nohost opts: %#v", optsNoHost)

	// MaskedMihomo masks secret uuid and path while keeping non-secret fields intact and not mutating the input.
	eMask := seed()
	eMask.Params["host"] = "front.example.com"
	maskedNode, err := endpoint.MaskedMihomo(eMask)
	ok(t, err == nil, "masked: %v", err)
	rawMasked, mMasked := marshalMap(maskedNode)
	optsMasked, _ := mMasked["xhttp-opts"].(map[string]any)
	ok(t, mMasked["name"] == "🇳🇱 Netherlands 1" && mMasked["type"] == "vless" && mMasked["server"] == "nl-1.hosts.proxier.test" && mMasked["port"] == 443 &&
		mMasked["uuid"] == endpoint.Masked && mMasked["tls"] == true && mMasked["udp"] == true && mMasked["servername"] == "nl-1.hosts.proxier.test" &&
		mMasked["client-fingerprint"] == "chrome" && mMasked["network"] == "xhttp" &&
		optsMasked["path"] == "/"+endpoint.Masked && optsMasked["host"] == "front.example.com" && optsMasked["mode"] == "stream-up" &&
		!strings.Contains(rawMasked, uuid1) && !strings.Contains(rawMasked, "0123456789abcdef") &&
		eMask.Credential == uuid1 && eMask.Params["path"] == "/0123456789abcdef", "masked yaml: %s", rawMasked)

	// MaskedMihomo without path param still masks uuid and does not invent a path.
	eNoPath := endpoint.Endpoint{Key: "nopath", Type: endpoint.VlessXHTTPTLS, Host: "nl-1.hosts.proxier.test", Port: 443, Credential: uuid1, DisplayName: "NoPath"}
	maskedNoPath, err := endpoint.MaskedMihomo(eNoPath)
	ok(t, err == nil, "masked nopath: %v", err)
	_, mNoPath := marshalMap(maskedNoPath)
	optsNoPath, _ := mNoPath["xhttp-opts"].(map[string]any)
	_, hasPath := optsNoPath["path"]
	ok(t, mNoPath["uuid"] == endpoint.Masked && !hasPath, "masked nopath: %#v", mNoPath)

	// Unknown / unsupported endpoint types return errors.
	for _, badType := range []string{"wireguard", ""} {
		bad := seed()
		bad.Type = badType
		_, err1 := endpoint.Mihomo(bad)
		_, err2 := endpoint.MaskedMihomo(bad)
		ok(t, err1 != nil && strings.Contains(err1.Error(), "unknown type") && err2 != nil && strings.Contains(err2.Error(), "unknown type"), "bad type %q: %v %v", badType, err1, err2)
	}
}
