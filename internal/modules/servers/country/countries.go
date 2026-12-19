// Package country knows ISO 3166-1 countries: flag emoji and EN/RU names.
package country

import (
	"slices"
	"strings"
	"sync"

	"golang.org/x/text/language"
	"golang.org/x/text/language/display"
)

var (
	en       = display.Regions(language.English)
	ru       = display.Regions(language.Russian)
	listOnce sync.Once
	all      []string
)

type Entry struct{ Code, Flag, Name string }

func Valid(code string) bool {
	if len(code) != 2 || code != strings.ToUpper(code) {
		return false
	}
	r, err := language.ParseRegion(code)
	return err == nil && r.IsCountry() && r.String() == code && r.Canonicalize() == r && en.Name(r) != ""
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
	if lang == "ru" {
		return ru.Name(language.MustParseRegion(code))
	}
	return en.Name(language.MustParseRegion(code))
}

func Codes() []string {
	listOnce.Do(func() {
		for a := 'A'; a <= 'Z'; a++ {
			for b := 'A'; b <= 'Z'; b++ {
				if c := string([]rune{a, b}); Valid(c) {
					all = append(all, c)
				}
			}
		}
	})
	return all
}

func List(lang string) []Entry {
	codes := Codes()
	out := make([]Entry, len(codes))
	for i, c := range codes {
		out[i] = Entry{c, Flag(c), Name(c, lang)}
	}
	slices.SortStableFunc(out, func(a, b Entry) int { return strings.Compare(a.Name, b.Name) })
	return out
}

func Label(code, lang string) string {
	if !Valid(code) {
		return code
	}
	return Flag(code) + " " + Name(code, lang) + " · " + code
}

func Prefix(code string) string { return strings.ToLower(code) }

func Parse(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "·"); i >= 0 {
		s = strings.TrimSpace(s[i+len("·"):])
	}
	if c := strings.ToUpper(s); Valid(c) {
		return c
	}
	s = strings.TrimSpace(strings.TrimLeftFunc(s, func(r rune) bool { return r >= 0x1F1E6 && r <= 0x1F1FF }))
	for _, c := range Codes() {
		if strings.EqualFold(s, Name(c, "en")) || strings.EqualFold(s, Name(c, "ru")) {
			return c
		}
	}
	return ""
}
