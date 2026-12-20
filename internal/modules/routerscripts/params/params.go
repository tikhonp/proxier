// Package params reads a router script's PARAMETERS block (ADR 0011) and writes
// values back as RouterOS literals without touching any other bytes.
package params

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	Error, Warning = "error", "warning"
	FillLink       = "subscription-link"
	FillList       = "routing-address-list"
	FillForwarder  = "routing-doh-forwarder"
	FillKey        = "proxier-ssh-key"
)

var (
	FillKinds    = []string{FillLink, FillList, FillForwarder, FillKey}
	ErrUnknown   = errors.New("params: not a parameter of the script")
	ErrControl   = errors.New("params.err.control")
	ErrBare      = errors.New("params.err.bare")
	escapes      = map[byte]byte{'"': '"', '\\': '\\', '$': '$', '?': '?', 'n': '\n', 'r': '\r', 't': '\t', '_': ' ', 'a': 0x07, 'b': 0x08, 'f': 0x0c, 'v': 0x0b}
	quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, `?`, `\?`)
	startLine    = regexp.MustCompile(`^#[ \t]*PARAMETERS[ \t]*$`)
	endLine      = regexp.MustCompile(`^#[ \t]*END[ \t]+PARAMETERS[ \t]*$`)
	localLine    = regexp.MustCompile(`^[ \t]*:local(?:[ \t]|$)`)
	nameShape    = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)
	bareShape    = regexp.MustCompile(`^[A-Za-z0-9._:/+-]+$`)
)

