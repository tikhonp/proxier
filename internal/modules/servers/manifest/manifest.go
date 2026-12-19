// Package manifest parses and validates template manifest.yaml files.
package manifest

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"go.yaml.in/yaml/v3"
)

const Name = "manifest.yaml"

type (
	Manifest struct {
		Name, Description, Dir string
		Requires               Requires
		HasRequires            bool
		Ports                  []Port
		Parameters             []Parameter
		Generated              []Generated
		Files                  []File
		Steps                  Steps
		Endpoints              []Endpoint
		Checks                 []Check
		ProxyTest              *ProxyTest
	}
	Requires struct{ OS, Arch []string }
	Port     struct {
		Number, Line int
		Proto        string
	}
	Parameter struct {
		Key, Label, Type, Help string
		Required, Secret       bool
		Default, Sample        *string
		Options                []string
		Line                   int
	}
	Generated struct {
		Key, Kind, Prefix   string
		Length, Bytes, Line int
		Rotate              bool
	}
	File struct {
		Path, Validate string
		Mode           fs.FileMode
		Line           int
	}
	Steps struct{ Install, Redeploy, Uninstall []Step }
	Step  struct {
		Kind, Pos string
		Args      map[string]any
		Line      int
	}
	Check struct {
		Kind, Pos string
		Args      map[string]any
		Line      int
	}
	Endpoint struct {
		Key, Type, Host, Port, Credential string
		Params                            map[string]string
		Address, Line                     int
	}
	ProxyTest struct {
		URL  string
		Line int
	}
)

var (
	StepKinds         = []string{"base-bootstrap", "upload-files", "run", "compose-up", "compose-down", "wait-http"}
	CheckKinds        = []string{"compose-running", "http-local", "cert-expiry", "disk-free", "run"}
	GeneratedKinds    = []string{"uuid", "hex", "base64", "password"}
	ParameterTypes    = []string{"string", "email", "int", "bool", "choice", "text"}
	Validators        = []string{"xray", "compose", "nginx", "json", "yaml", "shell"}
	EndpointTypes     = []string{"vless-xhttp-tls"}
	stepArgs          = map[string][]string{"base-bootstrap": nil, "upload-files": nil, "run": {"run", "timeout"}, "compose-up": {"pull"}, "compose-down": {"volumes"}, "wait-http": {"url", "resolve", "status", "timeout"}}
	checkArgs         = map[string][]string{"compose-running": nil, "http-local": {"url", "status"}, "cert-expiry": {"file"}, "disk-free": nil, "run": {"run", "timeout"}}
	requiredStepArgs  = map[string][]string{"run": {"run"}, "wait-http": {"url"}}
	requiredCheckArgs = map[string][]string{"http-local": {"url"}, "cert-expiry": {"file"}, "run": {"run"}}
	yamlLine          = regexp.MustCompile(`line (\d+)`)
	keyPattern        = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	endpointKeyExpr   = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
	pathChars         = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

type (
	fMap   = map[string]func(*yaml.Node)
	parser struct{ fs []finding.Finding }
)

func (p *parser) err(line int, format string, args ...any) {
	p.fs = append(p.fs, finding.Errorf("manifest", Name, line, format, args...))
}
func (p *parser) errAt(n *yaml.Node, format string, args ...any) {
	line := 0
	if n != nil {
		line = n.Line
	}
	p.err(line, format, args...)
}

func Parse(b []byte) (*Manifest, []finding.Finding) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		line := 0
		if m := yamlLine.FindStringSubmatch(err.Error()); m != nil {
			line, _ = strconv.Atoi(m[1])
		}
		return nil, []finding.Finding{finding.Errorf("manifest", Name, line, "%s", strings.TrimPrefix(err.Error(), "yaml: "))}
	}
	m := &Manifest{}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return m, []finding.Finding{finding.Errorf("manifest", Name, 0, "the manifest is empty")}
	}
	p, root := &parser{}, doc.Content[0]
	if root.Kind != yaml.MappingNode {
		p.errAt(root, "the manifest must be a mapping")
		return m, p.fs
	}
	p.top(m, root)
	return m, p.fs
}

