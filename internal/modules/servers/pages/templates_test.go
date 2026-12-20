package pages_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestTemplatesListAndNewPages(t *testing.T) {
	e := newTplEnv(t)
	eq(t, e.Site.Do(sitetest.Req{Path: "/templates"}).Code != 200, "list open to signed-out visitor")
	e.run(G("/templates", "VLESS XHTTP behind nginx", "vless-xhttp", "New template", "Import…", "none yet"))
	seed, _ := e.Svc.List(bg, false)
	must(t, e.Svc.Delete(bg, seed[0].ID, "admin"))
	e.run(G("/templates", "No templates yet."), P("/templates", vals("name", "", "slug", "X!", "description", "hello"), 422, "Use 1–80 characters.", "Use a lower-case letter", `value="X!"`, `value="hello"`))
	loc := e.L.MustRedirect("/templates", vals("name", "My Fresh Stack", "slug", ""), "/templates/*")
	id := idIn(t, loc)
	info, _ := e.Svc.Get(bg, id)
	eq(t, strings.HasSuffix(loc, "/edit") && info.Slug == "my-fresh-stack", "loc=%q slug=%q", loc, info.Slug)
	e.run(
		P("/templates", vals("name", "Other", "slug", "my-fresh-stack"), 422, "This slug is already used."),
		G("/templates", "My Fresh Stack", "my-fresh-stack", "draft", "new, never published", "Archived · 0"),
		R("/templates/"+sid(id)+"/archive", nil, ""), step{p: "/templates", not: s("my-fresh-stack")},
		G("/templates?archived=1", "my-fresh-stack", "Archived · 1"),
		R("/templates/"+sid(id)+"/unarchive", nil, ""), G("/templates", "my-fresh-stack"),
	)
}
func TestEditorSaveAndValidate(t *testing.T) {
	e := newTplEnv(t)
	id := idIn(t, e.L.MustRedirect("/templates", vals("name", "Edit me", "slug", "edit-me"), "/templates/*"))
	base := "/templates/" + sid(id)
	body := e.L.MustGet(base + "/edit")
	has(t, body, `name="file[manifest.yaml]"`, `name="file[compose.yaml]"`, `name="revision"`, `value="1"`, "services:", "Save draft", "Validate", "Preview", "Publish v1", `src="/static/`, "editor.bundle.js", `type="module"`, `<aside class="ed-side" id="ed-side" aria-live="polite" tabindex="-1">`, `class="ed code-fill"`, `data-code-wrap`, `data-code-full`, ">Full screen<", "In a code editor", "Indent two spaces")
	eq(t, regexp.MustCompile(`data-action="tpl.validate"[^>]*hx-target="#ed-side"[^>]*data-reveal`).MatchString(body), "Validate does not bring results into view")
	d, _ := e.Svc.Draft(bg, id)
	compose := strings.Replace(string(d.Files["compose.yaml"]), "nginx:stable-alpine", "nginx:latest", 1)
	f := edForm(1, map[string]string{"manifest.yaml": string(d.Files["manifest.yaml"]), "compose.yaml": strings.ReplaceAll(compose, "\n", "\r\n")})
	f.Set("active", "compose.yaml")
	has(t, e.L.MustRedirect(base+"/draft", f, ""), "saved=1", "file=compose.yaml")
	d, _ = e.Svc.Draft(bg, id)
	eq(t, d.Revision == 2 && string(d.Files["compose.yaml"]) == compose && !bytes.Contains(d.Files["compose.yaml"], []byte("\r")), "rev %d", d.Revision)
	man := strings.Replace(string(d.Files["manifest.yaml"]), "  - { path: compose.yaml, validate: compose }", "  - { path: compose.yaml, validate: compose }\n  - { path: bad.json, validate: json }", 1)
	e.run(G(base+"/edit?saved=1", "Draft saved.", `name="revision" id="ed-revision" value="2"`), HX(base+"/draft/validate", edForm(2, map[string]string{"manifest.yaml": man, "compose.yaml": compose, "bad.json": "{\n  \"a\": ,\n}\n"}), "1 error", "1 warning", `data-path="bad.json"`, `data-line="2"`, `data-sev="error"`, "bad.json:2", `data-path="compose.yaml"`, `data-sev="warning"`, "nginx:latest", `id="ed-revision"`, `value="3"`, "hx-swap-oob"))
	d, _ = e.Svc.Draft(bg, id)
	eq(t, d.Revision == 3 && string(d.Files["bad.json"]) != "", "validate did not save first")
	skel := templates.Skeleton("Edit me", "edit-me", "")
	clean := e.draftForm(id, map[string]string{"manifest.yaml": string(skel["manifest.yaml"]), "compose.yaml": string(skel["compose.yaml"])})
	delete(clean, "file[bad.json]")
	e.run(HX(base+"/draft/validate", clean, "No problems found"), P(base+"/draft", edForm(4, map[string]string{"manifest.yaml": "x", "../evil": "x"}), 422, "must be relative"))
}
func TestEditorStaleSave(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("stale")
	base := "/templates/" + sid(id)
	d, _ := e.Svc.Draft(bg, id)
	man, comp := string(d.Files["manifest.yaml"]), string(d.Files["compose.yaml"])
	e.run(R(base+"/draft", edForm(1, map[string]string{"manifest.yaml": man, "compose.yaml": comp + "# from tab A\n"}), ""))
	tabB := edForm(1, map[string]string{"manifest.yaml": man, "compose.yaml": comp + "# from tab B\n"})
	body := e.L.MustPost(base+"/draft", tabB, 409)
	check(t, body, s("The draft changed since you opened it", "Copy my version", "Reload", "from tab B", "data-copy-draft"), s("from tab A"))
	eq(t, regexp.MustCompile(`data-action="tpl.save" disabled`).MatchString(body), "Save not disabled in stale editor")
	got, _ := e.Svc.Draft(bg, id)
	eq(t, strings.Contains(string(got.Files["compose.yaml"]), "from tab A") && !strings.Contains(string(got.Files["compose.yaml"]), "from tab B") && got.Revision == 2, "draft overwritten")
	e.run(HX(base+"/draft/validate", tabB, "The draft changed since you opened it", "data-copy-draft"), P(base+"/publish", vals("revision", "1", "notes", "x"), 409))
	got, _ = e.Svc.Draft(bg, id)
	vs, _ := e.Svc.Versions(bg, id)
	eq(t, got.Revision == 2 && len(vs) == 0, "stale op mutated state")
}
func TestPreviewUsesPostedFiles(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("preview")
	base := "/templates/" + sid(id)
	d, _ := e.Svc.Draft(bg, id)
	man, comp := string(d.Files["manifest.yaml"]), string(d.Files["compose.yaml"])
	f := edForm(1, map[string]string{"manifest.yaml": man})
	f.Set("server", "7")
	e.run(
		step{m: "HX", p: base + "/draft/preview", v: edForm(1, map[string]string{"manifest.yaml": man, "compose.yaml": comp + "# server {{ .Server.Name }} at {{ .Server.IP }}\n"}), has: s("# server xx-1 at 192.0.2.10", "compose.yaml", "sample server xx-1"), not: s("{{")},
		HX(base+"/draft/preview", edForm(1, map[string]string{"manifest.yaml": man, "compose.yaml": comp + "# {{ .Gen.nope }}\n"}), "compose.yaml", "nope"),
		HX(base+"/draft/preview", f, "not an active server of this template"),
	)
	got, _ := e.Svc.Draft(bg, id)
	eq(t, got.Revision == 1 && !strings.Contains(string(got.Files["compose.yaml"]), "Server.Name"), "preview stored something")
}
func TestPublishFlow(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("flow")
	base, pub := "/templates/"+sid(id), "/templates/"+sid(id)+"/publish"
	d, _ := e.Svc.Draft(bg, id)
	e.save(id, 1, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]})
	e.run(G(pub, "Publish v1", "Fix them in the editor", "compose.yaml", "disabled"), P(pub, vals("revision", "2", "notes", "first"), 422))
	vs, _ := e.Svc.Versions(bg, id)
	eq(t, len(vs) == 0, "version created with errors")
	compose := strings.Replace(string(d.Files["compose.yaml"]), "nginx:stable-alpine", "nginx:latest", 1)
	e.save(id, 2, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"], "compose.yaml": []byte(compose)})
	e.run(
		G(pub, "Validation passed with 1 warnings", "Publish v1 with 1 warnings", `name="confirm_warnings" value="1"`, "nginx:latest", "Version notes"),
		P(pub, vals("revision", "3", "notes", "first"), 422, "Publishing confirms them."),
		R(pub, vals("revision", "3", "notes", "first release", "confirm_warnings", "1"), base+"?saved=published&v=1", "Published version 1.", "first release", "default v1", "1 warning"),
		G(base+"/edit"),
	)
	nd, _ := e.Svc.Draft(bg, id)
	eq(t, nd.BasedOn == 1, "based on %d", nd.BasedOn)
	clean := strings.Replace(compose, "nginx:latest", "nginx:1.27-alpine", 1)
	e.save(id, nd.Revision, map[string][]byte{"manifest.yaml": nd.Files["manifest.yaml"], "compose.yaml": []byte(clean)})
	e.run(G(pub, "Validation passed.", "Publish v2", "New servers keep using v1 until you make v2 the default"), R(pub, vals("revision", fmt.Sprint(nd.Revision+1), "notes", "pinned"), ""), G(base, ">v2<", ">v1<", "pinned", "Make default", "Start a draft"))
	_, err := e.Svc.EditDraft(bg, id, "admin")
	must(t, err)
	nd, _ = e.Svc.Draft(bg, id)
	f := e.draftForm(id, map[string]string{"compose.yaml": clean + "# more\n"})
	f.Set("next", "publish")
	e.run(R(base+"/draft", f, pub))
	got, _ := e.Svc.Draft(bg, id)
	eq(t, got.Revision == nd.Revision+1, "not saved first")
}
func TestVersionPagesAndActions(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("vers")
	base := "/templates/" + sid(id)
	e.publish(id, nil, "one")
	e.publish(id, map[string]string{"compose.yaml": "services:\n  web:\n    image: nginx:1.27\n"}, "two")
	e.run(
		G(base, `<span class="wrap clamp" title="two">two</span>`, `name="slug" value="vers" autocomplete="off" spellcheck="false" readonly`),
		step{p: base + "/versions/1", has: s(`title="compose.yaml"><span class="ed-name">compose.yaml</span></a>`, "Stack vers v1", "manifest.yaml", "compose.yaml", `class="cl`, `id="code-L1"`, "read-only", "Export"), not: s("Make default")},
		G(base+"/versions/2?file=compose.yaml", "nginx:1.27", "Diff", "Make default", `href="`+base+`/diff?a=1&amp;b=2"`),
		step{p: base + "/versions/9", st: 404}, R(base+"/versions/2/default", nil, "", "Version 2 is now the default"),
	)
	info, _ := e.Svc.Get(bg, id)
	eq(t, info.DefaultVersion == 2, "default %d", info.DefaultVersion)
	if err := e.Svc.DiscardDraft(bg, id, "admin"); err != nil && !errors.Is(err, templates.ErrNoDraft) {
		t.Fatal(err)
	}
	e.run(R(base+"/versions/1/draft", nil, ""))
	d, _ := e.Svc.Draft(bg, id)
	eq(t, d.BasedOn == 1 && d.Source.Kind == "version", "draft %+v", d)
	e.run(G(base, "Replace the draft with v1?", "Publishing the new draft makes v3.", "based on v1", "Discard draft…", "Discard the draft?"), R(base+"/draft/discard", nil, "", "Draft discarded."), R(base, vals("name", "Renamed", "slug", "other", "description", "d"), ""))
	_, err := e.Svc.Draft(bg, id)
	info, _ = e.Svc.Get(bg, id)
	eq(t, err != nil && info.Name == "Renamed" && info.Slug == "vers", "after discard/rename")
}
func TestDiffPage(t *testing.T) {
	e := newTplEnv(t)
	id, id2 := e.create("diffs"), e.create("single")
	base := "/templates/" + sid(id)
	e.publish(id, nil, "one")
	d, _ := e.Svc.EditDraft(bg, id, "admin")
	withExtra := strings.Replace(string(d.Files["manifest.yaml"]), "  - { path: compose.yaml, validate: compose }", "  - { path: compose.yaml, validate: compose }\n  - { path: extra.txt }", 1)
	e.publish(id, map[string]string{"manifest.yaml": withExtra, "compose.yaml": "services:\n  web:\n    image: nginx:1.27\n", "extra.txt": "hello\n"}, "two")
	e.publish(id2, nil, "only")
	e.run(
		step{p: base + "/diff?a=1&b=2", has: s(`class="diff"`, `class="dl add"`, `class="dl del"`, "@@", "nginx:1.27", "extra.txt", "added", "changed", "−", "3 files differ", `aria-pressed="true">Unified`), not: s(`class="drow"`)},
		G(base+"/diff?a=1&b=2&view=split", `class="diff split"`, `class="drow"`, `dl half add`, `dl half del`, `aria-pressed="true">Side by side`),
		G(base+"/diff", "nginx:1.27"), G(base+"/diff?a=2&b=2", "Choose two different versions."), G("/templates/"+sid(id2)+"/diff", "A diff needs two versions."),
	)
}
func TestExportDownload(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("export-me")
	e.publish(id, nil, "one")
	rec := e.L.Get("/templates/" + sid(id) + "/versions/1/export")
	code(t, rec, 200)
	eq(t, rec.Header().Get("Content-Type") == "application/zip" && rec.Header().Get("Content-Disposition") == `attachment; filename="export-me-v1.zip"`, "headers mismatch")
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	must(t, err)
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	eq(t, strings.Join(names, ",") == "compose.yaml,manifest.yaml", "entries %v", names)
	e.run(step{p: "/templates/" + sid(id) + "/versions/4/export", st: 404})
}
func TestImportZipPages(t *testing.T) {
	e := newTplEnv(t)
	skel := templates.Skeleton("Zipped stack", "zipped", "from a zip")
	archive := fileOf("zip", "stack.zip", zipOf(map[string]string{"zipped/manifest.yaml": string(skel["manifest.yaml"]), "zipped/compose.yaml": string(skel["compose.yaml"])}))
	e.run(G("/templates/import", `type="file"`, `name="zip"`, `name="url"`, `name="ref"`, `name="path"`, "A new template"))
	rec := e.L.PostMultipart("/templates/import", vals("source", "zip", "into", "new"), archive)
	code(t, rec, 303)
	id := idIn(t, rec.Header().Get("Location"))
	info, _ := e.Svc.Get(bg, id)
	d, _ := e.Svc.Draft(bg, id)
	eq(t, info.Name == "Zipped stack" && info.Slug == "zipped-stack" && d.Source.Kind == "zip" && d.Source.Name == "stack.zip" && len(d.Files) == 2, "imported mismatch")
	other := e.create("has-draft")
	before, _ := e.Svc.Draft(bg, other)
	e.run(G(rec.Header().Get("Location"), "imported from stack.zip"), M("/templates/import", vals("source", "zip", "into", sid(other)), archive, 409, "has a draft, and importing replaces it", "has a draft"))
	after, _ := e.Svc.Draft(bg, other)
	eq(t, after.Revision == before.Revision, "draft replaced without confirmation")
	e.run(
		M("/templates/import", vals("source", "zip", "into", sid(other), "confirm", "1"), archive, 303),
		M("/templates/import", vals("source", "zip", "into", "new"), fileOf("zip", "deep.zip", zipOf(map[string]string{"a/b/manifest.yaml": "x"})), 422, "manifest.yaml not found at the root"),
		M("/templates/import", vals("source", "zip", "into", "new"), nil, 422, "Choose a file."),
		M("/templates/import", vals("source", "git", "into", "new", "url", "http://example.com/r.git"), nil, 422, "Use an https:// repository URL"),
	)
	after, _ = e.Svc.Draft(bg, other)
	eq(t, after.Revision == before.Revision+1 && after.Source.Kind == "zip", "after confirmed import")
}
func TestDraftUploadKeepsEdits(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("upload")
	base := "/templates/" + sid(id)
	d, _ := e.Svc.Draft(bg, id)
	f := edForm(1, map[string]string{"manifest.yaml": string(d.Files["manifest.yaml"]), "compose.yaml": "services: {}\n# unsaved edit\n"})
	f.Set("dir", "site")
	skel := templates.Skeleton("Z", "zz", "")
	z, ed1 := zipOf(map[string]string{"manifest.yaml": string(skel["manifest.yaml"]), "nginx/site.conf": "server {}\n"}), edForm(1, map[string]string{"manifest.yaml": "x"})
	e.run(
		M(base+"/draft/upload", f, fileOf("upload", "index.html", []byte("<h1>hi</h1>\n")), 200, `id="ed-files"`, `name="file[site/index.html]"`, "&lt;h1&gt;hi&lt;/h1&gt;", "# unsaved edit", `data-dir="site"`, `data-active="site/index.html"`),
		M(base+"/draft/upload", ed1, fileOf("upload", "more.zip", z), 200, `name="file[nginx/site.conf]"`, `name="file[manifest.yaml]"`),
		M(base+"/draft/upload", ed1, fileOf("upload", "bad.zip", []byte("nope")), 200, `name="file[manifest.yaml]"`, "This is not a zip file.", `id="ed-msg"`),
		M(base+"/draft/upload", ed1, fileOf("upload", "logo.png", []byte{0x89, 'P', 'N', 'G', 0, 1, 2}), 200, `name="bin[logo.png]"`, `value="iVBORwABAg=="`),
	)
	got, _ := e.Svc.Draft(bg, id)
	eq(t, got.Revision == 1 && len(got.Files) == 2, "upload saved")
	save := edForm(1, map[string]string{"manifest.yaml": string(d.Files["manifest.yaml"]), "compose.yaml": string(d.Files["compose.yaml"])})
	save.Set("bin[logo.png]", "iVBORwABAg==")
	e.run(R(base+"/draft", save, ""))
	got, _ = e.Svc.Draft(bg, id)
	eq(t, bytes.Equal(got.Files["logo.png"], []byte{0x89, 'P', 'N', 'G', 0, 1, 2}), "binary file mismatch")
}
func TestDeleteUsedTemplatePage(t *testing.T) {
	e := newTplEnv(t)
	id, free := e.create("in-use"), e.create("unused")
	base := "/templates/" + sid(id)
	e.publish(id, nil, "one")
	execDB(t, e.Site, `INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at, retired_at) VALUES ('NL', 1, 'nl-1', '203.0.113.7', 'h', 'h', 'retired', ?, 1, '2026-10-07T00:00:00.000Z', '2026-10-07T00:00:00.000Z')`, id)
	e.run(G(base, `data-confirm-name="in-use"`, "Delete template Stack in-use?", "1 server built from it"), P(base+"/delete", nil, 409, "Archive it instead", `action="`+base+`/archive"`, "retired ones count"), R("/templates/"+sid(free)+"/delete", nil, "/templates?saved=deleted"))
	_, err := e.Svc.Get(bg, id)
	must(t, err)
	_, err = e.Svc.Get(bg, free)
	eq(t, err != nil, "unused template still there")
}
func TestTemplatePagesHaveNoInlineScriptOrStyle(t *testing.T) {
	e := newTplEnv(t)
	id, other := e.create("csp"), e.create("bad")
	e.publish(id, nil, "one")
	e.publish(id, map[string]string{"compose.yaml": "services:\n  web:\n    image: nginx:1.27\n"}, "two")
	_, err := e.Svc.EditDraft(bg, id, "admin")
	must(t, err)
	d, _ := e.Svc.Draft(bg, other)
	e.save(other, d.Revision, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]})
	base, ob := "/templates/"+sid(id), "/templates/"+sid(other)
	for _, p := range s("/templates", "/templates?archived=1", "/templates/new", "/templates/import", base, base+"/versions/2?file=compose.yaml", base+"/diff?a=1&b=2", base+"/diff?a=1&b=2&view=split", base+"/edit", base+"/publish", ob+"/publish") {
		b := e.L.MustGet(p)
		eq(t, len(b) >= 50, "%s: empty page", p)
		sitetest.AssertNoInline(t, p, b)
	}
	for name, b := range map[string]string{
		"validate": e.L.MustPost(ob+"/draft/validate", e.draftForm(other, nil), 200, sitetest.HX),
		"preview":  e.L.MustPost(base+"/draft/preview", e.draftForm(id, nil), 200, sitetest.HX),
		"stale":    e.L.MustPost(base+"/draft", edForm(99, map[string]string{"manifest.yaml": "x"}), 409),
	} {
		eq(t, len(b) >= 50, "%s: empty page", name)
		sitetest.AssertNoInline(t, name, b)
	}
}
func TestDraftSavesOfMembersAndOfTheOldAdminBothRead(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("both")
	execDB(t, e.Site, `INSERT INTO events (time, module, type, subject_type, subject_id, actor, payload) VALUES ('2026-10-01T00:00:00.000Z', 'servers', 'template.draft_saved', 'template', ?, 'admin', '{"by":"admin","files":["compose.yaml"],"changed":1}')`, id)
	e.run(R("/templates/"+sid(id)+"/draft", e.draftForm(id, map[string]string{"compose.yaml": "services: {}\n"}), ""))
	saved, err := events.List(bg, e.Site.App.DB.R, events.Filter{Type: "template.draft_saved"})
	must(t, err)
	eq(t, len(saved) >= 2 && fmt.Sprint(saved[0].Payload["by"]) == templates.ByMember && saved[0].Actor == events.MemberActor(1) && fmt.Sprint(saved[len(saved)-1].Payload["by"]) == "admin" && strings.Count(e.L.MustGet("/activity?subject=template:"+sid(id)), "Saved the draft of") == len(saved), "saved/activity mismatch")
}
func TestHandOffDialog(t *testing.T) {
	h, base := handOffEnv(t)
	f := handOffForm(h, base)
	f.Set("problem", "   ")
	hRun(h, step{p: base + "/agent", has: s("Hand off the draft to an agent", `name="problem"`, `name="agent"`, `name="for"`, "Validation report", "Diff against the base version", "It can", "It can&#39;t", "Claude Code", "Codex"), not: s("pxa_")}, G(base, base+"/agent"), P(base+"/agent", f, 422, "Say what the agent should do"))
	eq(t, len(h.Events("template.agent_session_opened")) == 0, "session opened for refused form")
	f = handOffForm(h, base)
	rec := h.Login.Post(base+"/agent", f)
	code(t, rec, 200)
	has(t, rec.Header().Get("Cache-Control"), "no-store")
	opened := rec.Body.String()
	m := dataCopy.FindStringSubmatch(opened)
	eq(t, m != nil, "no Copy prompt button")
	prompt := html.UnescapeString(m[1])
	token := tokenRe.FindString(prompt)
	eq(t, token != "" && strings.Contains(prompt, "nginx will not start") && strings.Contains(prompt, "/agent/v1") && strings.Contains(prompt, "Never publish"), "copied prompt:\n%s", prompt)
	visible := dataCopy.ReplaceAllString(opened, "")
	has(t, visible, "Copy prompt", "pxa_••••", "nginx will not start", "the token is shown once", "Anyone who has it can edit this draft")
	eq(t, !strings.Contains(visible, token) && !tokenRe.MatchString(visible), "page shows token")
	api(h, token, "GET", "/draft", nil, nil, 200)
	hRun(h, step{m: "P", p: base + "/agent", v: f, has: s("Already copied", "Open a new hand-off"), not: s("pxa_", "data-copy=")}, step{p: base + "/agent", not: s("pxa_")})
	eq(t, len(h.Events("template.agent_session_opened")) == 1, "repost opened second session")
	api(h, token, "GET", "/draft", nil, nil, 200)
	second, _ := handOff(h, base)
	api(h, token, "GET", "/draft", nil, nil, 401)
	api(h, second, "GET", "/draft", nil, nil, 200)
}
func TestSessionBand(t *testing.T) {
	h, base := handOffEnv(t)
	lacks(t, page(h, base), "Revoke access")
	token, _ := handOff(h, base)
	sessID := agentSessID(h)
	actor := "agent:" + sid(sessID)
	api(h, token, "PUT", "/draft/files/notes.txt", map[string]string{"If-None-Match": "*"}, []byte("hi"), 201)
	api(h, token, "POST", "/draft/validate", nil, nil, 200)
	want := s("Handed to Claude Code", "nginx will not start", "1 saves · 1 validations", "expires", "What it changed", "/activity?module=servers&amp;actor="+actor, "Revoke access", base+"/agent/"+sid(sessID)+"/revoke")
	hRun(h, G(base, want...), G(base+"/edit", want...), step{p: "/activity?actor=" + url.QueryEscape(actor), has: s("agent #" + sid(sessID)), not: s("Handed the draft")}, R(base+"/agent/"+sid(sessID)+"/revoke", nil, ""), step{p: base + "?saved=revoked", has: s("The agent&#39;s access was revoked."), not: s("Revoke access", "Handed to")}, P("/templates/9999/agent/"+sid(sessID)+"/revoke", nil, 404))
	api(h, token, "GET", "/draft", nil, nil, 401)
	d, err := h.Mod.Templates.Draft(bg, h.TemplateID)
	eq(t, err == nil && string(d.Files["notes.txt"]) == "hi", "agent's file gone")
}
func TestEditorSeesAgentSave(t *testing.T) {
	h, base := handOffEnv(t)
	poll := base + "/draft/revision"
	lacks(t, page(h, base+"/edit"), `id="ed-poll"`)
	token, _ := handOff(h, base)
	body := page(h, base+"/edit")
	has(t, body, `id="ed-poll"`, `hx-get="`+poll+`"`, `hx-trigger="every 10s"`, `hx-include="#ed-revision"`)
	rev := revisionR.FindStringSubmatch(body)[1]
	check(t, page(h, poll+"?revision="+rev), s(`id="ed-poll"`, "every 10s"), s("changed since"))
	api(h, token, "PUT", "/draft/files/notes.txt", map[string]string{"If-None-Match": "*"}, []byte("hi"), 201)
	hRun(h, step{p: poll + "?revision=" + rev, has: s("The draft changed since you opened it", "data-ed-stale", "data-copy-draft", "data-ed-reload"), not: s("every 10s")}, P(base+"/draft", vals("revision", rev, "active", "manifest.yaml", "file[manifest.yaml]", "name: mine\n"), 409, "The draft changed since you opened it", "name: mine"))
	cur := revisionR.FindStringSubmatch(page(h, base+"/edit"))[1]
	hRun(h, R(base+"/agent/"+sid(agentSessID(h))+"/revoke", nil, ""))
	eq(t, strings.TrimSpace(page(h, poll+"?revision="+cur)) == "", "poll goes on after session ended")
}
