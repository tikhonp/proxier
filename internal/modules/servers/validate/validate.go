// Package validate checks a template version before publishing: manifest,
// sample render, size limits, and file linters (all pure Go).
package validate

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/compose-spec/compose-go/v2/dotenv"
	"github.com/compose-spec/compose-go/v2/interpolation"
	"github.com/compose-spec/compose-go/v2/loader"
	"github.com/compose-spec/compose-go/v2/template"
	"github.com/compose-spec/compose-go/v2/types"
	crossplane "github.com/nginxinc/nginx-go-crossplane"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"go.yaml.in/yaml/v3"
	"mvdan.cc/sh/v3/syntax"
)

const (
	MaxFile    = 1 << 20
	MaxVersion = 10 << 20
)

type Input struct {
	Slug     string
	Files    map[string][]byte
	Previous *manifest.Manifest
}

var (
	XrayConfig     func(rendered []byte) error
	EndpointFields func(e render.RenderedEndpoint) []string
	lineRe         = regexp.MustCompile(`line (\d+)`)
	envRef         = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}|\$([A-Za-z_][A-Za-z0-9_]*)`)
)

// Validate runs every check and returns findings sorted by file, line, severity.
func Validate(ctx context.Context, in Input) finding.Report {
	var fs []finding.Finding
	total := 0
	for _, p := range slices.Sorted(maps.Keys(in.Files)) {
		n := len(in.Files[p])
		total += n
		if n > MaxFile {
			fs = append(fs, finding.Errorf("size", p, 0, "the file is %.1f MiB; a file may be at most 1 MiB", float64(n)/(1<<20)))
		}
	}
	if total > MaxVersion {
		fs = append(fs, finding.Errorf("size", "", 0, "the template is %.1f MiB; a version may be at most 10 MiB", float64(total)/(1<<20)))
	}
	raw, ok := in.Files[manifest.Name]
	if !ok {
		return sortReport(append(fs, finding.Errorf("manifest", manifest.Name, 0, "%s is missing", manifest.Name)))
	}
	m, parseFs := manifest.Parse(raw)
	fs = append(fs, parseFs...)
	if m == nil || !(finding.Report{Findings: parseFs}).OK() {
		return sortReport(fs)
	}
	fs = append(fs, manifest.Verify(m, in.Files)...)

	c := render.SampleContext(m, in.Slug, nil)
	c.Template.Version = 0
	rendered, rf := render.Render(m, in.Files, c)
	fs = append(fs, rf...)

	files := make(map[string]render.RenderedFile, len(rendered.Files))
	for _, f := range rendered.Files {
		files[f.Path] = f
	}
	cp := &composeCache{}
	for _, mf := range m.Files {
		if ctx.Err() != nil {
			break
		}
		if f, ok := files[mf.Path]; ok {
			fs = append(fs, lintFile(mf.Validate, f, files, cp)...)
		}
	}
	if EndpointFields != nil {
		for _, e := range rendered.Endpoints {
			line := 0
			if i := slices.IndexFunc(m.Endpoints, func(me manifest.Endpoint) bool { return me.Key == e.Key }); i >= 0 {
				line = m.Endpoints[i].Line
			}
			for _, msg := range EndpointFields(e) {
				fs = append(fs, finding.Errorf("endpoints", manifest.Name, line, "endpoint %q: %s", e.Key, msg))
			}
		}
	}
	if in.Previous != nil {
		for _, e := range in.Previous.Endpoints {
			if !slices.ContainsFunc(m.Endpoints, func(cur manifest.Endpoint) bool { return cur.Key == e.Key }) {
				fs = append(fs, finding.Warnf("endpoints", manifest.Name, 0,
					"endpoint %q of the previous version is gone: servers upgrading will lose it from their subscriptions", e.Key))
			}
		}
	}
	return sortReport(fs)
}

func sortReport(fs []finding.Finding) finding.Report {
	slices.SortStableFunc(fs, func(a, b finding.Finding) int {
		return cmp.Or(strings.Compare(a.Path, b.Path), cmp.Compare(a.Line, b.Line), strings.Compare(string(a.Severity), string(b.Severity)))
	})
	return finding.Report{Findings: fs}
}

func errLineNum(err error) int {
	if m := lineRe.FindStringSubmatch(err.Error()); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n
	}
	return 0
}
func lineOf(content []byte, needle string) int {
	if i := bytes.Index(content, []byte(needle)); needle != "" && i >= 0 {
		return bytes.Count(content[:i], []byte{'\n'}) + 1
	}
	return 0
}
func lineAt(content []byte, offset int64) int {
	return bytes.Count(content[:min(int(max(offset, 0)), len(content))], []byte{'\n'}) + 1
}
func errorf(check string, f render.RenderedFile, line int, format string, args ...any) finding.Finding {
	return finding.Errorf(check, f.Path, line, "%s", fmt.Sprintf(format, args...))
}

func lintFile(kind string, f render.RenderedFile, files map[string]render.RenderedFile, cp *composeCache) []finding.Finding {
	switch kind {
	case "json":
		if json.Valid(f.Content) {
			return nil
		}
		var v any
		err := json.Unmarshal(f.Content, &v)
		var se *json.SyntaxError
		if errors.As(err, &se) {
			return []finding.Finding{errorf("json", f, lineAt(f.Content, se.Offset), "%s", se.Error())}
		}
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) {
			return []finding.Finding{errorf("json", f, lineAt(f.Content, te.Offset), "%s", te.Error())}
		}
		return []finding.Finding{errorf("json", f, 0, "%v", err)}
	case "yaml":
		var n yaml.Node
		if err := yaml.Unmarshal(f.Content, &n); err != nil {
			return []finding.Finding{errorf("yaml", f, errLineNum(err), "%s", strings.TrimPrefix(err.Error(), "yaml: "))}
		}
	case "shell":
		if _, err := syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(bytes.NewReader(f.Content), f.Path); err != nil {
			var pe syntax.ParseError
			if errors.As(err, &pe) {
				return []finding.Finding{errorf("shell", f, int(pe.Pos.Line()), "%s (column %d)", pe.Text, pe.Pos.Col())}
			}
			var le syntax.LangError
			if errors.As(err, &le) {
				return []finding.Finding{errorf("shell", f, int(le.Pos.Line()), "%s", le.Error())}
			}
			return []finding.Finding{errorf("shell", f, 0, "%v", err)}
		}
	case "compose":
		return cp.findings(f, files)
	case "nginx":
		return nginxFindings(f, files, cp)
	case "xray":
		if XrayConfig != nil {
			if err := XrayConfig(f.Content); err != nil {
				return []finding.Finding{errorf("xray", f, 0, "%v", err)}
			}
		}
	}
	return nil
}

type composeCache struct {
	done    bool
	project *types.Project
	path    string
	fs      []finding.Finding
}

func (c *composeCache) load(f render.RenderedFile, files map[string]render.RenderedFile) {
	if c.done {
		return
	}
	c.done, c.path = true, f.Path
	env := map[string]string{}
	if e, ok := files[".env"]; ok {
		if m, err := dotenv.UnmarshalBytesWithLookup(e.Content, nil); err == nil {
			env = m
		}
	}
	p, err := loader.LoadWithContext(context.Background(), types.ConfigDetails{
		WorkingDir: "/", ConfigFiles: []types.ConfigFile{{Filename: f.Path, Content: f.Content}}, Environment: env,
	}, func(o *loader.Options) {
		o.SetProjectName("template", true)
		o.SkipResolveEnvironment, o.SkipResolveLabels, o.SkipInclude, o.SkipExtends, o.ResolvePaths = true, true, true, true, false
		o.Interpolate = &interpolation.Options{
			LookupValue: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
			Substitute: func(t string, m template.Mapping) (string, error) {
				return template.SubstituteWithOptions(t, m, template.WithoutLogging)
			},
		}
	})
	if err != nil {
		c.fs = append(c.fs, errorf("compose", f, errLineNum(err), "%v", err))
		return
	}
	c.project = p
	if len(p.Services) == 0 {
		c.fs = append(c.fs, errorf("compose", f, 0, "the compose file has no services"))
		return
	}
	for _, n := range slices.Sorted(maps.Keys(p.Services)) {
		img := p.Services[n].Image
		if img == "" || strings.Contains(img, "@") {
			continue
		}
		_, tag, hasTag := strings.Cut(img[strings.LastIndex(img, "/")+1:], ":")
		if !hasTag || tag == "" || tag == "latest" {
			why := "latest moves"
			if !hasTag || tag == "" {
				why = "it has none and means latest"
			}
			c.fs = append(c.fs, finding.Warnf("compose", f.Path, lineOf(f.Content, img),
				"service %q uses image %s: pin a version tag (%s), or updates arrive unannounced", n, img, why))
		}
	}
}

func (c *composeCache) findings(f render.RenderedFile, files map[string]render.RenderedFile) []finding.Finding {
	c.load(f, files)
	if c.path != f.Path {
		other := &composeCache{}
		other.load(f, files)
		return other.fs
	}
	return c.fs
}

func (c *composeCache) firstMount(path string) (*types.ServiceConfig, string) {
	if c.project == nil {
		return nil, ""
	}
	for _, n := range slices.Sorted(maps.Keys(c.project.Services)) {
		svc := c.project.Services[n]
		for _, v := range svc.Volumes {
			if v.Type != "bind" || v.Target == "" {
				continue
			}
			src := strings.TrimSuffix(strings.TrimPrefix(v.Source, "./"), "/")
			if strings.HasPrefix(src, "/") || src == "." || src == "" {
				continue
			}
			if src == path {
				return &svc, v.Target
			}
			if strings.HasPrefix(path, src+"/") {
				return &svc, strings.TrimSuffix(v.Target, "/") + path[len(src):]
			}
		}
	}
	return nil, ""
}

func nginxFindings(f render.RenderedFile, files map[string]render.RenderedFile, cp *composeCache) (out []finding.Finding) {
	for _, name := range []string{"compose.yaml", "compose.yml", "docker-compose.yaml"} {
		if rf, ok := files[name]; ok {
			cp.load(rf, files)
			break
		}
	}
	content := string(f.Content)
	svc, target := cp.firstMount(f.Path)
	if svc != nil && strings.HasSuffix(f.Path, ".template") {
		content = envRef.ReplaceAllStringFunc(content, func(m string) string {
			if v := svc.Environment[strings.Trim(m, "${}")]; v != nil {
				return *v
			}
			return m
		})
	}
	isMain := target == "/etc/nginx/nginx.conf" || (!strings.HasPrefix(target, "/etc/nginx/templates/") && !strings.HasPrefix(target, "/etc/nginx/conf.d/") && (f.Path == "nginx.conf" || strings.HasSuffix(f.Path, "/nginx.conf")))
	if !isMain {
		content = "http { " + content + "\n}"
	}
	payload, err := crossplane.Parse("nginx.conf", &crossplane.ParseOptions{
		SingleFile: true, ErrorOnUnknownDirectives: true,
		Open: func(string) (io.ReadCloser, error) { return io.NopCloser(strings.NewReader(content)), nil },
		Glob: func(p string) ([]string, error) { return []string{p}, nil },
	})
	if err != nil {
		return []finding.Finding{errorf("nginx", f, 0, "%v", err)}
	}
	for _, pe := range payload.Errors {
		line := 0
		if pe.Line != nil {
			line = *pe.Line
		}
		msg, _, _ := strings.Cut(pe.Error.Error(), " in nginx.conf")
		out = append(out, errorf("nginx", f, line, "%s", msg))
	}
	return out
}