func (p *parser) mapNodes(n *yaml.Node, what string, fn func(k, v *yaml.Node)) {
	if n.Kind != yaml.MappingNode {
		p.errAt(n, "%s must be a mapping", what)
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i], n.Content[i+1]
		if seen[k.Value] {
			p.errAt(k, "%s: %q is given twice", what, k.Value)
			continue
		}
		seen[k.Value] = true
		fn(k, v)
	}
}
func (p *parser) fields(n *yaml.Node, what string, hs fMap) {
	p.mapNodes(n, what, func(k, v *yaml.Node) {
		if h := hs[k.Value]; h != nil {
			h(v)
		} else {
			p.errAt(k, "%s: unknown field %q", what, k.Value)
		}
	})
}
func (p *parser) seq(n *yaml.Node, what string, fn func(*yaml.Node)) {
	if n.Kind != yaml.SequenceNode {
		p.errAt(n, "%s must be a list", what)
		return
	}
	for _, c := range n.Content {
		fn(c)
	}
}
func (p *parser) scalar(n *yaml.Node, what string) (string, bool) {
	if n.Kind != yaml.ScalarNode {
		p.errAt(n, "%s must be a single value", what)
		return "", false
	}
	return n.Value, true
}
func (p *parser) str(dst *string, what string) func(*yaml.Node) {
	return func(v *yaml.Node) { *dst, _ = p.scalar(v, what) }
}
func (p *parser) strPtr(dst **string, what string) func(*yaml.Node) {
	return func(v *yaml.Node) {
		if s, ok := p.scalar(v, what); ok {
			*dst = &s
		}
	}
}
func (p *parser) bool(dst *bool, what string) func(*yaml.Node) {
	return func(v *yaml.Node) {
		if s, ok := p.scalar(v, what); ok {
			if s == "true" || s == "false" {
				*dst = s == "true"
			} else {
				p.errAt(v, "%s must be true or false", what)
			}
		}
	}
}
func (p *parser) int(dst *int, what string) func(*yaml.Node) {
	return func(v *yaml.Node) {
		if s, ok := p.scalar(v, what); ok {
			if n, err := strconv.Atoi(s); err != nil {
				p.errAt(v, "%s must be a whole number", what)
			} else {
				*dst = n
			}
		}
	}
}
func (p *parser) strSlice(dst *[]string, what string) func(*yaml.Node) {
	return func(v *yaml.Node) {
		p.seq(v, what, func(c *yaml.Node) {
			if s, ok := p.scalar(c, what); ok {
				*dst = append(*dst, s)
			}
		})
	}
}

