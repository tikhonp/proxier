package mihomo_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/mihomo"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestMihomoAgent(t *testing.T) {
	h := routingtest.New(t)
	mh := h.Mod.Mihomo
	const original = customTemplate + `secret: "secret-value"
authentication: ["member:private-value"]
proxies:
  - {name: edge, password: inline-value}
listeners:
  - name: test
    private-key: |
      multiline-value
`
	id := routingtest.Must(mh.CreateTemplate(bg, routingtest.Owner, "Shared", original, "", "admin"))(t)
	tpl := routingtest.Must(mh.GetTemplate(bg, id, access.All))(t)
	open := func() string {
		op := routingtest.Must(mh.OpenAgent(bg, tpl, "Fix DNS", "codex", time.Hour, "admin"))(t)
		sitetest.MustContain(t, op.Prompt, "You are Codex.", op.Token, mihomo.AgentPrefix, "Fix DNS", "Every save is live")
		return op.Token
	}
	token := open()
	request := func(method, path, tag, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		header := http.Header{"Authorization": {"Bearer " + token}}
		if tag != "" {
			header.Set("If-Match", tag)
		}
		rec := h.Do(sitetest.Req{Method: method, Path: mihomo.AgentPrefix + path, Header: header, Body: []byte(body), ContentType: "text/plain"})
		sitetest.ExpectCode(t, rec, want)
		h.Check(!strings.Contains(rec.Body.String(), "-value"), "secret in %s response", path)
		return rec
	}
	sitetest.MustContain(t, request("GET", "/context", "", "", 200).Body.String(), `"problem":"Fix DNS"`, `"name":"Shared"`, `"hidden":4`)
	get := request("GET", "/template", "", "", 200)
	tag, body := get.Header().Get("ETag"), get.Body.String()
	h.Check(tag == `"1"` && get.Header().Get("Cache-Control") == "no-store", "template headers: %v", get.Header())
	sitetest.MustContain(t, body, "{{proxy_url}}", "MASKED-BY-PROXIER")
	sitetest.MustContain(t, request("GET", "/output", "", "", 200).Body.String(), "https://proxier.example/s/example?format=mihomo", "rules.txt", "rules.yaml")
	sitetest.MustContain(t, request("POST", "/template/check", "", "", 200).Body.String(), `"saved":true`, `"ok":true`)
	for _, bad := range []string{
		"bad: [", body + "---\na: 1",
		strings.Replace(body, "secret:", "stolen:", 1),
		strings.Replace(body, "MASKED-BY-PROXIER", "other", 1),
		body + "# MASKED-BY-PROXIER",
		body + "extra: 'https://example.invalid/?url={{proxy_url}}'\n",
		body + "other: '{{rules_url}}'\n",
		body + "extra: '{{rules_yaml_url}}'\n",
		strings.Replace(body, "{{proxy_url}}", "{{rules_url}}", 1)} {
		sitetest.MustContain(t, request("POST", "/template/check", "", bad, 200).Body.String(), `"ok":false`)
		request("PUT", "/template", tag, bad, 422)
	}
	request("PUT", "/template", "", body, 428)
	request("PUT", "/template", tag, "", 422)
	request("PUT", "/template?note="+strings.Repeat("x", 201), tag, body, 422)
	request("PUT", "/template", tag, strings.Repeat("x", mihomo.MaxTemplate*2+1), 413)
	sitetest.MustContain(t, request("PUT", "/template", tag, body, 200).Body.String(), `"changed":false`)
	linkID := h.Links.Add(1, "mac-link", "Family", "active")
	cfgID := routingtest.Must(mh.CreateConfig(bg, routingtest.Owner, mihomo.NewConfig{
		Name: "mac", TemplateID: id, ListID: 1, LinkMode: mihomo.LinkExisting, LinkID: linkID,
	}, "admin"))(t)
	cfgURL := routingtest.Must(mh.ConfigURL(bg, cfgID, access.All))(t)
	edit := strings.Replace(body, "mode: rule", "mode: global", 1)
	edit = strings.Replace(edit, "rule-providers:", `rule-providers:
  remote: {type: http, url: "https://example.test/remote-value"}
  local: {type: inline, payload: ["local-value.test"]}`, 1)
	sitetest.MustContain(t, request("POST", "/template/check", "", edit, 200).Body.String(), `"ok":true`, `"saved":false`)
	h.Check(len(h.Events("routing.mihomo_template_updated")) == 0, "check or unchanged save wrote a version")
	put := request("PUT", "/template?note=changed", tag, edit, 200)
	h.Check(put.Header().Get("ETag") == `"2"`, "etag after save")
	request("PUT", "/template", tag, body, 412)
	masked := request("GET", "/template", "", "", 200).Body.String()
	h.Check(strings.Count(masked, "MASKED-BY-PROXIER") == 6, "new provider fields were not masked")
	live := fetch(h, "GET", pathOf(cfgURL))
	sitetest.ExpectCode(t, live, 200)
	sitetest.MustContain(t, live.Body.String(), "mode: global", "secret-value", "remote-value", "local-value.test", "?format=mihomo")
	sitetest.Must(t, mh.DeleteConfig(bg, cfgID, access.All, "admin"))
	v := routingtest.Must(mh.TemplateVersion(bg, id, 0))(t)
	h.Check(v.Number == 2 && v.Note == "changed", "saved version %d note %q", v.Number, v.Note)
	sitetest.MustContain(t, v.Content, "mode: global", "secret-value", "member:private-value", "inline-value", "multiline-value")
	sess := routingtest.Must(mh.Agent.Current(bg, id))(t)
	ev := h.Events("routing.mihomo_template_updated")
	h.Check(sess.Saves == 1 && len(ev) == 1 && ev[0].Actor == events.AgentActor(sess.ID), "incorrect save count or actor")
	_, _, err := mh.SaveTemplateVersion(bg, id, access.All, 1, "stale", original, "", "admin")
	h.Check(errors.Is(err, mihomo.ErrTemplateChanged), "stale save: %v", err)
	next := open()
	request("GET", "/template", "", "", 401)
	token = next
	h.Advance(time.Hour)
	request("GET", "/context", "", "", 401)
	h.RunSched(mh.Agent.JobType)
	closed := h.Events("routing.mihomo_agent_session_closed")
	h.Check(len(closed) == 2 && closed[0].Payload["reason"] == "replaced" && closed[1].Payload["reason"] == "expired", "closed: %v", closed)
	token = open()
	sitetest.Must(t, mh.DeleteTemplate(bg, id, access.All, "admin"))
	request("GET", "/template", "", "", 401)
	h.Check(h.Count("SELECT count(*) FROM routing_mihomo_agent_sessions") == 0, "orphan session")
}

