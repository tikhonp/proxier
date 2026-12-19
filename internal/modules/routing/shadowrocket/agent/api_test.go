package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket/agent"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	bg    = context.Background()
	leaks = []string{"pw-home-1", "203.0.113.9", "pass-3", "MIIKpkey4"}
)

const base = "[General]\nbypass-system = true\n\n[Proxy]\nHome = vless, 203.0.113.9, 443, password=pw-home-1\n\n" +
	"[Rule]\nRULE-SET,https://example.com/ads.list,REJECT\nFINAL,DIRECT\n\n" +
	"[MITM]\nhostname = *.example.com\nca-passphrase = pass-3\nca-p12 = MIIKpkey4\n"

type env struct {
	T  *testing.T
	H  *routingtest.Harness
	ID int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	h := routingtest.New(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.List("Main", h.Upstream("anthropic"))
	id, err := h.Mod.Shadowrocket.Create(bg, routingtest.Owner, shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: base}, events.MemberActor(1))
	sitetest.Must(t, err)
	return &env{T: t, H: h, ID: id}
}

func (e *env) open(o agent.Open) agent.Opened {
	e.T.Helper()
	if o.ConfigID == 0 {
		o.ConfigID = e.ID
	}
	if o.Problem == "" {
		o.Problem = "Shadowrocket says the config has an error; fix it"
	}
	if o.Agent == "" {
		o.Agent = "claude-code"
	}
	op, err := e.H.Mod.ShadowrocketAgent.OpenSession(bg, o, events.MemberActor(1))
	sitetest.Must(e.T, err)
	return op
}

func (e *env) do(method, path, token, etag, body string) *httptest.ResponseRecorder {
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if etag != "" {
		h.Set("If-Match", etag)
	}
	sr := sitetest.Req{Method: method, Path: agent.APIPrefix + path, Header: h}
	if body != "" {
		sr.Body, sr.ContentType = []byte(body), "text/plain"
	}
	return e.H.Site.Do(sr)
}

func (e *env) current() shadowrocket.Version {
	e.T.Helper()
	v, err := e.H.Mod.Shadowrocket.Version(bg, e.ID, 0)
	sitetest.Must(e.T, err)
	return v
}

func decode(t *testing.T, rec *httptest.ResponseRecorder, v any) {
	t.Helper()
	sitetest.Must(t, json.Unmarshal(rec.Body.Bytes(), v))
}

func noLeak(t *testing.T, what, s string) {
	t.Helper()
	for _, l := range leaks {
		if strings.Contains(s, l) {
			t.Errorf("%s holds secret %q", what, l)
		}
	}
}

type checkJSON struct {
	OK          bool     `json:"ok"`
	Errors      []string `json:"errors"`
	RuleSection int      `json:"rule_section_line"`
	Final       int      `json:"final_line"`
	InsertAt    string   `json:"rules_inserted"`
	Hidden      []struct {
		Section, Key string
		Line         int
	} `json:"hidden"`
}

func TestOpenSessionAndWiring(t *testing.T) {
	e := newEnv(t)
	ag := e.H.Mod.ShadowrocketAgent
	for name, tc := range map[string]struct {
		o   agent.Open
		err error
	}{
		"empty problem": {agent.Open{ConfigID: e.ID, Problem: "  ", Agent: "codex"}, agent.ErrNoProblem},
		"unknown agent": {agent.Open{ConfigID: e.ID, Problem: "x", Agent: "gpt"}, agent.ErrBadAgent},
		"no config":     {agent.Open{ConfigID: 99, Problem: "x", Agent: "codex"}, agent.ErrNotFound},
	} {
		if _, err := ag.OpenSession(bg, tc.o, "admin"); !errors.Is(err, tc.err) {
			t.Errorf("%s: got %v, want %v", name, err, tc.err)
		}
	}
	if len(e.H.Events("routing.shadowrocket_agent_session_opened")) != 0 {
		t.Fatal("refused hand-offs recorded events")
	}

	op := e.open(agent.Open{For: 24 * time.Hour})
	if !op.ExpiresAt.Equal(e.H.Now.Add(8 * time.Hour)) {
		t.Errorf("expires %v", op.ExpiresAt)
	}
	sitetest.MustContain(t, op.Prompt, op.Token, "http://proxier.test"+agent.APIPrefix, "Shadowrocket says the config has an error", `"iphone.conf"`, "Every save is live", agent.Masked)
	noLeak(t, "prompt", op.Prompt)
	ev := e.H.Events("routing.shadowrocket_agent_session_opened")
	raw, _ := json.Marshal(ev[0].Payload)
	if len(ev) != 1 || ev[0].Actor != events.MemberActor(1) || ev[0].Subject != shadowrocket.Subject(e.ID) || strings.Contains(string(raw), "pxa_") {
		t.Fatalf("opened: %+v", ev)
	}

	sitetest.ExpectCode(t, e.do("GET", "/base", "", "", ""), http.StatusUnauthorized)
	sitetest.ExpectCode(t, e.H.Site.Do(sitetest.Req{Path: agent.APIPrefix + "/base", Cookies: []*http.Cookie{e.H.Login.Cookie}}), http.StatusUnauthorized)
	sitetest.ExpectCode(t, e.do("GET", "/base", op.Token, "", ""), http.StatusOK)

	other, err := e.H.Mod.Shadowrocket.Create(bg, routingtest.Owner, shadowrocket.New{Name: "ipad", ListID: 1, Policy: "PROXY", Base: base}, "admin")
	sitetest.Must(t, err)
	if err := ag.Revoke(bg, other, op.SessionID, "admin"); !errors.Is(err, agent.ErrNotFound) {
		t.Errorf("revoke other: %v", err)
	}
	sitetest.Must(t, ag.Revoke(bg, e.ID, op.SessionID, events.MemberActor(1)))
	sitetest.ExpectCode(t, e.do("GET", "/base", op.Token, "", ""), http.StatusUnauthorized)

	e.open(agent.Open{For: 30 * time.Minute})
	e.H.Advance(31 * time.Minute)
	e.H.StartJobs()
	e.H.RunSchedule(agent.JobType)
	e.H.Drain()
	if closed := e.H.Events("routing.shadowrocket_agent_session_closed"); len(closed) != 2 || closed[1].Payload["reason"] != "expired" || !strings.HasPrefix(closed[1].Actor, "job:") {
		t.Errorf("closed: %+v", closed)
	}
	op = e.open(agent.Open{})
	sitetest.Must(t, e.H.Mod.Shadowrocket.Delete(bg, e.ID, access.All, "admin"))
	sitetest.ExpectCode(t, e.do("GET", "/base", op.Token, "", ""), http.StatusUnauthorized)
}

