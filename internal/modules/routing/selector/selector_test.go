package selector

import (
	"errors"
	"strings"
	"testing"
)

func TestSelectorParseTagsPinAndSlug(t *testing.T) {
	for _, c := range []struct {
		in, want, tag string
		err           error
	}{
		{"anthropic", "v2fly:anthropic", "anthropic", nil},
		{"  V2FLY:Anthropic ", "v2fly:anthropic", "anthropic", nil},
		{"v2fly:geolocation-!cn", "v2fly:geolocation-!cn", "geolocation-!cn", nil},
		{"iplist:YouTube.com", "iplist:youtube.com", "youtube.com", nil},
		{"IPLIST:copilot", "iplist:copilot", "copilot", nil},
		{"iplist:beta:apple", "iplist:beta:apple", "apple", nil},
		{"iplist:alpha:apple", "", "", ErrUnknownPortal},
		{"foo:bar", "", "", ErrUnknownSource},
		{"ftp://x/y", "", "", ErrBadURL},
		{"https:///nohost", "", "", ErrBadURL},
		{"Mine=https://Example.com/List.txt", "mine=https://Example.com/List.txt", "mine", nil},
		{"https://example.com/a.txt?x=y", "https://example.com/a.txt?x=y", "a", nil},
		{"v2fly:bad name", "", "", ErrBadName}, {"v2fly:", "", "", ErrBadName}, {"", "", "", ErrEmpty},
	} {
		s, err := Parse(c.in)
		if !errors.Is(err, c.err) {
			t.Errorf("%q: %v, want %v", c.in, err, c.err)
		} else if err == nil {
			if tag, terr := s.Tag(); s.String() != c.want || tag != c.tag || terr != nil {
				t.Errorf("%q -> %q %q %v", c.in, s.String(), tag, terr)
			}
		}
	}
	for in, want := range map[string]string{
		"https://files.example.com/share/x/tunneled-domains.txt":                           "tunneled-domains",
		"mine=https://files.example.com/share/x/list.txt":                                  "mine",
		"https://iplist.opencck.org/?format=text&data=domains&wildcard=1&site=YouTube.com": "youtube.com",
		"https://iplist.opencck.org/?format=text&group=apple":                              "apple",
		"https://example.com/": "example.com", "https://Example.com": "example.com",
		"https://x/a.list": "a", "https://x/dir/": "dir", "https://x/a.b.conf": "a.b", "https://x/list?token=abc=def": "list",
	} {
		if s, err := Parse(in); err != nil || s.Source != URL {
			t.Errorf("%s: %v", in, err)
		} else if got, err := s.Tag(); got != want || err != nil {
			t.Errorf("%s -> %q %v, want %q", in, got, err, want)
		}
	}
	if s, _ := Parse("https://x/.txt"); func() error { _, err := s.Tag(); return err }() == nil {
		t.Error(".txt accepted")
	}
	for _, bad := range []string{"telegram-cidr", "", `a"b`, "a$b", "a b", strings.Repeat("a", 64), "mtvpn:x", "-a", "Abc"} {
		if !errors.Is(ValidTag(bad), ErrBadTag) {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, good := range []string{"geolocation-!cn", "a", "youtube.com", "my_sites", strings.Repeat("a", 63)} {
		if ValidTag(good) != nil {
			t.Errorf("%q rejected", good)
		}
	}
	for _, c := range []struct{ in, portal, want string }{
		{"iplist:x", "main", "iplist:x"}, {"iplist:x", "beta", "iplist:beta:x"},
		{"iplist:russia:x", "beta", "iplist:russia:x"}, {"v2fly:x", "beta", "v2fly:x"},
	} {
		s, _ := Parse(c.in)
		if got := s.Pin(c.portal).String(); got != c.want {
			t.Errorf("Pin(%s, %s) = %s", c.in, c.portal, got)
		}
	}
	for in, want := range map[string]string{
		"My sites": "my-sites", "Мои сайты": "", "  Work -- VPN!! ": "work-vpn", "Кино 2": "2",
		strings.Repeat("ab ", 40): strings.TrimRight(strings.Repeat("ab-", 21), "-"),
	} {
		if got := Slug(in); got != want {
			t.Errorf("Slug(%q) = %q, want %q", in, got, want)
		}
	}
}
