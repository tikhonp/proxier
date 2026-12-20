package agent_test

import (
	"bytes"
	"cmp"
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
type draftResp struct {
	Revision int                           `json:"revision"`
	Manifest string                        `json:"manifest"`
	Files    []struct{ Path, ETag string } `json:"files"`
}

func (d draftResp) etag(path string) string {
	for _, f := range d.Files {
		if f.Path == path {
			return f.ETag
		}
	}
	return ""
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
func (e *env) ok(cond bool, msg string, args ...any) {
	e.T.Helper()
	if !cond {
		e.T.Fatalf(msg, args...)
	}
}
func (e *env) open(o agent.Open) agent.Opened {
	o.TemplateID, o.Problem, o.Agent = cmp.Or(o.TemplateID, e.Tpl), cmp.Or(o.Problem, "nginx will not start; fix the draft"), cmp.Or(o.Agent, "claude-code")
	op, err := e.Ag.OpenSession(bg, o, "admin")
	e.ok(err == nil, "open: %v", err)
	return op
}
func (e *env) do(method, path, token string, body []byte, hdr ...string) *httptest.ResponseRecorder {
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
	return e.H.Do(sr)
}
func (e *env) status(rec *httptest.ResponseRecorder, want int) {
	e.T.Helper()
	e.ok(rec.Code == want, "status %d != %d\n%s", rec.Code, want, rec.Body)
}
func (e *env) ended(rec *httptest.ResponseRecorder) {
	e.status(rec, 401)
	e.ok(strings.Contains(rec.Body.String(), "session ended"), "401: %s", rec.Body)
}
func (e *env) sess(id int64) agentapi.Session {
	s, err := e.Ag.ByID(bg, e.H.App.DB.R, id)
	e.ok(err == nil, "%v", err)
	return s
}
func (e *env) draft(token string) (d draftResp) {
	rec := e.do("GET", "/draft", token, nil)
	e.status(rec, 200)
	e.ok(json.Unmarshal(rec.Body.Bytes(), &d) == nil, "draft json")
	return d
}

func TestSessionLifecycleWritesAndContext(t *testing.T) {
	e := newEnv(t)
	op := e.open(agent.Open{})
	notifies := false
	for _, typ := range servers.Events {
		notifies = notifies || (typ.Name == "template.agent_session_opened" && typ.Notify)
	}
	evs := e.H.Events("template.agent_session_opened")
	e.ok(strings.HasPrefix(op.Token, "pxa_") && len(op.Token) == 47 && strings.Contains(op.Prompt, op.Token) &&
		string(e.sess(op.SessionID).TokenLookup) == string(e.H.App.Vault.Lookup(op.Token)) &&
		e.H.Count(`SELECT (SELECT count(*) FROM servers_agent_sessions WHERE problem LIKE '%pxa_%' OR context LIKE '%pxa_%') + (SELECT count(*) FROM events WHERE payload LIKE '%pxa_%')`) == 0 &&
		notifies && len(evs) == 1 && evs[0].Actor == "admin" && evs[0].Payload["expires_at"] != nil && op.ExpiresAt.Equal(e.Now.Add(2*time.Hour)), "open/token/notify")
	e.status(e.do("GET", "/draft", op.Token, nil), 200)
	for _, bad := range []agent.Open{{TemplateID: e.Tpl, Agent: "codex", Problem: "  "}, {TemplateID: e.Tpl, Agent: "gpt", Problem: "x"}} {
		_, err := e.Ag.OpenSession(bg, bad, "admin")
		e.ok(err != nil, "accepted %+v", bad)
	}

	// Replace -> Revoke -> double Revoke -> Expiry schedule wiring.
	second := e.open(agent.Open{Agent: "codex", For: 30 * time.Minute})
	e.ended(e.do("GET", "/draft", op.Token, nil))
	e.status(e.do("GET", "/draft", second.Token, nil), 200)
	cur, err := e.Ag.Current(bg, e.Tpl)
	e.ok(err == nil && cur.ID == second.SessionID && e.sess(op.SessionID).CloseReason == "replaced" &&
		e.Ag.Revoke(bg, second.SessionID, "admin") == nil && e.Ag.Revoke(bg, second.SessionID, "admin") == agent.ErrNotOpen, "replace/revoke")
	e.ended(e.do("GET", "/draft", second.Token, nil))

	third := e.open(agent.Open{For: 30 * time.Minute})
	e.Now = e.Now.Add(31 * time.Minute)
	e.ended(e.do("GET", "/draft", third.Token, nil))
	_, err = e.Ag.Current(bg, e.Tpl)
	e.ok(err == store.ErrNotFound && e.Ag.Schedule().Name == agent.JobType && e.Ag.Schedule().Every == 5*time.Minute, "expired/sched")
	_, _ = e.H.App.Jobs.EnqueueNow(bg, jobs.Request{Type: agent.JobType, CreatedBy: "schedule:servers.agent_sessions"})
	e.H.Drain()
	e.ok(e.sess(third.SessionID).CloseReason == "expired", "expired reason")

	// ETag writes, create/delete, bad paths, scope, cookies, validation.
	op = e.open(agent.Open{})
	d := e.draft(op.Token)
	tag := d.etag(manifest.Name)
	rec := e.do("GET", "/draft/files/"+manifest.Name, op.Token, nil)
	e.status(rec, 200)
	e.ok(strings.HasPrefix(tag, `"`+strconv.Itoa(d.Revision)+"-") && rec.Header().Get("ETag") == tag, "ETag")
	edited := append(rec.Body.Bytes(), []byte("\n# edited by the agent\n")...)
	before := len(e.H.Events("template.draft_saved"))
	put := func(p string, body []byte, hdr ...string) *httptest.ResponseRecorder {
		return e.do("PUT", "/draft/files/"+p, op.Token, body, hdr...)
	}
	e.status(put(manifest.Name, edited), 428)
	e.status(put(manifest.Name, edited, "If-Match", `"0-0000000000000000"`), 412)
	e.ok(e.draft(op.Token).Revision == d.Revision && len(e.H.Events("template.draft_saved")) == before, "refused write")
	rec = put(manifest.Name, edited, "If-Match", tag)
	e.status(rec, 200)
	after := e.draft(op.Token)
	evs = e.H.Events("template.draft_saved")
	e.ok(after.Revision == d.Revision+1 && rec.Header().Get("ETag") == after.etag(manifest.Name) && strings.Contains(after.Manifest, "# edited by the agent") &&
		len(evs) == before+1 && evs[0].Actor == "agent:"+strconv.FormatInt(op.SessionID, 10) && evs[0].Payload["by"] == "agent", "PUT")
	e.status(put(manifest.Name, edited, "If-Match", tag), 412)
	e.status(put(manifest.Name, edited, "If-Match", after.etag(manifest.Name)), 200)
	e.ok(e.draft(op.Token).Revision == after.Revision && e.sess(op.SessionID).Saves == 1, "noop PUT")

	const p = "site/notes.txt"
	body := []byte("hello")
	e.status(put(p, body), 428)
	e.status(put(p, body, "If-Match", `"1-ab"`), 412)
	e.status(put(p, body, "If-None-Match", "*"), 201)
	etag := e.draft(op.Token).etag(p)
	e.status(put(p, body, "If-None-Match", "*"), 428)
	for _, bad := range []string{"../etc/passwd", "a//b", ".git/config"} {
		code := put(bad, body, "If-None-Match", "*").Code
		e.ok(code >= 400 && code < 500, "bad path %s: %d", bad, code)
	}
	e.status(e.do("DELETE", "/draft/files/"+p, op.Token, nil), 428)
	e.status(e.do("DELETE", "/draft/files/"+p, op.Token, nil, "If-Match", `"1-ab"`), 412)
	e.status(e.do("DELETE", "/draft/files/"+p, op.Token, nil, "If-Match", etag), 200)
	e.status(e.do("GET", "/draft/files/"+p, op.Token, nil), 404)
	e.status(e.do("DELETE", "/draft/files/"+p, op.Token, nil, "If-Match", etag), 404)
	e.ok(e.sess(op.SessionID).Saves == 3, "saves=%d", e.sess(op.SessionID).Saves)

	other, _ := e.H.Mod.Templates.Create(bg, "Other", "other", "", "admin")
	otherBefore, _ := e.H.Mod.Templates.Draft(bg, other)
	own, _ := e.H.Mod.Templates.Draft(bg, e.Tpl)
	versBefore, _ := e.H.Mod.Templates.Versions(bg, e.Tpl)
	id, tid := strconv.FormatInt(e.Tpl, 10), strconv.FormatInt(other, 10)
	for _, c := range [][2]string{{"POST", "/publish"}, {"POST", "/draft/discard"}, {"DELETE", "/draft"}, {"POST", "/import"}, {"POST", "/deploy"}, {"GET", "/servers"}, {"GET", "/templates/" + tid + "/draft"}} {
		e.ok(e.do(c[0], c[1], op.Token, nil).Code >= 400, "api %v", c)
	}
	for _, c := range [][2]string{{"POST", "/templates/" + id + "/publish"}, {"POST", "/templates/" + id + "/draft/discard"}, {"POST", "/templates/import"}, {"POST", "/servers/new"}, {"GET", "/templates/" + id + "/edit"}} {
		r := e.H.Do(sitetest.Req{Method: c[0], Path: c[1], Header: http.Header{"Authorization": {"Bearer " + op.Token}}})
		e.ok((r.Code < 200 || r.Code >= 300) && (r.Code/100 != 3 || strings.HasPrefix(r.Header().Get("Location"), "/login")), "web %v: %d", c, r.Code)
	}
	ownNow, _ := e.H.Mod.Templates.Draft(bg, e.Tpl)
	versNow, _ := e.H.Mod.Templates.Versions(bg, e.Tpl)
	otherNow, _ := e.H.Mod.Templates.Draft(bg, other)
	e.ok(ownNow.Revision == own.Revision && len(versNow) == len(versBefore) && otherNow.Revision == otherBefore.Revision, "mutated")
	rec = e.H.Do(sitetest.Req{Method: "GET", Path: "/agent/v1/draft", Cookies: []*http.Cookie{e.H.Login.Cookie}})
	e.ended(rec)
	e.ok(rec.Header().Get("Set-Cookie") == "", "cookie")
	rec = e.H.Do(sitetest.Req{Method: "POST", Path: "/agent/v1/draft/validate", Header: http.Header{"Authorization": {"Bearer " + op.Token}}, Cookies: []*http.Cookie{e.H.Login.Cookie}})
	e.status(rec, 200)
	vevs := e.H.Events("template.draft_validated")
	e.ok(rec.Header().Get("Set-Cookie") == "" && e.sess(op.SessionID).Validations == 1 && len(vevs) == 1 && vevs[0].Payload["by"] == "agent" && vevs[0].Actor == "agent:"+strconv.FormatInt(op.SessionID, 10), "validate")

	// Preview, context, size limits, docs sync.
	sid := e.H.Provisioned()
	sv, job := e.H.Server(sid), e.H.Job(sid)
	stored := e.H.Log(job.ID)
	op = e.open(agent.Open{ServerIDs: []int64{sid}, JobID: job.ID, IncludeReport: true, IncludeDiff: true})
	for _, bad := range []string{"nl-99", "xx-1", ""} {
		e.status(e.do("POST", "/draft/preview?server="+bad, op.Token, nil), 403)
	}
	pv := e.do("POST", "/draft/preview?server="+sv.Name, op.Token, nil)
	e.status(pv, 200)
	e.ok(strings.Contains(pv.Body.String(), "•••") && strings.Contains(pv.Body.String(), sv.ProxyHostname), "preview")
	cxRec := e.do("GET", "/context", op.Token, nil)
	e.status(cxRec, 200)
	var cx struct {
		Problem  string                `json:"problem"`
		Previews []string              `json:"previews"`
		Report   *struct{ Errors int } `json:"report"`
		Job      *struct {
			ID  int64    `json:"id"`
			Log []string `json:"log"`
		} `json:"failed_job"`
		Diff  []map[string]any  `json:"diff"`
		Links map[string]string `json:"links"`
	}
	e.ok(json.Unmarshal(cxRec.Body.Bytes(), &cx) == nil && cx.Problem != "" && cx.Job != nil && cx.Job.ID == job.ID && len(cx.Job.Log) > 0 && cx.Report != nil &&
		cx.Diff != nil && len(cx.Previews) == 1 && cx.Previews[0] == sv.Name && cx.Links["draft"] != "" && cx.Links["docs_manifest"] != "", "context")
	jobSec := e.H.JobSecrets(job.ID)
	gen, _ := e.H.Generated(sid)
	e.ok(strings.TrimSpace(stored) != "" && len(jobSec)+len(gen) > 0 && len(gen) > 0, "no secrets to check")
	combined := pv.Body.String() + cxRec.Body.String()
	e.ok(!strings.Contains(combined, serverstest.DefaultRootPassword), "leaked root password")
	for _, m := range []map[string]string{jobSec, gen} {
		for k, v := range m {
			e.ok(len(v) < 6 || !strings.Contains(combined, v), "leaked %s", k)
		}
	}
	stepPrefix := regexp.MustCompile(`^\[[^\]]*\] `)
	for _, line := range cx.Job.Log {
		e.ok(strings.Contains(stored, strings.TrimSpace(stepPrefix.ReplaceAllString(line, ""))), "log %q", line)
	}
	for _, bad := range []agent.Open{{TemplateID: e.Tpl, Agent: "other", Problem: "x", JobID: 999999}, {TemplateID: other, Agent: "other", Problem: "x", JobID: job.ID}} {
		_, err := e.Ag.OpenSession(bg, bad, "admin")
		e.ok(err != nil, "bad job %+v", bad)
	}
	create := func(name string, n int) int {
		return e.do("PUT", "/draft/files/"+name, op.Token, bytes.Repeat([]byte("a"), n), "If-None-Match", "*").Code
	}
	e.ok(create("big.bin", 1<<20+1) == 413 && create("ok.bin", 1<<20) == 201, "file size")
	refused := false
	for i := range 10 {
		if create("part"+strconv.Itoa(i)+".bin", 1<<20) == 413 {
			refused = true
			break
		}
	}
	e.ok(refused, "10 MiB cap")
	raw, err := os.ReadFile("../../../../docs/modules/servers.md")
	e.ok(err == nil, "docs")
	doc := string(raw)
	want := strings.ReplaceAll(strings.TrimRight(doc[strings.Index(doc, "### Manifest\n"):strings.Index(doc, "### The client list")], "\n")+"\n", "](../", "](../../../../docs/")
	docs := e.do("GET", "/docs/manifest", op.Token, nil)
	e.status(docs, 200)
	e.ok(agent.ManifestDocs == want && docs.Body.String() == want && strings.HasPrefix(docs.Header().Get("Content-Type"), "text/markdown"), "docs sync")

	// Publish & discard close active session.
	for _, publish := range []bool{true, false} {
		e2 := newEnv(t)
		op := e2.open(agent.Open{})
		want := "discarded"
		if publish {
			d, _ := e2.H.Mod.Templates.Draft(bg, e2.Tpl)
			_, err := e2.H.Mod.Templates.Publish(bg, e2.Tpl, d.Revision, "by hand", true, "admin")
			e2.ok(err == nil, "publish")
			want = "published"
		} else {
			e2.ok(e2.H.Mod.Templates.DiscardDraft(bg, e2.Tpl, "admin") == nil, "discard")
			_, err := e2.Ag.OpenSession(bg, agent.Open{TemplateID: e2.Tpl, Agent: "codex", Problem: "x"}, "admin")
			e2.ok(err != nil, "open without draft")
		}
		e2.ended(e2.do("GET", "/draft", op.Token, nil))
		evs := e2.H.Events("template.agent_session_closed")
		e2.ok(len(evs) == 1 && evs[0].Payload["reason"] == want, "%s", want)
	}
}