type (
	Annotations struct {
		Secret, Required bool
		Choices          []string
		Pattern, Fill    string
	}
	Param struct {
		Name, Default, Literal, Description string
		Line, at                            int
		Bare                                bool
		Annotations                         Annotations
	}
	Computed struct {
		Name, Expr, Description string
		Line                    int
	}
	Item struct {
		Param    *Param
		Computed *Computed
	}
	Group struct {
		Heading string
		Items   []Item
	}
	Finding struct {
		Line     int            `json:"line"`
		Severity string         `json:"severity"`
		Key      string         `json:"key"`
		Args     map[string]any `json:"args,omitempty"`
	}
	Script struct {
		Block, Ended bool
		Start, End   int
		Params       []Param
		Computed     []Computed
		Groups       []Group
		Findings     []Finding
	}
	line struct {
		text  string
		start int
	}
	walker struct {
		s          *Script
		lines      []line
		run, group []int
		raw        [][]int
		names      []string
		seen       map[string]bool
		fills      map[string]string
	}
)

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func (p Param) IsSecret() bool       { return p.Annotations.Secret || p.Annotations.Fill == FillLink }
func (s Script) Errors() []Finding   { e, _ := SplitFindings(s.Findings); return e }
func (s Script) Warnings() []Finding { _, w := SplitFindings(s.Findings); return w }
func trimWS(t string) string         { return strings.TrimLeft(t, " \t") }
func commentText(t string) string    { return strings.TrimPrefix(strings.TrimPrefix(trimWS(t), "#"), " ") }
func isComment(t string) bool        { return strings.HasPrefix(trimWS(t), "#") }
func isAnn(t string) bool            { return isComment(t) && strings.HasPrefix(trimWS(commentText(t)), "@") }
func (it Item) Name() string {
	if it.Param != nil {
		return it.Param.Name
	}
	return it.Computed.Name
}
func (it Item) Description() string {
	if it.Param != nil {
		return it.Param.Description
	}
	return it.Computed.Description
}
func (s Script) Param(name string) (Param, bool) {
	if i := slices.IndexFunc(s.Params, func(p Param) bool { return p.Name == name }); i >= 0 {
		return s.Params[i], true
	}
	return Param{}, false
}
func (a Annotations) Strings() (out []string) {
	for _, x := range []struct {
		on bool
		s  string
	}{
		{a.Secret, "@secret"}, {a.Required, "@required"},
		{len(a.Choices) > 0, "@choices " + strings.Join(a.Choices, "|")},
		{a.Pattern != "", "@pattern " + a.Pattern}, {a.Fill != "", "@fill " + a.Fill},
	} {
		if x.on {
			out = append(out, x.s)
		}
	}
	return out
}
func SplitFindings(fs []Finding) (errs, warns []Finding) {
	for _, f := range fs {
		if f.Severity == Error {
			errs = append(errs, f)
		} else {
			warns = append(warns, f)
		}
	}
	return errs, warns
}
func (s Script) Values() map[string]string {
	out := make(map[string]string, len(s.Params))
	for _, p := range s.Params {
		out[p.Name] = p.Default
	}
	return out
}
func Changed(s Script, values map[string]string) (out []string) {
	for _, p := range s.Params {
		if v, ok := values[p.Name]; ok && v != p.Default {
			out = append(out, p.Name)
		}
	}
	return out
}
func Gone(base Script, n int, s Script) (out []Finding) {
	for _, p := range base.Params {
		if _, ok := s.Param(p.Name); !ok {
			out = append(out, Finding{Severity: Warning, Key: "params.warn.gone", Args: map[string]any{"name": p.Name, "version": n}})
		}
	}
	return out
}
func Fill(body []byte, values map[string]string) ([]byte, error) {
	return FillParsed(body, Parse(body), values)
}
func FillParsed(body []byte, s Script, values map[string]string) ([]byte, error) {
	for name := range values {
		if _, ok := s.Param(name); !ok {
			return nil, fmt.Errorf("%w: %s", ErrUnknown, name)
		}
	}
	out, prev := make([]byte, 0, len(body)+64), 0
	for _, p := range s.Params {
		if v, ok := values[p.Name]; ok && v != p.Default {
			lit, err := Literal(p, v)
			if err != nil {
				return nil, fmt.Errorf("params: %s: %w", p.Name, err)
			}
			out, prev = append(append(out, body[prev:p.at]...), lit...), p.at+len(p.Literal)
		}
	}
	return append(out, body[prev:]...), nil
}
func unquote(s string) (string, int, bool) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		if s[i] == '"' {
			return b.String(), i + 1, true
		}
		if s[i] != '\\' {
			b.WriteByte(s[i])
			continue
		}
		if i+2 < len(s) && s[i+1] <= 'F' && s[i+2] <= 'F' {
			if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 2
				continue
			}
		}
		if i+1 >= len(s) || escapes[s[i+1]] == 0 {
			break
		}
		b.WriteByte(escapes[s[i+1]])
		i++
	}
	return "", 0, false
}
func Literal(p Param, value string) (string, error) {
	if !utf8.ValidString(value) || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", ErrControl
	}
	if !p.Bare {
		return `"` + quoteEscaper.Replace(value) + `"`, nil
	}
	return pick(bareShape.MatchString(value), value, ""), pick(bareShape.MatchString(value), error(nil), ErrBare)
}
func Check(p Param, value string) string {
	value, a := strings.TrimSpace(value), p.Annotations
	switch {
	case value == "" && a.Required:
		return "params.err.required"
	case value != "" && len(a.Choices) > 0 && !slices.Contains(a.Choices, value):
		return "params.err.choice"
	case value != "" && a.Pattern != "":
		if re, err := regexp.Compile("^(?:" + a.Pattern + ")$"); err != nil || !re.MatchString(value) {
			return "params.err.pattern"
		}
	}
	if _, err := Literal(p, value); err != nil {
		return err.Error()
	}
	return ""
}
func Eval(s Script, values map[string]string) map[string]string {
	env, out := map[string]string{}, map[string]string{}
	for _, g := range s.Groups {
		for _, it := range g.Items {
			if p := it.Param; p != nil {
				v, ok := values[p.Name]
				env[p.Name] = pick(ok, v, p.Default)
			} else if v, ok := evalExpr(it.Computed.Expr, env); ok {
				env[it.Computed.Name], out[it.Computed.Name] = v, v
			}
		}
	}
	return out
}
func evalExpr(e string, env map[string]string) (string, bool) {
	if e = strings.TrimSpace(e); strings.HasPrefix(e, "$") {
		v, rest, ok := variable(e, env)
		return v, ok && strings.TrimSpace(rest) == ""
	}
	if !strings.HasPrefix(e, "(") || !strings.HasSuffix(e, ")") {
		return "", false
	}
	var b strings.Builder
	for e = e[1 : len(e)-1]; ; e = e[1:] {
		e = trimWS(e)
		v, n, ok := "", 0, false
		if strings.HasPrefix(e, `"`) {
			v, n, ok = unquote(e)
			e = e[min(n, len(e)):]
		} else if strings.HasPrefix(e, "$") {
			v, e, ok = variable(e, env)
		}
		if !ok {
			return "", false
		}
		b.WriteString(v)
		if e = trimWS(e); e == "" || e[0] != '.' {
			return b.String(), e == ""
		}
	}
}
func variable(e string, env map[string]string) (string, string, bool) {
	if e = e[1:]; strings.HasPrefix(e, `"`) {
		name, n, ok := unquote(e)
		v, has := env[name]
		return v, e[min(n, len(e)):], ok && has && name != ""
	}
	name := nameShape.FindString(e)
	v, ok := env[name]
	return v, e[len(name):], ok && name != ""
}

