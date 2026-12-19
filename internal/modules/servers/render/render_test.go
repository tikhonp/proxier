package render_test

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"text/template"

	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
)

func seedManifest(t *testing.T) (*manifest.Manifest, map[string][]byte) {
	t.Helper()
	files := seed.Files()
	m, fs := manifest.Parse(files["manifest.yaml"])
	if len(fs) != 0 {
		t.Fatal(fs)
	}
	return m, files
}

func fileContent(t *testing.T, out *render.Rendered, path string) string {
	t.Helper()
	for _, f := range out.Files {
		if f.Path == path {
			return string(f.Content)
		}
	}
	t.Fatalf("rendered file %q not found", path)
	return ""
}

func TestFunctionMap(t *testing.T) {
	exec := func(src string, data any) (string, error) {
		tpl, err := template.New("t").Funcs(render.Funcs()).Option("missingkey=error").Parse(src)
		if err != nil {
			return "", err
		}
		var b bytes.Buffer
		err = tpl.Execute(&b, data)
		return b.String(), err
	}
	data := map[string]any{"s": "a<b>&\"c\"", "list": []string{"x", "y", "z"}, "empty": "", "n": 0, "pad": "l1\nl2"}
	for _, c := range []struct{ src, want string }{
		{`{{ json .s }}`, `"a<b>&\"c\""`}, {`{{ json .list }}`, `["x","y","z"]`}, {`{{ quote "a b" }}`, `"a b"`},
		{`{{ .empty | default "fallback" }}`, `fallback`}, {`{{ .s | default "fallback" }}`, `a<b>&"c"`}, {`{{ .n | default 7 }}`, `7`},
		{`{{ lower "AbC" }}{{ upper "AbC" }}`, `abcABC`}, {`{{ trim "  x  " }}`, `x`}, {`{{ urlquery "a b/c" }}`, `a+b%2Fc`},
		{`{{ b64enc "hello" }}`, `aGVsbG8=`}, {`{{ sha256 "abc" }}`, `ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad`},
		{`{{ .list | join "," }}`, `x,y,z`}, {`{{ .pad | indent 2 }}`, "  l1\n  l2"}, {`{{ if eq (len .list) 3 }}three{{ end }}`, `three`},
	} {
		if got, err := exec(c.src, data); err != nil || got != c.want {
			t.Errorf("%s = %q (%v), want %q", c.src, got, err, c.want)
		}
	}
	for _, fn := range []string{`env "HOME"`, `readFile "/etc/passwd"`, `exec "id"`, `getenv "HOME"`, `now`, `include "x"`} {
		if _, err := exec(`{{ `+fn+` }}`, nil); err == nil || !strings.Contains(err.Error(), "not defined") {
			t.Errorf("%s must not exist: %v", fn, err)
		}
	}
	if _, err := exec(`{{ join "," 5 }}`, nil); err == nil {
		t.Error("join on non-list must fail")
	}
}

func TestMissingKeysAndParseErrors(t *testing.T) {
	m, files := seedManifest(t)
	files["xray-config.json"] = []byte(strings.Replace(string(files["xray-config.json"]), ".Gen.xhttp_path", ".Gen.client_uid", 1))
	c := render.SampleContext(m, "t", nil)
	if _, fs := render.Render(m, files, c); len(fs) != 1 || fs[0].Severity != finding.Error || fs[0].Path != "xray-config.json" || fs[0].Line != 20 || !strings.Contains(fs[0].Message, "client_uid") {
		t.Fatalf("missing key finding: %v", fs)
	}
	files["site/index.html"] = []byte("<p>\n{{ if }}\n")
	if _, fs := render.Render(m, files, c); !slices.ContainsFunc(fs, func(f finding.Finding) bool { return f.Path == "site/index.html" && f.Line == 2 }) {
		t.Errorf("parse error line missing: %v", fs)
	}
	m2, files2 := seedManifest(t)
	m2.Steps.Install[4].Args["url"] = "https://{{ .Server.ProxyHostnam }}/"
	if _, fs := render.Render(m2, files2, render.SampleContext(m2, "t", nil)); len(fs) != 1 || fs[0].Path != "manifest.yaml" || !strings.Contains(fs[0].Message, "steps.install[4].url") || fs[0].Line == 0 {
		t.Errorf("manifest field error: %v", fs)
	}
}