func TestAgentReadCheckSaveAndRefusals(t *testing.T) {
	e := newEnv(t)
	op := e.open(agent.Open{})

	// Reads mask secrets.
	rec := e.do("GET", "/base", op.Token, "", "")
	sitetest.ExpectCode(t, rec, http.StatusOK)
	noLeak(t, "GET /base", rec.Body.String())
	if rec.Header().Get("ETag") != `"1"` {
		t.Errorf("etag: %v", rec.Header())
	}
	sitetest.MustContain(t, rec.Body.String(), "Home = "+agent.Masked+"\n", "ca-p12 = "+agent.Masked+"\n", "hostname = *.example.com\n")
	masked := rec.Body.String()

	rec = e.do("GET", "/context", op.Token, "", "")
	sitetest.ExpectCode(t, rec, http.StatusOK)
	noLeak(t, "GET /context", rec.Body.String())
	sitetest.MustNotContain(t, rec.Body.String(), "/r/")
	var ctx struct {
		Config struct {
			File        string `json:"file"`
			RoutingList string `json:"routing_list"`
			Policy      string `json:"rule_policy"`
			Rules       int    `json:"rules_inserted"`
			Version     int    `json:"base_version"`
		} `json:"config"`
		Masked string    `json:"masked_value"`
		Check  checkJSON `json:"check"`
	}
	decode(t, rec, &ctx)
	if ctx.Config.File != "iphone.conf" || ctx.Config.RoutingList != "Main" || ctx.Config.Policy != "PROXY" || ctx.Config.Rules != 2 || ctx.Config.Version != 1 || ctx.Masked != agent.Masked ||
		!ctx.Check.OK || ctx.Check.RuleSection != 7 || ctx.Check.Final != 9 || ctx.Check.InsertAt != "before line 9" || len(ctx.Check.Hidden) != 3 {
		t.Errorf("context: %+v", ctx)
	}

	rec = e.do("GET", "/output", op.Token, "", "")
	sitetest.ExpectCode(t, rec, http.StatusOK)
	noLeak(t, "GET /output", rec.Body.String())
	sitetest.MustContain(t, rec.Body.String(), "DOMAIN-SUFFIX,anthropic.com,PROXY\n", "Home = "+agent.Masked)

	// ETag + refusals keep v1 untouched.
	edited := strings.Replace(masked, "FINAL,DIRECT", "DOMAIN-SUFFIX,example.org,DIRECT\nFINAL,DIRECT", 1)
	sitetest.ExpectCode(t, e.do("PUT", "/base", op.Token, "", edited), http.StatusPreconditionRequired)
	sitetest.ExpectCode(t, e.do("PUT", "/base", op.Token, `"7"`, edited), http.StatusPreconditionFailed)
	for name, tc := range map[string]struct {
		path, body string
		code       int
	}{
		"renamed proxy": {"/base", strings.Replace(masked, "Home = ", "House = ", 1), http.StatusUnprocessableEntity},
		"mask on rule":  {"/base", strings.Replace(masked, "FINAL,DIRECT", "FINAL,"+agent.Masked, 1), http.StatusUnprocessableEntity},
		"no [Rule]":     {"/base", strings.Replace(masked, "[Rule]", "[Rules]", 1), http.StatusUnprocessableEntity},
		"not UTF-8":     {"/base", masked + "\xff\xfe", http.StatusUnprocessableEntity},
		"over 256 KiB":  {"/base", masked + "#" + strings.Repeat("x", 256<<10) + "\n", http.StatusUnprocessableEntity},
		"over 512 KiB":  {"/base", strings.Repeat("x", 513<<10), http.StatusRequestEntityTooLarge},
		"empty":         {"/base", "", http.StatusUnprocessableEntity},
		"note too long": {"/base?note=" + strings.Repeat("n", 201), masked + "# x\n", http.StatusUnprocessableEntity},
	} {
		if rec := e.do("PUT", tc.path, op.Token, `"1"`, tc.body); rec.Code != tc.code {
			t.Errorf("%s: got %d, want %d", name, rec.Code, tc.code)
		}
	}
	if v := e.current(); v.Number != 1 || v.Content != base {
		t.Fatalf("refused saves changed base: v%d", v.Number)
	}

	// Check endpoint.
	var chk struct {
		Saved bool      `json:"saved"`
		Check checkJSON `json:"check"`
	}
	decode(t, e.do("POST", "/base/check", op.Token, "", "[General]\n\n[Rule]\nDOMAIN,example.com,PROXY\n\n[Host]\nexample.com = 1.2.3.4\n"), &chk)
	if chk.Saved || !chk.Check.OK || chk.Check.InsertAt != "before line 5, followed by FINAL,DIRECT" {
		t.Errorf("check no FINAL: %+v", chk)
	}
	decode(t, e.do("POST", "/base/check", op.Token, "", "[General]\n"), &chk)
	if chk.Check.OK || chk.Check.InsertAt != "nowhere: there is no [Rule] section" {
		t.Errorf("check no rule: %+v", chk)
	}
	decode(t, e.do("POST", "/base/check", op.Token, "", ""), &chk)
	if !chk.Saved || !chk.Check.OK || len(chk.Check.Hidden) != 3 {
		t.Errorf("check saved: %+v", chk)
	}

	// Valid save, no-op save, default note, concurrent conflict + CRLF preservation.
	rec = e.do("PUT", "/base?note="+url.QueryEscape("allow example.org"), op.Token, `"1"`, edited)
	sitetest.ExpectCode(t, rec, http.StatusOK)
	noLeak(t, "save answer", rec.Body.String())
	var ans struct {
		Version int       `json:"version"`
		ETag    string    `json:"etag"`
		Changed bool      `json:"changed"`
		Check   checkJSON `json:"check"`
	}
	decode(t, rec, &ans)
	if ans.Version != 2 || ans.ETag != `"2"` || !ans.Changed || !ans.Check.OK || e.current().Note != "allow example.org" {
		t.Errorf("save: %+v", ans)
	}
	out, _ := e.H.Mod.Shadowrocket.Output(bg, e.ID, access.All)
	sitetest.MustContain(t, string(out), "DOMAIN-SUFFIX,example.org,DIRECT", "pw-home-1")

	evBefore := len(e.H.Events("routing.shadowrocket_updated"))
	decode(t, e.do("PUT", "/base", op.Token, `"2"`, edited), &ans)
	if ans.Changed || ans.Version != 2 || len(e.H.Events("routing.shadowrocket_updated")) != evBefore {
		t.Errorf("unchanged save: %+v", ans)
	}
	sitetest.ExpectCode(t, e.do("PUT", "/base", op.Token, `"2"`, strings.Replace(edited, "example.org", "example.net", 1)), http.StatusOK)
	if e.current().Note != "saved by an agent" {
		t.Errorf("default note: %q", e.current().Note)
	}
	if sess, err := e.H.Mod.ShadowrocketAgent.Current(bg, e.ID); err != nil || sess.Saves != 2 {
		t.Errorf("saves: %d %v", sess.Saves, err)
	}

	crlf := strings.ReplaceAll(base, "\n", "\r\n")
	_, _, err := e.H.Mod.Shadowrocket.SaveBase(bg, e.ID, access.All, 3, crlf, "", events.MemberActor(1))
	sitetest.Must(t, err)
	sitetest.ExpectCode(t, e.do("PUT", "/base", op.Token, `"3"`, masked+"# stale\n"), http.StatusPreconditionFailed)
	lf := strings.ReplaceAll(e.do("GET", "/base", op.Token, "", "").Body.String(), "\r\n", "\n")
	sitetest.ExpectCode(t, e.do("PUT", "/base", op.Token, `"4"`, strings.Replace(lf, "bypass-system = true", "bypass-system = false", 1)), http.StatusOK)
	if e.current().Content != strings.Replace(crlf, "bypass-system = true", "bypass-system = false", 1) {
		t.Error("CRLF lost")
	}
}