// Parse reads a body's PARAMETERS block. It never fails: what it can't read is a finding.
func Parse(body []byte) Script {
	var lines []line
	for s, off := string(body), 0; off < len(s); {
		chunk, _, found := strings.Cut(s[off:], "\n")
		lines, off = append(lines, line{strings.TrimSuffix(chunk, "\r"), off}), off+len(chunk)+1
		if !found {
			break
		}
	}
	s, start, last := Script{}, -1, -1
	for i, l := range lines {
		if start < 0 && startLine.MatchString(l.text) {
			start = i
		} else if endLine.MatchString(l.text) {
			if start >= 0 {
				s.Ended, s.End, last = true, i+1, i-1
				break
			}
			s.Findings = append(s.Findings, Finding{i + 1, Warning, "params.warn.end_without_block", map[string]any{"line": i + 1}})
		}
	}
	if start < 0 {
		s.Findings = append([]Finding{{Severity: Warning, Key: "params.warn.no_block"}}, s.Findings...)
		return s
	}
	s.Block, s.Start = true, start+1
	if !s.Ended {
		for last = start; last+1 < len(lines) && (trimWS(lines[last+1].text) == "" || isComment(lines[last+1].text) || localLine.MatchString(lines[last+1].text)); last++ {
		}
		s.End = last + 1
	}
	w := walker{s: &s, lines: lines, seen: map[string]bool{}, fills: map[string]string{}}
	for i := start + 1; i <= last; i++ {
		t, n := lines[i].text, i+1
		switch {
		case trimWS(t) == "":
			w.orphans()
			if len(w.group) > 0 {
				w.raw, w.group = append(w.raw, w.group), nil
			}
		case isComment(t) && !startLine.MatchString(t):
			w.run = append(w.run, i)
		case localLine.MatchString(t):
			w.local(i)
		default:
			w.add(n, pick(startLine.MatchString(t), Error, Warning), pick(startLine.MatchString(t), "params.err.second_block", "params.warn.code_in_block"), "line", n)
			w.orphans()
		}
	}
	w.orphans()
	if len(w.group) > 0 {
		w.raw = append(w.raw, w.group)
	}
	for _, g := range w.raw {
		items, descCount := make([]Item, len(g)), 0
		for i, r := range g {
			if r >= 0 {
				items[i] = Item{Param: &s.Params[r]}
			} else {
				items[i] = Item{Computed: &s.Computed[-r-1]}
			}
			if items[i].Description() != "" {
				descCount++
			}
		}
		s.Groups = append(s.Groups, Group{Heading: pick(descCount == 1, items[0].Description(), ""), Items: items})
	}
	if !s.Ended {
		names := w.names[max(0, len(w.names)-3):]
		w.add(s.End, Warning, pick(len(names) == 0, "params.warn.no_end_empty", "params.warn.no_end"), "line", s.End, "names", strings.Join(names, ", "))
	}
	slices.SortStableFunc(s.Findings, func(a, b Finding) int { return a.Line - b.Line })
	return s
}

