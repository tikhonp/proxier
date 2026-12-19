package params

import (
	"regexp"
	"slices"
	"strings"
)

var (
	startLine = regexp.MustCompile(`^#[ \t]*PARAMETERS[ \t]*$`)
	endLine   = regexp.MustCompile(`^#[ \t]*END[ \t]+PARAMETERS[ \t]*$`)
	localLine = regexp.MustCompile(`^[ \t]*:local(?:[ \t]|$)`)
	nameShape = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*`)
	bareShape = regexp.MustCompile(`^[A-Za-z0-9._:/+-]+$`)
)

type line struct {
	text  string
	start int
}

func splitLines(body []byte) []line {
	var out []line
	for s, off := string(body), 0; off < len(s); {
		end, next := len(s), len(s)
		if i := strings.IndexByte(s[off:], '\n'); i >= 0 {
			end, next = off+i, off+i+1
		}
		out = append(out, line{strings.TrimSuffix(s[off:end], "\r"), off})
		off = next
	}
	return out
}

func isBlank(t string) bool   { return strings.TrimLeft(t, " \t") == "" }
func isComment(t string) bool { return strings.HasPrefix(strings.TrimLeft(t, " \t"), "#") }
func commentText(t string) string {
	return strings.TrimPrefix(strings.TrimPrefix(strings.TrimLeft(t, " \t"), "#"), " ")
}
func isAnnotation(t string) bool {
	return isComment(t) && strings.HasPrefix(strings.TrimLeft(commentText(t), " \t"), "@")
}
func anchored(p string) string { return "^(?:" + p + ")$" }

// Parse reads a body's PARAMETERS block. It never fails: what it can't read is a finding.
func Parse(body []byte) Script {
	lines, s, start, last := splitLines(body), Script{}, -1, -1
	for i, l := range lines {
		if start < 0 && startLine.MatchString(l.text) {
			start = i
		} else if endLine.MatchString(l.text) {
			if start < 0 {
				s.Findings = append(s.Findings, Finding{i + 1, Warning, "params.warn.end_without_block", map[string]any{"line": i + 1}})
			} else {
				s.Ended, s.End, last = true, i+1, i-1
				break
			}
		}
	}
	if start < 0 {
		s.Findings = append([]Finding{{Severity: Warning, Key: "params.warn.no_block"}}, s.Findings...)
		return s
	}
	s.Block, s.Start = true, start+1
	if !s.Ended {
		i := start + 1
		for i < len(lines) && (isBlank(lines[i].text) || isComment(lines[i].text) || localLine.MatchString(lines[i].text)) {
			i++
		}
		last, s.End = i-1, i
	}
	w := walker{s: &s, lines: lines, seen: map[string]bool{}, fills: map[string]string{}}
	for i := start + 1; i <= last; i++ {
		w.line(i)
	}
	w.orphans()
	w.flush()
	for _, g := range w.raw {
		items, descCount := make([]Item, len(g)), 0
		for i, r := range g {
			if r.param >= 0 {
				items[i] = Item{Param: &s.Params[r.param]}
			} else {
				items[i] = Item{Computed: &s.Computed[r.computed]}
			}
			if items[i].Description() != "" {
				descCount++
			}
		}
		gr := Group{Items: items}
		if descCount == 1 && items[0].Description() != "" {
			gr.Heading = items[0].Description()
		}
		s.Groups = append(s.Groups, gr)
	}
	if !s.Ended {
		names, key := w.names, "params.warn.no_end"
		if len(names) > 3 {
			names = names[len(names)-3:]
		}
		if len(names) == 0 {
			key = "params.warn.no_end_empty"
		}
		w.add(s.End, Warning, key, map[string]any{"line": s.End, "names": strings.Join(names, ", ")})
	}
	slices.SortStableFunc(s.Findings, func(a, b Finding) int { return a.Line - b.Line })
	return s
}

type ref struct{ param, computed int }

type walker struct {
	s     *Script
	lines []line
	run   []int
	group []ref
	raw   [][]ref
	names []string
	seen  map[string]bool
	fills map[string]string
}

func (w *walker) add(n int, sev, key string, args map[string]any) {
	w.s.Findings = append(w.s.Findings, Finding{n, sev, key, args})
}

func (w *walker) line(i int) {
	t, n := w.lines[i].text, i+1
	switch {
	case isBlank(t):
		w.orphans()
		w.flush()
	case startLine.MatchString(t):
		w.add(n, Error, "params.err.second_block", map[string]any{"line": n})
		w.orphans()
	case isComment(t):
		w.run = append(w.run, i)
	case localLine.MatchString(t):
		w.local(i)
	default:
		w.add(n, Warning, "params.warn.code_in_block", map[string]any{"line": n})
		w.orphans()
	}
}

func (w *walker) orphans() {
	for _, i := range w.run {
		if a, ok := readAnnotation(w.lines[i].text, i+1); ok {
			if f := a.check(); f != nil {
				w.s.Findings = append(w.s.Findings, *f)
			}
			w.add(i+1, Warning, "params.warn.annotation_orphan", map[string]any{"annotation": "@" + a.name})
		}
	}
	w.run = nil
}

func (w *walker) flush() {
	if len(w.group) > 0 {
		w.raw, w.group = append(w.raw, w.group), nil
	}
}

func (w *walker) local(i int) {
	l, n, run := w.lines[i], i+1, w.run
	w.run = nil
	rest := strings.TrimLeft(l.text[strings.Index(l.text, ":local")+len(":local"):], " \t")
	name := nameShape.FindString(rest)
	after := rest[len(name):]
	if name == "" || len(after) > 0 && after[0] != ' ' && after[0] != '\t' {
		w.add(n, Error, "params.err.unreadable", map[string]any{"line": n})
		w.annotationsOf(run, nil, false)
		return
	}
	trimmed := strings.TrimLeft(after, " \t")
	vs, expr := len(l.text)-len(trimmed), strings.TrimRight(trimmed, " \t")
	var desc []string
	for _, j := range run {
		if !isAnnotation(w.lines[j].text) {
			if d := strings.TrimSpace(commentText(w.lines[j].text)); d != "" {
				desc = append(desc, d)
			}
		}
	}
	if w.seen[name] {
		w.add(n, Error, "params.err.duplicate", map[string]any{"name": name})
		w.annotationsOf(run, nil, false)
		return
	}
	w.seen[name], w.names = true, append(w.names, name)
	var p *Param
	if strings.HasPrefix(expr, `"`) {
		v, end, ok := unquote(expr)
		if !ok {
			w.add(n, Error, "params.err.unreadable", map[string]any{"line": n})
			w.annotationsOf(run, nil, false)
			return
		}
		if end == len(expr) {
			p = &Param{Name: name, Line: n, Default: v, Literal: expr, at: l.start + vs}
		}
	} else if bareShape.MatchString(expr) {
		p = &Param{Name: name, Line: n, Default: expr, Literal: expr, Bare: true, at: l.start + vs}
	}
	if p == nil {
		w.s.Computed = append(w.s.Computed, Computed{name, expr, strings.Join(desc, " "), n})
		w.group = append(w.group, ref{-1, len(w.s.Computed) - 1})
		w.annotationsOf(run, nil, true)
		return
	}
	p.Description = strings.Join(desc, " ")
	w.annotationsOf(run, p, false)
	w.s.Params = append(w.s.Params, *p)
	w.group = append(w.group, ref{len(w.s.Params) - 1, -1})
}

