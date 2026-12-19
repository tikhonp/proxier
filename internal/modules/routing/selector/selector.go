// Package selector implements the pure domain-source selector grammar, tag derivation, and portals.
package selector

import (
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

var (
	ErrEmpty         = errors.New("selector: empty")
	ErrBadURL        = errors.New("selector: only http:// and https:// addresses with a host")
	ErrBadName       = errors.New("selector: not a valid list, site or group name")
	ErrUnknownPortal = errors.New("selector: unknown iplist portal")
	ErrUnknownSource = errors.New("selector: unknown source")
	ErrBadTag        = errors.New("selector: can't make a tag")

	Portals    = []string{"main", "beta", "russia"}
	namedURL   = regexp.MustCompile(`(?i)^([a-z0-9][a-z0-9._-]*)=([a-z][a-z0-9+.-]*://.+)$`)
	v2flyName  = regexp.MustCompile(`^[a-z0-9][a-z0-9._!-]{0,62}$`)
	siteName   = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,252}$`)
	extensions = []string{".txt", ".list", ".lst", ".dat", ".conf", ".md"}
)

type Source string

const (
	V2fly       Source = "v2fly"
	Iplist      Source = "iplist"
	URL         Source = "url"
	Custom      Source = "custom"
	reservedTag        = "telegram-cidr"
)

type Selector struct {
	Source                      Source
	Name, Portal, URL, NamedTag string
}

func Parse(s string) (Selector, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return Selector{}, ErrEmpty
	}
	if m := namedURL.FindStringSubmatch(s); m != nil {
		if err := checkURL(m[2]); err != nil {
			return Selector{}, err
		}
		return Selector{Source: URL, URL: m[2], NamedTag: strings.ToLower(m[1])}, nil
	}
	if strings.Contains(s, "://") {
		if err := checkURL(s); err != nil {
			return Selector{}, err
		}
		return Selector{Source: URL, URL: s}, nil
	}
	prefix, rest, found := strings.Cut(s, ":")
	if !found {
		return named(V2fly, "", strings.ToLower(s))
	}
	rest = strings.ToLower(rest)
	switch strings.ToLower(prefix) {
	case "v2fly":
		return named(V2fly, "", rest)
	case "iplist":
		portal, sel, pinned := strings.Cut(rest, ":")
		if !pinned {
			return named(Iplist, "", rest)
		}
		if !slices.Contains(Portals, portal) {
			return Selector{}, fmt.Errorf("%w '%s'", ErrUnknownPortal, portal)
		}
		return named(Iplist, portal, sel)
	}
	return Selector{}, fmt.Errorf("%w '%s'", ErrUnknownSource, strings.ToLower(prefix))
}

func named(src Source, portal, name string) (Selector, error) {
	re := v2flyName
	if src == Iplist {
		re = siteName
	}
	if !re.MatchString(name) {
		return Selector{}, ErrBadName
	}
	return Selector{Source: src, Name: name, Portal: portal}, nil
}

func checkURL(s string) error {
	u, err := url.Parse(s)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return ErrBadURL
	}
	return nil
}

func (s Selector) String() string {
	switch s.Source {
	case V2fly:
		return "v2fly:" + s.Name
	case Iplist:
		if s.Portal != "" {
			return "iplist:" + s.Portal + ":" + s.Name
		}
		return "iplist:" + s.Name
	case URL:
		if s.NamedTag != "" {
			return s.NamedTag + "=" + s.URL
		}
		return s.URL
	}
	return ""
}

func (s Selector) Pin(portal string) Selector {
	if s.Source == Iplist && s.Portal == "" && portal != Portals[0] {
		s.Portal = portal
	}
	return s
}

func ValidTag(t string) error {
	if !v2flyName.MatchString(t) || t == reservedTag {
		return fmt.Errorf("%w: '%s'", ErrBadTag, t)
	}
	return nil
}

func (s Selector) Tag() (string, error) {
	var t string
	switch s.Source {
	case V2fly, Iplist:
		t = s.Name
	case URL:
		if t = s.NamedTag; t == "" {
			t = urlTag(s.URL)
		}
	default:
		return "", ErrBadTag
	}
	return t, ValidTag(t)
}

func urlTag(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	q := u.Query()
	for _, k := range []string{"site", "group"} {
		if v := q.Get(k); v != "" {
			return strings.ToLower(v)
		}
	}
	p := strings.TrimRight(u.EscapedPath(), "/")
	if p == "" {
		return strings.ToLower(u.Hostname())
	}
	seg := strings.ToLower(p[strings.LastIndexByte(p, '/')+1:])
	for _, ext := range extensions {
		if base, ok := strings.CutSuffix(seg, ext); ok && base != "" {
			return base
		}
	}
	return seg
}

func Slug(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
			continue
		}
		dash = true
	}
	s := b.String()
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}