func TestRenderSeedClientsAndHostname(t *testing.T) {
	m, files := seedManifest(t)
	c := render.SampleContext(m, "t", nil)
	out, fs := render.Render(m, files, c)
	if len(fs) != 0 || c.Gen["client_uuid"] == "" || !strings.HasPrefix(c.Gen["xhttp_path"], "/") {
		t.Fatalf("render seed: %v %+v", fs, c.Gen)
	}
	xray := fileContent(t, out, "xray-config.json")
	if !strings.Contains(xray, `{ "id": "`+c.Gen["client_uuid"]+`", "email": "shared" }`) || !strings.Contains(xray, `"path": "`+c.Gen["xhttp_path"]+`"`) ||
		len(out.Endpoints) != 1 || out.Endpoints[0].Credential != c.Gen["client_uuid"] || out.Endpoints[0].Port != 443 ||
		out.Endpoints[0].Host != "xx-1.hosts.example.invalid" || out.Endpoints[0].Params["path"] != c.Gen["xhttp_path"] ||
		out.Files[0].Path != "compose.yaml" || out.Files[4].Path != ".env" || out.Files[4].Mode != 0o600 ||
		!strings.Contains(string(out.Files[4].Content), "SERVER_DOMAIN=xx-1.hosts.example.invalid") ||
		out.Install[4].Args["url"] != "https://xx-1.hosts.example.invalid/" ||
		out.Checks[2].Args["file"] != "certbot/conf/live/xx-1.hosts.example.invalid/fullchain.pem" {
		t.Errorf("rendered seed mismatch")
	}
	c.Clients = []render.Client{{ID: "a", Name: "A"}, {ID: "b", Name: "B"}}
	if out, _ = render.Render(m, files, c); !strings.Contains(fileContent(t, out, "xray-config.json"), `"id": "a", "email": "A" },{ "id": "b"`) {
		t.Error("explicit clients ignored")
	}
	c = render.SampleContext(m, "t", nil)
	delete(c.Params, "letsencrypt_email")
	if out, fs = render.Render(m, files, c); len(fs) != 0 || !strings.Contains(fileContent(t, out, "issue-cert.sh"), "EMAIL=''") {
		t.Errorf("optional param: %v", fs)
	}
	// Legacy location + country rendering.
	files["probe.txt"] = []byte("{{ .Server.Country.Code }} {{ .Server.Country.Name }} {{ .Server.Country.Flag }} {{ .Server.Location.Code }} {{ .Server.Location.Name }} {{ .Server.Location.Country }}")
	m.Files = append(m.Files, manifest.File{Path: "probe.txt", Mode: 0o644})
	c.Server.Country, c.Server.Location = render.Country{Code: "NL", Name: "Netherlands", Flag: "🇳🇱"}, render.Location{Code: "ams", Name: "Netherlands", Country: "NL"}
	if out, fs = render.Render(m, files, c); len(fs) != 0 || fileContent(t, out, "probe.txt") != "NL Netherlands 🇳🇱 ams Netherlands NL" {
		t.Errorf("country/location: %v", fs)
	}
	m.Endpoints[0].Port = "{{ .Server.SSHPort }}0000"
	if _, fs = render.Render(m, files, render.SampleContext(m, "t", nil)); len(fs) != 1 || fs[0].Check != "endpoints" || !strings.Contains(fs[0].Message, "220000") {
		t.Errorf("bad port: %v", fs)
	}
	for _, p := range []string{"{country}-{number}.hosts.proxier.test", "{location}-{number}.hosts.proxier.test"} {
		if h, err := render.Hostname(p, "nl", 1); err != nil || h != "nl-1.hosts.proxier.test" {
			t.Errorf("%s: %q %v", p, h, err)
		}
	}
	for _, bad := range []string{"{country}.hosts.proxier.test", "x-{number}.hosts.proxier.test", "{country}_{number}.example.com", "{country}-{number}", "{country}-{number}.-bad.example", "{country}-{number}.exa mple.com", "{country}-{number}..example.com"} {
		if _, err := render.Hostname(bad, "nl", 1); err == nil {
			t.Errorf("pattern %q must fail", bad)
		}
	}
}

