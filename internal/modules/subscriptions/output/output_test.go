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
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

var (
	now       = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	moscow, _ = time.LoadLocation("Europe/Moscow")
)

func chk(t *testing.T, ok bool, format string, a ...any) {
	t.Helper()
	if !ok {
		t.Errorf(format, a...)
	}
}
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
func nl1() output.Server { return srv(1, "nl-1", "🇳🇱 Netherlands 1") }
func de1() output.Server { return srv(2, "de-1", "🇩🇪 Germany 1") }
func loc(lang i18n.Lang) *i18n.Localizer {
	c := i18n.NewCatalog()
	_ = c.Add("subscriptions", output.Messages)
	return c.Localizer(lang, moscow)
}
func req(servers ...output.Server) output.Request {
	return output.Request{Link: output.Link{State: "active"}, Title: "Family", UpdateHours: 12, Format: "uri-plain", Servers: servers, Contact: "@example_admin", Now: now}
}
func build(t *testing.T, r output.Request) output.Response {
	t.Helper()
	resp, err := output.Build(loc(i18n.EN), r)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestBuildFormatsHeadersStubsAndEscape(t *testing.T) {
	resp := build(t, req(nl1(), de1()))
	chk(t, resp.Outcome == output.OK && len(resp.Lines) == 2 && string(resp.Body) == resp.Lines[0]+"\n"+resp.Lines[1]+"\n" && len(resp.Served) == 2 && len(resp.Hidden) == 0 && !resp.AllHidden, "build: %+v", resp)
	for i, suf := range []string{"#%F0%9F%87%B3%F0%9F%87%B1%20Netherlands%201", "#%F0%9F%87%A9%F0%9F%87%AA%20Germany%201"} {
		chk(t, strings.HasPrefix(resp.Lines[i], "vless://") && strings.HasSuffix(resp.Lines[i], suf), "line %d: %s", i, resp.Lines[i])
	}
	_, err := output.Build(loc(i18n.EN), output.Request{Format: "mihomo"})
	chk(t, err == output.ErrBadFormat, "unknown format: %v", err)
	s := nl1()
	s.Endpoints = append(s.Endpoints, ep("nl-1", "backup", "🇳🇱 Netherlands 1 · backup", 9))
	r3 := build(t, req(s, de1()))
	chk(t, len(r3.Lines) == 3 && strings.HasSuffix(r3.Lines[1], "backup") && strings.HasSuffix(r3.Lines[2], "Germany%201"), "multi-ep: %v", r3.Lines)
	mr := req(nl1(), de1())
	mr.Masked = true
	mresp := build(t, mr)
	for i, sv := range []output.Server{nl1(), de1()} {
		e := sv.Endpoints[0]
		chk(t, !strings.Contains(mresp.Lines[i], e.Credential) && !strings.Contains(mresp.Lines[i], strings.TrimPrefix(e.Params["path"], "/")) &&
			strings.HasPrefix(mresp.Lines[i], "vless://••••••••@"+e.Host+":443?") && strings.Contains(mresp.Lines[i], "&path=%2F••••••••&"), "masked %d: %s", i, mresp.Lines[i])
	}

	br := req(nl1(), de1())
	br.Format = "uri-base64"
	chk(t, string(build(t, br).Body) == base64.StdEncoding.EncodeToString(resp.Body), "base64 body")
	f, _ := output.Lookup("uri-base64")
	chk(t, string(f.Render([]string{"a"})) == "YQo=" && slices.Equal(output.Names(), []string{"uri-plain", "uri-base64"}), "format lookup/names")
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
		chk(t, (err != nil) == c.err && got == c.want && (!c.err || err == output.ErrBadFormat), "%+v: %q %v", c, got, err)
	}
	expires := time.Date(2026, 12, 1, 21, 0, 0, 0, time.UTC)
	wantH := []output.Header{
		{Name: "profile-title", Value: "base64:0KHQtdC80YzRjw=="}, {Name: "profile-update-interval", Value: "12"},
		{Name: "subscription-userinfo", Value: "upload=0; download=0; total=0; expire=1796158799"}, {Name: "content-disposition", Value: "inline; filename*=UTF-8''%D0%A1%D0%B5%D0%BC%D1%8C%D1%8F.txt"},
	}
	chk(t, slices.Equal(output.Headers("Семья", 12, expires), wantH) && output.Headers("Family", 24, time.Time{})[2].Value == "upload=0; download=0; total=0; expire=0", "headers")

	past, noEp := now.Add(-time.Hour), nl1()
	noEp.Endpoints = nil
	for _, c := range []struct {
		link    output.Link
		servers []output.Server
		want    string
	}{
		{output.Link{State: "deleted", Expires: past}, nil, output.StubDeleted},
		{output.Link{State: "disabled", Expires: past}, []output.Server{nl1()}, output.StubDisabled},
		{output.Link{State: "active", Expires: past}, nil, output.StubExpired},
		{output.Link{State: "active", Expires: now}, []output.Server{nl1()}, output.StubExpired},
		{output.Link{State: "active", Expires: now.Add(time.Second)}, nil, output.StubEmpty},
		{output.Link{State: "active"}, []output.Server{noEp}, output.StubEmpty},
		{output.Link{State: "active"}, []output.Server{nl1()}, output.OK},
	} {
		r := req(c.servers...)
		r.Link = c.link
		got := build(t, r)
		chk(t, got.Outcome == c.want && len(got.Headers) == 4 && (c.want == output.OK || (len(got.Lines) == 1 && strings.HasPrefix(got.Lines[0], "vless://00000000-0000-0000-0000-000000000000@127.0.0.1:1?"))), "%+v: %s", c.link, got.Outcome)
	}
	en, ru := loc(i18n.EN), loc(i18n.RU)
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
	const wantURI = "vless://00000000-0000-0000-0000-000000000000@127.0.0.1:1?encryption=none&type=tcp&security=none#%E2%9B%94%20Link%20disabled%20%C2%B7%20%40example_admin"
	chk(t, output.StubURI(output.StubText(en, output.StubDisabled, time.Time{}, "@example_admin")) == wantURI && output.Escape("aZ09-._~ /") == "aZ09-._~%20%2F", "StubURI or Escape")
}

