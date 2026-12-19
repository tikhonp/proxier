package validate_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/validate"
)

const nginxPath = "nginx/default.conf.template"

func seedWith(change map[string]string) map[string][]byte {
	files := seed.Files()
	for p, c := range change {
		if c == "\x00delete" {
			delete(files, p)
		} else {
			files[p] = []byte(c)
		}
	}
	return files
}

func run(t *testing.T, files map[string][]byte) finding.Report {
	t.Helper()
	return validate.Validate(context.Background(), validate.Input{Slug: "t", Files: files})
}

func has(r finding.Report, sev finding.Severity, check, path string, line int, text string) bool {
	return slices.ContainsFunc(r.Findings, func(f finding.Finding) bool {
		return f.Severity == sev && f.Check == check && f.Path == path && (line == 0 || f.Line == line) && strings.Contains(f.Message, text)
	})
}

func TestSeedAndEndpoints(t *testing.T) {
	r := validate.Validate(context.Background(), validate.Input{Slug: seed.Slug, Files: seed.Files()})
	if len(r.Errors()) != 0 || len(r.Warnings()) != 2 {
		t.Fatalf("seed findings: %v", r.Findings)
	}
	joined := r.Warnings()[0].Message + "\n" + r.Warnings()[1].Message
	if !strings.Contains(joined, "certbot/certbot:latest") || !strings.Contains(joined, "ghcr.io/xtls/xray-core:latest") || strings.Contains(joined, "nginx:stable-alpine") {
		t.Errorf("unexpected warnings:\n%s", joined)
	}

	prev, fs := manifest.Parse(seedWith(nil)["manifest.yaml"])
	if len(fs) != 0 {
		t.Fatal(fs)
	}
	m := string(seedWith(nil)["manifest.yaml"])
	r = validate.Validate(t.Context(), validate.Input{Slug: "t", Files: seedWith(map[string]string{"manifest.yaml": strings.Replace(m, "key: main ", "key: primary ", 1)}), Previous: prev})
	if !has(r, finding.Warning, "endpoints", "manifest.yaml", 0, `"main"`) {
		t.Errorf("dropped endpoint must warn: %v", r.Findings)
	}
	r = validate.Validate(t.Context(), validate.Input{Slug: "t", Files: seedWith(nil), Previous: prev})
	if has(r, finding.Warning, "endpoints", "manifest.yaml", 0, "") {
		t.Errorf("unchanged manifest warned on endpoints: %v", r.Findings)
	}

	dup := strings.Replace(m, "checks:", "  - key: main\n    type: vless-xhttp-tls\n    host: x.example.com\n    port: 443\n    credential: \"{{ .Gen.client_uuid }}\"\n\nchecks:", 1)
	if !has(run(t, seedWith(map[string]string{"manifest.yaml": dup})), finding.Error, "manifest", "manifest.yaml", 0, "used twice") {
		t.Error("duplicate endpoint key must fail")
	}
	if !has(run(t, seedWith(map[string]string{"manifest.yaml": strings.Replace(m, "    port: 443\n", "    port: 70000\n", 1)})), finding.Error, "endpoints", "manifest.yaml", 0, "70000") {
		t.Error("port 70000 must fail")
	}
}

func TestComposeFindings(t *testing.T) {
	compose := string(seedWith(nil)["compose.yaml"])
	if !has(run(t, seedWith(nil)), finding.Warning, "compose", "compose.yaml", 0, "ghcr.io/xtls/xray-core:latest") {
		t.Error("missing :latest warning")
	}
	if !has(run(t, seedWith(map[string]string{"compose.yaml": strings.Replace(compose, "nginx:stable-alpine", "nginx", 1)})), finding.Warning, "compose", "compose.yaml", 0, "image nginx") {
		t.Error("untagged image must warn")
	}
	pinned := strings.Replace(compose, "certbot/certbot:latest", "certbot/certbot@sha256:"+strings.Repeat("0", 64), 1)
	if has(run(t, seedWith(map[string]string{"compose.yaml": pinned})), finding.Warning, "compose", "compose.yaml", 0, "certbot") {
		t.Error("digest-pinned image must not warn")
	}
	if !has(run(t, seedWith(map[string]string{"compose.yaml": "services: {}\n"})), finding.Error, "compose", "compose.yaml", 0, "no services") {
		t.Error("empty services must fail")
	}
	if run(t, seedWith(map[string]string{"compose.yaml": "services:\n  web:\n    image: x\n    bogus_key: 1\n"})).OK() {
		t.Error("unknown compose service key must fail")
	}
}

