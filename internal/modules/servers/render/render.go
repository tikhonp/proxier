// Package render renders template manifests and files with Go templates.
package render

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/mail"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/template"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/gen"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
)

const (
	SharedClient       = "shared"
	sampleUUID         = "00000000-0000-4000-8000-000000000000"
	maxSampleAddresses = 200
)

type (
	Country  struct{ Code, Name, Flag string }
	Location struct{ Code, Name, Country string }
	Server   struct {
		Name                              string
		Number                            int
		Country                           Country
		Location                          Location
		IP, SSHIP                         string
		SSHPort                           int
		ManagementHostname, ProxyHostname string
	}
	Address struct {
		IP, Hostname string
		Number       int
		Primary      bool
	}
	Client   struct{ ID, Name string }
	Template struct {
		Slug    string
		Version int
	}
	Context struct {
		Server    Server
		Addresses []Address
		Address   *Address
		Params    map[string]any
		Gen       map[string]string
		Clients   []Client
		Template  Template
	}
	Rendered struct {
		Files                        []RenderedFile
		Install, Redeploy, Uninstall []manifest.Step
		Endpoints                    []RenderedEndpoint
		Checks                       []manifest.Check
		ProxyTestURL                 string
	}
	RenderedFile struct {
		Path    string
		Mode    fs.FileMode
		Content []byte
	}
	RenderedEndpoint struct {
		Key, Type, Host, Credential string
		Port                        int
		Params                      map[string]string
	}
)

var (
	hostLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	errLine   = regexp.MustCompile(`^template: (.+?):(\d+)(?::\d+)?: (.*)$`)
)

func (f RenderedFile) Describe() string { return fmt.Sprintf("%s (%04o)", f.Path, f.Mode) }

func Where(code, prefix string) (Country, Location) {
	name := country.Name(code, "en")
	return Country{code, name, country.Flag(code)}, Location{prefix, name, code}
}

func SampleContext(m *manifest.Manifest, slug string, genValues map[string]string) Context {
	params := map[string]any{}
	for _, p := range m.Parameters {
		raw := ""
		if p.Sample != nil {
			raw = *p.Sample
		} else if p.Default != nil {
			raw = *p.Default
		}
		params[p.Key] = ParamValue(p, raw)
	}
	all, _, err := gen.Ensure(m.Generated, genValues)
	if err != nil {
		all = maps.Clone(genValues)
		if all == nil {
			all = map[string]string{}
		}
	}
	n := 2
	for _, e := range m.Endpoints {
		n = max(n, min(e.Address, maxSampleAddresses))
	}
	addrs := make([]Address, 0, n)
	for i := 1; i <= n; i++ {
		host := "xx-1.hosts.example.invalid"
		if i == 2 {
			host = "xx-1-alt.hosts.example.invalid"
		} else if i > 2 {
			host = fmt.Sprintf("xx-1-alt%d.hosts.example.invalid", i)
		}
		addrs = append(addrs, Address{IP: fmt.Sprintf("192.0.2.%d", 9+i), Hostname: host, Number: i, Primary: i == 1})
	}
	c := Context{
		Server: Server{
			Name: "xx-1", Number: 1, IP: "192.0.2.10", SSHIP: "192.0.2.10", SSHPort: 22,
			Country: Country{Code: "XX", Name: "Sample"}, Location: Location{Code: "xx", Name: "Sample", Country: "XX"},
			ManagementHostname: "xx-1.hosts.example.invalid", ProxyHostname: "xx-1.hosts.example.invalid",
		},
		Addresses: addrs, Params: params, Gen: all, Template: Template{Slug: slug},
	}
	if !slices.ContainsFunc(m.Endpoints, func(e manifest.Endpoint) bool { return strings.TrimSpace(e.Credential) != "" }) {
		id := sampleUUID
		if v, ok := all["client_uuid"]; ok {
			id = v
		} else if u, err := uuid.NewRandom(); err == nil {
			id = u.String()
		}
		c.Clients = []Client{{ID: id, Name: SharedClient}}
	}
	return c
}

func ParamValue(p manifest.Parameter, raw string) any {
	switch p.Type {
	case "int":
		n, _ := strconv.ParseInt(raw, 10, 64)
		return n
	case "bool":
		return raw == "true"
	}
	return raw
}