type annotation struct {
	line      int
	name, arg string
}

func readAnnotation(text string, n int) (annotation, bool) {
	if !isAnnotation(text) {
		return annotation{}, false
	}
	t := strings.TrimSpace(commentText(text))[1:]
	if i := strings.IndexAny(t, " \t"); i >= 0 {
		return annotation{n, t[:i], strings.TrimSpace(t[i+1:])}, true
	}
	return annotation{line: n, name: t}, true
}

func (a annotation) check() *Finding {
	bad := func(key string, extra ...string) *Finding {
		args := map[string]any{"annotation": "@" + a.name}
		for i := 0; i+1 < len(extra); i += 2 {
			args[extra[i]] = extra[i+1]
		}
		return &Finding{a.line, Error, key, args}
	}
	switch a.name {
	case "secret", "required":
		if a.arg != "" {
			return bad("params.err.annotation_args")
		}
	case "choices":
		if _, ok := choices(a.arg); !ok {
			return bad("params.err.choices")
		}
	case "pattern":
		if a.arg == "" {
			return bad("params.err.pattern_bad", "error", "empty")
		}
		if _, err := regexp.Compile(anchored(a.arg)); err != nil {
			return bad("params.err.pattern_bad", "error", err.Error())
		}
	case "fill":
		if !slices.Contains(FillKinds, a.arg) {
			return bad("params.err.fill_kind", "kinds", strings.Join(FillKinds, ", "))
		}
	default:
		return bad("params.err.annotation_unknown")
	}
	return nil
}

func choices(arg string) ([]string, bool) {
	if strings.TrimSpace(arg) == "" {
		return nil, false
	}
	var out []string
	for _, c := range strings.Split(arg, "|") {
		if c = strings.TrimSpace(c); c == "" || slices.Contains(out, c) {
			return nil, false
		}
		out = append(out, c)
	}
	return out, true
}

func (w *walker) annotationsOf(run []int, p *Param, computed bool) {
	seen, fillLine := map[string]bool{}, 0
	for _, i := range run {
		a, ok := readAnnotation(w.lines[i].text, i+1)
		if !ok {
			continue
		}
		if f := a.check(); f != nil {
			w.s.Findings = append(w.s.Findings, *f)
			continue
		}
		if p == nil {
			if computed {
				w.add(a.line, Warning, "params.warn.annotation_computed", map[string]any{"annotation": "@" + a.name})
			}
			continue
		}
		if seen[a.name] {
			w.add(a.line, Error, "params.err.annotation_twice", map[string]any{"annotation": "@" + a.name, "name": p.Name})
			continue
		}
		seen[a.name] = true
		switch a.name {
		case "secret":
			p.Annotations.Secret = true
		case "required":
			p.Annotations.Required = true
		case "choices":
			p.Annotations.Choices, _ = choices(a.arg)
		case "pattern":
			p.Annotations.Pattern = a.arg
		case "fill":
			p.Annotations.Fill, fillLine = a.arg, a.line
		}
	}
	if p == nil {
		return
	}
	an := p.Annotations
	if an.Fill != "" {
		if p.Bare {
			w.add(fillLine, Error, "params.err.fill_bare", map[string]any{"name": p.Name})
		} else if len(an.Choices) > 0 {
			w.add(fillLine, Error, "params.err.fill_choices", map[string]any{"name": p.Name})
		}
		if first, taken := w.fills[an.Fill]; taken {
			w.add(fillLine, Error, "params.err.fill_twice", map[string]any{"kind": an.Fill, "name": first})
		} else {
			w.fills[an.Fill] = p.Name
		}
	}
	if p.Default != "" && len(an.Choices) > 0 && !slices.Contains(an.Choices, p.Default) {
		w.add(p.Line, Error, "params.err.default_choice", map[string]any{"name": p.Name})
	}
	if p.Default != "" && an.Pattern != "" && !regexp.MustCompile(anchored(an.Pattern)).MatchString(p.Default) {
		w.add(p.Line, Warning, "params.warn.default_pattern", map[string]any{"name": p.Name})
	}
}