func (p *parser) top(m *Manifest, root *yaml.Node) {
	p.fields(root, "the manifest", fMap{
		"name": p.str(&m.Name, "name"), "description": p.str(&m.Description, "description"), "dir": p.str(&m.Dir, "dir"),
		"requires": func(v *yaml.Node) {
			m.HasRequires = true
			p.fields(v, "requires", fMap{"os": p.strSlice(&m.Requires.OS, "requires.os"), "arch": p.strSlice(&m.Requires.Arch, "requires.arch")})
		},
		"ports": func(v *yaml.Node) {
			p.seq(v, "ports", func(c *yaml.Node) {
				if s, ok := p.scalar(c, "a port"); ok {
					num, proto, found := strings.Cut(s, "/")
					if n, err := strconv.Atoi(num); !found || err != nil || n < 1 || n > 65535 || (proto != "tcp" && proto != "udp") {
						p.errAt(c, "port %q must look like 443/tcp (1–65535, tcp or udp)", s)
					} else {
						m.Ports = append(m.Ports, Port{n, c.Line, proto})
					}
				}
			})
		},
		"parameters": func(v *yaml.Node) {
			p.seq(v, "parameters", func(c *yaml.Node) {
				par := Parameter{Line: c.Line}
				p.fields(c, "a parameter", fMap{
					"key": p.str(&par.Key, "parameter key"), "label": p.str(&par.Label, "label"), "type": p.str(&par.Type, "type"),
					"help": p.str(&par.Help, "help"), "required": p.bool(&par.Required, "required"), "secret": p.bool(&par.Secret, "secret"),
					"default": p.strPtr(&par.Default, "default"), "sample": p.strPtr(&par.Sample, "sample"), "options": p.strSlice(&par.Options, "options"),
				})
				m.Parameters = append(m.Parameters, par)
			})
		},
		"generated": func(v *yaml.Node) {
			p.seq(v, "generated", func(c *yaml.Node) {
				g := Generated{Line: c.Line}
				p.fields(c, "a generated value", fMap{
					"key": p.str(&g.Key, "generated key"), "kind": p.str(&g.Kind, "kind"), "prefix": p.str(&g.Prefix, "prefix"),
					"length": p.int(&g.Length, "length"), "bytes": p.int(&g.Bytes, "bytes"), "rotate": p.bool(&g.Rotate, "rotate"),
				})
				m.Generated = append(m.Generated, g)
			})
		},
		"files": func(v *yaml.Node) {
			p.seq(v, "files", func(c *yaml.Node) {
				f := File{Mode: 0o644, Line: c.Line}
				p.fields(c, "a file", fMap{
					"path": p.str(&f.Path, "path"), "validate": p.str(&f.Validate, "validate"),
					"mode": func(vv *yaml.Node) {
						if s, ok := p.scalar(vv, "mode"); ok {
							if n, err := strconv.ParseUint(s, 8, 32); err != nil || n > 0o777 {
								p.errAt(vv, "mode %q must be an octal file mode such as \"0644\"", s)
							} else {
								f.Mode = fs.FileMode(n)
							}
						}
					},
				})
				m.Files = append(m.Files, f)
			})
		},
		"steps": func(v *yaml.Node) {
			p.fields(v, "steps", fMap{
				"install":   func(vv *yaml.Node) { m.Steps.Install = p.stepList(vv, "steps.install") },
				"redeploy":  func(vv *yaml.Node) { m.Steps.Redeploy = p.stepList(vv, "steps.redeploy") },
				"uninstall": func(vv *yaml.Node) { m.Steps.Uninstall = p.stepList(vv, "steps.uninstall") },
			})
		},
		"endpoints": func(v *yaml.Node) {
			p.seq(v, "endpoints", func(c *yaml.Node) {
				e := Endpoint{Line: c.Line, Params: map[string]string{}}
				p.fields(c, "an endpoint", fMap{
					"key": p.str(&e.Key, "endpoint key"), "type": p.str(&e.Type, "endpoint type"), "host": p.str(&e.Host, "host"),
					"port": p.str(&e.Port, "port"), "credential": p.str(&e.Credential, "credential"),
					"address": func(vv *yaml.Node) {
						if s, ok := p.scalar(vv, "endpoint address"); ok {
							if n, err := strconv.Atoi(strings.TrimSpace(s)); err != nil || n < 1 {
								p.errAt(vv, "endpoint address must be a number of the server's addresses, 1 or more")
							} else {
								e.Address = n
							}
						}
					},
					"params": func(vv *yaml.Node) {
						p.mapNodes(vv, "endpoint params", func(pk, pv *yaml.Node) {
							if s, ok := p.scalar(pv, "param "+pk.Value); ok {
								e.Params[pk.Value] = s
							}
						})
					},
				})
				m.Endpoints = append(m.Endpoints, e)
			})
		},
		"checks": func(v *yaml.Node) {
			for _, s := range p.stepList(v, "checks") {
				m.Checks = append(m.Checks, Check(s))
			}
		},
		"proxy_test": func(v *yaml.Node) {
			p.fields(v, "proxy_test", fMap{"url": func(vv *yaml.Node) { u, _ := p.scalar(vv, "proxy_test.url"); m.ProxyTest = &ProxyTest{u, vv.Line} }})
		},
	})
}