func ParamProblem(p manifest.Parameter, raw string) string {
	switch p.Type {
	case "email":
		if strings.ContainsAny(raw, `'"$`+"`"+`\ `) || strings.ContainsFunc(raw, func(r rune) bool { return r < 0x20 }) {
			return "servers.err.param_email"
		}
		if a, err := mail.ParseAddress(raw); err != nil || a.Address != raw || a.Name != "" {
			return "servers.err.param_email"
		}
	case "int":
		if _, err := strconv.ParseInt(raw, 10, 64); err != nil {
			return "servers.err.param_int"
		}
	case "bool":
		if raw != "true" && raw != "false" {
			return "servers.err.param_bool"
		}
	case "choice":
		if !slices.Contains(p.Options, raw) {
			return "servers.err.param_choice"
		}
	case "text":
		if utf8.RuneCountInString(raw) > 10000 {
			return "servers.err.param_long"
		}
	default:
		if utf8.RuneCountInString(raw) > 1000 {
			return "servers.err.param_long"
		}
	}
	return ""
}

func Hostname(pattern, prefix string, number int) (string, error) {
	if (!strings.Contains(pattern, "{country}") && !strings.Contains(pattern, "{location}")) || !strings.Contains(pattern, "{number}") {
		return "", errors.New("the pattern must contain {country} and {number}")
	}
	h := strings.NewReplacer("{country}", prefix, "{location}", prefix, "{number}", strconv.Itoa(number)).Replace(pattern)
	return h, ValidHostname(h)
}

func ValidHostname(h string) error {
	if len(h) > 253 {
		return errors.New("the hostname is longer than 253 characters")
	}
	labels := strings.Split(h, ".")
	if len(labels) < 2 {
		return fmt.Errorf("%q is not a fully qualified name", h)
	}
	if slices.ContainsFunc(labels, func(l string) bool { return !hostLabel.MatchString(l) }) {
		return fmt.Errorf("%q is not a valid hostname", h)
	}
	return nil
}

func Funcs() template.FuncMap {
	return template.FuncMap{
		"json": toJSON, "quote": toJSON, "default": def, "join": join,
		"lower": strings.ToLower, "upper": strings.ToUpper, "trim": strings.TrimSpace, "urlquery": url.QueryEscape,
		"b64enc": func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) },
		"sha256": func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) },
		"indent": func(n int, s string) string {
			pad := strings.Repeat(" ", max(n, 0))
			return pad + strings.ReplaceAll(s, "\n", "\n"+pad)
		},
	}
}

func toJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	err := enc.Encode(v)
	return strings.TrimSuffix(buf.String(), "\n"), err
}

func def(d, v any) any {
	if v == nil {
		return d
	}
	rv := reflect.ValueOf(v)
	if k := rv.Kind(); k == reflect.Slice || k == reflect.Map || k == reflect.Array {
		if rv.Len() == 0 {
			return d
		}
		return v
	}
	if rv.IsZero() {
		return d
	}
	return v
}

func join(sep string, list any) (string, error) {
	rv := reflect.ValueOf(list)
	if rv.Kind() != reflect.Slice && rv.Kind() != reflect.Array {
		return "", fmt.Errorf("join: %T is not a list", list)
	}
	parts := make([]string, rv.Len())
	for i := range parts {
		parts[i] = fmt.Sprint(rv.Index(i).Interface())
	}
	return strings.Join(parts, sep), nil
}

func ClientsOf(eps []RenderedEndpoint) (out []Client) {
	seen := map[string]bool{}
	for _, e := range eps {
		if e.Credential == "" || seen[e.Credential] {
			continue
		}
		seen[e.Credential] = true
		name := SharedClient
		if len(out) > 0 {
			name = SharedClient + "-" + e.Key
		}
		out = append(out, Client{ID: e.Credential, Name: name})
	}
	return out
}

