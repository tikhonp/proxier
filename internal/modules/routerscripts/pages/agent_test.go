package pages_test

import (
	"html"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func handoffScript(t *testing.T) (*rscriptstest.Harness, int64, string) {
	t.Helper()
	h := rscriptstest.New(t)
	id := h.Script("fresh-router", paramstest.Annotate(paramstest.Annotated(), "lanNet", "@secret"))
	_, err := h.Mod.Scripts.EditDraft(ctx, id, "admin")
	sitetest.Must(t, err)
	return h, id, "/router-scripts/" + strconv.FormatInt(id, 10)
}

func TestHandOffFormOpensOnceAndWithoutDraft(t *testing.T) {
	h, id, base := handoffScript(t)
	page := h.Login.MustGet(base)
	sitetest.MustContain(t, page, `href="`+base+`/agent"`, "Hand off to an agent…")
	sitetest.MustNotContain(t, page, `id="ed-poll"`)

	fb := h.Login.MustGet(base + "/agent")
	sitetest.AssertNoInline(t, "hand-off form", fb)
	sitetest.MustContain(t, html.UnescapeString(fb), "draft based on v1", "Diff against the base version", "lanNet, subUrl", "MASKED-BY-PROXIER", `name="form_id"`)
	fid := sitetest.Between(fb, `name="form_id" value="`, `"`)

	sitetest.MustContain(t, h.Login.MustPost(base+"/agent", url.Values{"problem": {"  "}, "agent": {"codex"}, "for": {"30"}, "form_id": {fid + "x"}}, http.StatusUnprocessableEntity), "Say what the agent should do")

	post := url.Values{"problem": {"the container does not start"}, "agent": {"codex"}, "for": {"30"}, "diff": {"1"}, "form_id": {fid}}
	rec := h.Login.Post(base+"/agent", post)
	if rec.Code != http.StatusOK || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("open: %d %q", rec.Code, rec.Header().Get("Cache-Control"))
	}
	sitetest.AssertNoInline(t, "hand-off result", rec.Body.String())
	res := html.UnescapeString(rec.Body.String())
	tok := sitetest.Between(html.UnescapeString(sitetest.Between(rec.Body.String(), `data-copy="`, `"`)), "Bearer ", "`")
	if !strings.HasPrefix(tok, "pxa_") || len(tok) < 40 {
		t.Fatalf("token in data-copy: %q", tok)
	}
	shown := sitetest.Between(res, `<pre class="agent-prompt" tabindex="0">`, "</pre>")
	sitetest.MustNotContain(t, shown, tok)
	sitetest.MustContain(t, shown, "pxa_••••", "You are Codex")
	sitetest.MustContain(t, sitetest.Between(res, `<div class="alert gold" role="status">`, "</div>"),
		"until the access expires <time datetime=", "</time>. To end it sooner, revoke access on the script page.")

	sess, err := h.Mod.Agent.Current(ctx, id)
	sitetest.Must(t, err)
	if sess.Agent != "codex" || sess.ExpiresAt.Sub(sess.OpenedAt.Time).Minutes() != 30 || !strings.Contains(sess.Context, `"diff":true`) {
		t.Errorf("session: %+v", sess)
	}
	again := h.Login.MustPost(base+"/agent", post, http.StatusOK)
	sitetest.MustContain(t, again, "Already copied")
	sitetest.MustNotContain(t, again, "pxa_")
	if cur, _ := h.Mod.Agent.Current(ctx, id); len(h.Events("routerscript.agent_session_opened")) != 1 || cur.ID != sess.ID {
		t.Fatal("repost replaced session")
	}

	sitetest.Must(t, h.Mod.Scripts.DiscardDraft(ctx, id, "admin"))
	sitetest.MustNotContain(t, h.Login.MustGet(base), base+"/agent")
	if r := h.Login.Get(base + "/agent"); r.Code != http.StatusSeeOther || r.Header().Get("Location") != base {
		t.Errorf("GET without draft: %d %q", r.Code, r.Header().Get("Location"))
	}
	h.Login.MustRedirect(base+"/agent", url.Values{"problem": {"x"}, "agent": {"codex"}}, base)
}

func TestBandRevokeAndPoll(t *testing.T) {
	h, id, base := handoffScript(t)
	h.Login.MustPost(base+"/agent", url.Values{"problem": {"fix the DoH forwarder\nsecond line"}, "agent": {"claude-code"}, "for": {"120"}}, http.StatusOK)
	sess, err := h.Mod.Agent.Current(ctx, id)
	sitetest.Must(t, err)
	revoke := base + "/agent/" + strconv.FormatInt(sess.ID, 10) + "/revoke"

	page := h.Login.MustGet(base)
	sitetest.AssertNoInline(t, "script page with session", page)
	sitetest.MustContain(t, html.UnescapeString(page), "Handed to Claude Code", "fix the DoH forwarder", "0 saves · expires ",
		"/activity?module=routerscripts&actor=agent:"+strconv.FormatInt(sess.ID, 10), revoke, `id="ed-poll"`, `hx-include="#ed-revision"`, `id="ed-revision"`)
	sitetest.MustNotContain(t, page, "second line")

	d, _ := h.Mod.Scripts.Draft(ctx, id)
	poll := func(rev int) string { return h.Login.MustGet(base + "/draft/revision?revision=" + strconv.Itoa(rev)) }
	p := poll(d.Revision)
	sitetest.MustContain(t, p, `hx-get="`+base+`/draft/revision"`)
	sitetest.MustNotContain(t, p, "data-ed-stale")

	_, err = h.Mod.Scripts.SaveDraft(ctx, id, d.Revision, d.Body+"\n# by the agent\n", events.AgentActor(sess.ID))
	sitetest.Must(t, err)
	stale := poll(d.Revision)
	sitetest.MustContain(t, stale, "data-ed-stale", "an agent or another tab saved it")
	sitetest.MustNotContain(t, stale, "hx-get")

	other := h.Script("other", paramstest.WithEnd(paramstest.Today()))
	sitetest.ExpectCode(t, h.Login.Post("/router-scripts/"+strconv.FormatInt(other, 10)+"/agent/"+strconv.FormatInt(sess.ID, 10)+"/revoke", nil), http.StatusNotFound)
	h.Login.MustRedirect(revoke, nil, base+"?revoked=1#draft")
	h.Login.MustRedirect(revoke, nil, base+"?revoked=1#draft")

	after := h.Login.MustGet(base + "?revoked=1")
	sitetest.MustContain(t, after, "The agent&#39;s access was revoked.")
	sitetest.MustNotContain(t, after, "Handed to", `id="ed-poll"`)
	d, _ = h.Mod.Scripts.Draft(ctx, id)
	if strings.TrimSpace(poll(d.Revision)) != "" {
		t.Error("poll stayed active after revoke")
	}
	if ev := h.Events("routerscript.agent_session_closed"); len(ev) != 1 || ev[0].Payload["reason"] != "revoked" {
		t.Fatalf("closed event: %+v", ev)
	}
}