func TestAddressesAndDistinctClients(t *testing.T) {
	m, files := seedManifest(t)
	if len(render.SampleContext(m, "t", nil).Addresses) != 2 {
		t.Fatal("default sample addresses != 2")
	}
	m.Endpoints = append(m.Endpoints, manifest.Endpoint{
		Key: "third", Type: "vless-xhttp-tls", Port: "443", Credential: "{{ .Gen.client_uuid }}",
		Params: map[string]string{"path": "{{ .Gen.xhttp_path }}", "sni": "{{ .Address.Hostname }}", "bad": "{{ .Gen.nope }}"}, Address: 3, Line: 7,
	})
	c := render.SampleContext(m, "t", nil)
	seen := map[string]bool{}
	for i, a := range c.Addresses {
		if a.Number != i+1 || a.Primary != (i == 0) || !strings.HasPrefix(a.IP, "192.0.2.") || seen[a.IP] || seen[a.Hostname] {
			t.Fatalf("address %d: %+v", i, a)
		}
		seen[a.IP], seen[a.Hostname] = true, true
	}
	if _, fs := render.Render(m, files, c); len(c.Addresses) != 3 || !slices.ContainsFunc(fs, func(f finding.Finding) bool { return strings.Contains(f.Message, "nope") && f.Line == 7 }) {
		t.Fatalf("address 3 error missing: %v", fs)
	}

	m, files = seedManifest(t)
	m.Generated = append(m.Generated, manifest.Generated{Key: "uuid_alt", Kind: "uuid", Rotate: true})
	m.Endpoints = append(m.Endpoints,
		manifest.Endpoint{Key: "alt", Type: "vless-xhttp-tls", Port: "443", Credential: "{{ .Gen.uuid_alt }}",
			Params: map[string]string{"path": "{{ .Gen.xhttp_path }}", "sni": "{{ .Address.Hostname }}"}, Address: 2, Line: 1},
		manifest.Endpoint{Key: "dup", Type: "vless-xhttp-tls", Port: "8443", Credential: "{{ .Gen.client_uuid }}",
			Params: map[string]string{"path": "{{ .Gen.xhttp_path }}", "sni": "{{ .Server.ProxyHostname }}"}, Line: 1})
	files["site/index.html"] = []byte(`{{ range .Clients }}{{ .Name }}={{ .ID }};{{ end }}`)
	c = render.SampleContext(m, "t", nil)
	out, fs := render.Render(m, files, c)
	if len(fs) != 0 || fileContent(t, out, "site/index.html") != "shared="+c.Gen["client_uuid"]+";shared-alt="+c.Gen["uuid_alt"]+";" {
		t.Fatalf("distinct clients: %v", fs)
	}
	if i := slices.IndexFunc(out.Endpoints, func(e render.RenderedEndpoint) bool { return e.Key == "alt" }); i < 0 ||
		out.Endpoints[i].Host != "xx-1-alt.hosts.example.invalid" || out.Endpoints[i].Params["sni"] != out.Endpoints[i].Host {
		t.Fatalf("alt endpoint: %+v", out.Endpoints)
	}
	c.Addresses = c.Addresses[:1]
	if out, fs = render.Render(m, files, c); len(fs) != 0 || slices.ContainsFunc(out.Endpoints, func(e render.RenderedEndpoint) bool { return e.Key == "alt" }) {
		t.Fatalf("alt rendered without address: %+v %v", out.Endpoints, fs)
	}
	m, files = seedManifest(t)
	files["site/index.html"] = []byte(`{{ range .Clients }}{{ .Name }}={{ .ID }};{{ end }}`)
	c = render.SampleContext(m, "t", nil)
	if out, fs = render.Render(m, files, c); len(fs) != 0 || fileContent(t, out, "site/index.html") != "shared="+c.Gen["client_uuid"]+";" {
		t.Fatalf("single client: %v", fs)
	}
}
