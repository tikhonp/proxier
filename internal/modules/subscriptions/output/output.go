// Package output builds subscription responses: format selection, hiding
// unhealthy servers, score suffixes, URIs/stubs, and headers.
package output

import (
	"encoding/base64"
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

const (
	Masked       = endpoint.Masked
	OK           = "ok"
	StubDisabled = "stub-disabled"
	StubExpired  = "stub-expired"
	StubDeleted  = "stub-deleted"
	StubEmpty    = "stub-empty"
	stubPrefix   = "vless://00000000-0000-0000-0000-000000000000@127.0.0.1:1?encryption=none&type=tcp&security=none#"
)

var (
	ErrBadFormat = errors.New("output: format not allowed")
	HideStates   = []string{"blocked", "down", "degraded", "unknown"}
	ScoreModes   = []string{"", "ip", "claude", "chatgpt"}
	scoreLabels  = map[string]string{"ip": "IP", "claude": "Claude", "chatgpt": "ChatGPT"}
	formats      = []Format{
		{"uri-plain", plain},
		{"uri-base64", func(lines []string) []byte { return []byte(base64.StdEncoding.EncodeToString(plain(lines))) }},
	}
	Messages = i18n.Messages{
		"links.stub.disabled":         {EN: "⛔ Link disabled", RU: "⛔ Ссылка отключена"},
		"links.stub.disabled.contact": {EN: "⛔ Link disabled · {contact}", RU: "⛔ Ссылка отключена · {contact}"},
		"links.stub.expired":          {EN: "⏳ Expired on {date}", RU: "⏳ Истекла {date}"},
		"links.stub.expired.contact":  {EN: "⏳ Expired on {date} · {contact}", RU: "⏳ Истекла {date} · {contact}"},
		"links.stub.deleted":          {EN: "⛔ Link removed", RU: "⛔ Ссылка удалена"},
		"links.stub.empty":            {EN: "⚠️ No servers yet", RU: "⚠️ Серверов пока нет"},
	}
)

type (
	Format struct {
		Name   string
		Render func([]string) []byte
	}
	Header struct{ Name, Value string }
	Server struct {
		ID           int64
		Name, Health string
		HealthSince  time.Time
		Endpoints    []endpoint.Endpoint
		Scores       map[string]map[string]float64
	}
	Hide struct {
		On     bool
		States []string
		Grace  time.Duration
	}
	Hidden struct {
		Server Server
		For    time.Duration
	}
	Link struct {
		State   string
		Expires time.Time
	}
	Request struct {
		Link                               Link
		Title, Format, Contact, ScoreNames string
		UpdateHours                        int
		Servers                            []Server
		Hide                               Hide
		Now                                time.Time
		Masked                             bool
	}
	Response struct {
		Outcome   string
		Headers   []Header
		Lines     []string
		Body      []byte
		Served    []Server
		Hidden    []Hidden
		AllHidden bool
	}
)

func plain(lines []string) []byte {
	if len(lines) == 0 {
		return []byte{}
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}
func Lookup(name string) (Format, bool) {
	if i := slices.IndexFunc(formats, func(f Format) bool { return f.Name == name }); i >= 0 {
		return formats[i], true
	}
	return Format{}, false
}
func Names() []string { return []string{"uri-plain", "uri-base64"} }

func PickFormat(query string, allowed []string, def, override string) (string, error) {
	if query != "" {
		if _, ok := Lookup(query); !ok || !slices.Contains(allowed, query) {
			return "", ErrBadFormat
		}
		return query, nil
	}
	if override != "" && slices.Contains(allowed, override) {
		return override, nil
	}
	return def, nil
}

// Escape percent-encodes every byte but A–Z a–z 0–9 - . _ ~ (RFC 3986).
func Escape(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if c := s[i]; 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
		} else {
			b.Write([]byte{'%', hex[c>>4], hex[c&15]})
		}
	}
	return b.String()
}