func TestHideAndScoreNames(t *testing.T) {
	h := output.Hide{On: true, States: []string{"blocked", "down"}, Grace: 30 * time.Minute}
	sv := func(base output.Server, health string, age time.Duration) output.Server {
		base.Health, base.HealthSince = health, now.Add(-age)
		return base
	}
	for _, c := range []struct {
		name               string
		servers            []output.Server
		hide               output.Hide
		wantServed, wantHd int
		wantAll            bool
	}{
		{"inside grace", []output.Server{nl1(), sv(de1(), "blocked", 10*time.Minute)}, h, 2, 0, false},
		{"past grace", []output.Server{nl1(), sv(de1(), "blocked", 31*time.Minute)}, h, 1, 1, false},
		{"paused never hides", []output.Server{nl1(), sv(de1(), "paused", 48*time.Hour)}, output.Hide{On: true, States: []string{"blocked", "down", "paused"}, Grace: 30 * time.Minute}, 2, 0, false},
		{"hide off", []output.Server{nl1(), sv(de1(), "blocked", time.Hour)}, output.Hide{States: h.States, Grace: h.Grace}, 2, 0, false},
		{"unchosen state", []output.Server{nl1(), sv(de1(), "degraded", time.Hour)}, h, 2, 0, false},
		{"all hidden fallback", []output.Server{sv(nl1(), "down", time.Hour), sv(de1(), "blocked", 2*time.Hour)}, h, 2, 0, true},
		{"empty", nil, h, 0, 0, false},
	} {
		served, hidden, all := output.Select(c.servers, c.hide, now)
		chk(t, len(served) == c.wantServed && len(hidden) == c.wantHd && all == c.wantAll, "%s", c.name)
	}
	ar := req(sv(nl1(), "down", time.Hour), sv(de1(), "blocked", 2*time.Hour))
	ar.Hide = h
	ab := build(t, ar)
	chk(t, ab.AllHidden && len(ab.Lines) == 2, "all hidden build")

	s := nl1()
	s.Endpoints[0].DisplayName += " · main"
	s.Endpoints = append(s.Endpoints, ep("nl-1", "extra", "🇳🇱 Netherlands 1 · extra", 9))
	s.Scores = map[string]map[string]float64{"main": {"ip": 85.5, "claude": 0, "chatgpt": 63}}
	suffix := map[string]string{"": "", "ip": " · IP 85.5", "claude": " · Claude 0", "chatgpt": " · ChatGPT 63"}
	wantBase := []string{"🇳🇱 Netherlands 1 · main", "🇳🇱 Netherlands 1 · extra", "🇩🇪 Germany 1"}
	for _, mode := range output.ScoreModes {
		for _, format := range output.Names() {
			for _, masked := range []bool{false, true} {
				r := req(s, de1())
				r.ScoreNames, r.Format, r.Masked = mode, format, masked
				resp := build(t, r)
				body := resp.Body
				if format == "uri-base64" {
					body, _ = base64.StdEncoding.DecodeString(string(body))
				}
				chk(t, string(body) == strings.Join(resp.Lines, "\n")+"\n" && s.Endpoints[0].DisplayName == "🇳🇱 Netherlands 1 · main", "format/mutation")
				base, _ := output.URIs(r.Servers, masked)
				for i, line := range resp.Lines {
					gotConn, frag, _ := strings.Cut(line, "#")
					wantConn, _, _ := strings.Cut(base[i], "#")
					name, err := url.PathUnescape(frag)
					want := wantBase[i]
					if i == 0 {
						want += suffix[mode]
					}
					chk(t, err == nil && name == want && gotConn == wantConn, "%s %s masked=%t [%d]: %q vs %q", mode, format, masked, i, name, want)
				}
			}
		}
	}
	for _, state := range []string{"disabled", "deleted"} {
		r := req(s)
		r.Link.State, r.ScoreNames = state, "claude"
		with := build(t, r).Lines
		r.ScoreNames = ""
		chk(t, slices.Equal(with, build(t, r).Lines), "%s stub decorated", state)
	}
}