func (p *parser) stepList(v *yaml.Node, what string) (out []Step) {
	i := 0
	p.seq(v, what, func(c *yaml.Node) {
		pos := fmt.Sprintf("%s[%d]", what, i)
		i++
		s := Step{Pos: pos, Line: c.Line, Args: map[string]any{}}
		readArgs := func(node *yaml.Node, label string) {
			p.mapNodes(node, label, func(k, vv *yaml.Node) {
				if sv, ok := p.scalar(vv, pos+" "+k.Value); ok {
					s.Args[k.Value] = sv
					if vv.Tag == "!!bool" {
						s.Args[k.Value] = sv == "true"
					} else if vv.Tag == "!!int" {
						if n, err := strconv.Atoi(sv); err == nil {
							s.Args[k.Value] = n
						}
					}
				}
			})
		}
		switch c.Kind {
		case yaml.ScalarNode:
			s.Kind = c.Value
		case yaml.MappingNode:
			if len(c.Content) == 0 {
				p.errAt(c, "%s is empty", pos)
				return
			}
			s.Kind = c.Content[0].Value
			if s.Kind == "run" {
				readArgs(c, pos)
				break
			}
			if len(c.Content) > 2 {
				p.errAt(c.Content[2], "%s: %q is a step of its own; put its fields in a mapping under %q", pos, c.Content[2].Value, s.Kind)
			}
			if val := c.Content[1]; val.Kind == yaml.MappingNode {
				readArgs(val, pos+" "+s.Kind)
			} else if val.Kind != yaml.ScalarNode || val.Tag != "!!null" {
				p.errAt(val, "%s: %q takes fields in a mapping", pos, s.Kind)
			}
		default:
			p.errAt(c, "%s must be a step name or a mapping", pos)
			return
		}
		out = append(out, s)
	})
	return out
}

func ValidPath(p string) error {
	switch {
	case p == "":
		return errors.New("the path is empty")
	case len(p) > 255:
		return errors.New("the path is longer than 255 bytes")
	case strings.HasPrefix(p, "/"):
		return errors.New("the path must be relative (no leading /)")
	case !pathChars.MatchString(p):
		return errors.New("the path may contain only letters, digits and . _ - /")
	case strings.HasSuffix(p, "/") || strings.Contains(p, "//"):
		return errors.New("the path has an empty part")
	}
	for _, part := range strings.Split(p, "/") {
		if part == ".." || part == "." {
			return fmt.Errorf("the path may not contain %q", part)
		}
	}
	return nil
}