func TestNginxValidation(t *testing.T) {
	compose := string(seedWith(nil)["compose.yaml"])
	src := string(seedWith(nil)[nginxPath])
	for _, tc := range []struct {
		name string
		mod  map[string]string
		line int
		want string
	}{
		{"seed", nil, 0, ""},
		{"undefined env", map[string]string{"compose.yaml": strings.Replace(compose, "      - SERVER_DOMAIN=$SERVER_DOMAIN\n", "", 1)}, 0, ""},
		{"unmounted", map[string]string{"compose.yaml": strings.Replace(compose, `      - "./nginx/default.conf.template:/etc/nginx/templates/default.conf.template:ro"`+"\n", "", 1)}, 0, ""},
		{"empty env", map[string]string{"compose.yaml": strings.Replace(compose, "SERVER_DOMAIN=$SERVER_DOMAIN", "SERVER_DOMAIN=", 1)}, 30, "server_name"},
		{"main context", map[string]string{"compose.yaml": strings.Replace(compose, "/etc/nginx/templates/default.conf.template", "/etc/nginx/nginx.conf", 1)}, 0, "server"},
		{"missing semicolon", map[string]string{nginxPath: strings.Replace(src, "server_tokens off;", "server_tokens off", 1)}, 0, "expecting"},
		{"unknown directive", map[string]string{nginxPath: strings.Replace(src, "server_tokens off;", "server_tokenz off;", 1)}, 4, "server_tokenz"},
		{"wrong context", map[string]string{nginxPath: strings.Replace(src, "server_tokens off;", "listen 80;", 1)}, 4, "listen"},
		{"wrong args", map[string]string{nginxPath: strings.Replace(src, "server_tokens off;", "server_tokens;", 1)}, 4, "server_tokens"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, seedWith(tc.mod))
			if tc.want == "" {
				if has(r, finding.Error, "nginx", nginxPath, 0, "") {
					t.Errorf("unexpected nginx error: %v", r.Findings)
				}
				return
			}
			if tc.name == "missing semicolon" {
				if !has(r, finding.Error, "nginx", nginxPath, 0, "") || slices.ContainsFunc(r.Findings, func(f finding.Finding) bool { return f.Check == "nginx" && f.Line == 0 }) {
					t.Errorf("missing semicolon error with line expected: %v", r.Findings)
				}
				return
			}
			if !has(r, finding.Error, "nginx", nginxPath, tc.line, tc.want) {
				t.Errorf("want nginx error line=%d %q in %v", tc.line, tc.want, r.Findings)
			}
		})
	}
}

func TestShellJSONYAMLAndSize(t *testing.T) {
	r := run(t, seedWith(map[string]string{"issue-cert.sh": "#!/bin/bash\nset -e\nif true; then\n  echo hi\n"}))
	if !has(r, finding.Error, "shell", "issue-cert.sh", 0, "") || slices.ContainsFunc(r.Findings, func(f finding.Finding) bool { return f.Check == "shell" && f.Line == 0 }) {
		t.Errorf("shell syntax error with line expected: %v", r.Findings)
	}

	m := strings.Replace(string(seedWith(nil)["manifest.yaml"]),
		"  - { path: site/index.html }\n",
		"  - { path: site/index.html }\n  - { path: data.json, validate: json }\n  - { path: data.yaml, validate: yaml }\n", 1)
	r = run(t, seedWith(map[string]string{
		"manifest.yaml": m,
		"data.json":     "{\n  \"a\": 1,\n  \"b\": 2,\n}\n",
		"data.yaml":     "a: 1\nb: [1, 2\nc: 3\n",
	}))
	if !has(r, finding.Error, "json", "data.json", 4, "") && !has(r, finding.Error, "json", "data.json", 3, "") {
		t.Errorf("json error with line expected: %v", r.Findings)
	}
	if !slices.ContainsFunc(r.Findings, func(f finding.Finding) bool { return f.Check == "yaml" && f.Path == "data.yaml" && f.Line > 0 }) {
		t.Errorf("yaml error with line expected: %v", r.Findings)
	}

	r = run(t, seedWith(map[string]string{"site/index.html": strings.Repeat("a", 1200*1024)}))
	if !has(r, finding.Error, "size", "site/index.html", 0, "at most 1 MiB") {
		t.Errorf("1.2 MiB file must fail: %v", r.Findings)
	}
	files := seedWith(nil)
	for i := range 11 {
		files[fmt.Sprintf("extra%d.bin", i)] = bytes.Repeat([]byte("b"), 950*1024)
	}
	r = run(t, files)
	if !has(r, finding.Error, "size", "", 0, "at most 10 MiB") || slices.ContainsFunc(r.Findings, func(f finding.Finding) bool { return f.Check == "size" && f.Path != "" }) {
		t.Errorf("10 MiB global limit error expected: %v", r.Findings)
	}
}
