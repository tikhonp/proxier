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
)

func script() []byte {
	b := paramstest.Replace(paramstest.Annotated(),
		`:local subUrl "https://files.example.com/subscription"`, `:local subUrl "https://proxier.example/s/link-token-1"`)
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
	_, err := h.Mod.Scripts.EditDraft(bg, id, events.MemberActor(1))
	sitetest.Must(t, err)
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
	op, err := e.H.Mod.Agent.OpenSession(bg, o, events.MemberActor(1))
	sitetest.Must(e.T, err)
	return op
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

func (e *env) draftBody() string {
	e.T.Helper()
	d, err := e.H.Mod.Scripts.Draft(bg, e.ID)
	sitetest.Must(e.T, err)
	return d.Body
}

func TestAgentWiringMaskingSaveCheckAndContext(t *testing.T) {
	e := newEnv(t)
	ag, sc := e.H.Mod.Agent, e.H.Mod.Scripts

	// no-draft refusal, cookie auth rejected, prompt & opened event safe
	sitetest.Must(t, sc.DiscardDraft(bg, e.ID, "admin"))
	if _, err := ag.OpenSession(bg, agent.Open{ScriptID: e.ID, Problem: "x", Agent: "codex"}, "admin"); !errors.Is(err, agent.ErrNoDraft) {
		t.Fatalf("no draft: %v", err)
	}
	_, err := sc.EditDraft(bg, e.ID, "admin")
	sitetest.Must(t, err)
	op := e.open(agent.Open{For: 24 * time.Hour, IncludeDiff: true})
	if !op.ExpiresAt.Equal(e.H.Now.Add(8 * time.Hour)) {
		t.Errorf("expires %v, want 8h cap", op.ExpiresAt)
	}
	sitetest.MustContain(t, op.Prompt, op.Token, agent.APIPrefix, "the container does not start", "based on version 1")
	ev := e.H.Events("routerscript.agent_session_opened")
	raw, _ := json.Marshal(ev)
	if len(ev) != 1 || strings.Contains(string(raw), op.Token) {
		t.Fatalf("opened event: %s", raw)
	}
	sitetest.ExpectCode(t, e.H.Site.Do(sitetest.Req{Path: agent.APIPrefix + "/draft", Cookies: []*http.Cookie{e.H.Login.Cookie}}), http.StatusUnauthorized)

	// GET /draft, GET /context, POST /draft/check mask secrets
	rec := e.do("GET", "/draft", op.Token, "", "")
	sitetest.ExpectCode(t, rec, http.StatusOK)
	masked, etag := rec.Body.String(), rec.Header().Get("ETag")
	sitetest.MustNotContain(t, masked, leaks...)
	sitetest.MustContain(t, masked, `:local subUrl "MASKED-BY-PROXIER"`, `:local adminPass "MASKED-BY-PROXIER"`, `:local lanNet "10.20.1"`)
	for _, r := range []*httptest.ResponseRecorder{e.do("GET", "/context", op.Token, "", ""), e.do("POST", "/draft/check", op.Token, "", "")} {
		sitetest.ExpectCode(t, r, http.StatusOK)
		sitetest.MustNotContain(t, r.Body.String(), leaks...)
	}
	sitetest.MustContain(t, e.do("POST", "/draft/check", op.Token, "", "").Body.String(), `"saved":true`)

	// PUT /draft preserves secrets, bumps ETag, records agent actor, no-ops unchanged
	edited := strings.Replace(masked, `:local lanNet "10.20.1"`, `:local lanNet "10.240.1"`, 1)
	sitetest.ExpectCode(t, e.do("PUT", "/draft", op.Token, "", edited), http.StatusPreconditionRequired)
	sitetest.ExpectCode(t, e.do("PUT", "/draft", op.Token, `"99"`, edited), http.StatusPreconditionFailed)
	ok := e.do("PUT", "/draft", op.Token, etag, edited)
	sitetest.ExpectCode(t, ok, http.StatusOK)
	var putOut struct {
		ETag    string `json:"etag"`
		Changed bool   `json:"changed"`
		Check   struct {
			OK    bool `json:"ok"`
			Ended bool `json:"end_marker"`
		} `json:"check"`
	}
	sitetest.Must(t, json.Unmarshal(ok.Body.Bytes(), &putOut))
	if !putOut.Changed || putOut.ETag == etag || ok.Header().Get("ETag") != putOut.ETag || !putOut.Check.OK || !putOut.Check.Ended ||
		e.draftBody() != strings.Replace(string(script()), "10.20.1", "10.240.1", 1) {
		t.Fatalf("put answer or body mismatch: %s", ok.Body.String())
	}
	if evs := e.H.Events("routerscript.draft_saved"); evs[len(evs)-1].Actor != "agent:"+strconv.FormatInt(op.SessionID, 10) {
		t.Errorf("actor: %+v", evs[len(evs)-1])
	}
	same := e.do("PUT", "/draft", op.Token, putOut.ETag, edited)
	sitetest.ExpectCode(t, same, http.StatusOK)
	sitetest.MustContain(t, same.Body.String(), `"changed":false`)
	if sess, _ := ag.Current(bg, e.ID); sess.Saves != 1 {
		t.Errorf("saves = %d, want 1", sess.Saves)
	}

	// refusals leave draft untouched
	stored := e.draftBody()
	for _, c := range []struct {
		body, want string
		code       int
	}{
		{strings.Replace(edited, ":local adminPass ", ":local rootPass ", 1), "rootPass", http.StatusUnprocessableEntity},
		{"\x00binary", "", http.StatusUnprocessableEntity},
		{strings.Repeat("# x\n", 600<<10/4), "512 KiB", http.StatusUnprocessableEntity},
		{strings.Repeat("x", 2<<20), "", http.StatusRequestEntityTooLarge},
	} {
		r := e.do("PUT", "/draft", op.Token, putOut.ETag, c.body)
		sitetest.ExpectCode(t, r, c.code)
		if c.want != "" {
			sitetest.MustContain(t, r.Body.String(), c.want)
		}
	}
	if e.draftBody() != stored {
		t.Fatal("refused save modified draft")
	}

	// unsaved check: duplicate error, derived secret masked, gone param warns, draft untouched
	broken := strings.Replace(strings.Replace(edited, "# END PARAMETERS\n", ":local lanNet \"10.1.1\"\n:local passCopy ($adminPass . \"!\")\n# END PARAMETERS\n", 1), ":local proxierKey \"\"\n", "", 1)
	r := e.do("POST", "/draft/check", op.Token, "", broken)
	sitetest.ExpectCode(t, r, http.StatusOK)
	sitetest.MustNotContain(t, r.Body.String(), leaks...)
	sitetest.MustContain(t, r.Body.String(), "Duplicate parameter lanNet.", "MASKED-BY-PROXIER!", "proxierKey")
	if e.draftBody() != stored {
		t.Fatal("check saved draft")
	}

	// context diff hides secret changes, shows plain changes; admin save invalidates ETag; IncludeDiff=false -> null
	d, _ := sc.Draft(bg, e.ID)
	_, err = sc.SaveDraft(bg, e.ID, d.Revision, strings.Replace(d.Body, "pass word 1", "pass word 2", 1), "admin")
	sitetest.Must(t, err)
	ctxRec := e.do("GET", "/context", op.Token, "", "")
	sitetest.MustNotContain(t, ctxRec.Body.String(), "pass word 1", "pass word 2")
	var ctxOut struct{ Diff *string }
	sitetest.Must(t, json.Unmarshal(ctxRec.Body.Bytes(), &ctxOut))
	if ctxOut.Diff == nil || strings.Contains(*ctxOut.Diff, "adminPass") || !strings.Contains(*ctxOut.Diff, `+:local lanNet "10.240.1"`) {
		t.Fatalf("context diff: %v", ctxOut.Diff)
	}
	sitetest.ExpectCode(t, e.do("PUT", "/draft", op.Token, putOut.ETag, edited+"# agent\n"), http.StatusPreconditionFailed)
	noDiff := e.open(agent.Open{})
	sitetest.MustContain(t, e.do("GET", "/context", noDiff.Token, "", "").Body.String(), `"diff":null`)
}

func TestAgentCRLFLifecycleAndDocs(t *testing.T) {
	e := newEnv(t)
	ag, sc := e.H.Mod.Agent, e.H.Mod.Scripts
	d, _ := sc.Draft(bg, e.ID)
	crlf := strings.ReplaceAll(d.Body, "\n", "\r\n")
	_, err := sc.SaveDraft(bg, e.ID, d.Revision, crlf, "admin")
	sitetest.Must(t, err)
	op := e.open(agent.Open{})
	rec := e.do("GET", "/draft", op.Token, "", "")
	lf := strings.ReplaceAll(rec.Body.String(), "\r\n", "\n")
	sitetest.ExpectCode(t, e.do("PUT", "/draft", op.Token, rec.Header().Get("ETag"), strings.Replace(lf, "10.20.1", "10.240.1", 1)), http.StatusOK)
	if e.draftBody() != strings.Replace(crlf, "10.20.1", "10.240.1", 1) {
		t.Fatal("CRLF save corrupted line endings or secrets")
	}

	// parameter docs in sync with docs/modules/router-scripts.md and served as markdown
	raw, err := os.ReadFile("../../../../docs/modules/router-scripts.md")
	sitetest.Must(t, err)
	doc := string(raw)
	from, to := strings.Index(doc, "## Parameters\n"), strings.Index(doc, "## Generations\n")
	wantDoc := strings.ReplaceAll(strings.TrimRight(doc[from:to], "\n")+"\n", "](../", "](../../../../docs/")
	docsRec := e.do("GET", "/docs/parameters", op.Token, "", "")
	if from < 0 || to < from || agent.ParameterDocs != wantDoc || docsRec.Code != http.StatusOK || docsRec.Body.String() != wantDoc || !strings.HasPrefix(docsRec.Header().Get("Content-Type"), "text/markdown") {
		t.Fatal("parameter docs out of sync or badly served")
	}

	// publish, discard, revoke, delete each end the session
	checkClosed := func(reason, tok string) {
		t.Helper()
		ev := e.H.Events("routerscript.agent_session_closed")
		if len(ev) == 0 || ev[len(ev)-1].Payload["reason"] != reason {
			t.Fatalf("want closed %s: %+v", reason, ev)
		}
		sitetest.ExpectCode(t, e.do("GET", "/draft", tok, "", ""), http.StatusUnauthorized)
	}
	d, _ = sc.Draft(bg, e.ID)
	_, err = sc.Publish(bg, e.ID, d.Revision, "", true, "admin")
	sitetest.Must(t, err)
	checkClosed("published", op.Token)

	_, err = sc.EditDraft(bg, e.ID, "admin")
	sitetest.Must(t, err)
	op = e.open(agent.Open{})
	sitetest.Must(t, sc.DiscardDraft(bg, e.ID, "admin"))
	checkClosed("discarded", op.Token)

	_, err = sc.EditDraft(bg, e.ID, "admin")
	sitetest.Must(t, err)
	op = e.open(agent.Open{})
	sitetest.Must(t, ag.Revoke(bg, e.ID, op.SessionID, "admin"))
	checkClosed("revoked", op.Token)

	other := e.H.Script("other", paramstest.WithEnd(paramstest.Today()))
	_, err = sc.EditDraft(bg, other, "admin")
	sitetest.Must(t, err)
	op = e.open(agent.Open{ScriptID: other})
	sitetest.Must(t, sc.Delete(bg, other, "admin"))
	sitetest.ExpectCode(t, e.do("GET", "/draft", op.Token, "", ""), http.StatusUnauthorized)
}
