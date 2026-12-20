package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/agent"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	bg    = context.Background()
	leaks = []string{"link-token-1", "pass word 1"}
	check = rscriptstest.Check
)

func script() []byte {
	b := paramstest.Replace(paramstest.Annotated(), `:local subUrl "https://files.example.com/subscription"`, `:local subUrl "https://proxier.example/s/link-token-1"`)
	return paramstest.Replace(b, "# END PARAMETERS\n", "# router admin password\n# @secret\n:local adminPass \"pass word 1\"\n# END PARAMETERS\n")
}

type env struct {
	T  *testing.T
	H  *rscriptstest.Harness
	ID int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	h := rscriptstest.New(t)
	id := h.Script("fresh-router", script())
	rscriptstest.Must(h.Mod.Scripts.EditDraft(bg, id, events.MemberActor(1)))(t)
	return &env{t, h, id}
}
func (e *env) open(o agent.Open) agent.Opened {
	e.T.Helper()
	if o.ScriptID == 0 {
		o.ScriptID = e.ID
	}
	if o.Problem == "" {
		o.Problem = "the container does not start on 7.24.5; fix the script"
	}
	if o.Agent == "" {
		o.Agent = "claude-code"
	}
	return rscriptstest.Must(e.H.Mod.Agent.OpenSession(bg, o, events.MemberActor(1)))(e.T)
}
func (e *env) do(method, path, token, etag, body string) *httptest.ResponseRecorder {
	e.T.Helper()
	hdr := http.Header{}
	if token != "" {
		hdr.Set("Authorization", "Bearer "+token)
	}
	if etag != "" {
		hdr.Set("If-Match", etag)
	}
	sr := sitetest.Req{Method: method, Path: agent.APIPrefix + path, Header: hdr}
	if body != "" {
		sr.Body, sr.ContentType = []byte(body), "text/plain"
	}
	return e.H.Site.Do(sr)
}
func (e *env) draftBody() string { return rscriptstest.Must(e.H.Mod.Scripts.Draft(bg, e.ID))(e.T).Body }