func Render(m *manifest.Manifest, files map[string][]byte, c Context) (*Rendered, []finding.Finding) {
	r := &renderer{c: c}
	r.c.Params = map[string]any{}
	maps.Copy(r.c.Params, c.Params)
	for _, p := range m.Parameters {
		if _, ok := r.c.Params[p.Key]; !ok {
			raw := ""
			if p.Default != nil {
				raw = *p.Default
			}
			r.c.Params[p.Key] = ParamValue(p, raw)
		}
	}
	if r.c.Gen == nil {
		r.c.Gen = map[string]string{}
	}
	out := &Rendered{}
	r.c.Clients = nil
	for _, e := range m.Endpoints {
		if e.Address <= len(c.Addresses) {
			if re, ok := r.endpoint(e); ok {
				out.Endpoints = append(out.Endpoints, re)
			}
		}
	}
	if c.Clients != nil {
		r.c.Clients = c.Clients
	} else {
		r.c.Clients = ClientsOf(out.Endpoints)
	}
	for _, f := range m.Files {
		if raw, ok := files[f.Path]; ok {
			if b, ok := r.text(f.Path, f.Line, string(raw)); ok {
				out.Files = append(out.Files, RenderedFile{f.Path, f.Mode, []byte(b)})
			}
		}
	}
	out.Install, out.Redeploy, out.Uninstall = r.steps(m.Steps.Install), r.steps(m.Steps.Redeploy), r.steps(m.Steps.Uninstall)
	cs := make([]manifest.Step, len(m.Checks))
	for i, ch := range m.Checks {
		cs[i] = manifest.Step(ch)
	}
	for _, st := range r.steps(cs) {
		out.Checks = append(out.Checks, manifest.Check(st))
	}
	if m.ProxyTest != nil {
		out.ProxyTestURL, _ = r.text("proxy_test.url", m.ProxyTest.Line, m.ProxyTest.URL)
	}
	return out, r.fs
}

type renderer struct {
	c  Context
	fs []finding.Finding
}

func (r *renderer) text(name string, base int, src string) (string, bool) {
	t, err := template.New(name).Funcs(Funcs()).Option("missingkey=error").Parse(src)
	if err == nil {
		var buf bytes.Buffer
		if err = t.Execute(&buf, r.c); err == nil {
			return buf.String(), true
		}
	}
	path, line, msg := name, 0, err.Error()
	if m := errLine.FindStringSubmatch(msg); m != nil {
		line, _ = strconv.Atoi(m[2])
		msg = m[3]
	}
	if p, rest, ok := strings.Cut(name, "#"); ok {
		path, msg = p, rest+": "+msg
		if base > 0 {
			line = base
		}
	} else if line == 0 {
		line = base
	}
	r.fs = append(r.fs, finding.Errorf("render", path, line, "%s", msg))
	return "", false
}

func (r *renderer) field(where string, line int, src string) (string, bool) {
	if !strings.Contains(src, "{{") {
		return src, true
	}
	return r.text(manifest.Name+"#"+where, line, src)
}

func (r *renderer) steps(in []manifest.Step) (out []manifest.Step) {
	for _, s := range in {
		args, ok := make(map[string]any, len(s.Args)), true
		for k, v := range s.Args {
			if str, isStr := v.(string); isStr {
				rs, good := r.field(s.Pos+"."+k, s.Line, str)
				args[k], ok = rs, ok && good
			} else {
				args[k] = v
			}
		}
		if ok {
			out = append(out, manifest.Step{Kind: s.Kind, Args: args, Pos: s.Pos, Line: s.Line})
		}
	}
	return out
}

func (r *renderer) endpoint(e manifest.Endpoint) (RenderedEndpoint, bool) {
	where, re := "endpoints."+e.Key, RenderedEndpoint{Key: e.Key, Type: e.Type, Params: map[string]string{}}
	if e.Address > 0 {
		a, saved := r.c.Addresses[e.Address-1], r.c.Address
		r.c.Address = &a
		defer func() { r.c.Address = saved }()
	}
	ok := true
	str := func(field, src string) string {
		s, good := r.field(where+"."+field, e.Line, src)
		ok = ok && good
		return s
	}
	if r.c.Address != nil && strings.TrimSpace(e.Host) == "" {
		re.Host = r.c.Address.Hostname
	} else {
		re.Host = str("host", e.Host)
	}
	re.Credential = str("credential", e.Credential)
	port := str("port", e.Port)
	for k, v := range e.Params {
		re.Params[k] = str("params."+k, v)
	}
	if ok {
		if n, err := strconv.Atoi(strings.TrimSpace(port)); err != nil || n < 1 || n > 65535 {
			r.fs = append(r.fs, finding.Errorf("endpoints", manifest.Name, e.Line, "endpoint %q: the port renders to %q, which is not a port number (1–65535)", e.Key, port))
			return re, false
		} else {
			re.Port = n
		}
	}
	return re, ok
}
