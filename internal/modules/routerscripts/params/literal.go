package params

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

var (
	escapes = map[byte]byte{
		'"': '"', '\\': '\\', '$': '$', '?': '?',
		'n': '\n', 'r': '\r', 't': '\t', '_': ' ', 'a': 0x07, 'b': 0x08, 'f': 0x0c, 'v': 0x0b,
	}
	quoteEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, `?`, `\?`)
)

func unquote(s string) (string, int, bool) {
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch c := s[i]; c {
		case '"':
			return b.String(), i + 1, true
		case '\\':
			if i+1 >= len(s) {
				return "", 0, false
			}
			if i+2 < len(s) && s[i+1] <= 'F' && s[i+2] <= 'F' {
				if v, err := strconv.ParseUint(s[i+1:i+3], 16, 8); err == nil {
					b.WriteByte(byte(v))
					i += 2
					continue
				}
			}
			r, ok := escapes[s[i+1]]
			if !ok {
				return "", 0, false
			}
			b.WriteByte(r)
			i++
		default:
			b.WriteByte(c)
		}
	}
	return "", 0, false
}

// Literal writes value as p's RouterOS literal.
func Literal(p Param, value string) (string, error) {
	if !utf8.ValidString(value) || strings.ContainsFunc(value, func(r rune) bool { return r < 0x20 || r == 0x7f }) {
		return "", ErrControl
	}
	if p.Bare {
		if !bareShape.MatchString(value) {
			return "", ErrBare
		}
		return value, nil
	}
	return `"` + quoteEscaper.Replace(value) + `"`, nil
}

// Check validates a value (trimmed) for p: the i18n key of the problem, or "".
func Check(p Param, value string) string {
	value, a := strings.TrimSpace(value), p.Annotations
	if value == "" && a.Required {
		return "params.err.required"
	}
	if value != "" && len(a.Choices) > 0 && !slices.Contains(a.Choices, value) {
		return "params.err.choice"
	}
	if value != "" && a.Pattern != "" {
		if re, err := regexp.Compile(anchored(a.Pattern)); err != nil || !re.MatchString(value) {
			return "params.err.pattern"
		}
	}
	if _, err := Literal(p, value); err != nil {
		return err.Error()
	}
	return ""
}

// Eval evaluates simple computed values ($name or parenthesised '.' concatenations).
func Eval(s Script, values map[string]string) map[string]string {
	env, out := map[string]string{}, map[string]string{}
	for _, g := range s.Groups {
		for _, it := range g.Items {
			if p := it.Param; p != nil {
				if v, ok := values[p.Name]; ok {
					env[p.Name] = v
				} else {
					env[p.Name] = p.Default
				}
			} else if v, ok := evalExpr(it.Computed.Expr, env); ok {
				env[it.Computed.Name], out[it.Computed.Name] = v, v
			}
		}
	}
	return out
}

func evalExpr(e string, env map[string]string) (string, bool) {
	e = strings.TrimSpace(e)
	if strings.HasPrefix(e, "$") {
		v, rest, ok := variable(e, env)
		return v, ok && strings.TrimSpace(rest) == ""
	}
	if !strings.HasPrefix(e, "(") || !strings.HasSuffix(e, ")") {
		return "", false
	}
	var b strings.Builder
	for e = e[1 : len(e)-1]; ; e = e[1:] {
		e = strings.TrimLeft(e, " \t")
		var v string
		var ok bool
		if strings.HasPrefix(e, `"`) {
			var n int
			v, n, ok = unquote(e)
			e = e[min(n, len(e)):]
		} else if strings.HasPrefix(e, "$") {
			v, e, ok = variable(e, env)
		}
		if !ok {
			return "", false
		}
		b.WriteString(v)
		if e = strings.TrimLeft(e, " \t"); e == "" {
			return b.String(), true
		}
		if e[0] != '.' {
			return "", false
		}
	}
}

func variable(e string, env map[string]string) (string, string, bool) {
	e = e[1:]
	name := ""
	if strings.HasPrefix(e, `"`) {
		v, n, ok := unquote(e)
		if !ok {
			return "", "", false
		}
		name, e = v, e[n:]
	} else {
		name = nameShape.FindString(e)
		e = e[len(name):]
	}
	v, ok := env[name]
	return v, e, ok && name != ""
}