func (w *walker) add(n int, sev, key string, kv ...any) {
	args := map[string]any{}
	for i := 0; i+1 < len(kv); i += 2 {
		args[kv[i].(string)] = kv[i+1]
	}
	w.s.Findings = append(w.s.Findings, Finding{n, sev, key, args})
}
func (w *walker) orphans() {
	for _, i := range w.run {
		w.applyAnn(i, nil, nil, true, false)
	}
	w.run = nil
}
func (w *walker) local(i int) {
	l, n, run := w.lines[i], i+1, w.run
	w.run = nil
	fail := func(key string, kv ...any) { w.add(n, Error, key, kv...); w.annotationsOf(run, nil, false) }
	rest := trimWS(l.text[strings.Index(l.text, ":local")+6:])
	name := nameShape.FindString(rest)
	after := rest[len(name):]
	if name == "" || len(after) > 0 && after[0] != ' ' && after[0] != '\t' {
		fail("params.err.unreadable", "line", n)
		return
	}
	if w.seen[name] {
		fail("params.err.duplicate", "name", name)
		return
	}
	trimmed := trimWS(after)
	vs, expr, desc := len(l.text)-len(trimmed), strings.TrimRight(trimmed, " \t"), []string(nil)
	for _, j := range run {
		if t := w.lines[j].text; !isAnn(t) {
			if d := strings.TrimSpace(commentText(t)); d != "" {
				desc = append(desc, d)
			}
		}
	}
	w.seen[name], w.names = true, append(w.names, name)
	var p *Param
	if strings.HasPrefix(expr, `"`) {
		v, end, ok := unquote(expr)
		if !ok {
			fail("params.err.unreadable", "line", n)
			return
		}
		if end == len(expr) {
			p = &Param{Name: name, Line: n, Default: v, Literal: expr, Description: strings.Join(desc, " "), at: l.start + vs}
		}
	} else if bareShape.MatchString(expr) {
		p = &Param{Name: name, Line: n, Default: expr, Literal: expr, Description: strings.Join(desc, " "), Bare: true, at: l.start + vs}
	}
	if p == nil {
		w.s.Computed = append(w.s.Computed, Computed{name, expr, strings.Join(desc, " "), n})
		w.group = append(w.group, -len(w.s.Computed))
		w.annotationsOf(run, nil, true)
		return
	}
	w.annotationsOf(run, p, false)
	w.s.Params, w.group = append(w.s.Params, *p), append(w.group, len(w.s.Params))
}
func (w *walker) applyAnn(i int, p *Param, seen map[string]bool, orphan, computed bool) int {
	text, n := w.lines[i].text, i+1
	if !isAnn(text) {
		return 0
	}
	t := strings.TrimSpace(commentText(text))[1:]
	name, arg := t, ""
	if k := strings.IndexAny(t, " \t"); k >= 0 {
		name, arg = t[:k], strings.TrimSpace(t[k+1:])
	}
	bad := func(key string, kv ...any) { w.add(n, Error, key, append([]any{"annotation", "@" + name}, kv...)...) }
	var set func()
	switch name {
	case "secret", "required":
		if arg != "" {
			bad("params.err.annotation_args")
		} else {
			set = func() { *pick(name == "secret", &p.Annotations.Secret, &p.Annotations.Required) = true }
		}
	case "choices":
		var ch []string
		for _, c := range strings.Split(arg, "|") {
			if c = strings.TrimSpace(c); c == "" || slices.Contains(ch, c) {
				ch = nil
				break
			}
			ch = append(ch, c)
		}
		if ch != nil {
			set = func() { p.Annotations.Choices = ch }
		} else {
			bad("params.err.choices")
		}
	case "pattern":
		if _, err := regexp.Compile("^(?:" + arg + ")$"); arg == "" || err != nil {
			bad("params.err.pattern_bad", "error", pick(arg == "", "empty", fmt.Sprint(err)))
		} else {
			set = func() { p.Annotations.Pattern = arg }
		}
	case "fill":
		if slices.Contains(FillKinds, arg) {
			set = func() { p.Annotations.Fill = arg }
		} else {
			bad("params.err.fill_kind", "kinds", strings.Join(FillKinds, ", "))
		}
	default:
		bad("params.err.annotation_unknown")
	}
	switch {
	case orphan:
		w.add(n, Warning, "params.warn.annotation_orphan", "annotation", "@"+name)
	case set == nil:
	case p == nil:
		if computed {
			w.add(n, Warning, "params.warn.annotation_computed", "annotation", "@"+name)
		}
	case seen[name]:
		bad("params.err.annotation_twice", "name", p.Name)
	default:
		seen[name] = true
		set()
		return pick(name == "fill", n, 0)
	}
	return 0
}
func (w *walker) annotationsOf(run []int, p *Param, computed bool) {
	seen, fillLine := map[string]bool{}, 0
	for _, i := range run {
		if fl := w.applyAnn(i, p, seen, false, computed); fl != 0 {
			fillLine = fl
		}
	}
	if p == nil {
		return
	}
	an := p.Annotations
	if an.Fill != "" {
		if p.Bare || len(an.Choices) > 0 {
			w.add(fillLine, Error, pick(p.Bare, "params.err.fill_bare", "params.err.fill_choices"), "name", p.Name)
		}
		if first, taken := w.fills[an.Fill]; taken {
			w.add(fillLine, Error, "params.err.fill_twice", "kind", an.Fill, "name", first)
		} else {
			w.fills[an.Fill] = p.Name
		}
	}
	if p.Default != "" {
		if len(an.Choices) > 0 && !slices.Contains(an.Choices, p.Default) {
			w.add(p.Line, Error, "params.err.default_choice", "name", p.Name)
		}
		if an.Pattern != "" && !regexp.MustCompile("^(?:"+an.Pattern+")$").MatchString(p.Default) {
			w.add(p.Line, Warning, "params.warn.default_pattern", "name", p.Name)
		}
	}
}
