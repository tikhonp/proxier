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
		Key, Kind, Prefix string
		Length, Bytes     int
		Line              int
		Rotate            bool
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
	Check    = Step
	Endpoint struct {
		Key, Type, Host, Port, Credential string
		Params                            map[string]string
		Address                           int
		Line                              int
	}
	ProxyTest struct {
		URL  string
		Line int
	}
	argSpec struct{ args, req []string }
)

var (
	stepSpecs = map[string]argSpec{
		"base-bootstrap": {}, "upload-files": {}, "run": {[]string{"run", "timeout"}, []string{"run"}},
		"compose-up": {[]string{"pull"}, nil}, "compose-down": {[]string{"volumes"}, nil},
		"wait-http": {[]string{"url", "resolve", "status", "timeout"}, []string{"url"}},
	}
	checkSpecs = map[string]argSpec{
		"compose-running": {}, "disk-free": {}, "http-local": {[]string{"url", "status"}, []string{"url"}},
		"cert-expiry": {[]string{"file"}, []string{"file"}}, "run": {[]string{"run", "timeout"}, []string{"run"}},
	}
	genKinds        = []string{"uuid", "hex", "base64", "password"}
	paramTypes      = []string{"string", "email", "int", "bool", "choice", "text"}
	validators      = []string{"xray", "compose", "nginx", "json", "yaml", "shell"}
	endpointTypes   = []string{"vless-xhttp-tls"}
	yamlLine        = regexp.MustCompile(`line (\d+)`)
	keyPattern      = regexp.MustCompile(`^[a-z][a-z0-9_]{0,39}$`)
	endpointKeyExpr = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,39}$`)
	pathChars       = regexp.MustCompile(`^[A-Za-z0-9._/-]+$`)
)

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
	var findings []finding.Finding
	addErr := func(line int, f string, a ...any) {
		findings = append(findings, finding.Errorf("manifest", Name, line, f, a...))
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		addErr(root.Line, "the manifest must be a mapping")
		return m, findings
	}

	pairs := func(n *yaml.Node, what string, fn func(k, v *yaml.Node)) {
		if n.Kind != yaml.MappingNode {
			addErr(n.Line, "%s must be a mapping", what)
			return
		}
		seen := map[string]bool{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			k, v := n.Content[i], n.Content[i+1]
			if seen[k.Value] {
				addErr(k.Line, "%s: %q is given twice", what, k.Value)
			} else {
				seen[k.Value] = true
				fn(k, v)
			}
		}
	}
	scalar := func(n *yaml.Node, what string) (string, bool) {
		if n.Kind != yaml.ScalarNode {
			addErr(n.Line, "%s must be a single value", what)
			return "", false
		}
		return n.Value, true
	}
	seq := func(n *yaml.Node, what string) []*yaml.Node {
		if n.Kind != yaml.SequenceNode {
			addErr(n.Line, "%s must be a list", what)
			return nil
		}
		return n.Content
	}
	strList := func(n *yaml.Node, what string) (out []string) {
		for _, c := range seq(n, what) {
			if s, ok := scalar(c, what); ok {
				out = append(out, s)
			}
		}
		return out
	}
	parseBool := func(n *yaml.Node, what string) bool {
		if s, ok := scalar(n, what); !ok {
			return false
		} else if s == "true" || s == "false" {
			return s == "true"
		}
		addErr(n.Line, "%s must be true or false", what)
		return false
	}
	parseInt := func(n *yaml.Node, what string) int {
		s, ok := scalar(n, what)
		if !ok {
			return 0
		}
		v, err := strconv.Atoi(s)
		if err != nil {
			addErr(n.Line, "%s must be a whole number", what)
		}
		return v
	}
	decode := func(n *yaml.Node, what string, spec map[string]any) {
		pairs(n, what, func(k, v *yaml.Node) {
			t, ok := spec[k.Value]
			if !ok {
				addErr(k.Line, "%s: unknown field %q", what, k.Value)
				return
			}
			switch d := t.(type) {
			case *string:
				*d, _ = scalar(v, k.Value)
			case **string:
				if s, ok := scalar(v, k.Value); ok {
					*d = &s
				}
			case *bool:
				*d = parseBool(v, k.Value)
			case *int:
				*d = parseInt(v, k.Value)
			case *[]string:
				*d = strList(v, k.Value)
			case func(*yaml.Node):
				d(v)
			}
		})
	}
	parseSteps := func(v *yaml.Node, what string) (out []Step) {
		readArgs := func(n *yaml.Node, scope, pos string, args map[string]any) {
			pairs(n, scope, func(k, vv *yaml.Node) {
				s, ok := scalar(vv, pos+" "+k.Value)
				if !ok {
					return
				}
				args[k.Value] = s
				switch vv.Tag {
				case "!!bool":
					args[k.Value] = s == "true"
				case "!!int":
					if n, err := strconv.Atoi(s); err == nil {
						args[k.Value] = n
					}
				}
			})
		}
		for i, c := range seq(v, what) {
			pos := fmt.Sprintf("%s[%d]", what, i)
			s := Step{Pos: pos, Line: c.Line, Args: map[string]any{}}
			switch c.Kind {
			case yaml.ScalarNode:
				s.Kind = c.Value
			case yaml.MappingNode:
				if len(c.Content) == 0 {
					addErr(c.Line, "%s is empty", pos)
					continue
				}
				if s.Kind = c.Content[0].Value; s.Kind == "run" {
					readArgs(c, pos, pos, s.Args)
					break
				}
				if len(c.Content) > 2 {
					addErr(c.Content[2].Line, "%s: %q is a step of its own; put its fields in a mapping under %q", pos, c.Content[2].Value, s.Kind)
				}
				if val := c.Content[1]; val.Kind == yaml.MappingNode {
					readArgs(val, pos+" "+s.Kind, pos, s.Args)
				} else if val.Kind != yaml.ScalarNode || val.Tag != "!!null" {
					addErr(val.Line, "%s: %q takes fields in a mapping", pos, s.Kind)
				}
			default:
				addErr(c.Line, "%s must be a step name or a mapping", pos)
				continue
			}
			out = append(out, s)
		}
		return out
	}

	decode(root, "the manifest", map[string]any{
		"name": &m.Name, "description": &m.Description, "dir": &m.Dir,
		"requires": func(v *yaml.Node) {
			m.HasRequires = true
			decode(v, "requires", map[string]any{
				"os":   func(vv *yaml.Node) { m.Requires.OS = strList(vv, "requires.os") },
				"arch": func(vv *yaml.Node) { m.Requires.Arch = strList(vv, "requires.arch") },
			})
		},
		"ports": func(v *yaml.Node) {
			for _, c := range seq(v, "ports") {
				if s, ok := scalar(c, "a port"); ok {
					num, proto, found := strings.Cut(s, "/")
					if n, err := strconv.Atoi(num); !found || err != nil || n < 1 || n > 65535 || (proto != "tcp" && proto != "udp") {
						addErr(c.Line, "port %q must look like 443/tcp (1–65535, tcp or udp)", s)
					} else {
						m.Ports = append(m.Ports, Port{n, c.Line, proto})
					}
				}
			}
		},
		"parameters": func(v *yaml.Node) {
			for _, c := range seq(v, "parameters") {
				par := Parameter{Line: c.Line}
				decode(c, "a parameter", map[string]any{
					"key": func(vv *yaml.Node) { par.Key, _ = scalar(vv, "parameter key") }, "label": &par.Label, "type": &par.Type,
					"help": &par.Help, "required": &par.Required, "secret": &par.Secret, "default": &par.Default, "sample": &par.Sample, "options": &par.Options,
				})
				m.Parameters = append(m.Parameters, par)
			}
		},
		"generated": func(v *yaml.Node) {
			for _, c := range seq(v, "generated") {
				g := Generated{Line: c.Line}
				decode(c, "a generated value", map[string]any{
					"key": func(vv *yaml.Node) { g.Key, _ = scalar(vv, "generated key") }, "kind": &g.Kind, "prefix": &g.Prefix,
					"length": &g.Length, "bytes": &g.Bytes, "rotate": &g.Rotate,
				})
				m.Generated = append(m.Generated, g)
			}
		},
		"files": func(v *yaml.Node) {
			for _, c := range seq(v, "files") {
				f := File{Mode: 0o644, Line: c.Line}
				decode(c, "a file", map[string]any{
					"path": &f.Path, "validate": &f.Validate,
					"mode": func(vv *yaml.Node) {
						if s, ok := scalar(vv, "mode"); ok {
							if n, err := strconv.ParseUint(s, 8, 32); err != nil || n > 0o777 {
								addErr(vv.Line, "mode %q must be an octal file mode such as \"0644\"", s)
							} else {
								f.Mode = fs.FileMode(n)
							}
						}
					},
				})
				m.Files = append(m.Files, f)
			}
		},
		"steps": func(v *yaml.Node) {
			decode(v, "steps", map[string]any{
				"install":   func(vv *yaml.Node) { m.Steps.Install = parseSteps(vv, "steps.install") },
				"redeploy":  func(vv *yaml.Node) { m.Steps.Redeploy = parseSteps(vv, "steps.redeploy") },
				"uninstall": func(vv *yaml.Node) { m.Steps.Uninstall = parseSteps(vv, "steps.uninstall") },
			})
		},
		"endpoints": func(v *yaml.Node) {
			for _, c := range seq(v, "endpoints") {
				e := Endpoint{Line: c.Line, Params: map[string]string{}}
				decode(c, "an endpoint", map[string]any{
					"key": func(vv *yaml.Node) { e.Key, _ = scalar(vv, "endpoint key") }, "type": func(vv *yaml.Node) { e.Type, _ = scalar(vv, "endpoint type") },
					"host": &e.Host, "port": &e.Port, "credential": &e.Credential,
					"address": func(vv *yaml.Node) {
						if s, ok := scalar(vv, "endpoint address"); ok {
							if n, err := strconv.Atoi(strings.TrimSpace(s)); err != nil || n < 1 {
								addErr(vv.Line, "endpoint address must be a number of the server's addresses, 1 or more")
							} else {
								e.Address = n
							}
						}
					},
					"params": func(vv *yaml.Node) {
						pairs(vv, "endpoint params", func(pk, pv *yaml.Node) {
							if s, ok := scalar(pv, "param "+pk.Value); ok {
								e.Params[pk.Value] = s
							}
						})
					},
				})
				m.Endpoints = append(m.Endpoints, e)
			}
		},
		"checks": func(v *yaml.Node) { m.Checks = parseSteps(v, "checks") },
		"proxy_test": func(v *yaml.Node) {
			decode(v, "proxy_test", map[string]any{
				"url": func(vv *yaml.Node) {
					u, _ := scalar(vv, "proxy_test.url")
					m.ProxyTest = &ProxyTest{URL: u, Line: vv.Line}
				},
			})
		},
	})
	return m, findings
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
	for part := range strings.SplitSeq(p, "/") {
		if part == ".." || part == "." {
			return fmt.Errorf("the path may not contain %q", part)
		}
	}
	return nil
}

func Verify(m *Manifest, files map[string][]byte) (out []finding.Finding) {
	err := func(line int, f string, a ...any) { out = append(out, finding.Errorf("manifest", Name, line, f, a...)) }
	checkKey := func(seen map[string]bool, key string, line int, re *regexp.Regexp, invalidFmt, dupFmt string) {
		if !re.MatchString(key) {
			err(line, invalidFmt, key)
		} else if seen[key] {
			err(line, dupFmt, key)
		}
		seen[key] = true
	}
	checkEnum := func(line int, prefix, what, val string, allowed []string) {
		if !slices.Contains(allowed, val) {
			err(line, "%s: unknown %s %q (one of %s)", prefix, what, val, strings.Join(allowed, ", "))
		}
	}

	if strings.TrimSpace(m.Name) == "" {
		err(0, "name is required")
	}
	switch {
	case m.Dir == "":
		err(0, "dir is required: the directory the stack lives in on the server")
	case !strings.HasPrefix(m.Dir, "/"):
		err(0, "dir %q must be an absolute path", m.Dir)
	case strings.Trim(m.Dir, "/") == "":
		err(0, "dir may not be /")
	case !pathChars.MatchString(m.Dir) || slices.Contains(strings.Split(m.Dir, "/"), ".."):
		err(0, "dir %q may contain only letters, digits and . _ - / and no ..", m.Dir)
	}
	if !m.HasRequires {
		out = append(out, finding.Warnf("manifest", Name, 0, "requires is missing: say which operating systems and architectures the template supports"))
	}

	seen := map[string]bool{}
	for _, p := range m.Parameters {
		checkKey(seen, p.Key, p.Line, keyPattern, "parameter key %q must be lower case letters, digits and _ (starting with a letter)", "parameter %q is declared twice")
		if p.Type == "" {
			err(p.Line, "parameter %q has no type", p.Key)
		} else {
			checkEnum(p.Line, fmt.Sprintf("parameter %q", p.Key), "type", p.Type, paramTypes)
		}
		if p.Type == "choice" && len(p.Options) == 0 {
			err(p.Line, "parameter %q is a choice without options", p.Key)
		}
		if p.Required && p.Sample == nil && p.Default == nil {
			out = append(out, finding.Errorf("parameters", Name, p.Line, "required parameter %q has no sample or default value: give a sample value, validation renders the template with it", p.Key))
		}
	}
	seen = map[string]bool{}
	for _, g := range m.Generated {
		checkKey(seen, g.Key, g.Line, keyPattern, "generated key %q must be lower case letters, digits and _ (starting with a letter)", "generated value %q is declared twice")
		if b, ok := map[string]struct {
			name        string
			val, lo, hi int
		}{"hex": {"length", g.Length, 4, 128}, "password": {"length", g.Length, 8, 128}, "base64": {"bytes", g.Bytes, 8, 96}}[g.Kind]; ok {
			if b.val < b.lo || b.val > b.hi {
				err(g.Line, "generated %q: %s must be %d–%d", g.Key, b.name, b.lo, b.hi)
			}
		} else if g.Kind != "uuid" {
			checkEnum(g.Line, fmt.Sprintf("generated %q", g.Key), "kind", g.Kind, genKinds)
		}
	}

	declared := map[string]bool{}
	for _, f := range m.Files {
		if perr := ValidPath(f.Path); perr != nil {
			err(f.Line, "file %q: %v", f.Path, perr)
			continue
		}
		if f.Path == Name {
			err(f.Line, "%s is the manifest and cannot be listed as a file", Name)
			continue
		}
		if declared[f.Path] {
			err(f.Line, "file %q is declared twice", f.Path)
		}
		declared[f.Path] = true
		if f.Validate != "" {
			checkEnum(f.Line, fmt.Sprintf("file %q", f.Path), "validator", f.Validate, validators)
		}
		if files != nil {
			if _, ok := files[f.Path]; !ok {
				err(f.Line, "file %q is declared but not in the template", f.Path)
			}
		}
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if perr := ValidPath(p); perr != nil {
			out = append(out, finding.Errorf("manifest", p, 0, "%v", perr))
		} else if p != Name && !declared[p] {
			out = append(out, finding.Errorf("manifest", p, 0, "not declared in the manifest: add it to files or delete it"))
		}
	}

	checkStep := func(what string, st Step, specs map[string]argSpec) {
		sp, ok := specs[st.Kind]
		if !ok {
			err(st.Line, "%s: unknown %s kind %q (one of %s)", st.Pos, what, st.Kind, strings.Join(slices.Sorted(maps.Keys(specs)), ", "))
			return
		}
		for k := range st.Args {
			if !slices.Contains(sp.args, k) {
				err(st.Line, "%s: %s has no field %q", st.Pos, st.Kind, k)
			}
		}
		for _, k := range sp.req {
			if s, ok := st.Args[k].(string); !ok || strings.TrimSpace(s) == "" {
				err(st.Line, "%s: %s needs %s", st.Pos, st.Kind, k)
			}
		}
		if t, ok := st.Args["timeout"].(string); ok && !strings.Contains(t, "{{") {
			if d, derr := time.ParseDuration(t); derr != nil || d <= 0 {
				err(st.Line, "%s: timeout %q is not a duration such as 5m", st.Pos, t)
			}
		}
		if v, ok := st.Args["status"]; ok {
			if n, isInt := v.(int); (!isInt || n < 100 || n > 599) && !strings.Contains(fmt.Sprint(v), "{{") {
				err(st.Line, "%s: status %v is not an HTTP status", st.Pos, v)
			}
		}
		for _, k := range []string{"pull", "volumes"} {
			if v, ok := st.Args[k]; ok {
				if _, isBool := v.(bool); !isBool {
					err(st.Line, "%s: %s must be true or false", st.Pos, k)
				}
			}
		}
		if cmd, ok := st.Args["run"].(string); ok {
			if f := strings.Fields(cmd); len(f) > 0 && strings.HasPrefix(f[0], "./") && !declared[strings.TrimPrefix(f[0], "./")] {
				err(st.Line, "%s: %s is not among the files", st.Pos, f[0])
			}
		}
	}
	checkList := func(list string, steps []Step, first ...string) {
		ord := [...]string{"first", "second"}
		if len(steps) == 0 && len(first) > 0 {
			err(0, "steps.%s is required", list)
		}
		for i, st := range steps {
			checkStep("step", st, stepSpecs)
			if i < len(first) && st.Kind != first[i] {
				err(st.Line, "%s: %s must be the %s %s step", st.Pos, first[i], ord[i], list)
			} else if i >= len(first) && (st.Kind == "base-bootstrap" || st.Kind == "upload-files") {
				if len(first) == 0 {
					err(st.Line, "%s: %s cannot be in %s", st.Pos, st.Kind, list)
				} else {
					err(st.Line, "%s: %s may only be at the start of %s", st.Pos, st.Kind, list)
				}
			}
		}
		if len(steps) < len(first) && len(steps) > 0 {
			err(steps[len(steps)-1].Line, "steps.%s must start with %s", list, strings.Join(first, ", "))
		}
	}
	checkList("install", m.Steps.Install, "base-bootstrap", "upload-files")
	checkList("redeploy", m.Steps.Redeploy, "upload-files")
	checkList("uninstall", m.Steps.Uninstall)

	seen = map[string]bool{}
	for _, e := range m.Endpoints {
		checkKey(seen, e.Key, e.Line, endpointKeyExpr, "endpoint key %q must be lower case letters, digits, _ and - (starting with a letter)", "endpoint key %q is used twice")
		checkEnum(e.Line, fmt.Sprintf("endpoint %q", e.Key), "type", e.Type, endpointTypes)
		if strings.TrimSpace(e.Host) == "" && e.Address == 0 {
			err(e.Line, "endpoint %q needs a host, or an address to take it from", e.Key)
		}
		if strings.TrimSpace(e.Port) == "" {
			err(e.Line, "endpoint %q needs a port", e.Key)
		}
	}
	for _, ch := range m.Checks {
		checkStep("check", ch, checkSpecs)
	}
	if m.ProxyTest != nil && strings.TrimSpace(m.ProxyTest.URL) == "" {
		err(m.ProxyTest.Line, "proxy_test.url is empty")
	}
	return out
}
