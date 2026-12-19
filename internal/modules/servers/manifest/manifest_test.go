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

func verify(t *testing.T, old, new string) []finding.Finding {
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

func hasErr(fs []finding.Finding, text string) *finding.Finding {
	if i := slices.IndexFunc(fs, func(f finding.Finding) bool { return f.Severity == finding.Error && strings.Contains(f.Message, text) }); i >= 0 {
		return &fs[i]
	}
	return nil
}

func TestParseSeedAndYAMLProblems(t *testing.T) {
	m, fs := manifest.Parse(seed.Files()["manifest.yaml"])
	if len(fs) != 0 || m.Name != "VLESS XHTTP behind nginx" || m.Dir != "/opt/proxier/vless-xhttp" || !m.HasRequires ||
		!reflect.DeepEqual(m.Requires, manifest.Requires{OS: []string{"debian-12+", "ubuntu-22.04+"}, Arch: []string{"amd64", "arm64"}}) ||
		len(m.Ports) != 2 || m.Ports[0].Number != 80 || m.Ports[1].Proto != "tcp" ||
		len(m.Parameters) != 1 || m.Parameters[0].Key != "letsencrypt_email" || m.Parameters[0].Type != "email" ||
		m.Parameters[0].Required || m.Parameters[0].Sample == nil || *m.Parameters[0].Sample != "admin@example.com" ||
		len(m.Files) != 6 || m.Files[4].Path != ".env" || m.Files[4].Mode != 0o600 || m.Files[5].Mode != 0o755 || m.Files[0].Mode != 0o644 || m.Files[5].Validate != "shell" {
		t.Fatalf("parsed seed mismatch: %+v %v", m, fs)
	}
	for i, want := range []string{"client_uuid:uuid:true", "xhttp_path:hex:true", "container_postfix:hex:false"} {
		if g := m.Generated[i]; fmt.Sprintf("%s:%s:%t", g.Key, g.Kind, g.Rotate) != want {
			t.Errorf("generated[%d] = %+v, want %s", i, g, want)
		}
	}
	kinds := func(steps []manifest.Step) (out []string) {
		for _, s := range steps {
			out = append(out, s.Kind)
		}
		return
	}
	if m.Generated[1].Length != 16 || m.Generated[1].Prefix != "/" ||
		!reflect.DeepEqual(kinds(m.Steps.Install), []string{"base-bootstrap", "upload-files", "run", "compose-up", "wait-http"}) ||
		!reflect.DeepEqual(kinds(m.Steps.Redeploy), []string{"upload-files", "compose-up"}) ||
		m.Steps.Install[2].Args["run"] != "./issue-cert.sh" || m.Steps.Install[2].Args["timeout"] != "5m" || m.Steps.Install[2].Pos != "steps.install[2]" ||
		m.Steps.Install[3].Args["pull"] != true || m.Steps.Install[4].Args["status"] != 200 || m.Steps.Install[4].Args["resolve"] != "127.0.0.1" ||
		m.Steps.Uninstall[0].Args["volumes"] != true ||
		len(m.Endpoints) != 1 || m.Endpoints[0].Key != "main" || m.Endpoints[0].Port != "443" || m.Endpoints[0].Params["mode"] != "stream-up" || m.Endpoints[0].Credential != "{{ .Gen.client_uuid }}" ||
		len(m.Checks) != 4 || m.Checks[0].Kind != "compose-running" || m.Checks[2].Args["file"] == nil || m.Checks[3].Kind != "disk-free" ||
		m.ProxyTest == nil || m.ProxyTest.URL != "https://speed.cloudflare.com/__down?bytes=262144" ||
		len(manifest.Verify(m, seed.Files())) != 0 {
		t.Errorf("seed manifest details/verify mismatch")
	}
	if _, fs := manifest.Parse([]byte("name: x\nsteps: [\n")); len(fs) != 1 || fs[0].Line == 0 {
		t.Errorf("syntax error needs line: %v", fs)
	}
	if _, fs := manifest.Parse([]byte("name: x\nstep: {}\n")); len(fs) != 1 || fs[0].Line != 2 {
		t.Errorf("unknown field needs line 2: %v", fs)
	}
}

func TestManifestSchemaAndOrderErrors(t *testing.T) {
	for _, c := range []struct {
		name, old, new, want string
		noLine               bool
	}{
		{"step kind", "    - compose-up: { pull: true }", "    - compose-upp: { pull: true }", `unknown step kind "compose-upp"`, false},
		{"check kind", "  - disk-free", "  - disk-fre", `unknown check kind "disk-fre"`, false},
		{"generated kind", "kind: uuid", "kind: uuidv9", `unknown kind "uuidv9"`, false},
		{"validator", "validate: shell", "validate: bash", `unknown validator "bash"`, false},
		{"endpoint type", "type: vless-xhttp-tls", "type: vmess", `unknown type "vmess"`, false},
		{"endpoint address", "type: vless-xhttp-tls", "type: vless-xhttp-tls\n    address: 0", "endpoint address must be", false},
		{"duplicate generated", "  - { key: container_postfix", "  - { key: client_uuid, kind: uuid }\n  - { key: container_postfix", "declared twice", false},
		{"duplicate file", "  - { path: site/index.html }", "  - { path: site/index.html }\n  - { path: site/index.html }", "declared twice", false},
		{"bad port", "ports: [80/tcp, 443/tcp]", "ports: [80/tcp, 99999/tcp]", "must look like 443/tcp", false},
		{"bad proto", "ports: [80/tcp, 443/tcp]", "ports: [80/icmp]", "must look like 443/tcp", false},
		{"relative dir", "dir: /opt/proxier/vless-xhttp", "dir: opt/proxier", "must be an absolute path", true},
		{"root dir", "dir: /opt/proxier/vless-xhttp", "dir: /", "may not be /", true},
		{"hex length", "kind: hex, length: 16", "kind: hex, length: 2", "length must be 4–128", false},
		{"step field", "compose-up: { pull: true }", "compose-up: { pul: true }", `has no field "pul"`, false},
		{"bad timeout", "timeout: 5m", "timeout: soon", "not a duration", false},
		{"install starts wrong", "    - base-bootstrap\n    - upload-files\n", "    - upload-files\n    - base-bootstrap\n", "base-bootstrap must be the first install step", false},
		{"upload-files second", "    - base-bootstrap\n    - upload-files\n", "    - base-bootstrap\n    - compose-up\n    - upload-files\n", "upload-files must be the second install step", false},
		{"base-bootstrap later", "    - compose-up: { pull: true }\n", "    - compose-up: { pull: true }\n    - base-bootstrap\n", "base-bootstrap may only be at the start of install", false},
		{"redeploy order", "  redeploy:                          # redeploy, upgrade, rotation\n    - upload-files\n    - compose-up\n", "  redeploy:\n    - compose-up\n    - upload-files\n", "upload-files must be the first redeploy step", false},
		{"upload-files uninstall", "    - compose-down: { volumes: true }", "    - upload-files\n    - compose-down: { volumes: true }", "upload-files cannot be in uninstall", false},
		{"bootstrap redeploy", "    - upload-files\n    - compose-up\n  uninstall", "    - upload-files\n    - base-bootstrap\n  uninstall", "base-bootstrap may only be at the start of redeploy", false},
	} {
		fs := verify(t, c.old, c.new)
		if f := hasErr(fs, c.want); f == nil || (!c.noLine && f.Line == 0) {
			t.Errorf("%s: want error %q (noLine=%v), got %v", c.name, c.want, c.noLine, fs)
		}
	}
	if fs := verify(t, "timeout: 5m", "timeout: 6m"); len(fs) != 0 {
		t.Errorf("valid order must pass: %v", fs)
	}
}

func TestManifestSpecialCasesAndPaths(t *testing.T) {
	// Endpoint address replaces host; neither fails.
	files := seed.Files()
	src := strings.Replace(string(files["manifest.yaml"]), `host: "{{ .Server.ProxyHostname }}"`, "address: 2", 1)
	files["manifest.yaml"] = []byte(src)
	m, _ := manifest.Parse(files["manifest.yaml"])
	if m.Endpoints[0].Address != 2 || m.Endpoints[0].Host != "" || len(manifest.Verify(m, files)) != 0 {
		t.Fatalf("address-only endpoint failed")
	}
	files["manifest.yaml"] = []byte(strings.Replace(src, "    address: 2\n", "", 1))
	m, _ = manifest.Parse(files["manifest.yaml"])
	if hasErr(manifest.Verify(m, files), "needs a host, or an address") == nil {
		t.Error("endpoint without host/address must fail")
	}

	// Step running undeclared file fails with step name and line.
	files = seed.Files()
	delete(files, "issue-cert.sh")
	files["manifest.yaml"] = []byte(strings.Replace(string(files["manifest.yaml"]), "  - { path: issue-cert.sh, mode: \"0755\", validate: shell }\n", "", 1))
	m, _ = manifest.Parse(files["manifest.yaml"])
	if f := hasErr(manifest.Verify(m, files), "./issue-cert.sh is not among the files"); f == nil || !strings.Contains(f.Message, "steps.install[2]") || f.Line == 0 {
		t.Fatalf("missing script error: %v", f)
	}

	// Missing requires warns; required param needs sample or default.
	fs := verify(t, "requires:\n  os: [debian-12+, ubuntu-22.04+]\n  arch: [amd64, arm64]\n", "")
	if !slices.ContainsFunc(fs, func(f finding.Finding) bool {
		return f.Severity == finding.Warning && strings.Contains(f.Message, "requires is missing")
	}) ||
		slices.ContainsFunc(fs, func(f finding.Finding) bool { return f.Severity == finding.Error }) {
		t.Errorf("requires warning: %v", fs)
	}
	fs = verify(t, "    required: false\n    sample: admin@example.com        # used by validation\n", "    required: true\n")
	if f := hasErr(fs, "give a sample value"); f == nil || f.Check != "parameters" {
		t.Fatalf("required param error: %v", fs)
	}
	if fs := verify(t, "    required: false\n    sample: admin@example.com        # used by validation\n", "    required: true\n    default: a@b.example\n"); len(fs) != 0 {
		t.Errorf("default must suffice: %v", fs)
	}

	// File path rules (ValidPath, manifest declaration, tree mismatch).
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
	if fs := verify(t, "  - { path: site/index.html }", "  - { path: ../site/index.html }"); hasErr(fs, "relative") == nil && hasErr(fs, "may not contain") == nil {
		t.Errorf(".. path in files: %v", fs)
	}
	files = seed.Files()
	files["extra.txt"], files["bad name.txt"] = []byte("x"), []byte("x")
	m, _ = manifest.Parse(files["manifest.yaml"])
	fs = manifest.Verify(m, files)
	if hasErr(fs, "not declared in the manifest") == nil || !slices.ContainsFunc(fs, func(f finding.Finding) bool { return f.Path == "bad name.txt" }) {
		t.Errorf("tree mismatch: %v", fs)
	}
	delete(files, "site/index.html")
	if hasErr(manifest.Verify(m, files), "declared but not in the template") == nil {
		t.Error("missing declared file must fail")
	}
}
