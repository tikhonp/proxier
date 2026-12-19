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

func TestValidate(t *testing.T) {
	const nginxPath = "nginx/default.conf.template"
	seedWith := func(change map[string]string) map[string][]byte {
		files := seed.Files()
		for p, c := range change {
			files[p] = []byte(c)
		}
		return files
	}
	run := func(files map[string][]byte) finding.Report {
		return validate.Validate(context.Background(), validate.Input{Slug: "t", Files: files})
	}
	has := func(r finding.Report, sev finding.Severity, check, path string, line int, text string) bool {
		return slices.ContainsFunc(r.Findings, func(f finding.Finding) bool {
			return f.Severity == sev && f.Check == check && f.Path == path && (line == 0 || f.Line == line) && strings.Contains(f.Message, text)
		})
	}

	raw := seed.Files()
	r := validate.Validate(context.Background(), validate.Input{Slug: seed.Slug, Files: raw})
	if len(r.Errors()) != 0 || len(r.Warnings()) != 2 ||
		!strings.Contains(r.Warnings()[0].Message+r.Warnings()[1].Message, "certbot/certbot:latest") ||
		!strings.Contains(r.Warnings()[0].Message+r.Warnings()[1].Message, "ghcr.io/xtls/xray-core:latest") ||
		strings.Contains(r.Warnings()[0].Message+r.Warnings()[1].Message, "nginx:stable-alpine") {
		t.Fatalf("seed findings: %v", r.Findings)
	}
	prev, _ := manifest.Parse(raw["manifest.yaml"])
	m, compose, src := string(raw["manifest.yaml"]), string(raw["compose.yaml"]), string(raw[nginxPath])
	if !has(validate.Validate(t.Context(), validate.Input{Slug: "t", Files: seedWith(map[string]string{"manifest.yaml": strings.Replace(m, "key: main ", "key: primary ", 1)}), Previous: prev}), finding.Warning, "endpoints", "manifest.yaml", 0, `"main"`) ||
		has(validate.Validate(t.Context(), validate.Input{Slug: "t", Files: raw, Previous: prev}), finding.Warning, "endpoints", "manifest.yaml", 0, "") {
		t.Error("previous endpoint warning check failed")
	}
	dup := strings.Replace(m, "checks:", "  - key: main\n    type: vless-xhttp-tls\n    host: x.example.com\n    port: 443\n    credential: \"{{ .Gen.client_uuid }}\"\n\nchecks:", 1)
	if !has(run(seedWith(map[string]string{"manifest.yaml": dup})), finding.Error, "manifest", "manifest.yaml", 0, "used twice") ||
		!has(run(seedWith(map[string]string{"manifest.yaml": strings.Replace(m, "    port: 443\n", "    port: 70000\n", 1)})), finding.Error, "endpoints", "manifest.yaml", 0, "70000") ||
		!has(run(raw), finding.Warning, "compose", "compose.yaml", 0, "ghcr.io/xtls/xray-core:latest") ||
		!has(run(seedWith(map[string]string{"compose.yaml": strings.Replace(compose, "nginx:stable-alpine", "nginx", 1)})), finding.Warning, "compose", "compose.yaml", 0, "image nginx") ||
		has(run(seedWith(map[string]string{"compose.yaml": strings.Replace(compose, "certbot/certbot:latest", "certbot/certbot@sha256:"+strings.Repeat("0", 64), 1)})), finding.Warning, "compose", "compose.yaml", 0, "certbot") ||
		!has(run(seedWith(map[string]string{"compose.yaml": "services: {}\n"})), finding.Error, "compose", "compose.yaml", 0, "no services") ||
		run(seedWith(map[string]string{"compose.yaml": "services:\n  web:\n    image: x\n    bogus_key: 1\n"})).OK() {
		t.Error("endpoint/compose checks failed")
	}
	for _, tc := range []struct {
		mod  map[string]string
		line int
		want string
	}{
		{nil, 0, ""},
		{map[string]string{"compose.yaml": strings.Replace(compose, "      - SERVER_DOMAIN=$SERVER_DOMAIN\n", "", 1)}, 0, ""},
		{map[string]string{"compose.yaml": strings.Replace(compose, `      - "./nginx/default.conf.template:/etc/nginx/templates/default.conf.template:ro"`+"\n", "", 1)}, 0, ""},
		{map[string]string{"compose.yaml": strings.Replace(compose, "SERVER_DOMAIN=$SERVER_DOMAIN", "SERVER_DOMAIN=", 1)}, 30, "server_name"},
		{map[string]string{"compose.yaml": strings.Replace(compose, "/etc/nginx/templates/default.conf.template", "/etc/nginx/nginx.conf", 1)}, 0, "server"},
		{map[string]string{nginxPath: strings.Replace(src, "server_tokens off;", "server_tokens off", 1)}, -1, ""},
		{map[string]string{nginxPath: strings.Replace(src, "server_tokens off;", "server_tokenz off;", 1)}, 4, "server_tokenz"},
		{map[string]string{nginxPath: strings.Replace(src, "server_tokens off;", "listen 80;", 1)}, 4, "listen"},
		{map[string]string{nginxPath: strings.Replace(src, "server_tokens off;", "server_tokens;", 1)}, 4, "server_tokens"},
	} {
		r := run(seedWith(tc.mod))
		if tc.want == "" && tc.line == 0 && has(r, finding.Error, "nginx", nginxPath, 0, "") {
			t.Errorf("unexpected nginx error: %v", r.Findings)
		} else if tc.line == -1 && (!has(r, finding.Error, "nginx", nginxPath, 0, "") || slices.ContainsFunc(r.Findings, func(f finding.Finding) bool { return f.Check == "nginx" && f.Line == 0 })) {
			t.Errorf("error with line expected: %v", r.Findings)
		} else if tc.want != "" && !has(r, finding.Error, "nginx", nginxPath, tc.line, tc.want) {
			t.Errorf("want nginx error line=%d %q in %v", tc.line, tc.want, r.Findings)
		}
	}
	if r = run(seedWith(map[string]string{"issue-cert.sh": "#!/bin/bash\nset -e\nif true; then\n  echo hi\n"})); !has(r, finding.Error, "shell", "issue-cert.sh", 0, "") || slices.ContainsFunc(r.Findings, func(f finding.Finding) bool { return f.Check == "shell" && f.Line == 0 }) {
		t.Errorf("shell syntax error expected: %v", r.Findings)
	}
	m2 := strings.Replace(m, "  - { path: site/index.html }\n", "  - { path: site/index.html }\n  - { path: data.json, validate: json }\n  - { path: data.yaml, validate: yaml }\n", 1)
	if r = run(seedWith(map[string]string{"manifest.yaml": m2, "data.json": "{\n  \"a\": 1,\n  \"b\": 2,\n}\n", "data.yaml": "a: 1\nb: [1, 2\nc: 3\n"})); (!has(r, finding.Error, "json", "data.json", 4, "") && !has(r, finding.Error, "json", "data.json", 3, "")) ||
		!slices.ContainsFunc(r.Findings, func(f finding.Finding) bool { return f.Check == "yaml" && f.Path == "data.yaml" && f.Line > 0 }) {
		t.Errorf("json/yaml errors expected: %v", r.Findings)
	}
	if !has(run(seedWith(map[string]string{"site/index.html": strings.Repeat("a", 1200*1024)})), finding.Error, "size", "site/index.html", 0, "at most 1 MiB") {
		t.Error("1.2 MiB file must fail")
	}
	files := seed.Files()
	for i := range 11 {
		files[fmt.Sprintf("extra%d.bin", i)] = bytes.Repeat([]byte("b"), 950*1024)
	}
	if r = run(files); !has(r, finding.Error, "size", "", 0, "at most 10 MiB") || slices.ContainsFunc(r.Findings, func(f finding.Finding) bool { return f.Check == "size" && f.Path != "" }) {
		t.Errorf("10 MiB global limit error expected: %v", r.Findings)
	}
}
