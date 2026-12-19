package agent

import (
	"errors"
	"fmt"
	"iter"
	"regexp"
	"strings"
)

// Masked stands in for every hidden value the agent reads.
const Masked = "MASKED-BY-PROXIER"

var (
	mitmKeys    = map[string]bool{"ca-p12": true, "ca-passphrase": true}
	sectionLine = regexp.MustCompile(`^\[([^\]]+)\]$`)
	errMaskOut  = errors.New(Masked + " is outside a hidden value")
)

// Spot is one hidden value: where it is and under which key.
type Spot struct {
	Section string `json:"section"`
	Key     string `json:"key"`
	Line    int    `json:"line"`
}

type line struct {
	text, end, section, key string
	eq                      int
}

func (l line) value() string { return l.text[l.eq+1:] }

func splitLines(body string) iter.Seq2[int, line] {
	return func(yield func(int, line) bool) {
		section, idx := "", 0
		for raw := range strings.Lines(body) {
			idx++
			var l line
			switch {
			case strings.HasSuffix(raw, "\r\n"):
				l.text, l.end = raw[:len(raw)-2], "\r\n"
			case strings.HasSuffix(raw, "\n"):
				l.text, l.end = raw[:len(raw)-1], "\n"
			default:
				l.text = raw
			}
			t := strings.TrimSpace(l.text)
			if m := sectionLine.FindStringSubmatch(t); m != nil {
				section = strings.ToLower(strings.TrimSpace(m[1]))
			}
			l.section = section
			comment := strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") || strings.HasPrefix(t, "//")
			if eq := strings.IndexByte(l.text, '='); eq > 0 && !comment && strings.TrimSpace(l.text[eq+1:]) != "" {
				key := strings.TrimSpace(l.text[:eq])
				if section == "proxy" || section == "mitm" && mitmKeys[strings.ToLower(key)] {
					l.key, l.eq = key, eq
				}
			}
			if !yield(idx, l) {
				return
			}
		}
	}
}

func spotKey(section, key string) string {
	if section == "mitm" {
		key = strings.ToLower(key)
	}
	return section + "\x00" + key
}

func sectionName(section string) string {
	if section == "mitm" {
		return "MITM"
	}
	return "Proxy"
}

// Spots lists the base's hidden values.
func Spots(body string) []Spot {
	var out []Spot
	for i, l := range splitLines(body) {
		if l.key != "" {
			out = append(out, Spot{Section: sectionName(l.section), Key: l.key, Line: i})
		}
	}
	return out
}

func maskBody(body string) string {
	var b strings.Builder
	b.Grow(len(body))
	for _, l := range splitLines(body) {
		if l.key == "" {
			b.WriteString(l.text + l.end)
			continue
		}
		v := l.value()
		lead := v[:len(v)-len(strings.TrimLeft(v, " \t"))]
		b.WriteString(l.text[:l.eq+1] + lead + Masked + l.end)
	}
	return b.String()
}

func unmask(body, stored string) (string, error) {
	if !strings.Contains(body, Masked) {
		return body, nil
	}
	kept := map[string][]string{}
	for _, l := range splitLines(stored) {
		if l.key != "" {
			k := spotKey(l.section, l.key)
			kept[k] = append(kept[k], l.value())
		}
	}
	var b strings.Builder
	b.Grow(len(body))
	for _, l := range splitLines(body) {
		if l.key == "" || strings.TrimSpace(l.value()) != Masked {
			if strings.Contains(l.text, Masked) {
				return "", errMaskOut
			}
			b.WriteString(l.text + l.end)
			continue
		}
		k := spotKey(l.section, l.key)
		vals := kept[k]
		if len(vals) == 0 {
			return "", fmt.Errorf("%s on %s in [%s] holds no hidden value", Masked, l.key, sectionName(l.section))
		}
		kept[k] = vals[1:]
		b.WriteString(l.text[:l.eq+1] + vals[0] + l.end)
	}
	return b.String(), nil
}
