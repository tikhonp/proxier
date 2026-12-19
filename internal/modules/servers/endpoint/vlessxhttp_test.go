package endpoint_test

import (
	"maps"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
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
	defCfg, _ := typ.ProxyConfig(seed(), endpoint.ProxyOptions{})
	bad := seed()
	bad.Params["mode"] = "x"
	_, badErr := typ.ProxyConfig(bad, endpoint.ProxyOptions{})
	ok(t, strings.Contains(string(defCfg), `"address":"nl-1.hosts.proxier.test","port":443`) && !strings.Contains(string(defCfg), "pinnedPeerCertSha256") && badErr != nil, "defaults/bad")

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
