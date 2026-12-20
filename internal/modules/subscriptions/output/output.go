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
	"go.yaml.in/yaml/v3"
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
		{Name: "uri-plain", ContentType: "text/plain; charset=utf-8", Ext: ".txt", Render: func(p Payload) ([]byte, error) { return plain(p.Lines), nil }},
		{Name: "uri-base64", ContentType: "text/plain; charset=utf-8", Ext: ".txt", Render: func(p Payload) ([]byte, error) { return []byte(base64.StdEncoding.EncodeToString(plain(p.Lines))), nil }},
		{Name: "mihomo", ContentType: "text/yaml; charset=utf-8", Ext: ".yaml", Render: renderMihomo},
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
	Payload struct {
		Lines    []string
		Servers  []Server
		StubText string
		Masked   bool
	}
	Format struct {
		Name, ContentType, Ext string
		Render                 func(Payload) ([]byte, error)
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
		Outcome     string
		ContentType string
		Headers     []Header
		Lines       []string
		Body        []byte
		Served      []Server
		Hidden      []Hidden
		AllHidden   bool
	}
)

func plain(lines []string) []byte {
	if len(lines) == 0 {
		return []byte{}
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}
func renderMihomo(p Payload) ([]byte, error) {
	var proxies []any
	if p.StubText != "" {
		proxies = []any{endpoint.MihomoProxy{
			Name:    p.StubText,
			Type:    "vless",
			Server:  "127.0.0.1",
			Port:    1,
			UUID:    "00000000-0000-0000-0000-000000000000",
			Network: "tcp",
		}}
	} else {
		fn := endpoint.Mihomo
		if p.Masked {
			fn = endpoint.MaskedMihomo
		}
		for _, s := range p.Servers {
			for _, e := range s.Endpoints {
				node, err := fn(e)
				if err != nil {
					return nil, err
				}
				proxies = append(proxies, node)
			}
		}
	}
	return yaml.Marshal(struct {
		Proxies []any `yaml:"proxies"`
	}{Proxies: proxies})
}

func Lookup(name string) (Format, bool) {
	if i := slices.IndexFunc(formats, func(f Format) bool { return f.Name == name }); i >= 0 {
		return formats[i], true
	}
	return Format{}, false
}
func Names() []string { return []string{"uri-plain", "uri-base64", "mihomo"} }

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
	return HeadersFor(title, updateHours, expires, ".txt")
}

func HeadersFor(title string, updateHours int, expires time.Time, ext string) []Header {
	var exp int64
	if !expires.IsZero() {
		exp = expires.Unix() - 1
	}
	return []Header{
		{"profile-title", "base64:" + base64.StdEncoding.EncodeToString([]byte(title))},
		{"profile-update-interval", strconv.Itoa(updateHours)},
		{"subscription-userinfo", "upload=0; download=0; total=0; expire=" + strconv.FormatInt(exp, 10)},
		{"content-disposition", "inline; filename*=UTF-8''" + Escape(title) + ext},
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
	resp := Response{ContentType: f.ContentType, Headers: HeadersFor(r.Title, r.UpdateHours, r.Link.Expires, f.Ext)}
	var scored []Server
	switch {
	case r.Link.State == "deleted":
		resp.Outcome = StubDeleted
	case r.Link.State == "disabled":
		resp.Outcome = StubDisabled
	case !r.Link.Expires.IsZero() && !r.Now.Before(r.Link.Expires):
		resp.Outcome = StubExpired
	default:
		resp.Served, resp.Hidden, resp.AllHidden = Select(r.Servers, r.Hide, r.Now)
		scored = WithScores(resp.Served, r.ScoreNames)
		lines, err := URIs(scored, r.Masked)
		if err != nil {
			return Response{}, err
		}
		if len(lines) == 0 {
			resp.Outcome, resp.Served, resp.Hidden, resp.AllHidden, scored = StubEmpty, nil, nil, false, nil
		} else {
			resp.Outcome, resp.Lines = OK, lines
		}
	}
	var stubText string
	if resp.Outcome != OK {
		stubText = StubText(loc, resp.Outcome, r.Link.Expires, r.Contact)
		resp.Lines = []string{StubURI(stubText)}
	}
	body, err := f.Render(Payload{Lines: resp.Lines, Servers: scored, StubText: stubText, Masked: r.Masked})
	if err != nil {
		return Response{}, err
	}
	resp.Body = body
	return resp, nil
}
