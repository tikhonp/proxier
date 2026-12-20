// Package endpoint is the registry of endpoint types: what a client connects
// to, how it is described to apps (the connection URI) and how Proxier itself
// connects to it for the proxy test (docs/integrations/vless-xhttp.md).
package endpoint

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
)

type Endpoint struct {
	Key, Type, Host, Credential string
	Port                        int
	Params                      map[string]string
	DisplayName                 string
}

type ProxyOptions struct {
	Address string
	Port    int
	PinCert string
}

type Type struct {
	Name        string
	Check       func(e render.RenderedEndpoint) []string
	URI         func(e Endpoint) string
	Mihomo      func(e Endpoint) any
	ProxyConfig func(e Endpoint, o ProxyOptions) ([]byte, error)
	Mask        func(e Endpoint) Endpoint
}

type MihomoProxy struct {
	Name              string           `yaml:"name"`
	Type              string           `yaml:"type"`
	Server            string           `yaml:"server"`
	Port              int              `yaml:"port"`
	UUID              string           `yaml:"uuid,omitempty"`
	UDP               bool             `yaml:"udp,omitempty"`
	TLS               bool             `yaml:"tls,omitempty"`
	ServerName        string           `yaml:"servername,omitempty"`
	ClientFingerprint string           `yaml:"client-fingerprint,omitempty"`
	ALPN              []string         `yaml:"alpn,omitempty"`
	Network           string           `yaml:"network,omitempty"`
	XHTTPOpts         *MihomoXHTTPOpts `yaml:"xhttp-opts,omitempty"`
}

type MihomoXHTTPOpts struct {
	Path string `yaml:"path,omitempty"`
	Host string `yaml:"host,omitempty"`
	Mode string `yaml:"mode,omitempty"`
}

const (
	Masked        = "••••••••"
	VlessXHTTPTLS = "vless-xhttp-tls"
)

var (
	xhttpModes   = []string{"auto", "packet-up", "stream-up", "stream-one"}
	fingerprints = []string{"chrome", "firefox", "safari", "ios", "android", "edge", "360", "qq", "random", "randomized", "randomizednoalpn"}
	pathPattern  = regexp.MustCompile(`^/[A-Za-z0-9._~\-/]*$`)
	registry     = map[string]Type{VlessXHTTPTLS: {Name: VlessXHTTPTLS, Check: checkVlessXHTTP, URI: uriVlessXHTTP, Mihomo: mihomoVlessXHTTP, ProxyConfig: configVlessXHTTP, Mask: maskVlessXHTTP}}
	maskedUnesc  = strings.NewReplacer(url.QueryEscape(Masked), Masked, url.PathEscape(Masked), Masked)
)

func Lookup(name string) (Type, bool) { t, ok := registry[name]; return t, ok }

func lookupOrErr(e Endpoint) (Type, error) {
	t, ok := Lookup(e.Type)
	if !ok {
		return t, fmt.Errorf("endpoint %s: unknown type %q", e.Key, e.Type)
	}
	return t, nil
}

func URI(e Endpoint) (string, error) {
	t, err := lookupOrErr(e)
	if err != nil {
		return "", err
	}
	return t.URI(e), nil
}

func MaskedURI(e Endpoint) (string, error) {
	t, err := lookupOrErr(e)
	if err != nil {
		return "", err
	}
	if t.Mask != nil {
		e = t.Mask(e)
	}
	return maskedUnesc.Replace(t.URI(e)), nil
}

func Mihomo(e Endpoint) (any, error) {
	t, err := lookupOrErr(e)
	if err != nil {
		return nil, err
	}
	if t.Mihomo == nil {
		return nil, fmt.Errorf("endpoint %s: %q has no mihomo format", e.Key, e.Type)
	}
	return t.Mihomo(e), nil
}

func MaskedMihomo(e Endpoint) (any, error) {
	t, err := lookupOrErr(e)
	if err != nil {
		return nil, err
	}
	if t.Mihomo == nil {
		return nil, fmt.Errorf("endpoint %s: %q has no mihomo format", e.Key, e.Type)
	}
	if t.Mask != nil {
		e = t.Mask(e)
	}
	return t.Mihomo(e), nil
}

func Check(e render.RenderedEndpoint) []string {
	if t, ok := Lookup(e.Type); ok {
		return t.Check(e)
	}
	return nil
}

func DisplayName(flag, countryName string, number int, key string, many bool) string {
	s := countryName + " " + strconv.Itoa(number)
	if flag != "" {
		s = flag + " " + s
	}
	if many {
		s += " · " + key
	}
	return s
}