func TestAgentWiringMaskingSaveCheckAndContext(t *testing.T) {
	e := newEnv(t)
	ag, sc := e.H.Mod.Agent, e.H.Mod.Scripts
	sitetest.Must(t, sc.DiscardDraft(bg, e.ID, "admin"))
	_, err := ag.OpenSession(bg, agent.Open{ScriptID: e.ID, Problem: "x", Agent: "codex"}, "admin")
	check(t, errors.Is(err, agent.ErrNoDraft), "no draft")
	rscriptstest.Must(sc.EditDraft(bg, e.ID, "admin"))(t)
	op := e.open(agent.Open{For: 24 * time.Hour, IncludeDiff: true})
	ev := e.H.Events("routerscript.agent_session_opened")
	raw, _ := json.Marshal(ev)
	check(t, op.ExpiresAt.Equal(e.H.Now.Add(8*time.Hour)) && len(ev) == 1 && !strings.Contains(string(raw), op.Token), "opened")
	sitetest.MustContain(t, op.Prompt, op.Token, agent.APIPrefix, "the container does not start", "based on version 1")
	sitetest.ExpectCode(t, e.H.Site.Do(sitetest.Req{Path: agent.APIPrefix + "/draft", Cookies: []*http.Cookie{e.H.Login.Cookie}}), 401)
	rec := e.do("GET", "/draft", op.Token, "", "")
	sitetest.ExpectCode(t, rec, 200)
	masked, etag := rec.Body.String(), rec.Header().Get("ETag")
	sitetest.MustNotContain(t, masked, leaks...)
	sitetest.MustContain(t, masked, `:local subUrl "MASKED-BY-PROXIER"`, `:local adminPass "MASKED-BY-PROXIER"`, `:local lanNet "10.20.1"`)
	ctx0, chk0 := e.do("GET", "/context", op.Token, "", ""), e.do("POST", "/draft/check", op.Token, "", "")
	for _, r := range []*httptest.ResponseRecorder{ctx0, chk0} {
		sitetest.ExpectCode(t, r, 200)
		sitetest.MustNotContain(t, r.Body.String(), leaks...)
	}
	type paramInfo struct {
		Name, Default string
		Hidden        bool
	}
	type checkInfo struct {
		OK               bool `json:"ok"`
		Ended            bool `json:"end_marker"`
		Errors, Warnings int
		Parameters       []paramInfo
	}
	type checkResp struct {
		Saved bool
		Check checkInfo
	}
	var chkOut checkResp
	sitetest.Must(t, json.Unmarshal(chk0.Body.Bytes(), &chkOut))
	pByName := map[string]paramInfo{}
	for _, p := range chkOut.Check.Parameters {
		pByName[p.Name] = p
	}
	check(t, chkOut.Saved && pByName["subUrl"] == paramInfo{"subUrl", agent.Masked, true} &&
		pByName["adminPass"] == paramInfo{"adminPass", agent.Masked, true} &&
		pByName["lanNet"] == paramInfo{"lanNet", "10.20.1", false}, "check params")
	edited, before := strings.Replace(masked, `:local lanNet "10.20.1"`, `:local lanNet "10.240.1"`, 1), len(e.H.Events("routerscript.draft_saved"))
	sitetest.ExpectCode(t, e.do("PUT", "/draft", op.Token, "", edited), 428)
	sitetest.ExpectCode(t, e.do("PUT", "/draft", op.Token, `"99"`, edited), 412)
	check(t, len(e.H.Events("routerscript.draft_saved")) == before && rscriptstest.Must(ag.Current(bg, e.ID))(t).Saves == 0, "refused put")
	ok := e.do("PUT", "/draft", op.Token, etag, edited)
	sitetest.ExpectCode(t, ok, 200)
	var putOut struct {
		ETag    string
		Changed bool
		Check   checkInfo
	}
	sitetest.Must(t, json.Unmarshal(ok.Body.Bytes(), &putOut))
	same := e.do("PUT", "/draft", op.Token, putOut.ETag, edited)
	sitetest.ExpectCode(t, same, 200)
	sitetest.MustContain(t, same.Body.String(), `"changed":false`)
	evs := e.H.Events("routerscript.draft_saved")
	check(t, putOut.Changed && putOut.ETag != etag && ok.Header().Get("ETag") == putOut.ETag && putOut.Check.OK && putOut.Check.Ended &&
		e.draftBody() == strings.Replace(string(script()), "10.20.1", "10.240.1", 1) &&
		len(evs) == before+1 && evs[before].Actor == "agent:"+strconv.FormatInt(op.SessionID, 10) &&
		rscriptstest.Must(ag.Current(bg, e.ID))(t).Saves == 1, "put/saves")
	stored := e.draftBody()
	for _, c := range []struct {
		body, want string
		code       int
	}{
		{strings.Replace(edited, ":local adminPass ", ":local rootPass ", 1), "rootPass", 422}, {"\x00binary", "", 422},
		{strings.Repeat("# x\n", 600<<10/4), "512 KiB", 422}, {strings.Repeat("x", 2<<20), "", 413},
	} {
		r := e.do("PUT", "/draft", op.Token, putOut.ETag, c.body)
		sitetest.ExpectCode(t, r, c.code)
		if c.want != "" {
			sitetest.MustContain(t, r.Body.String(), c.want)
		}
	}
	broken := strings.Replace(strings.Replace(edited, "# END PARAMETERS\n", ":local lanNet \"10.1.1\"\n:local passCopy ($adminPass . \"!\")\n# END PARAMETERS\n", 1), ":local proxierKey \"\"\n", "", 1)
	r := e.do("POST", "/draft/check", op.Token, "", broken)
	sitetest.ExpectCode(t, r, 200)
	sitetest.MustNotContain(t, r.Body.String(), leaks...)
	sitetest.MustContain(t, r.Body.String(), "Duplicate parameter lanNet.", "MASKED-BY-PROXIER!", "proxierKey")
	var badOut checkResp
	sitetest.Must(t, json.Unmarshal(r.Body.Bytes(), &badOut))
	check(t, !badOut.Saved && !badOut.Check.OK && badOut.Check.Errors == 1 && badOut.Check.Warnings == 1, "broken check")
	uh := e.do("POST", "/draft/check", op.Token, "", strings.Replace(edited, "# router admin password\n# @secret\n", "# router admin password\n", 1))
	sitetest.ExpectCode(t, uh, 422)
	sitetest.MustNotContain(t, uh.Body.String(), leaks...)
	check(t, e.draftBody() == stored && rscriptstest.Must(ag.Current(bg, e.ID))(t).Saves == 1 && len(e.H.Events("routerscript.draft_saved")) == before+1, "draft/saves unchanged")
	d := rscriptstest.Must(sc.Draft(bg, e.ID))(t)
	adminBody := strings.Replace(d.Body, "pass word 1", "pass word 2", 1)
	rscriptstest.Must(sc.SaveDraft(bg, e.ID, d.Revision, adminBody, "admin"))(t)
	ctxRec := e.do("GET", "/context", op.Token, "", "")
	sitetest.MustNotContain(t, ctxRec.Body.String(), "pass word 1", "pass word 2")
	var ctxOut struct {
		Problem string
		Diff    *string
		Masked  string `json:"masked_value"`
		Script  struct {
			Name, Slug  string
			BaseVersion int `json:"base_version"`
			Revision    int
		}
		Check checkInfo
	}
	sitetest.Must(t, json.Unmarshal(ctxRec.Body.Bytes(), &ctxOut))
	check(t, ctxOut.Diff != nil && !strings.Contains(*ctxOut.Diff, "adminPass") && strings.Contains(*ctxOut.Diff, `+:local lanNet "10.240.1"`) &&
		ctxOut.Script.Name == "fresh-router" && ctxOut.Script.Slug == "fresh-router" && ctxOut.Script.BaseVersion == 1 && ctxOut.Script.Revision == 3 &&
		ctxOut.Masked == agent.Masked && ctxOut.Check.OK && strings.Contains(ctxOut.Problem, "container"), "context")
	sitetest.ExpectCode(t, e.do("PUT", "/draft", op.Token, putOut.ETag, edited+"# agent\n"), 412)
	check(t, e.draftBody() == adminBody && rscriptstest.Must(ag.Current(bg, e.ID))(t).Saves == 1, "stale put preserved admin edit")
	sitetest.MustContain(t, e.do("GET", "/context", e.open(agent.Open{}).Token, "", "").Body.String(), `"diff":null`)
}