func StubURI(text string) string { return stubPrefix + Escape(text) }
func StubText(loc *i18n.Localizer, outcome string, expires time.Time, contact string) string {
	sfx := ""
	if contact != "" {
		sfx = ".contact"
	}
	switch outcome {
	case StubDisabled:
		return loc.T("links.stub.disabled"+sfx, i18n.Args{"contact": contact})
	case StubExpired:
		return loc.T("links.stub.expired"+sfx, i18n.Args{"date": loc.Date(expires.Add(-time.Second)), "contact": contact})
	case StubDeleted:
		return loc.T("links.stub.deleted")
	}
	return loc.T("links.stub.empty")
}

func Headers(title string, updateHours int, expires time.Time) []Header {
	var exp int64
	if !expires.IsZero() {
		exp = expires.Unix() - 1
	}
	return []Header{
		{"profile-title", "base64:" + base64.StdEncoding.EncodeToString([]byte(title))},
		{"profile-update-interval", strconv.Itoa(updateHours)},
		{"subscription-userinfo", "upload=0; download=0; total=0; expire=" + strconv.FormatInt(exp, 10)},
		{"content-disposition", "inline; filename*=UTF-8''" + Escape(title) + ".txt"},
	}
}

func Select(servers []Server, h Hide, now time.Time) (served []Server, hidden []Hidden, allHidden bool) {
	for _, s := range servers {
		if d := now.Sub(s.HealthSince); h.On && s.Health != "paused" && slices.Contains(h.States, s.Health) && d >= h.Grace {
			hidden = append(hidden, Hidden{s, d})
		} else {
			served = append(served, s)
		}
	}
	if len(served) == 0 && len(hidden) > 0 {
		return servers, nil, true
	}
	return served, hidden, false
}

func WithScores(servers []Server, mode string) []Server {
	label := scoreLabels[mode]
	if label == "" {
		return servers
	}
	out := slices.Clone(servers)
	for i := range out {
		out[i].Endpoints = slices.Clone(out[i].Endpoints)
		for j := range out[i].Endpoints {
			e := &out[i].Endpoints[j]
			if sc, ok := out[i].Scores[e.Key][mode]; ok && !math.IsNaN(sc) && !math.IsInf(sc, 0) && sc >= 0 && sc <= 100 {
				e.DisplayName += " · " + label + " " + strconv.FormatFloat(sc, 'f', -1, 64)
			}
		}
	}
	return out
}

func URIs(servers []Server, masked bool) (out []string, err error) {
	fn := endpoint.URI
	if masked {
		fn = endpoint.MaskedURI
	}
	for _, s := range servers {
		for _, e := range s.Endpoints {
			u, err := fn(e)
			if err != nil {
				return nil, err
			}
			out = append(out, u)
		}
	}
	return out, nil
}

func Build(loc *i18n.Localizer, r Request) (Response, error) {
	f, ok := Lookup(r.Format)
	if !ok {
		return Response{}, ErrBadFormat
	}
	resp := Response{Headers: Headers(r.Title, r.UpdateHours, r.Link.Expires)}
	switch {
	case r.Link.State == "deleted":
		resp.Outcome = StubDeleted
	case r.Link.State == "disabled":
		resp.Outcome = StubDisabled
	case !r.Link.Expires.IsZero() && !r.Now.Before(r.Link.Expires):
		resp.Outcome = StubExpired
	default:
		resp.Served, resp.Hidden, resp.AllHidden = Select(r.Servers, r.Hide, r.Now)
		lines, err := URIs(WithScores(resp.Served, r.ScoreNames), r.Masked)
		if err != nil {
			return Response{}, err
		}
		if len(lines) == 0 {
			resp.Outcome, resp.Served, resp.Hidden, resp.AllHidden = StubEmpty, nil, nil, false
		} else {
			resp.Outcome, resp.Lines = OK, lines
		}
	}
	if resp.Outcome != OK {
		resp.Lines = []string{StubURI(StubText(loc, resp.Outcome, r.Link.Expires, r.Contact))}
	}
	resp.Body = f.Render(resp.Lines)
	return resp, nil
}
