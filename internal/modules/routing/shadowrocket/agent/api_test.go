package agent_test

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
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
	*routingtest.Harness
	T  *testing.T
	ID int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	h := routingtest.New(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	h.List("Main", h.Upstream("anthropic"))
	id := routingtest.Must(h.Mod.Shadowrocket.Create(bg, routingtest.Owner, shadowrocket.New{Name: "iphone", ListID: 1, Policy: "PROXY", Base: base}, events.MemberActor(1)))(t)
	return &env{Harness: h, T: t, ID: id}
}

func (e *env) open(o agent.Open) agent.Opened {
	e.T.Helper()
	o.ConfigID = cmp.Or(o.ConfigID, e.ID)
	o.Problem = cmp.Or(o.Problem, "Shadowrocket says the config has an error; fix it")
	o.Agent = cmp.Or(o.Agent, "claude-code")
	return routingtest.Must(e.Mod.ShadowrocketAgent.OpenSession(bg, o, events.MemberActor(1)))(e.T)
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
	return e.Do(sr)
}

func (e *env) current() shadowrocket.Version {
	e.T.Helper()
	return routingtest.Must(e.Mod.Shadowrocket.Version(bg, e.ID, 0))(e.T)
}
func (e *env) decode(rec *httptest.ResponseRecorder, v any) {
	e.T.Helper()
	sitetest.Must(e.T, json.Unmarshal(rec.Body.Bytes(), v))
}
func (e *env) noLeak(what, s string) {
	e.T.Helper()
	for _, l := range leaks {
		e.Check(!strings.Contains(s, l), "%s holds secret %q", what, l)
	}
}

type checkJSON struct {
	OK          bool         `json:"ok"`
	Errors      []string     `json:"errors"`
	RuleSection int          `json:"rule_section_line"`
	Final       int          `json:"final_line"`
	InsertAt    string       `json:"rules_inserted"`
	Hidden      []agent.Spot `json:"hidden"`
}

