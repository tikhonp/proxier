package agent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/agent"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

type env struct {
	T   *testing.T
	H   *serverstest.Harness
	Ag  *agent.Service
	Now time.Time
	Tpl int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	e := &env{T: t, H: h, Ag: h.Mod.Agent, Now: time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC), Tpl: h.TemplateID}
	e.Ag.Now = func() time.Time { return e.Now }
	if _, err := h.Mod.Templates.EditDraft(bg, e.Tpl, "admin"); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *env) open(o agent.Open) agent.Opened {
	e.T.Helper()
	if o.TemplateID == 0 {
		o.TemplateID = e.Tpl
	}
	if o.Problem == "" {
		o.Problem = "nginx will not start; fix the draft"
	}
	if o.Agent == "" {
		o.Agent = "claude-code"
	}
	op, err := e.Ag.OpenSession(bg, o, "admin")
	if err != nil {
		e.T.Fatalf("open session: %v", err)
	}
	return op
}

func (e *env) do(method, path, token string, body []byte, hdr ...string) *httptest.ResponseRecorder {
	e.T.Helper()
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	for i := 0; i+1 < len(hdr); i += 2 {
		h.Set(hdr[i], hdr[i+1])
	}
	sr := sitetest.Req{Method: method, Path: "/agent/v1" + path, Header: h}
	if body != nil {
		sr.Body, sr.ContentType = body, "application/octet-stream"
	}
	return e.H.Site.Do(sr)
}

func wantStatus(t *testing.T, rec *httptest.ResponseRecorder, want int) {
	t.Helper()
	if rec.Code != want {
		t.Fatalf("status %d, want %d\n%s", rec.Code, want, rec.Body)
	}
}

func wantEnded(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	wantStatus(t, rec, http.StatusUnauthorized)
	if !strings.Contains(rec.Body.String(), "session ended") {
		t.Fatalf("401 without session ended: %s", rec.Body)
	}
}

func (e *env) sess(id int64) agentapi.Session {
	e.T.Helper()
	s, err := e.Ag.ByID(bg, e.H.App.DB.R, id)
	if err != nil {
		e.T.Fatal(err)
	}
	return s
}

type draftResp struct {
	Revision int    `json:"revision"`
	Manifest string `json:"manifest"`
	Files    []struct {
		Path, ETag string
	} `json:"files"`
}

func (e *env) draft(token string) (d draftResp) {
	e.T.Helper()
	rec := e.do("GET", "/draft", token, nil)
	wantStatus(e.T, rec, http.StatusOK)
	if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
		e.T.Fatal(err)
	}
	return d
}

func (d draftResp) etag(path string) string {
	for _, f := range d.Files {
		if f.Path == path {
			return f.ETag
		}
	}
	return ""
}

