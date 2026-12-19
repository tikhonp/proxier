// Package domain provides pure domain validation, covering, IDN, registrable-domain,
// and user-input normalisation utilities.
package domain

import (
	"errors"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"unicode/utf8"

	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

var (
	nameRe         = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)
	ErrIP          = errors.New("domain: an IP address")
	ErrInvalid     = errors.New("domain: not a valid domain name")
	ErrUnsupported = errors.New("domain: not a domain rule")
	ErrEmpty       = errors.New("domain: empty")
)

type Name struct {
	Domain, Unicode string
	Exact           bool
}

func Valid(d string) bool          { return len(d) <= 253 && nameRe.MatchString(d) }
func Covers(suffix, n string) bool { return n == suffix || strings.HasSuffix(n, "."+suffix) }

func Parents(n string) []string {
	var out []string
	for {
		i := strings.IndexByte(n, '.')
		if i < 0 {
			return out
		}
		n = n[i+1:]
		if !strings.Contains(n, ".") {
			return out
		}
		out = append(out, n)
	}
}

func Registrable(host string) (string, error) {
	return publicsuffix.EffectiveTLDPlusOne(strings.TrimSuffix(strings.ToLower(host), "."))
}

func Unicode(d string) string {
	if !strings.HasPrefix(d, "xn--") && !strings.Contains(d, ".xn--") {
		return ""
	}
	u, err := idna.Display.ToUnicode(d)
	if err != nil || u == d {
		return ""
	}
	return u
}

func Normalise(s string) (Name, error) {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '#'); i >= 0 && !strings.Contains(s[:i], "://") {
		s = strings.TrimSpace(s[:i])
	}
	s = strings.ToLower(s)
	if s == "" {
		return Name{}, ErrEmpty
	}
	for _, p := range []string{"regexp:", "keyword:", "include:"} {
		if strings.HasPrefix(s, p) {
			return Name{}, ErrUnsupported
		}
	}
	var n Name
	if rest, ok := strings.CutPrefix(s, "domain:"); ok {
		s = strings.TrimSpace(rest)
	} else if rest, ok := strings.CutPrefix(s, "full:"); ok {
		s, n.Exact = strings.TrimSpace(rest), true
	}
	host, err := hostOf(s)
	if err != nil {
		return Name{}, err
	}
	if rest, ok := strings.CutPrefix(host, "*."); ok {
		host, n.Exact = rest, false
	}
	host = strings.TrimSuffix(host, ".")
	if host == "" {
		return Name{}, ErrEmpty
	}
	if _, err := netip.ParseAddr(host); err == nil {
		return Name{}, ErrIP
	}
	n.Domain = host
	for i := 0; i < len(host); i++ {
		if host[i] >= utf8.RuneSelf {
			a, err := idna.Lookup.ToASCII(host)
			if err != nil {
				return Name{}, ErrInvalid
			}
			n.Domain, n.Unicode = a, host
			break
		}
	}
	if !Valid(n.Domain) {
		return Name{}, ErrInvalid
	}
	return n, nil
}

func hostOf(s string) (string, error) {
	if strings.Contains(s, "://") {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" {
			return "", ErrInvalid
		}
		s = u.Host
	} else if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	if i := strings.LastIndexByte(s, '@'); i >= 0 {
		s = s[i+1:]
	}
	if strings.HasPrefix(s, "[") {
		if i := strings.IndexByte(s, ']'); i > 0 {
			if _, err := netip.ParseAddr(s[1:i]); err == nil {
				return "", ErrIP
			}
		}
		return "", ErrInvalid
	}
	if _, err := netip.ParseAddr(s); err == nil {
		return "", ErrIP
	}
	if i := strings.LastIndexByte(s, ':'); i >= 0 && digits(s[i+1:]) {
		s = s[:i]
	}
	return s, nil
}

func digits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