func TestOpenSessionAndWiring(t *testing.T) {
	e := newEnv(t)
	ag := e.Mod.ShadowrocketAgent
	for name, tc := range map[string]struct {
		o   agent.Open
		err error
	}{
		"empty problem": {agent.Open{ConfigID: e.ID, Problem: "  ", Agent: "codex"}, agent.ErrNoProblem},
		"unknown agent": {agent.Open{ConfigID: e.ID, Problem: "x", Agent: "gpt"}, agent.ErrBadAgent},
		"no config":     {agent.Open{ConfigID: 99, Problem: "x", Agent: "codex"}, agent.ErrNotFound},
	} {
		_, err := ag.OpenSession(bg, tc.o, "admin")
		e.Check(errors.Is(err, tc.err), "%s: got %v, want %v", name, err, tc.err)
	}
	e.Check(len(e.Events("routing.shadowrocket_agent_session_opened")) == 0, "refused hand-offs recorded events")

	op := e.open(agent.Open{For: 24 * time.Hour})
	e.Check(op.ExpiresAt.Equal(e.Now.Add(8*time.Hour)), "expires %v", op.ExpiresAt)
	sitetest.MustContain(t, op.Prompt, op.Token, "http://proxier.test"+agent.APIPrefix, "Shadowrocket says the config has an error", `"iphone.conf"`, "Every save is live", agent.Masked)
	e.noLeak("prompt", op.Prompt)
	ev := e.Events("routing.shadowrocket_agent_session_opened")
	raw, _ := json.Marshal(ev[0].Payload)
	e.Check(len(ev) == 1 && ev[0].Actor == events.MemberActor(1) && ev[0].Subject == shadowrocket.Subject(e.ID) && !strings.Contains(string(raw), "pxa_"), "opened: %+v", ev)

	sitetest.ExpectCode(t, e.do("GET", "/base", op.Token, "", ""), http.StatusOK)
	second := e.open(agent.Open{For: 30 * time.Minute})
	ended := e.do("GET", "/base", op.Token, "", "")
	sitetest.ExpectCode(t, ended, http.StatusUnauthorized)
	e.Check(strings.Contains(ended.Body.String(), "session ended"), "ended: %s", ended.Body.String())
	closed := e.Events("routing.shadowrocket_agent_session_closed")
	e.Check(len(closed) == 1 && closed[0].Payload["reason"] == "replaced", "replaced: %+v", closed)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"unknown": e.do("GET", "/base", "pxa_"+strings.Repeat("A", 43), "", ""),
		"none":    e.do("GET", "/base", "", "", ""),
		"cookie":  e.Do(sitetest.Req{Path: agent.APIPrefix + "/base", Cookies: []*http.Cookie{e.Login.Cookie}}),
	} {
		e.Check(rec.Code == ended.Code && rec.Body.String() == ended.Body.String() && rec.Header().Get("WWW-Authenticate") == ended.Header().Get("WWW-Authenticate"), "%s differed from ended", name)
	}

	for range 60 {
		sitetest.ExpectCode(t, e.do("GET", "/base", second.Token, "", ""), http.StatusOK)
	}
	lim := e.do("GET", "/base", second.Token, "", "")
	ra, _ := strconv.Atoi(lim.Header().Get("Retry-After"))
	e.Check(lim.Code == http.StatusTooManyRequests && ra >= 1 && ra <= 61, "rate limit: %d %q", lim.Code, lim.Header().Get("Retry-After"))
	e.Advance(time.Minute)
	sitetest.ExpectCode(t, e.do("GET", "/base", second.Token, "", ""), http.StatusOK)
	e.Exec(`UPDATE routing_shadowrocket_agent_sessions SET requests = 600 WHERE id = ?`, second.SessionID)
	sitetest.ExpectCode(t, e.do("GET", "/base", second.Token, "", ""), http.StatusTooManyRequests)

	other := routingtest.Must(e.Mod.Shadowrocket.Create(bg, routingtest.Owner, shadowrocket.New{Name: "ipad", ListID: 1, Policy: "PROXY", Base: base}, "admin"))(t)
	e.Check(errors.Is(ag.Revoke(bg, other, second.SessionID, "admin"), agent.ErrNotFound), "revoke other")
	sitetest.Must(t, ag.Revoke(bg, e.ID, second.SessionID, events.MemberActor(1)))
	sitetest.ExpectCode(t, e.do("GET", "/base", second.Token, "", ""), http.StatusUnauthorized)
	e.Check(errors.Is(ag.Revoke(bg, e.ID, second.SessionID, "admin"), agent.ErrNotOpen), "revoke twice")
	closed = e.Events("routing.shadowrocket_agent_session_closed")
	e.Check(len(closed) == 2 && closed[1].Payload["reason"] == "revoked" && closed[1].Actor == events.MemberActor(1), "revoked: %+v", closed)

	third := e.open(agent.Open{For: 30 * time.Minute})
	e.Advance(31 * time.Minute)
	sitetest.ExpectCode(t, e.do("GET", "/base", third.Token, "", ""), http.StatusUnauthorized)
	e.RunSched(agent.JobType)
	closed = e.Events("routing.shadowrocket_agent_session_closed")
	n, err := ag.Expire(bg, "job:8")
	e.Check(err == nil && n == 0 && len(closed) == 3 && closed[2].Payload["reason"] == "expired" && strings.HasPrefix(closed[2].Actor, "job:"), "expired: n=%d err=%v %+v", n, err, closed)
	fourth := e.open(agent.Open{For: 30 * time.Minute})
	e.Advance(time.Hour)
	op = e.open(agent.Open{})
	closed = e.Events("routing.shadowrocket_agent_session_closed")
	last := closed[len(closed)-1]
	e.Check(last.Payload["reason"] == "expired" && last.Payload["session"] == float64(fourth.SessionID), "unrecorded expiry: %+v", last)
	sitetest.Must(t, e.Mod.Shadowrocket.Delete(bg, e.ID, access.All, "admin"))
	sitetest.ExpectCode(t, e.do("GET", "/base", op.Token, "", ""), http.StatusUnauthorized)
}

