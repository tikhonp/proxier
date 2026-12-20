// Package manifest parses and validates template manifest.yaml files.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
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
		Line                   int `yaml:"-"`
	}
	Generated struct {
		Key, Kind, Prefix string
		Length, Bytes     int
		Line              int `yaml:"-"`
		Rotate            bool
	}
	File struct {
		Path, Validate string
		Mode           fs.FileMode
		Line           int `yaml:"-"`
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
		Line                              int `yaml:"-"`
	}
	ProxyTest struct {
		URL  string
		Line int `yaml:"-"`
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

func yamlErrFindings(err error) (out []finding.Finding) {
	msgs := []string{strings.TrimPrefix(err.Error(), "yaml: ")}
	if te, ok := errors.AsType[*yaml.TypeError](err); ok && len(te.Errors) > 0 {
		msgs = te.Errors
	}
	for _, msg := range msgs {
		line := 0
		if m := yamlLine.FindStringSubmatch(msg); m != nil {
			line, _ = strconv.Atoi(m[1])
		}
		out = append(out, finding.Errorf("manifest", Name, line, "%s", msg))
	}
	return out
}

func Parse(b []byte) (*Manifest, []finding.Finding) {
	var doc yaml.Node
	if err := yaml.Unmarshal(b, &doc); err != nil {
		return nil, yamlErrFindings(err)
	}
	if doc.Kind == 0 || len(doc.Content) == 0 {
		return &Manifest{}, []finding.Finding{finding.Errorf("manifest", Name, 0, "the manifest is empty")}
	}
	root := doc.Content[0]
	if root.Kind != yaml.MappingNode {
		return &Manifest{}, []finding.Finding{finding.Errorf("manifest", Name, root.Line, "the manifest must be a mapping")}
	}
	var raw struct {
		Name, Description, Dir string
		Requires               *Requires
		Ports                  []yaml.Node
		Parameters             []struct {
			Key, Label, Type, Help string
			Required, Secret       yaml.Node
			Default, Sample        *string
			Options                []string
		}
		Generated []struct {
			Key, Kind, Prefix     string
			Length, Bytes, Rotate yaml.Node
		}
		Files []struct {
			Path, Validate string
			Mode           yaml.Node
		}
		Steps     struct{ Install, Redeploy, Uninstall []yaml.Node }
		Endpoints []struct {
			Key, Type, Host, Port, Credential string
			Params                            map[string]string
			Address                           yaml.Node
		}
		Checks    []yaml.Node
		ProxyTest *ProxyTest `yaml:"proxy_test"`
	}
	dec := yaml.NewDecoder(bytes.NewReader(b))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil && !errors.Is(err, io.EOF) {
		return nil, yamlErrFindings(err)
	}
	m := &Manifest{
		Name: raw.Name, Description: raw.Description, Dir: raw.Dir,
		HasRequires: raw.Requires != nil, ProxyTest: raw.ProxyTest,
	}
	if raw.Requires != nil {
		m.Requires = *raw.Requires
	}
	var findings []finding.Finding
	addErr := func(line int, f string, a ...any) {
		findings = append(findings, finding.Errorf("manifest", Name, line, f, a...))
	}

	seqLines := map[string][]int{}
	for i := 0; i+1 < len(root.Content); i += 2 {
		k, v := root.Content[i].Value, root.Content[i+1]
		if v.Kind == yaml.SequenceNode {
			for _, c := range v.Content {
				seqLines[k] = append(seqLines[k], c.Line)
			}
		} else if k == "proxy_test" && m.ProxyTest != nil && len(v.Content) >= 2 {
			m.ProxyTest.Line = v.Content[1].Line
		}
	}
	lineAt := func(k string, i int) int {
		if ls := seqLines[k]; i < len(ls) {
			return ls[i]
		}
		return 0
	}
	parseBool := func(n yaml.Node, what string) bool {
		if n.Kind == 0 {
			return false
		}
		if n.Kind != yaml.ScalarNode {
			addErr(n.Line, "%s must be a single value", what)
		} else if n.Value == "true" || n.Value == "false" {
			return n.Value == "true"
		} else {
			addErr(n.Line, "%s must be true or false", what)
		}
		return false
	}
	parseInt := func(n yaml.Node, what string) int {
		if n.Kind == 0 {
			return 0
		}
		if n.Kind != yaml.ScalarNode {
			addErr(n.Line, "%s must be a single value", what)
		} else if v, err := strconv.Atoi(n.Value); err == nil {
			return v
		} else {
			addErr(n.Line, "%s must be a whole number", what)
		}
		return 0
	}
	for i, rp := range raw.Parameters {
		m.Parameters = append(m.Parameters, Parameter{
			rp.Key, rp.Label, rp.Type, rp.Help,
			parseBool(rp.Required, "required"), parseBool(rp.Secret, "secret"),
			rp.Default, rp.Sample, rp.Options, lineAt("parameters", i),
		})
	}
	for i, rg := range raw.Generated {
		m.Generated = append(m.Generated, Generated{
			rg.Key, rg.Kind, rg.Prefix,
			parseInt(rg.Length, "length"), parseInt(rg.Bytes, "bytes"),
			lineAt("generated", i), parseBool(rg.Rotate, "rotate"),
		})
	}
	for _, c := range raw.Ports {
		if num, proto, ok := strings.Cut(c.Value, "/"); c.Kind != yaml.ScalarNode {
			addErr(c.Line, "a port must be a single value")
		} else if n, err := strconv.Atoi(num); !ok || err != nil || n < 1 || n > 65535 || (proto != "tcp" && proto != "udp") {
			addErr(c.Line, "port %q must look like 443/tcp (1–65535, tcp or udp)", c.Value)
		} else {
			m.Ports = append(m.Ports, Port{n, c.Line, proto})
		}
	}
	for i, rf := range raw.Files {
		f := File{rf.Path, rf.Validate, 0o644, lineAt("files", i)}
		if rf.Mode.Kind != 0 {
			if n, err := strconv.ParseUint(rf.Mode.Value, 8, 32); rf.Mode.Kind != yaml.ScalarNode || err != nil || n > 0o777 {
				addErr(rf.Mode.Line, "mode %q must be an octal file mode such as \"0644\"", rf.Mode.Value)
			} else {
				f.Mode = fs.FileMode(n)
			}
		}
		m.Files = append(m.Files, f)
	}
	for i, re := range raw.Endpoints {
		if re.Params == nil {
			re.Params = map[string]string{}
		}
		e := Endpoint{re.Key, re.Type, re.Host, re.Port, re.Credential, re.Params, 0, lineAt("endpoints", i)}
		if re.Address.Kind != 0 {
			if n, err := strconv.Atoi(strings.TrimSpace(re.Address.Value)); re.Address.Kind != yaml.ScalarNode || err != nil || n < 1 {
				addErr(re.Address.Line, "endpoint address must be a number of the server's addresses, 1 or more")
			} else {
				e.Address = n
			}
		}
		m.Endpoints = append(m.Endpoints, e)
	}
	m.Steps = Steps{
		parseSteps(raw.Steps.Install, "steps.install", addErr),
		parseSteps(raw.Steps.Redeploy, "steps.redeploy", addErr),
		parseSteps(raw.Steps.Uninstall, "steps.uninstall", addErr),
	}
	m.Checks = parseSteps(raw.Checks, "checks", addErr)
	return m, findings
}

func parseSteps(nodes []yaml.Node, what string, addErr func(int, string, ...any)) (out []Step) {
	for i, c := range nodes {
		pos := fmt.Sprintf("%s[%d]", what, i)
		s := Step{Pos: pos, Line: c.Line, Args: map[string]any{}}
		readArgs := func(node *yaml.Node, scope string) {
			seen := map[string]bool{}
			for j := 0; j+1 < len(node.Content); j += 2 {
				k, vv := node.Content[j], node.Content[j+1]
				if seen[k.Value] {
					addErr(k.Line, "%s: %q is given twice", scope, k.Value)
					continue
				}
				seen[k.Value] = true
				if vv.Kind != yaml.ScalarNode {
					addErr(vv.Line, "%s %s must be a single value", pos, k.Value)
					continue
				}
				s.Args[k.Value] = vv.Value
				switch vv.Tag {
				case "!!bool":
					s.Args[k.Value] = vv.Value == "true"
				case "!!int":
					if n, err := strconv.Atoi(vv.Value); err == nil {
						s.Args[k.Value] = n
					}
				}
			}
		}
		switch c.Kind {
		case yaml.ScalarNode:
			s.Kind = c.Value
		case yaml.MappingNode:
			if len(c.Content) == 0 {
				addErr(c.Line, "%s is empty", pos)
				continue
			}
			if s.Kind = c.Content[0].Value; s.Kind == "run" {
				readArgs(&c, pos)
				break
			}
			if len(c.Content) > 2 {
				addErr(c.Content[2].Line, "%s: %q is a step of its own; put its fields in a mapping under %q", pos, c.Content[2].Value, s.Kind)
			}
			if val := c.Content[1]; val.Kind == yaml.MappingNode {
				readArgs(val, pos+" "+s.Kind)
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

	declared := map[string]bool{Name: true}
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
		} else if !declared[p] {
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