func TestSessionLifecycleAndWiring(t *testing.T) {
	e := newEnv(t)
	op := e.open(agent.Open{})
	if !strings.HasPrefix(op.Token, "pxa_") || len(op.Token) != 47 || !strings.Contains(op.Prompt, op.Token) ||
		string(e.sess(op.SessionID).TokenLookup) != string(e.H.App.Vault.Lookup(op.Token)) {
		t.Fatalf("token/prompt/hash mismatch: %q", op.Token)
	}
	if e.H.Count(`SELECT (SELECT count(*) FROM servers_agent_sessions WHERE problem LIKE '%pxa_%' OR context LIKE '%pxa_%') + (SELECT count(*) FROM events WHERE payload LIKE '%pxa_%')`) != 0 {
		t.Fatal("cleartext token leaked")
	}
	notifies := false
	for _, typ := range servers.Events {
		notifies = notifies || (typ.Name == "template.agent_session_opened" && typ.Notify)
	}
	if evs := e.H.Events("template.agent_session_opened"); !notifies || len(evs) != 1 || evs[0].Actor != "admin" || evs[0].Payload["expires_at"] == nil || op.ExpiresAt != e.Now.Add(2*time.Hour) {
		t.Fatalf("opened event/notify/expiry mismatch: %+v", evs)
	}
	wantStatus(t, e.do("GET", "/draft", op.Token, nil), http.StatusOK)

	if _, err := e.Ag.OpenSession(bg, agent.Open{TemplateID: e.Tpl, Agent: "codex", Problem: "  "}, "admin"); err == nil {
		t.Fatal("empty problem accepted")
	}
	if _, err := e.Ag.OpenSession(bg, agent.Open{TemplateID: e.Tpl, Agent: "gpt", Problem: "x"}, "admin"); err == nil {
		t.Fatal("unknown agent accepted")
	}

	// Replace -> Revoke -> double Revoke.
	second := e.open(agent.Open{Agent: "codex", For: 30 * time.Minute})
	wantEnded(t, e.do("GET", "/draft", op.Token, nil))
	wantStatus(t, e.do("GET", "/draft", second.Token, nil), http.StatusOK)
	if cur, err := e.Ag.Current(bg, e.Tpl); err != nil || cur.ID != second.SessionID || e.sess(op.SessionID).CloseReason != "replaced" {
		t.Fatalf("replace state wrong: %+v %v", cur, err)
	}
	if err := e.Ag.Revoke(bg, second.SessionID, "admin"); err != nil {
		t.Fatal(err)
	}
	wantEnded(t, e.do("GET", "/draft", second.Token, nil))
	if err := e.Ag.Revoke(bg, second.SessionID, "admin"); err != agent.ErrNotOpen {
		t.Fatalf("second revoke: %v", err)
	}

	// Expiry schedule wiring.
	third := e.open(agent.Open{For: 30 * time.Minute})
	e.Now = e.Now.Add(31 * time.Minute)
	wantEnded(t, e.do("GET", "/draft", third.Token, nil))
	if _, err := e.Ag.Current(bg, e.Tpl); err != store.ErrNotFound {
		t.Fatalf("expired current err = %v", err)
	}
	if s := e.Ag.Schedule(); s.Name != agent.JobType || s.Every != 5*time.Minute {
		t.Fatalf("schedule: %+v", s)
	}
	_, _ = e.H.App.Jobs.EnqueueNow(bg, jobs.Request{Type: agent.JobType, CreatedBy: "schedule:servers.agent_sessions"})
	e.H.Drain()
	if e.sess(third.SessionID).CloseReason != "expired" {
		t.Fatalf("expired reason %q", e.sess(third.SessionID).CloseReason)
	}

	// Draft publish & discard close open sessions.
	for _, publish := range []bool{true, false} {
		e2 := newEnv(t)
		op := e2.open(agent.Open{})
		want := "discarded"
		if publish {
			d, _ := e2.H.Mod.Templates.Draft(bg, e2.Tpl)
			if _, err := e2.H.Mod.Templates.Publish(bg, e2.Tpl, d.Revision, "by hand", true, "admin"); err != nil {
				t.Fatal(err)
			}
			want = "published"
		} else {
			if err := e2.H.Mod.Templates.DiscardDraft(bg, e2.Tpl, "admin"); err != nil {
				t.Fatal(err)
			}
			if _, err := e2.Ag.OpenSession(bg, agent.Open{TemplateID: e2.Tpl, Agent: "codex", Problem: "x"}, "admin"); err == nil {
				t.Fatal("open without draft accepted")
			}
		}
		wantEnded(t, e2.do("GET", "/draft", op.Token, nil))
		if evs := e2.H.Events("template.agent_session_closed"); len(evs) != 1 || evs[0].Payload["reason"] != want {
			t.Fatalf("%s closed events: %+v", want, evs)
		}
	}
}

