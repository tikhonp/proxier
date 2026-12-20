package agent

import (
	"errors"
	"fmt"
	"iter"
	"regexp"
	"strings"

	"github.com/tikhonp/proxier/internal/modules/routing/store"
)

// Masked stands in for every hidden value the agent reads.
const Masked = "MASKED-BY-PROXIER"

var (
	mitmKeys    = map[string]bool{"ca-p12": true, "ca-passphrase": true}
	sectionLine = regexp.MustCompile(`^\[([^\]]+)\]$`)
	errMaskOut  = errors.New(Masked + " is outside a hidden value")
)

type Spot struct {
	Section string `json:"section"`
	Key     string `json:"key"`
	Line    int    `json:"line"`
}
type line struct {
	text, end, section, key string
	eq                      int
}

func (l line) value() string            { return l.text[l.eq+1:] }
func sectionName(section string) string { return store.Pick(section == "mitm", "MITM", "Proxy") }
func spotKey(section, key string) string {
	return section + "\x00" + store.Pick(section == "mitm", strings.ToLower(key), key)
}

func splitLines(body string) iter.Seq2[int, line] {
	return func(yield func(int, line) bool) {
		section, idx := "", 0
		for raw := range strings.Lines(body) {
			idx++
			end := store.Pick(strings.HasSuffix(raw, "\r\n"), "\r\n", store.Pick(strings.HasSuffix(raw, "\n"), "\n", ""))
			l := line{text: raw[:len(raw)-len(end)], end: end}
			t := strings.TrimSpace(l.text)
			if m := sectionLine.FindStringSubmatch(t); m != nil {
				section = strings.ToLower(strings.TrimSpace(m[1]))
			}
			l.section = section
			comment := strings.HasPrefix(t, "#") || strings.HasPrefix(t, ";") || strings.HasPrefix(t, "//")
			if eq := strings.IndexByte(l.text, '='); eq > 0 && !comment && strings.TrimSpace(l.text[eq+1:]) != "" {
				if key := strings.TrimSpace(l.text[:eq]); section == "proxy" || section == "mitm" && mitmKeys[strings.ToLower(key)] {
					l.key, l.eq = key, eq
				}
			}
			if !yield(idx, l) {
				return
			}
		}
	}
}

func Spots(body string) (out []Spot) {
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
		b.WriteString(l.text[:l.eq+1] + v[:len(v)-len(strings.TrimLeft(v, " \t"))] + Masked + l.end)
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
		if len(kept[k]) == 0 {
			return "", fmt.Errorf("%s on %s in [%s] holds no hidden value", Masked, l.key, sectionName(l.section))
		}
		b.WriteString(l.text[:l.eq+1] + kept[k][0] + l.end)
		kept[k] = kept[k][1:]
	}
	return b.String(), nil
}