func TestAgentMaskProvider(t *testing.T) {
	h := routingtest.New(t)
	mh := h.Mod.Mihomo
	const src = `proxy-providers:
  private: {url: "https://provider.test/private-value", header: {Authorization: ["Bearer hidden-value"]}}
  shared: {url: "{{proxy_url}}", age-secret-key: age-private-value, header: {Authorization: ["secret-value"]}}
proxy-groups: [{name: route, proxies: [DIRECT]}]
`
	id := routingtest.Must(mh.CreateTemplate(bg, routingtest.Owner, "Shared", src, "", "admin"))(t)
	tpl := routingtest.Must(mh.GetTemplate(bg, id, access.All))(t)
	open := func() (string, error) {
		op, err := mh.OpenAgent(bg, tpl, "Fix DNS", "other", time.Hour, "admin")
		return op.Token, err
	}
	token := routingtest.Must(open())(t)
	hdr := http.Header{"Authorization": {"Bearer " + token}}
	get := fetch(h, "GET", mihomo.AgentPrefix+"/template", hdr)
	sitetest.ExpectCode(t, get, 200)
	body := get.Body.String()
	h.Check(!strings.Contains(body, "-value") && strings.Count(body, "MASKED-BY-PROXIER") == 4, "provider credentials exposed")
	sitetest.MustContain(t, body, "{{proxy_url}}", "DIRECT")
	preview := fetch(h, "GET", mihomo.AgentPrefix+"/output", hdr)
	sitetest.ExpectCode(t, preview, 200)
	h.Check(!strings.Contains(preview.Body.String(), "-value"), "provider credentials in preview")
	hdr.Set("If-Match", get.Header().Get("ETag"))
	edit := strings.Replace(body, "{{proxy_url}}", "https://other.invalid/", 1)
	submit := func(method, path, content string, want int) string {
		t.Helper()
		rec := h.Do(sitetest.Req{Method: method, Path: mihomo.AgentPrefix + path, Header: hdr, Body: []byte(content), ContentType: "text/plain"})
		sitetest.ExpectCode(t, rec, want)
		return rec.Body.String()
	}
	sitetest.MustContain(t, submit("POST", "/template/check", edit, 200), `"ok":false`, "original URL")
	sitetest.MustContain(t, submit("PUT", "/template", edit, 422), "original URL")
	submit("PUT", "/template", body+"mode: global\n", 200)
	saved := routingtest.Must(mh.TemplateVersion(bg, id, 0))(t)
	sitetest.MustContain(t, saved.Content, "mode: global", "age-private-value", "secret-value", "{{proxy_url}}")
	for _, bad := range []string{
		"secret: MASKED-BY-PROXIER",
		"alias: &a private-value\nsecret: *a",
		"shared: &a {url: secret}\nproxy-providers: {private: *a}",
		"shared: &a {private: {url: secret}}\nproxy-providers: *a",
		"header: &h {Authorization: [private-value]}\nheaders: *h",
		"proxies: [{name: &alias hidden}, {name: *alias}]",
	} {
		_, _, err := mh.SaveTemplate(bg, id, access.All, tpl.Name, bad, "", "admin")
		sitetest.Must(t, err)
		_, err = open()
		h.Check(errors.Is(err, mihomo.ErrMask), "unsafe handoff: %v", err)
		sitetest.ExpectCode(t, fetch(h, "GET", mihomo.AgentPrefix+"/template", hdr), 422)
	}
}