func TestAgentWriteETagCreateDelete(t *testing.T) {
	e := newEnv(t)
	op := e.open(agent.Open{})
	d := e.draft(op.Token)
	tag := d.etag(manifest.Name)
	rec := e.do("GET", "/draft/files/"+manifest.Name, op.Token, nil)
	wantStatus(t, rec, http.StatusOK)
	if !strings.HasPrefix(tag, `"`+strconv.Itoa(d.Revision)+"-") || rec.Header().Get("ETag") != tag {
		t.Fatalf("ETag mismatch: %s vs %s", rec.Header().Get("ETag"), tag)
	}
	edited := append(rec.Body.Bytes(), []byte("\n# edited by the agent\n")...)
	before := len(e.H.Events("template.draft_saved"))

	put := func(p string, body []byte, hdr ...string) *httptest.ResponseRecorder {
		return e.do("PUT", "/draft/files/"+p, op.Token, body, hdr...)
	}
	wantStatus(t, put(manifest.Name, edited), http.StatusPreconditionRequired)
	wantStatus(t, put(manifest.Name, edited, "If-Match", `"0-0000000000000000"`), http.StatusPreconditionFailed)
	if e.draft(op.Token).Revision != d.Revision || len(e.H.Events("template.draft_saved")) != before {
		t.Fatal("refused write changed draft")
	}

	rec = put(manifest.Name, edited, "If-Match", tag)
	wantStatus(t, rec, http.StatusOK)
	after := e.draft(op.Token)
	if after.Revision != d.Revision+1 || rec.Header().Get("ETag") != after.etag(manifest.Name) || !strings.Contains(after.Manifest, "# edited by the agent") {
		t.Fatalf("after PUT: rev=%d", after.Revision)
	}
	if evs := e.H.Events("template.draft_saved"); len(evs) != before+1 || evs[0].Actor != "agent:"+strconv.FormatInt(op.SessionID, 10) || evs[0].Payload["by"] != "agent" {
		t.Fatalf("draft_saved: %+v", evs)
	}
	wantStatus(t, put(manifest.Name, edited, "If-Match", tag), http.StatusPreconditionFailed)
	wantStatus(t, put(manifest.Name, edited, "If-Match", after.etag(manifest.Name)), http.StatusOK)
	if e.draft(op.Token).Revision != after.Revision || e.sess(op.SessionID).Saves != 1 {
		t.Fatal("identical write counted as a change")
	}

	const p = "site/notes.txt"
	body := []byte("hello")
	wantStatus(t, put(p, body), http.StatusPreconditionRequired)
	wantStatus(t, put(p, body, "If-Match", `"1-ab"`), http.StatusPreconditionFailed)
	wantStatus(t, put(p, body, "If-None-Match", "*"), http.StatusCreated)
	etag := e.draft(op.Token).etag(p)
	wantStatus(t, put(p, body, "If-None-Match", "*"), http.StatusPreconditionRequired)
	for _, bad := range []string{"../etc/passwd", "a//b", ".git/config"} {
		if code := put(bad, body, "If-None-Match", "*").Code; code < 400 || code >= 500 {
			t.Fatalf("PUT %s: %d", bad, code)
		}
	}
	wantStatus(t, e.do("DELETE", "/draft/files/"+p, op.Token, nil), http.StatusPreconditionRequired)
	wantStatus(t, e.do("DELETE", "/draft/files/"+p, op.Token, nil, "If-Match", `"1-ab"`), http.StatusPreconditionFailed)
	wantStatus(t, e.do("DELETE", "/draft/files/"+p, op.Token, nil, "If-Match", etag), http.StatusOK)
	wantStatus(t, e.do("GET", "/draft/files/"+p, op.Token, nil), http.StatusNotFound)
	wantStatus(t, e.do("DELETE", "/draft/files/"+p, op.Token, nil, "If-Match", etag), http.StatusNotFound)
	if e.sess(op.SessionID).Saves != 3 {
		t.Fatalf("saves = %d, want 3", e.sess(op.SessionID).Saves)
	}
}