func Verify(m *Manifest, files map[string][]byte) []finding.Finding {
	c := &parser{}
	checkKey := func(seen map[string]bool, key string, line int, re *regexp.Regexp, invalidFmt, dupFmt string) {
		if !re.MatchString(key) {
			c.err(line, invalidFmt, key)
		} else if seen[key] {
			c.err(line, dupFmt, key)
		}
		seen[key] = true
	}
	checkEnum := func(line int, prefix, what, val string, allowed []string) bool {
		if slices.Contains(allowed, val) {
			return true
		}
		c.err(line, "%s: unknown %s %q (one of %s)", prefix, what, val, strings.Join(allowed, ", "))
		return false
	}

	if strings.TrimSpace(m.Name) == "" {
		c.err(0, "name is required")
	}
	switch {
	case m.Dir == "":
		c.err(0, "dir is required: the directory the stack lives in on the server")
	case !strings.HasPrefix(m.Dir, "/"):
		c.err(0, "dir %q must be an absolute path", m.Dir)
	case m.Dir == "/" || strings.Trim(m.Dir, "/") == "":
		c.err(0, "dir may not be /")
	case !pathChars.MatchString(m.Dir) || slices.Contains(strings.Split(m.Dir, "/"), ".."):
		c.err(0, "dir %q may contain only letters, digits and . _ - / and no ..", m.Dir)
	}
	if !m.HasRequires {
		c.fs = append(c.fs, finding.Warnf("manifest", Name, 0, "requires is missing: say which operating systems and architectures the template supports"))
	}

	seen := map[string]bool{}
	for _, p := range m.Parameters {
		checkKey(seen, p.Key, p.Line, keyPattern, "parameter key %q must be lower case letters, digits and _ (starting with a letter)", "parameter %q is declared twice")
		if p.Type == "" {
			c.err(p.Line, "parameter %q has no type", p.Key)
		} else {
			checkEnum(p.Line, fmt.Sprintf("parameter %q", p.Key), "type", p.Type, ParameterTypes)
		}
		if p.Type == "choice" && len(p.Options) == 0 {
			c.err(p.Line, "parameter %q is a choice without options", p.Key)
		}
		if p.Required && p.Sample == nil && p.Default == nil {
			c.fs = append(c.fs, finding.Errorf("parameters", Name, p.Line, "required parameter %q has no sample or default value: give a sample value, validation renders the template with it", p.Key))
		}
	}

	seen = map[string]bool{}
	for _, g := range m.Generated {
		checkKey(seen, g.Key, g.Line, keyPattern, "generated key %q must be lower case letters, digits and _ (starting with a letter)", "generated value %q is declared twice")
		bound := func(name string, n, lo, hi int) {
			if n < lo || n > hi {
				c.err(g.Line, "generated %q: %s must be %d–%d", g.Key, name, lo, hi)
			}
		}
		switch g.Kind {
		case "uuid":
		case "hex":
			bound("length", g.Length, 4, 128)
		case "password":
			bound("length", g.Length, 8, 128)
		case "base64":
			bound("bytes", g.Bytes, 8, 96)
		default:
			checkEnum(g.Line, fmt.Sprintf("generated %q", g.Key), "kind", g.Kind, GeneratedKinds)
		}
	}

	declared := map[string]bool{Name: true}
	for _, f := range m.Files {
		if err := ValidPath(f.Path); err != nil {
			c.err(f.Line, "file %q: %v", f.Path, err)
			continue
		}
		if f.Path == Name {
			c.err(f.Line, "%s is the manifest and cannot be listed as a file", Name)
			continue
		}
		if declared[f.Path] {
			c.err(f.Line, "file %q is declared twice", f.Path)
		}
		declared[f.Path] = true
		if f.Validate != "" {
			checkEnum(f.Line, fmt.Sprintf("file %q", f.Path), "validator", f.Validate, Validators)
		}
		if files != nil {
			if _, ok := files[f.Path]; !ok {
				c.err(f.Line, "file %q is declared but not in the template", f.Path)
			}
		}
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if err := ValidPath(p); err != nil {
			c.fs = append(c.fs, finding.Errorf("manifest", p, 0, "%v", err))
		} else if !declared[p] {
			c.fs = append(c.fs, finding.Errorf("manifest", p, 0, "not declared in the manifest: add it to files or delete it"))
		}
	}

	checkStep := func(what string, st Step, args, req map[string][]string, kinds []string) {
		if !checkEnum(st.Line, st.Pos, what+" kind", st.Kind, kinds) {
			return
		}
		for k := range st.Args {
			if !slices.Contains(args[st.Kind], k) {
				c.err(st.Line, "%s: %s has no field %q", st.Pos, st.Kind, k)
			}
		}
		for _, k := range req[st.Kind] {
			if s, ok := st.Args[k].(string); !ok || strings.TrimSpace(s) == "" {
				c.err(st.Line, "%s: %s needs %s", st.Pos, st.Kind, k)
			}
		}
		if t, ok := st.Args["timeout"].(string); ok && !strings.Contains(t, "{{") {
			if d, err := time.ParseDuration(t); err != nil || d <= 0 {
				c.err(st.Line, "%s: timeout %q is not a duration such as 5m", st.Pos, t)
			}
		}
		if v, ok := st.Args["status"]; ok {
			if n, isInt := v.(int); (!isInt || n < 100 || n > 599) && !strings.Contains(fmt.Sprint(v), "{{") {
				c.err(st.Line, "%s: status %v is not an HTTP status", st.Pos, v)
			}
		}
		for _, k := range []string{"pull", "volumes"} {
			if v, ok := st.Args[k]; ok {
				if _, isBool := v.(bool); !isBool {
					c.err(st.Line, "%s: %s must be true or false", st.Pos, k)
				}
			}
		}
		if cmd, ok := st.Args["run"].(string); ok {
			if first := strings.Fields(cmd); len(first) > 0 && strings.HasPrefix(first[0], "./") {
				if target := strings.TrimPrefix(first[0], "./"); !slices.ContainsFunc(m.Files, func(f File) bool { return f.Path == target }) {
					c.err(st.Line, "%s: %s is not among the files", st.Pos, first[0])
				}
			}
		}
	}
	checkOrder := func(list string, steps []Step, first ...string) {
		ord := [...]string{"first", "second"}
		for i, st := range steps {
			if i < len(first) && st.Kind != first[i] {
				c.err(st.Line, "%s: %s must be the %s %s step", st.Pos, first[i], ord[i], list)
			} else if i >= len(first) && (st.Kind == "base-bootstrap" || st.Kind == "upload-files") {
				c.err(st.Line, "%s: %s may only be at the start of %s", st.Pos, st.Kind, list)
			}
		}
		if len(steps) < len(first) && len(steps) > 0 {
			c.err(steps[len(steps)-1].Line, "steps.%s must start with %s", list, strings.Join(first, ", "))
		}
	}

	s := m.Steps
	if len(s.Install) == 0 {
		c.err(0, "steps.install is required")
	}
	if len(s.Redeploy) == 0 {
		c.err(0, "steps.redeploy is required")
	}
	for _, list := range [3][]Step{s.Install, s.Redeploy, s.Uninstall} {
		for _, st := range list {
			checkStep("step", st, stepArgs, requiredStepArgs, StepKinds)
		}
	}
	checkOrder("install", s.Install, "base-bootstrap", "upload-files")
	checkOrder("redeploy", s.Redeploy, "upload-files")
	for _, st := range s.Uninstall {
		if st.Kind == "base-bootstrap" || st.Kind == "upload-files" {
			c.err(st.Line, "%s: %s cannot be in uninstall", st.Pos, st.Kind)
		}
	}

	seen = map[string]bool{}
	for _, e := range m.Endpoints {
		checkKey(seen, e.Key, e.Line, endpointKeyExpr, "endpoint key %q must be lower case letters, digits, _ and - (starting with a letter)", "endpoint key %q is used twice")
		checkEnum(e.Line, fmt.Sprintf("endpoint %q", e.Key), "type", e.Type, EndpointTypes)
		if strings.TrimSpace(e.Host) == "" && e.Address == 0 {
			c.err(e.Line, "endpoint %q needs a host, or an address to take it from", e.Key)
		}
		if strings.TrimSpace(e.Port) == "" {
			c.err(e.Line, "endpoint %q needs a port", e.Key)
		}
	}
	for _, ch := range m.Checks {
		checkStep("check", Step(ch), checkArgs, requiredCheckArgs, CheckKinds)
	}
	if m.ProxyTest != nil && strings.TrimSpace(m.ProxyTest.URL) == "" {
		c.err(m.ProxyTest.Line, "proxy_test.url is empty")
	}
	return c.fs
}
