package output_test

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	now       = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	moscow, _ = time.LoadLocation("Europe/Moscow")
	cat       = func() *i18n.Catalog { c := i18n.NewCatalog(); _ = c.Add("subscriptions", output.Messages); return c }()
	chk       = substest.Check
)

func ep(name, key, display string, id int64) endpoint.Endpoint {
	host := name + ".hosts.proxier.test"
	return endpoint.Endpoint{
		Key: key, Type: endpoint.VlessXHTTPTLS, Host: host, Port: 443, Credential: fmt.Sprintf("6f1c2b7e-0d3a-4c8e-9a51-%012x", id),
		Params: map[string]string{"path": fmt.Sprintf("/%016x", id*7919), "sni": host, "mode": "stream-up", "fp": "chrome", "alpn": "h2"}, DisplayName: display,
	}
}
func srv(id int64, name, display string) output.Server {
	return output.Server{ID: id, Name: name, Health: "healthy", HealthSince: now.Add(-time.Hour), Endpoints: []endpoint.Endpoint{ep(name, "main", display, id)}}
}
func req(servers ...output.Server) output.Request {
	return output.Request{Link: output.Link{State: "active"}, Title: "Family", UpdateHours: 12, Format: "uri-plain", Servers: servers, Contact: "@example_admin", Now: now}
}
func build(t *testing.T, r output.Request) output.Response {
	resp, err := output.Build(cat.Localizer(i18n.EN, moscow), r)
	sitetest.Must(t, err)
	return resp
}