func TestAgentScopeCookiesAndValidation(t *testing.T) {
	e := newEnv(t)
	other, _ := e.H.Mod.Templates.Create(bg, "Other", "other", "", "admin")
	otherBefore, _ := e.H.Mod.Templates.Draft(bg, other)
	op := e.open(agent.Open{})
	own, _ := e.H.Mod.Templates.Draft(bg, e.Tpl)
	versBefore, _ := e.H.Mod.Templates.Versions(bg, e.Tpl)
	id, tid := strconv.FormatInt(e.Tpl, 10), strconv.FormatInt(other, 10)

	for _, c := range [][2]string{
		{"POST", "/publish"}, {"POST", "/draft/discard"}, {"DELETE", "/draft"}, {"POST", "/import"},
		{"POST", "/deploy"}, {"GET", "/servers"}, {"GET", "/templates/" + tid + "/draft"},
	} {
		if rec := e.do(c[0], c[1], op.Token, nil); rec.Code < 400 {
			t.Errorf("%s /agent/v1%s: %d", c[0], c[1], rec.Code)
		}
	}
	for _, c := range [][2]string{
		{"POST", "/templates/" + id + "/publish"}, {"POST", "/templates/" + id + "/draft/discard"},
		{"POST", "/templates/import"}, {"POST", "/servers/new"}, {"GET", "/templates/" + id + "/edit"},
	} {
		rec := e.H.Site.Do(sitetest.Req{Method: c[0], Path: c[1], Header: http.Header{"Authorization": {"Bearer " + op.Token}}})
		if (rec.Code >= 200 && rec.Code < 300) || (rec.Code/100 == 3 && !strings.HasPrefix(rec.Header().Get("Location"), "/login")) {
			t.Errorf("%s %s with token: %d", c[0], c[1], rec.Code)
		}
	}
	ownNow, _ := e.H.Mod.Templates.Draft(bg, e.Tpl)
	versNow, _ := e.H.Mod.Templates.Versions(bg, e.Tpl)
	otherNow, _ := e.H.Mod.Templates.Draft(bg, other)
	if ownNow.Revision != own.Revision || len(versNow) != len(versBefore) || otherNow.Revision != otherBefore.Revision {
		t.Fatal("refused request mutated state")
	}

	// Admin cookie alone refused; token + cookie works with no Set-Cookie and no CSRF on validate.
	rec := e.H.Site.Do(sitetest.Req{Method: "GET", Path: "/agent/v1/draft", Cookies: []*http.Cookie{e.H.Login.Cookie}})
	wantEnded(t, rec)
	if rec.Header().Get("Set-Cookie") != "" {
		t.Fatal("Set-Cookie on refusal")
	}
	rec = e.H.Site.Do(sitetest.Req{Method: "POST", Path: "/agent/v1/draft/validate", Header: http.Header{"Authorization": {"Bearer " + op.Token}}, Cookies: []*http.Cookie{e.H.Login.Cookie}})
	wantStatus(t, rec, http.StatusOK)
	if rec.Header().Get("Set-Cookie") != "" || e.sess(op.SessionID).Validations != 1 {
		t.Fatalf("validate failed: cookie=%q val=%d", rec.Header().Get("Set-Cookie"), e.sess(op.SessionID).Validations)
	}
	if evs := e.H.Events("template.draft_validated"); len(evs) != 1 || evs[0].Payload["by"] != "agent" || evs[0].Actor != "agent:"+strconv.FormatInt(op.SessionID, 10) {
		t.Fatalf("validated events: %+v", evs)
	}
}