func TestAgentReadCheckSaveAndRefusals(t *testing.T) {
	e := newEnv(t)
	op := e.open(agent.Open{})

	// Reads mask secrets.
	rec := e.do("GET", "/base", op.Token, "", "")
	sitetest.ExpectCode(t, rec, http.StatusOK)
	masked := rec.Body.String()
	e.noLeak("GET /base", masked)
	e.Check(rec.Header().Get("ETag") == `"1"`, "etag: %v", rec.Header())
	sitetest.MustContain(t, masked, "Home = "+agent.Masked+"\n", "ca-p12 = "+agent.Masked+"\n", "hostname = *.example.com\n")

	rec = e.do("GET", "/context", op.Token, "", "")
	sitetest.ExpectCode(t, rec, http.StatusOK)
	e.noLeak("GET /context", rec.Body.String())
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
	e.decode(rec, &ctx)
	e.Check(ctx.Config.File == "iphone.conf" && ctx.Config.RoutingList == "Main" && ctx.Config.Policy == "PROXY" && ctx.Config.Rules == 2 && ctx.Config.Version == 1 &&
		ctx.Masked == agent.Masked && ctx.Check.OK && ctx.Check.RuleSection == 7 && ctx.Check.Final == 9 && ctx.Check.InsertAt == "before line 9" && len(ctx.Check.Hidden) == 3, "context: %+v", ctx)

	rec = e.do("GET", "/output", op.Token, "", "")
	sitetest.ExpectCode(t, rec, http.StatusOK)
	e.noLeak("GET /output", rec.Body.String())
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
		e.Check(e.do("PUT", tc.path, op.Token, `"1"`, tc.body).Code == tc.code, "%s: want %d", name, tc.code)
	}
	e.Check(e.current().Number == 1 && e.current().Content == base, "refused saves changed base")

	// Check endpoint.
	for _, tc := range []struct {
		body, insertAt string
		saved, ok      bool
		hidden         int
	}{
		{"[General]\n\n[Rule]\nDOMAIN,example.com,PROXY\n\n[Host]\nexample.com = 1.2.3.4\n", "before line 5, followed by FINAL,DIRECT", false, true, 0},
		{"[General]\n", "nowhere: there is no [Rule] section", false, false, 0},
		{"", "before line 9", true, true, 3},
	} {
		var chk struct {
			Saved bool      `json:"saved"`
			Check checkJSON `json:"check"`
		}
		e.decode(e.do("POST", "/base/check", op.Token, "", tc.body), &chk)
		e.Check(chk.Saved == tc.saved && chk.Check.OK == tc.ok && chk.Check.InsertAt == tc.insertAt && len(chk.Check.Hidden) == tc.hidden, "check %q: %+v", tc.body, chk)
	}

	// Valid save, no-op save, default note, concurrent conflict + CRLF preservation.
	rec = e.do("PUT", "/base?note="+url.QueryEscape("allow example.org"), op.Token, `"1"`, edited)
	sitetest.ExpectCode(t, rec, http.StatusOK)
	e.noLeak("save answer", rec.Body.String())
	var ans struct {
		Version int       `json:"version"`
		ETag    string    `json:"etag"`
		Changed bool      `json:"changed"`
		Check   checkJSON `json:"check"`
	}
	e.decode(rec, &ans)
	v := e.current()
	ev := e.Events("routing.shadowrocket_updated")
	e.Check(ans.Version == 2 && ans.ETag == `"2"` && rec.Header().Get("ETag") == `"2"` && ans.Changed && ans.Check.OK &&
		v.Number == 2 && v.Content == strings.Replace(base, "FINAL,DIRECT", "DOMAIN-SUFFIX,example.org,DIRECT\nFINAL,DIRECT", 1) && v.Note == "allow example.org", "save: %+v %+v", ans, v)
	e.Check(len(ev) == 1 && ev[0].Actor == events.AgentActor(op.SessionID) && ev[0].Payload["changes"] == "base" && ev[0].Payload["version"] == 2.0, "updated: %+v", ev)
	out, _ := e.Mod.Shadowrocket.Output(bg, e.ID, access.All)
	sitetest.MustContain(t, string(out), "DOMAIN-SUFFIX,example.org,DIRECT", "pw-home-1")

	e.decode(e.do("PUT", "/base", op.Token, `"2"`, edited), &ans)
	e.Check(!ans.Changed && ans.Version == 2 && len(e.Events("routing.shadowrocket_updated")) == len(ev), "unchanged save: %+v", ans)
	sitetest.ExpectCode(t, e.do("PUT", "/base", op.Token, `"2"`, strings.Replace(edited, "example.org", "example.net", 1)), http.StatusOK)
	sess, err := e.Mod.ShadowrocketAgent.Current(bg, e.ID)
	e.Check(e.current().Note == "saved by an agent" && err == nil && sess.Saves == 2, "note=%q saves=%d %v", e.current().Note, sess.Saves, err)

	crlf := strings.ReplaceAll(base, "\n", "\r\n")
	_, _, err = e.Mod.Shadowrocket.SaveBase(bg, e.ID, access.All, 3, crlf, "", events.MemberActor(1))
	sitetest.Must(t, err)
	sitetest.ExpectCode(t, e.do("PUT", "/base", op.Token, `"3"`, masked+"# stale\n"), http.StatusPreconditionFailed)
	lf := strings.ReplaceAll(e.do("GET", "/base", op.Token, "", "").Body.String(), "\r\n", "\n")
	sitetest.ExpectCode(t, e.do("PUT", "/base", op.Token, `"4"`, strings.Replace(lf, "bypass-system = true", "bypass-system = false", 1)), http.StatusOK)
	e.Check(e.current().Content == strings.Replace(crlf, "bypass-system = true", "bypass-system = false", 1), "CRLF lost")
}