func maskVlessXHTTP(e Endpoint) Endpoint {
	params := maps.Clone(e.Params)
	if _, ok := params["path"]; ok {
		params["path"] = "/" + Masked
	}
	e.Params, e.Credential = params, Masked
	return e
}

func checkVlessXHTTP(e render.RenderedEndpoint) []string {
	var out []string
	if id, err := uuid.Parse(e.Credential); err != nil || id.String() != strings.ToLower(e.Credential) {
		out = append(out, "the credential must be a UUID like 6f1c2b7e-0d3a-4c8e-9a51-2f7d8e4b1a90")
	}
	if e.Host == "" {
		out = append(out, "the host is empty")
	}
	switch path := e.Params["path"]; {
	case path == "":
		out = append(out, "params.path is missing")
	case !strings.HasPrefix(path, "/"):
		out = append(out, fmt.Sprintf("params.path %q must start with /", path))
	case !pathPattern.MatchString(path):
		out = append(out, fmt.Sprintf("params.path %q may only hold letters, digits and . _ ~ - /", path))
	}
	if e.Params["sni"] == "" {
		out = append(out, "params.sni is missing")
	}
	if m := e.Params["mode"]; !slices.Contains(xhttpModes, m) {
		out = append(out, fmt.Sprintf("params.mode %q must be one of %s", m, strings.Join(xhttpModes, ", ")))
	}
	if fp := e.Params["fp"]; !slices.Contains(fingerprints, fp) {
		out = append(out, fmt.Sprintf("params.fp %q must be one of %s", fp, strings.Join(fingerprints, ", ")))
	}
	if strings.TrimSpace(e.Params["alpn"]) == "" {
		out = append(out, "params.alpn is missing")
	}
	return out
}

func xhttpHost(e Endpoint) string { return cmp.Or(e.Params["host"], e.Host) }

func alpnList(raw string) []string {
	var out []string
	for _, a := range strings.Split(raw, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

func mihomoVlessXHTTP(e Endpoint) any {
	return MihomoProxy{
		Name:              cmp.Or(e.DisplayName, e.Host),
		Type:              "vless",
		Server:            e.Host,
		Port:              e.Port,
		UUID:              e.Credential,
		UDP:               true,
		TLS:               true,
		ServerName:        e.Params["sni"],
		ClientFingerprint: e.Params["fp"],
		ALPN:              alpnList(e.Params["alpn"]),
		Network:           "xhttp",
		XHTTPOpts: &MihomoXHTTPOpts{
			Path: e.Params["path"],
			Host: xhttpHost(e),
			Mode: e.Params["mode"],
		},
	}
}

func uriVlessXHTTP(e Endpoint) string {
	q := url.QueryEscape
	u := fmt.Sprintf("vless://%s@%s:%d?encryption=none&security=tls&sni=%s&fp=%s&host=%s&alpn=%s&type=xhttp&path=%s&mode=%s",
		e.Credential, e.Host, e.Port, q(e.Params["sni"]), q(e.Params["fp"]), q(xhttpHost(e)), q(e.Params["alpn"]), q(e.Params["path"]), q(e.Params["mode"]))
	if e.DisplayName != "" {
		u += "#" + url.PathEscape(e.DisplayName)
	}
	return u
}

func configVlessXHTTP(e Endpoint, o ProxyOptions) ([]byte, error) {
	if errs := checkVlessXHTTP(render.RenderedEndpoint{Key: e.Key, Type: e.Type, Host: e.Host, Credential: e.Credential, Port: e.Port, Params: e.Params}); len(errs) > 0 {
		return nil, fmt.Errorf("endpoint %s: %s", e.Key, errs[0])
	}
	tls := map[string]any{"serverName": e.Params["sni"], "fingerprint": e.Params["fp"], "alpn": alpnList(e.Params["alpn"])}
	if o.PinCert != "" {
		tls["pinnedPeerCertSha256"] = o.PinCert
	}
	return json.Marshal(map[string]any{
		"log": map[string]any{"loglevel": "none", "access": "none"},
		"outbounds": []any{map[string]any{
			"protocol": "vless",
			"settings": map[string]any{"vnext": []any{map[string]any{
				"address": cmp.Or(o.Address, e.Host), "port": cmp.Or(o.Port, e.Port),
				"users": []any{map[string]any{"id": e.Credential, "encryption": "none"}},
			}}},
			"streamSettings": map[string]any{
				"network": "xhttp", "security": "tls", "tlsSettings": tls,
				"xhttpSettings": map[string]any{"path": e.Params["path"], "mode": e.Params["mode"], "host": xhttpHost(e)},
			},
		}},
	})
}
