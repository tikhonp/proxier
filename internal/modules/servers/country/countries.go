// Package country knows ISO 3166-1 countries: flag emoji and EN/RU names.
package country

import (
	"cmp"
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

type Entry struct{ Code, Flag, Name string }

var (
	namers = map[string]display.Namer{"en": display.Regions(language.English), "ru": display.Regions(language.Russian)}
	all    = sync.OnceValue(func() (out []string) {
		for a := 'A'; a <= 'Z'; a++ {
			for b := 'A'; b <= 'Z'; b++ {
				if c := string([]rune{a, b}); Valid(c) {
					out = append(out, c)
				}
			}
		}
		return out
	})
)

func Prefix(code string) string { return strings.ToLower(code) }
func Valid(code string) bool {
	if len(code) != 2 || code != strings.ToUpper(code) {
		return false
	}
	r, err := language.ParseRegion(code)
	return err == nil && r.IsCountry() && r.String() == code && r.Canonicalize() == r && namers["en"].Name(r) != ""
}
func Flag(code string) string {
	if !Valid(code) {
		return ""
	}
	const base = 0x1F1E6 - 'A'
	return string([]rune{base + rune(code[0]), base + rune(code[1])})
}
func Name(code, lang string) string {
	if !Valid(code) {
		return code
	}
	return cmp.Or(namers[lang], namers["en"]).Name(language.MustParseRegion(code))
}
func Label(code, lang string) string {
	if !Valid(code) {
		return code
	}
	return Flag(code) + " " + Name(code, lang) + " · " + code
}
func List(lang string) []Entry {
	codes := all()
	out := make([]Entry, len(codes))
	for i, c := range codes {
		out[i] = Entry{c, Flag(c), Name(c, lang)}
	}
	slices.SortStableFunc(out, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	return out
}
func Parse(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "·"); i >= 0 {
		s = strings.TrimSpace(s[i+len("·"):])
	}
	if c := strings.ToUpper(s); Valid(c) {
		return c
	}
	s = strings.TrimSpace(strings.TrimLeftFunc(s, func(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }))
	for _, c := range all() {
		if strings.EqualFold(s, Name(c, "en")) || strings.EqualFold(s, Name(c, "ru")) {
			return c
		}
	}
	return ""
}