func TestAgentCRLFLifecycleAndDocs(t *testing.T) {
	e := newEnv(t)
	ag, sc := e.H.Mod.Agent, e.H.Mod.Scripts
	d := rscriptstest.Must(sc.Draft(bg, e.ID))(t)
	crlf := strings.ReplaceAll(d.Body, "\n", "\r\n")
	rscriptstest.Must(sc.SaveDraft(bg, e.ID, d.Revision, crlf, "admin"))(t)
	op := e.open(agent.Open{})
	rec := e.do("GET", "/draft", op.Token, "", "")
	sitetest.ExpectCode(t, e.do("PUT", "/draft", op.Token, rec.Header().Get("ETag"), strings.Replace(strings.ReplaceAll(rec.Body.String(), "\r\n", "\n"), "10.20.1", "10.240.1", 1)), 200)
	check(t, e.draftBody() == strings.Replace(crlf, "10.20.1", "10.240.1", 1), "CRLF save")
	doc := string(rscriptstest.Must(os.ReadFile("../../../../docs/modules/router-scripts.md"))(t))
	from, to := strings.Index(doc, "## Parameters\n"), strings.Index(doc, "## Generations\n")
	wantDoc := strings.ReplaceAll(strings.TrimRight(doc[from:to], "\n")+"\n", "](../", "](../../../../docs/")
	docsRec := e.do("GET", "/docs/parameters", op.Token, "", "")
	check(t, from >= 0 && to > from && agent.ParameterDocs == wantDoc && docsRec.Code == 200 && docsRec.Body.String() == wantDoc && strings.HasPrefix(docsRec.Header().Get("Content-Type"), "text/markdown"), "docs")
	checkClosed := func(reason, tok string) {
		t.Helper()
		ev := e.H.Events("routerscript.agent_session_closed")
		check(t, len(ev) > 0 && ev[len(ev)-1].Payload["reason"] == reason, "closed %s", reason)
		sitetest.ExpectCode(t, e.do("GET", "/draft", tok, "", ""), 401)
	}
	d = rscriptstest.Must(sc.Draft(bg, e.ID))(t)
	rscriptstest.Must(sc.Publish(bg, e.ID, d.Revision, "", true, "admin"))(t)
	checkClosed("published", op.Token)
	for _, c := range []struct {
		reason string
		close  func(agent.Opened) error
	}{
		{"discarded", func(agent.Opened) error { return sc.DiscardDraft(bg, e.ID, "admin") }},
		{"revoked", func(o agent.Opened) error { return ag.Revoke(bg, e.ID, o.SessionID, "admin") }},
	} {
		rscriptstest.Must(sc.EditDraft(bg, e.ID, "admin"))(t)
		o := e.open(agent.Open{})
		sitetest.Must(t, c.close(o))
		checkClosed(c.reason, o.Token)
	}
	first := e.open(agent.Open{For: 30 * time.Minute})
	second := e.open(agent.Open{For: 30 * time.Minute})
	checkClosed("replaced", first.Token)
	e.H.Advance(time.Hour)
	exp401 := e.do("GET", "/draft", second.Token, "", "")
	for _, r := range []*httptest.ResponseRecorder{e.do("GET", "/draft", "pxa_"+strings.Repeat("A", 43), "", ""), e.do("GET", "/draft", "", "", "")} {
		check(t, exp401.Code == 401 && r.Code == 401 && r.Body.String() == exp401.Body.String() && r.Header().Get("WWW-Authenticate") == exp401.Header().Get("WWW-Authenticate"), "identical 401")
	}
	check(t, rscriptstest.Must(ag.Expire(bg, "job:7"))(t) == 1 && rscriptstest.Must(ag.Expire(bg, "job:8"))(t) == 0, "expire")
	checkClosed("expired", second.Token)
	ev := e.H.Events("routerscript.agent_session_closed")
	check(t, ev[len(ev)-1].Actor == "job:7", "expire actor")
	other := e.H.Script("other", paramstest.WithEnd(paramstest.Today()))
	rscriptstest.Must(sc.EditDraft(bg, other, "admin"))(t)
	o := e.open(agent.Open{ScriptID: other})
	sitetest.Must(t, sc.Delete(bg, other, "admin"))
	sitetest.ExpectCode(t, e.do("GET", "/draft", o.Token, "", ""), 401)
}