func TestStreamingBodyTooLargeSingleJSON(t *testing.T) {
	e := newEnv(t)
	op := e.open(agent.Open{})
	big := strings.Repeat("x", 513<<10)

	for _, tc := range []struct {
		method, path, etag string
	}{
		{http.MethodPut, "/base", `"1"`},
		{http.MethodPost, "/base/check", ""},
	} {
		// Wrap strings.Reader so httptest.NewRequest leaves ContentLength = -1
		// (chunked/streaming body) and Auth does not short-circuit on ContentLength.
		req := httptest.NewRequest(tc.method, agent.APIPrefix+tc.path, struct{ io.Reader }{strings.NewReader(big)})
		req.ContentLength = -1
		req.RemoteAddr = sitetest.DefaultAddr
		req.Header.Set("Authorization", "Bearer "+op.Token)
		req.Header.Set("Content-Type", "text/plain")
		if tc.etag != "" {
			req.Header.Set("If-Match", tc.etag)
		}
		rec := httptest.NewRecorder()
		e.Handler.ServeHTTP(rec, req)

		sitetest.ExpectCode(t, rec, http.StatusRequestEntityTooLarge)
		var resp map[string]string
		err := json.Unmarshal(rec.Body.Bytes(), &resp)
		e.Check(err == nil && len(resp) == 1 && resp["error"] == "the request body is too large",
			"%s %s: want single 413 JSON error, got err=%v body=%q", tc.method, tc.path, err, rec.Body.String())
	}
	e.Check(e.current().Number == 1 && e.current().Content == base, "413 changed base")
}
