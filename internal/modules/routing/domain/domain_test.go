package domain

import (
	"errors"
	"slices"
	"testing"
)

func TestDomain(t *testing.T) {
	chk := func(ok bool, f string, a ...any) {
		if t.Helper(); !ok {
			t.Errorf(f, a...)
		}
	}
	for _, c := range []struct {
		in, want string
		exact    bool
		err      error
	}{
		{"https://www.Example.com/path", "www.example.com", false, nil}, {"*.cdn.example.net", "cdn.example.net", false, nil},
		{"full:api.example.org", "api.example.org", true, nil}, {"domain:yastatic.net", "yastatic.net", false, nil},
		{"  Rutracker.ORG  # torrents", "rutracker.org", false, nil}, {"user@mail.example.com:25", "mail.example.com", false, nil},
		{"example.com.:8443", "example.com", false, nil}, {"example.com/a?b#c", "example.com", false, nil},
		{"1.2.3.4", "", false, ErrIP}, {"[2001:db8::1]", "", false, ErrIP}, {"2001:db8::1", "", false, ErrIP},
		{"https://93.158.134.11/x", "", false, ErrIP}, {"regexp:x", "", false, ErrUnsupported}, {"keyword:netflix", "", false, ErrUnsupported},
		{"include:google", "", false, ErrUnsupported}, {"exa mple.com", "", false, ErrInvalid}, {"localhost", "", false, ErrInvalid},
		{"-bad.com", "", false, ErrInvalid}, {"", "", false, ErrEmpty}, {"# only a comment", "", false, ErrEmpty},
	} {
		got, err := Normalise(c.in)
		chk(errors.Is(err, c.err) && got.Domain == c.want && got.Exact == c.exact, "%q → %+v %v, want %q exact=%v %v", c.in, got, err, c.want, c.exact, c.err)
	}
	for _, c := range []struct{ in, domain, uni string }{
		{"пример.рф", "xn--e1afmkfd.xn--p1ai", "пример.рф"},
		{"https://Кинопоиск.рф/film", "xn--h1aaecngahu.xn--p1ai", "кинопоиск.рф"},
	} {
		n, err := Normalise(c.in)
		chk(err == nil && n.Domain == c.domain && n.Unicode == c.uni && !n.Exact, "IDN %s: %+v %v", c.in, n, err)
	}
	chk(Unicode("xn--e1afmkfd.xn--p1ai") == "пример.рф" && Unicode("example.com") == "", "Unicode")
	chk(Covers("example.com", "example.com") && Covers("example.com", "a.example.com") && !Covers("example.com", "badexample.com") && !Covers("a.example.com", "example.com"), "Covers")
	chk(slices.Equal(Parents("a.b.c.d"), []string{"b.c.d", "c.d"}) && len(Parents("example.com")) == 0, "Parents")
	for in, want := range map[string]string{"www.claude.ai": "claude.ai", "me.github.io": "me.github.io", "a.b.co.uk": "b.co.uk"} {
		got, err := Registrable(in)
		chk(err == nil && got == want, "Registrable(%s) = %q %v, want %q", in, got, err, want)
	}
}