func TestBuildFormatsHeadersStubsAndEscape(t *testing.T) {
	nl, de := srv(1, "nl-1", "🇳🇱 Netherlands 1"), srv(2, "de-1", "🇩🇪 Germany 1")
	resp := build(t, req(nl, de))
	chk(t, resp.Outcome == output.OK && len(resp.Lines) == 2 && string(resp.Body) == resp.Lines[0]+"\n"+resp.Lines[1]+"\n" && len(resp.Served) == 2 && len(resp.Hidden) == 0 && !resp.AllHidden &&
		strings.HasPrefix(resp.Lines[0], "vless://") && strings.HasSuffix(resp.Lines[0], "#%F0%9F%87%B3%F0%9F%87%B1%20Netherlands%201") &&
		strings.HasPrefix(resp.Lines[1], "vless://") && strings.HasSuffix(resp.Lines[1], "#%F0%9F%87%A9%F0%9F%87%AA%20Germany%201"), "build")
	_, err := output.Build(cat.Localizer(i18n.EN, moscow), output.Request{Format: "mihomo"})
	s := nl
	s.Endpoints = append(slices.Clone(s.Endpoints), ep("nl-1", "backup", "🇳🇱 Netherlands 1 · backup", 9))
	r3 := build(t, req(s, de))
	chk(t, err == output.ErrBadFormat && len(r3.Lines) == 3 && strings.HasSuffix(r3.Lines[1], "backup") && strings.HasSuffix(r3.Lines[2], "Germany%201"), "bad format/multi-ep")
	mr, br := req(nl, de), req(nl, de)
	mr.Masked, br.Format = true, "uri-base64"
	ml := build(t, mr).Lines
	for i, sv := range []output.Server{nl, de} {
		e := sv.Endpoints[0]
		chk(t, !strings.Contains(ml[i], e.Credential) && !strings.Contains(ml[i], strings.TrimPrefix(e.Params["path"], "/")) && strings.HasPrefix(ml[i], "vless://••••••••@"+e.Host+":443?") && strings.Contains(ml[i], "&path=%2F••••••••&"), "masked %d", i)
	}
	f, _ := output.Lookup("uri-base64")
	chk(t, string(build(t, br).Body) == base64.StdEncoding.EncodeToString(resp.Body) && string(f.Render([]string{"a"})) == "YQo=" && slices.Equal(output.Names(), []string{"uri-plain", "uri-base64"}), "base64/names")
	both, plainOnly := []string{"uri-plain", "uri-base64"}, []string{"uri-plain"}
	for _, c := range []struct {
		q, def, over, want string
		allowed            []string
		err                bool
	}{
		{"uri-base64", "uri-plain", "", "uri-base64", both, false}, {"uri-plain", "uri-base64", "uri-base64", "uri-plain", both, false},
		{"mihomo", "uri-plain", "", "", both, true}, {"uri-base64", "uri-plain", "", "", plainOnly, true},
		{"", "uri-plain", "", "uri-plain", both, false}, {"", "uri-plain", "uri-base64", "uri-base64", both, false}, {"", "uri-plain", "uri-base64", "uri-plain", plainOnly, false},
	} {
		got, err := output.PickFormat(c.q, c.allowed, c.def, c.over)
		chk(t, (err != nil) == c.err && got == c.want && (!c.err || err == output.ErrBadFormat), "%+v", c)
	}
	expires, past, noEp := time.Date(2026, 12, 1, 21, 0, 0, 0, time.UTC), now.Add(-time.Hour), nl
	noEp.Endpoints = nil
	chk(t, slices.Equal(output.Headers("Семья", 12, expires), []output.Header{
		{Name: "profile-title", Value: "base64:0KHQtdC80YzRjw=="}, {Name: "profile-update-interval", Value: "12"},
		{Name: "subscription-userinfo", Value: "upload=0; download=0; total=0; expire=1796158799"}, {Name: "content-disposition", Value: "inline; filename*=UTF-8''%D0%A1%D0%B5%D0%BC%D1%8C%D1%8F.txt"},
	}) && output.Headers("Family", 24, time.Time{})[2].Value == "upload=0; download=0; total=0; expire=0", "headers")
	for _, c := range []struct {
		link    output.Link
		servers []output.Server
		want    string
	}{
		{output.Link{State: "deleted", Expires: past}, nil, output.StubDeleted}, {output.Link{State: "disabled", Expires: past}, []output.Server{nl}, output.StubDisabled},
		{output.Link{State: "active", Expires: past}, nil, output.StubExpired}, {output.Link{State: "active", Expires: now}, []output.Server{nl}, output.StubExpired},
		{output.Link{State: "active", Expires: now.Add(time.Second)}, nil, output.StubEmpty}, {output.Link{State: "active"}, []output.Server{noEp}, output.StubEmpty},
		{output.Link{State: "active"}, []output.Server{nl}, output.OK},
	} {
		r := req(c.servers...)
		r.Link = c.link
		got := build(t, r)
		chk(t, got.Outcome == c.want && len(got.Headers) == 4 && (c.want == output.OK || len(got.Lines) == 1 && strings.HasPrefix(got.Lines[0], "vless://00000000-0000-0000-0000-000000000000@127.0.0.1:1?")), "%+v", c.link)
	}
	en, ru := cat.Localizer(i18n.EN, moscow), cat.Localizer(i18n.RU, moscow)
	for _, c := range []struct {
		l                      *i18n.Localizer
		outcome, contact, want string
	}{
		{en, output.StubDisabled, "@example_admin", "⛔ Link disabled · @example_admin"}, {en, output.StubDisabled, "", "⛔ Link disabled"},
		{ru, output.StubDisabled, "@example_admin", "⛔ Ссылка отключена · @example_admin"}, {ru, output.StubDisabled, "", "⛔ Ссылка отключена"},
		{en, output.StubExpired, "@example_admin", "⏳ Expired on 1 Dec 2026 · @example_admin"}, {en, output.StubExpired, "", "⏳ Expired on 1 Dec 2026"},
		{ru, output.StubExpired, "@example_admin", "⏳ Истекла 1 дек 2026 · @example_admin"}, {ru, output.StubExpired, "", "⏳ Истекла 1 дек 2026"},
		{en, output.StubDeleted, "@example_admin", "⛔ Link removed"}, {ru, output.StubDeleted, "@example_admin", "⛔ Ссылка удалена"},
		{en, output.StubEmpty, "@example_admin", "⚠️ No servers yet"}, {ru, output.StubEmpty, "@example_admin", "⚠️ Серверов пока нет"},
	} {
		chk(t, output.StubText(c.l, c.outcome, expires, c.contact) == c.want, "%s %s", c.l.Lang, c.outcome)
	}
	chk(t, output.StubURI(output.StubText(en, output.StubDisabled, time.Time{}, "@example_admin")) == "vless://00000000-0000-0000-0000-000000000000@127.0.0.1:1?encryption=none&type=tcp&security=none#%E2%9B%94%20Link%20disabled%20%C2%B7%20%40example_admin" &&
		output.Escape("aZ09-._~ /") == "aZ09-._~%20%2F", "StubURI/Escape")
}
func TestHideAndScoreNames(t *testing.T) {
	nl, de, h := srv(1, "nl-1", "🇳🇱 Netherlands 1"), srv(2, "de-1", "🇩🇪 Germany 1"), output.Hide{On: true, States: []string{"blocked", "down"}, Grace: 30 * time.Minute}
	sv := func(base output.Server, health string, age time.Duration) output.Server {
		base.Health, base.HealthSince = health, now.Add(-age)
		return base
	}
	for _, c := range []struct {
		servers            []output.Server
		hide               output.Hide
		wantServed, wantHd int
		wantAll            bool
	}{
		{[]output.Server{nl, sv(de, "blocked", 10*time.Minute)}, h, 2, 0, false}, {[]output.Server{nl, sv(de, "blocked", 31*time.Minute)}, h, 1, 1, false},
		{[]output.Server{nl, sv(de, "paused", 48*time.Hour)}, output.Hide{On: true, States: []string{"blocked", "down", "paused"}, Grace: 30 * time.Minute}, 2, 0, false},
		{[]output.Server{nl, sv(de, "blocked", time.Hour)}, output.Hide{States: h.States, Grace: h.Grace}, 2, 0, false}, {[]output.Server{nl, sv(de, "degraded", time.Hour)}, h, 2, 0, false},
		{[]output.Server{sv(nl, "down", time.Hour), sv(de, "blocked", 2*time.Hour)}, h, 2, 0, true}, {nil, h, 0, 0, false},
	} {
		served, hidden, all := output.Select(c.servers, c.hide, now)
		chk(t, len(served) == c.wantServed && len(hidden) == c.wantHd && all == c.wantAll, "select")
	}
	ar := req(sv(nl, "down", time.Hour), sv(de, "blocked", 2*time.Hour))
	ar.Hide = h
	s := nl
	s.Endpoints = append(slices.Clone(s.Endpoints), ep("nl-1", "extra", "🇳🇱 Netherlands 1 · extra", 9))
	s.Endpoints[0].DisplayName += " · main"
	s.Scores = map[string]map[string]float64{"main": {"ip": 85.5, "claude": 0, "chatgpt": 63}}
	chk(t, build(t, ar).AllHidden && len(build(t, ar).Lines) == 2, "all hidden")
	suffix, wantBase := map[string]string{"": "", "ip": " · IP 85.5", "claude": " · Claude 0", "chatgpt": " · ChatGPT 63"}, []string{"🇳🇱 Netherlands 1 · main", "🇳🇱 Netherlands 1 · extra", "🇩🇪 Germany 1"}
	for _, mode := range output.ScoreModes {
		for _, format := range output.Names() {
			for _, masked := range []bool{false, true} {
				r := req(s, de)
				r.ScoreNames, r.Format, r.Masked = mode, format, masked
				resp := build(t, r)
				base, _ := output.URIs(r.Servers, masked)
				body := resp.Body
				if format == "uri-base64" {
					body, _ = base64.StdEncoding.DecodeString(string(body))
				}
				chk(t, string(body) == strings.Join(resp.Lines, "\n")+"\n" && s.Endpoints[0].DisplayName == "🇳🇱 Netherlands 1 · main", "format/mutation")
				for i, line := range resp.Lines {
					gotConn, frag, _ := strings.Cut(line, "#")
					wantConn, _, _ := strings.Cut(base[i], "#")
					name, err := url.PathUnescape(frag)
					chk(t, err == nil && name == wantBase[i]+map[bool]string{true: suffix[mode]}[i == 0] && gotConn == wantConn, "%s %s [%d]", mode, format, i)
				}
			}
		}
	}
	for _, state := range []string{"disabled", "deleted"} {
		r, r0 := req(s), req(s)
		r.Link.State, r0.Link.State, r.ScoreNames = state, state, "claude"
		chk(t, slices.Equal(build(t, r).Lines, build(t, r0).Lines), "%s stub", state)
	}
}