func TestAgentPreviewContextSizeAndDocs(t *testing.T) {
	e := newEnv(t)
	sid := e.H.Provisioned()
	sv, job := e.H.Server(sid), e.H.Job(sid)
	stored := e.H.Log(job.ID)
	op := e.open(agent.Open{ServerIDs: []int64{sid}, JobID: job.ID, IncludeReport: true, IncludeDiff: true})

	for _, other := range []string{"nl-99", "xx-1", ""} {
		wantStatus(t, e.do("POST", "/draft/preview?server="+other, op.Token, nil), http.StatusForbidden)
	}
	pv := e.do("POST", "/draft/preview?server="+sv.Name, op.Token, nil)
	wantStatus(t, pv, http.StatusOK)
	if !strings.Contains(pv.Body.String(), "•••") || !strings.Contains(pv.Body.String(), sv.ProxyHostname) {
		t.Fatalf("preview:\n%.400s", pv.Body.String())
	}

	cxRec := e.do("GET", "/context", op.Token, nil)
	wantStatus(t, cxRec, http.StatusOK)
	var cx struct {
		Previews []string `json:"previews"`
		Report   *struct {
			Errors int `json:"errors"`
		} `json:"report"`
		Job *struct {
			ID  int64    `json:"id"`
			Log []string `json:"log"`
		} `json:"failed_job"`
		Diff  []map[string]any  `json:"diff"`
		Links map[string]string `json:"links"`
	}
	if err := json.Unmarshal(cxRec.Body.Bytes(), &cx); err != nil {
		t.Fatal(err)
	}
	if cx.Job == nil || cx.Job.ID != job.ID || len(cx.Job.Log) == 0 || cx.Report == nil || cx.Diff == nil ||
		len(cx.Previews) != 1 || cx.Previews[0] != sv.Name || cx.Links["draft"] == "" || cx.Links["docs_manifest"] == "" {
		t.Fatalf("context: %s", cxRec.Body)
	}
	gen, _ := e.H.Generated(sid)
	combined := pv.Body.String() + cxRec.Body.String()
	for _, m := range []map[string]string{e.H.JobSecrets(job.ID), gen} {
		for k, v := range m {
			if len(v) >= 6 && strings.Contains(combined, v) {
				t.Fatalf("leaked %s", k)
			}
		}
	}
	stepPrefix := regexp.MustCompile(`^\[[^\]]*\] `)
	for _, line := range cx.Job.Log {
		if !strings.Contains(stored, strings.TrimSpace(stepPrefix.ReplaceAllString(line, ""))) {
			t.Fatalf("line %q not in stored log", line)
		}
	}
	if _, err := e.Ag.OpenSession(bg, agent.Open{TemplateID: e.Tpl, Agent: "other", Problem: "x", JobID: 999999}, "admin"); err == nil {
		t.Fatal("unknown job accepted")
	}
	other, _ := e.H.Mod.Templates.Create(bg, "Other", "other", "", "admin")
	if _, err := e.Ag.OpenSession(bg, agent.Open{TemplateID: other, Agent: "other", Problem: "x", JobID: job.ID}, "admin"); err == nil {
		t.Fatal("foreign template job accepted")
	}

	// Size limits: 1 MiB per file, 10 MiB total draft.
	create := func(name string, n int) int {
		return e.do("PUT", "/draft/files/"+name, op.Token, bytes.Repeat([]byte("a"), n), "If-None-Match", "*").Code
	}
	if create("big.bin", 1<<20+1) != http.StatusRequestEntityTooLarge || create("ok.bin", 1<<20) != http.StatusCreated {
		t.Fatal("per-file size limit wrong")
	}
	refused := false
	for i := range 10 {
		if create("part"+strconv.Itoa(i)+".bin", 1<<20) == http.StatusRequestEntityTooLarge {
			refused = true
			break
		}
	}
	if !refused {
		t.Fatal("draft exceeded 10 MiB")
	}

	// ManifestDocs matches docs/modules/servers.md.
	raw, err := os.ReadFile("../../../../docs/modules/servers.md")
	if err != nil {
		t.Fatal(err)
	}
	doc := string(raw)
	from, to := strings.Index(doc, "### Manifest\n"), strings.Index(doc, "### The client list")
	want := strings.ReplaceAll(strings.TrimRight(doc[from:to], "\n")+"\n", "](../", "](../../../../docs/")
	docs := e.do("GET", "/docs/manifest", op.Token, nil)
	wantStatus(t, docs, http.StatusOK)
	if agent.ManifestDocs != want || docs.Body.String() != want || !strings.HasPrefix(docs.Header().Get("Content-Type"), "text/markdown") {
		t.Fatal("manifest.md out of sync with docs/modules/servers.md")
	}
}
