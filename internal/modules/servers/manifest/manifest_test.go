package manifest_test

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
)

func TestManifest(t *testing.T) {
	verify := func(old, new string) []finding.Finding {
		t.Helper()
		files := seed.Files()
		src := string(files["manifest.yaml"])
		if !strings.Contains(src, old) {
			t.Fatalf("seed manifest has no %q", old)
		}
		files["manifest.yaml"] = []byte(strings.Replace(src, old, new, 1))
		m, fs := manifest.Parse(files["manifest.yaml"])
		if m == nil {
			t.Fatalf("parse: %v", fs)
		}
		return append(fs, manifest.Verify(m, files)...)
	}
	hasErr := func(fs []finding.Finding, text string) *finding.Finding {
		if i := slices.IndexFunc(fs, func(f finding.Finding) bool { return f.Severity == finding.Error && strings.Contains(f.Message, text) }); i >= 0 {
			return &fs[i]
		}
		return nil
	}
	kinds := func(steps []manifest.Step) (out []string) {
		for _, s := range steps {
			out = append(out, s.Kind)
		}
		return
	}

	m, fs := manifest.Parse(seed.Files()["manifest.yaml"])
	if len(fs) != 0 || m.Name != "VLESS XHTTP behind nginx" || m.Dir != "/opt/proxier/vless-xhttp" || !m.HasRequires ||
		!reflect.DeepEqual(m.Requires, manifest.Requires{OS: []string{"debian-12+", "ubuntu-22.04+"}, Arch: []string{"amd64", "arm64"}}) ||
		len(m.Ports) != 2 || m.Ports[0].Number != 80 || m.Ports[1].Proto != "tcp" ||
		len(m.Parameters) != 1 || m.Parameters[0].Key != "letsencrypt_email" || m.Parameters[0].Type != "email" ||
		m.Parameters[0].Required || m.Parameters[0].Sample == nil || *m.Parameters[0].Sample != "admin@example.com" ||
		len(m.Files) != 6 || m.Files[4].Path != ".env" || m.Files[4].Mode != 0o600 || m.Files[5].Mode != 0o755 || m.Files[0].Mode != 0o644 || m.Files[5].Validate != "shell" ||
		m.Generated[1].Length != 16 || m.Generated[1].Prefix != "/" ||
		!reflect.DeepEqual(kinds(m.Steps.Install), []string{"base-bootstrap", "upload-files", "run", "compose-up", "wait-http"}) ||
		!reflect.DeepEqual(kinds(m.Steps.Redeploy), []string{"upload-files", "compose-up"}) ||
		m.Steps.Install[2].Args["run"] != "./issue-cert.sh" || m.Steps.Install[2].Args["timeout"] != "5m" || m.Steps.Install[2].Pos != "steps.install[2]" ||
		m.Steps.Install[3].Args["pull"] != true || m.Steps.Install[4].Args["status"] != 200 || m.Steps.Install[4].Args["resolve"] != "127.0.0.1" ||
		m.Steps.Uninstall[0].Args["volumes"] != true ||
		len(m.Endpoints) != 1 || m.Endpoints[0].Key != "main" || m.Endpoints[0].Port != "443" || m.Endpoints[0].Params["mode"] != "stream-up" || m.Endpoints[0].Credential != "{{ .Gen.client_uuid }}" ||
		len(m.Checks) != 4 || m.Checks[0].Kind != "compose-running" || m.Checks[2].Args["file"] == nil || m.Checks[3].Kind != "disk-free" ||
		m.ProxyTest == nil || m.ProxyTest.URL != "https://speed.cloudflare.com/__down?bytes=262144" ||
		len(manifest.Verify(m, seed.Files())) != 0 {
		t.Fatalf("seed parse/verify mismatch: %+v %v", m, fs)
	}
	for i, want := range []string{"client_uuid:uuid:true", "xhttp_path:hex:true", "container_postfix:hex:false"} {
		if g := m.Generated[i]; fmt.Sprintf("%s:%s:%t", g.Key, g.Kind, g.Rotate) != want {
			t.Errorf("generated[%d] = %+v, want %s", i, g, want)
		}
	}
	if _, fs := manifest.Parse([]byte("name: x\nsteps: [\n")); len(fs) != 1 || fs[0].Line == 0 {
		t.Errorf("syntax error needs line: %v", fs)
	}
	if m, fs := manifest.Parse([]byte("name: Example\nstep: {}\n")); m == nil || m.Name != "Example" || len(fs) != 1 || fs[0].Line != 2 {
		t.Errorf("unknown field needs Name preserved and line 2: %+v %v", m, fs)
	}
	if m, fs := manifest.Parse([]byte("parameters:\n  - { key: a, type: string, default: null, sample: null }\n  - { key: b, type: string, default: \"\" }\n  - { key: c, type: string }\n")); len(fs) != 0 ||
		m.Parameters[0].Default == nil || *m.Parameters[0].Default != "null" || m.Parameters[0].Sample == nil || *m.Parameters[0].Sample != "null" ||
		m.Parameters[1].Default == nil || *m.Parameters[1].Default != "" || m.Parameters[2].Default != nil || m.Parameters[2].Sample != nil {
		t.Errorf("parameter null/empty semantics: %+v %v", m.Parameters, fs)
	}
	if _, fs := manifest.Parse([]byte("requires: {os: null}\n")); hasErr(fs, "requires.os must be a list") == nil {
		t.Errorf("requires.os null must fail: %v", fs)
	}
	for _, c := range []struct {
		old, new, want string
		noLine         bool
	}{
		{"    - compose-up: { pull: true }", "    - compose-upp: { pull: true }", `unknown step kind "compose-upp"`, false},
		{"  - disk-free", "  - disk-fre", `unknown check kind "disk-fre"`, false},
		{"kind: uuid", "kind: uuidv9", `unknown kind "uuidv9"`, false},
		{"validate: shell", "validate: bash", `unknown validator "bash"`, false},
		{"type: vless-xhttp-tls", "type: vmess", `unknown type "vmess"`, false},
		{"type: vless-xhttp-tls", "type: vless-xhttp-tls\n    address: 0", "endpoint address must be", false},
		{`host: "{{ .Server.ProxyHostname }}"`, "", "needs a host, or an address", false},
		{"  - { key: container_postfix", "  - { key: client_uuid, kind: uuid }\n  - { key: container_postfix", "declared twice", false},
		{"  - { path: site/index.html }", "  - { path: site/index.html }\n  - { path: site/index.html }", "declared twice", false},
		{"ports: [80/tcp, 443/tcp]", "ports: [80/tcp, 99999/tcp]", "must look like 443/tcp", false},
		{"ports: [80/tcp, 443/tcp]", "ports: [80/icmp]", "must look like 443/tcp", false},
		{"dir: /opt/proxier/vless-xhttp", "dir: opt/proxier", "must be an absolute path", true},
		{"dir: /opt/proxier/vless-xhttp", "dir: /", "may not be /", true},
		{"kind: hex, length: 16", "kind: hex, length: 2", "length must be 4–128", false},
		{"compose-up: { pull: true }", "compose-up: { pul: true }", `has no field "pul"`, false},
		{"timeout: 5m", "timeout: soon", "not a duration", false},
		{"    - base-bootstrap\n    - upload-files\n", "    - upload-files\n    - base-bootstrap\n", "base-bootstrap must be the first install step", false},
		{"    - base-bootstrap\n    - upload-files\n", "    - base-bootstrap\n    - compose-up\n    - upload-files\n", "upload-files must be the second install step", false},
		{"    - compose-up: { pull: true }\n", "    - compose-up: { pull: true }\n    - base-bootstrap\n", "base-bootstrap may only be at the start of install", false},
		{"  redeploy:                          # redeploy, upgrade, rotation\n    - upload-files\n    - compose-up\n", "  redeploy:\n    - compose-up\n    - upload-files\n", "upload-files must be the first redeploy step", false},
		{"    - compose-down: { volumes: true }", "    - upload-files\n    - compose-down: { volumes: true }", "upload-files cannot be in uninstall", false},
		{"    - upload-files\n    - compose-up\n  uninstall", "    - upload-files\n    - base-bootstrap\n  uninstall", "base-bootstrap may only be at the start of redeploy", false},
		{"  - { path: site/index.html }", "  - { path: ../site/index.html }", "may not contain", false},
		{"    required: false\n    sample: admin@example.com        # used by validation\n", "    required: true\n", "give a sample value", false},
		{"compose-down: { volumes: true }", "compose-down: { volumes: false, volumes: true }", `"volumes" is given twice`, false},
		{"run: ./issue-cert.sh", "run: ./manifest.yaml", "./manifest.yaml is not among the files", false},
	} {
		if f := hasErr(verify(c.old, c.new), c.want); f == nil || (!c.noLine && f.Line == 0) {
			t.Errorf("%q: want %q (noLine=%v)", c.new, c.want, c.noLine)
		}
	}
	for _, tc := range []struct {
		raw  string
		want int
	}{{`length: "16"`, 16}, {`length: 010`, 10}} {
		src := strings.Replace(string(seed.Files()["manifest.yaml"]), "length: 16", tc.raw, 1)
		if m, fs := manifest.Parse([]byte(src)); m == nil || len(fs) != 0 || m.Generated[1].Length != tc.want {
			t.Errorf("%s: got %+v %v", tc.raw, m, fs)
		}
	}
	if len(verify("timeout: 5m", "timeout: 6m")) != 0 || len(verify(`host: "{{ .Server.ProxyHostname }}"`, "address: 2")) != 0 ||
		len(verify("    required: false\n    sample: admin@example.com        # used by validation\n", "    required: true\n    default: a@b.example\n")) != 0 {
		t.Error("valid modifications failed")
	}
	if fs := verify("requires:\n  os: [debian-12+, ubuntu-22.04+]\n  arch: [amd64, arm64]\n", ""); !slices.ContainsFunc(fs, func(f finding.Finding) bool {
		return f.Severity == finding.Warning && strings.Contains(f.Message, "requires is missing")
	}) || hasErr(fs, "") != nil {
		t.Errorf("requires warning: %v", fs)
	}
	files := seed.Files()
	delete(files, "issue-cert.sh")
	files["manifest.yaml"] = []byte(strings.Replace(string(files["manifest.yaml"]), "  - { path: issue-cert.sh, mode: \"0755\", validate: shell }\n", "", 1))
	m, _ = manifest.Parse(files["manifest.yaml"])
	if f := hasErr(manifest.Verify(m, files), "./issue-cert.sh is not among the files"); f == nil || !strings.Contains(f.Message, "steps.install[2]") || f.Line == 0 {
		t.Fatalf("missing script error: %v", f)
	}
	for _, bad := range []string{"../etc/passwd", "/etc/passwd", "a/../b", "./a", "a b", "a;b", "a$b", "a//b", "a/", "", strings.Repeat("a", 256), "ü.txt"} {
		if manifest.ValidPath(bad) == nil {
			t.Errorf("path %q must fail", bad)
		}
	}
	for _, ok := range []string{"compose.yaml", ".env", "nginx/default.conf.template", "a_b-c/d.e"} {
		if err := manifest.ValidPath(ok); err != nil {
			t.Errorf("path %q failed: %v", ok, err)
		}
	}
	files = seed.Files()
	files["extra.txt"], files["bad name.txt"] = []byte("x"), []byte("x")
	m, _ = manifest.Parse(files["manifest.yaml"])
	if fs := manifest.Verify(m, files); hasErr(fs, "not declared in the manifest") == nil || !slices.ContainsFunc(fs, func(f finding.Finding) bool { return f.Path == "bad name.txt" }) {
		t.Errorf("tree mismatch: %v", fs)
	}
	delete(files, "site/index.html")
	if hasErr(manifest.Verify(m, files), "declared but not in the template") == nil {
		t.Error("missing declared file must fail")
	}
}
