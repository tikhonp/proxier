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

const Masked = endpoint.Masked

var (
	ErrBadFormat = errors.New("output: format not allowed")
	HideStates   = []string{"blocked", "down", "degraded", "unknown"}
	ScoreModes   = []string{"", "ip", "claude", "chatgpt"}
	scoreLabels  = map[string]string{"ip": "IP", "claude": "Claude", "chatgpt": "ChatGPT"}
	formats      = []Format{
		{Name: "uri-plain", Render: plain},
		{Name: "uri-base64", Render: func(lines []string) []byte { return []byte(base64.StdEncoding.EncodeToString(plain(lines))) }},
	}
)

type Format struct {
	Name   string
	Render func(lines []string) []byte
}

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

func Names() []string {
	out := make([]string, len(formats))
	for i, f := range formats {
		out[i] = f.Name
	}
	return out
}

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

type Header struct{ Name, Value string }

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

type Server struct {
	ID          int64
	Name        string
	Health      string
	HealthSince time.Time
	Endpoints   []endpoint.Endpoint
	Scores      map[string]map[string]float64
}

type Hide struct {
	On     bool
	States []string
	Grace  time.Duration
}

type Hidden struct {
	Server Server
	For    time.Duration
}

func Select(servers []Server, h Hide, now time.Time) (served []Server, hidden []Hidden, allHidden bool) {
	for _, s := range servers {
		if h.On && s.Health != "paused" && slices.Contains(h.States, s.Health) {
			if d := now.Sub(s.HealthSince); d >= h.Grace {
				hidden = append(hidden, Hidden{Server: s, For: d})
				continue
			}
		}
		served = append(served, s)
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

func URIs(servers []Server, masked bool) ([]string, error) {
	fn := endpoint.URI
	if masked {
		fn = endpoint.MaskedURI
	}
	var out []string
	for _, s := range servers {
		for _, e := range s.Endpoints {
			uri, err := fn(e)
			if err != nil {
				return nil, err
			}
			out = append(out, uri)
		}
	}
	return out, nil
}

type Link struct {
	State   string
	Expires time.Time
}

type Request struct {
	Link                               Link
	Title, Format, Contact, ScoreNames string
	UpdateHours                        int
	Servers                            []Server
	Hide                               Hide
	Now                                time.Time
	Masked                             bool
}

type Response struct {
	Outcome   string
	Headers   []Header
	Lines     []string
	Body      []byte
	Served    []Server
	Hidden    []Hidden
	AllHidden bool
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
