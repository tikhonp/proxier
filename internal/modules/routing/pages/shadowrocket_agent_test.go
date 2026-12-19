package pages_test

import (
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	sragent "github.com/tikhonp/proxier/internal/modules/routing/shadowrocket/agent"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var formIDR = regexp.MustCompile(`name="form_id" value="([0-9a-f]+)"`)

func TestShadowrocketHandOff(t *testing.T) {
	h, id, _ := srSetup(t)
	const cfg = "/routing/shadowrocket/1"
	_, _, err := h.Mod.Shadowrocket.SaveBase(bg(), id, access.All, 0, srBase+"[Proxy]\nHome = vless, 203.0.113.9, 443, password=pw-1\n", "", "admin")
	sitetest.Must(t, err)

	page := h.Login.MustGet(cfg)
	sitetest.MustContain(t, page, `href="`+cfg+`/agent"`, "Hand off to an agent…")
	sitetest.MustNotContain(t, page, "Handed to")

	form := h.Login.MustGet(cfg + "/agent")
	sitetest.MustContain(t, form, "Hand off the base config to an agent", "iphone.conf · base config v2", `name="problem"`, `value="claude-code" checked`, `value="120" checked`,
		"The agent reads these values as MASKED-BY-PROXIER and never sees them: [Proxy] Home.",
		"Every save the agent makes is a new base version, and the phone gets it on its next refresh.", "change the routing list, the policy or the URL")
	sitetest.AssertNoInline(t, "form", form)
	fid := formIDR.FindStringSubmatch(form)
	if fid == nil {
		t.Fatal("no form id")
	}

	sitetest.MustContain(t, h.Login.MustPost(cfg+"/agent", url.Values{"problem": {" "}, "agent": {"codex"}, "for": {"30"}}, 422), "Say what the agent should do")
	if n := len(h.Events("routing.shadowrocket_agent_session_opened")); n != 0 {
		t.Fatalf("refused form opened %d sessions", n)
	}

	post := url.Values{"form_id": {fid[1]}, "problem": {"Shadowrocket shows an error at line 3\nsecond line"}, "agent": {"codex"}, "for": {"30"}}
	out := mustNoStore(t, h.Login.Post(cfg+"/agent", post))
	sitetest.MustContain(t, out, "You are Codex.", "pxa_••••••••••••", "Copy prompt", `data-copy="You are Codex.`, "revoke access on the config page")
	if !regexp.MustCompile(`data-copy="[^"]*pxa_[A-Za-z0-9_-]{20,}`).MatchString(out) {
		t.Error("the copy button has no real token")
	}
	sitetest.MustNotContain(t, out, "pw-1")
	sitetest.MustContain(t, h.Login.MustPost(cfg+"/agent", post, 200), "Already copied")
	if n := len(h.Events("routing.shadowrocket_agent_session_opened")); n != 1 {
		t.Fatalf("%d sessions opened", n)
	}

	sess, err := h.Mod.ShadowrocketAgent.Current(bg(), id)
	sitetest.Must(t, err)
	sid := i64s(sess.ID)
	page = h.Login.MustGet(cfg)
	sitetest.MustContain(t, page, "Handed to Codex", "Shadowrocket shows an error at line 3", "0 saves · expires ",
		"/activity?module=routing&amp;actor=agent:"+sid, `action="`+cfg+`/agent/`+sid+`/revoke"`, "Handed the base config of iphone to an agent")
	sitetest.MustNotContain(t, page, "second line")

	sitetest.MustContain(t, h.Login.MustGet(cfg+"/base"), "Handed to Codex", `id="ed-poll"`, `hx-get="`+cfg+`/base/version"`, `hx-include="#ed-revision"`, `id="ed-revision" name="version" value="2"`)
	poll := func(v string) string { return h.Login.MustGet(cfg+"/base/version?version="+v, sitetest.HX) }
	p := poll("2")
	sitetest.MustContain(t, p, `id="ed-poll"`)
	sitetest.MustNotContain(t, p, "data-ed-stale")
	_, _, err = h.Mod.Shadowrocket.SaveBase(bg(), id, access.All, 2, srBase+"# by the agent\n", "", events.AgentActor(sess.ID))
	sitetest.Must(t, err)
	p = poll("2")
	sitetest.MustContain(t, p, "data-ed-stale", "an agent or another tab saved it")
	sitetest.MustNotContain(t, p, "hx-get")

	sitetest.MustContain(t, h.Login.MustPost(cfg+"/base", url.Values{"base": {srBase + "# by the member\n"}, "version": {"2"}}, http.StatusConflict),
		"The base config changed since you opened it", "# by the member", `data-code-save disabled`, `href="`+cfg+`/base"`)
	if v, _ := h.Mod.Shadowrocket.Version(bg(), id, 0); v.Number != 3 || !strings.Contains(v.Content, "# by the agent") {
		t.Errorf("after stale save: v%d", v.Number)
	}
	h.Login.MustRedirect(cfg+"/base", url.Values{"base": {srBase + "# by the member\n"}, "version": {"3"}}, "")

	other := mustID(t)(h.Mod.Shadowrocket.Create(bg(), routingtest.Owner, shadowrocket.New{Name: "ipad", ListID: 1, Policy: "PROXY", Base: srBase}, "admin"))
	sitetest.ExpectCode(t, h.Login.Post(path("/routing/shadowrocket", other)+"/agent/"+sid+"/revoke", nil), 404)
	h.Login.MustRedirect(cfg+"/agent/"+sid+"/revoke", nil, cfg+"?revoked=1")
	page = h.Login.MustGet(cfg + "?revoked=1")
	sitetest.MustContain(t, page, "The agent&#39;s access was revoked.")
	sitetest.MustNotContain(t, page, "Handed to")
	sitetest.MustNotContain(t, poll("4"), "ed-poll")
	sitetest.MustNotContain(t, h.Login.MustGet(cfg+"/base"), `id="ed-poll"`)
}

func TestShadowrocketHandOffNeedsTheConfig(t *testing.T) {
	h, _, _ := srSetup(t)
	anna, vera := h.Site.Join("anna", ownGrant(), ""), h.Site.Join("vera", access.PresetViewer.Grant(), "")
	sitetest.ExpectCode(t, anna.Get("/routing/shadowrocket/1/agent"), 404)
	sitetest.ExpectCode(t, vera.Get("/routing/shadowrocket/1/agent"), 403)
	sitetest.ExpectCode(t, vera.Post("/routing/shadowrocket/1/agent", url.Values{"problem": {"x"}, "agent": {"codex"}}), 403)
	sitetest.MustNotContain(t, vera.MustGet("/routing/shadowrocket/1"), "Hand off to an agent")

	_, err := h.Mod.ShadowrocketAgent.OpenSession(bg(), sragent.Open{ConfigID: 1, Problem: "fix it", Agent: "other"}, "admin")
	sitetest.Must(t, err)
	page := vera.MustGet("/routing/shadowrocket/1")
	sitetest.MustContain(t, page, "Handed to Other")
	sitetest.MustNotContain(t, page, "/revoke")

	mem, err := h.App.Auth.MemberByUsername(bg(), "anna")
	sitetest.Must(t, err)
	annaW := access.Who{Member: mem.ID, Grant: ownGrant()}
	cid := mustID(t)(h.Mod.Shadowrocket.Create(bg(), annaW, shadowrocket.New{Name: "anna-phone", ListID: h.ListOf(annaW, "Anna's"), Policy: "PROXY", Base: srBase}, events.MemberActor(mem.ID)))
	sitetest.ExpectCode(t, anna.Get("/routing/shadowrocket/"+i64s(cid)+"/agent"), 200)
}
