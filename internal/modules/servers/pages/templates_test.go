package pages_test

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"html"
	"net/http"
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
	if rec := e.Site.Do(sitetest.Req{Path: "/templates"}); rec.Code == http.StatusOK {
		t.Fatal("the list is open to a signed-out visitor")
	}
	has(t, e.L.MustGet("/templates"), "VLESS XHTTP behind nginx", "vless-xhttp", "New template", "Import…", "none yet")
	seed, _ := e.Svc.List(bg, false)
	must(t, e.Svc.Delete(bg, seed[0].ID, "admin"))
	has(t, e.L.MustGet("/templates"), "No templates yet.")
	has(t, e.L.MustPost("/templates", url.Values{"name": {""}, "slug": {"X!"}, "description": {"hello"}}, 422),
		"Use 1–80 characters.", "Use a lower-case letter", `value="X!"`, `value="hello"`)

	loc := e.L.MustRedirect("/templates", url.Values{"name": {"My Fresh Stack"}, "slug": {""}}, "/templates/*")
	id := idIn(t, loc)
	if !strings.HasSuffix(loc, "/edit") {
		t.Errorf("location %q", loc)
	}
	if info, _ := e.Svc.Get(bg, id); info.Slug != "my-fresh-stack" {
		t.Errorf("slug %q", info.Slug)
	}
	has(t, e.L.MustPost("/templates", url.Values{"name": {"Other"}, "slug": {"my-fresh-stack"}}, 422), "This slug is already used.")
	has(t, e.L.MustGet("/templates"), "My Fresh Stack", "my-fresh-stack", "draft", "new, never published", "Archived · 0")
	e.L.MustRedirect("/templates/"+sid(id)+"/archive", nil, "")
	lacks(t, e.L.MustGet("/templates"), "my-fresh-stack")
	has(t, e.L.MustGet("/templates?archived=1"), "my-fresh-stack", "Archived · 1")
	e.L.MustRedirect("/templates/"+sid(id)+"/unarchive", nil, "")
	has(t, e.L.MustGet("/templates"), "my-fresh-stack")
}

func TestEditorSaveAndValidate(t *testing.T) {
	e := newTplEnv(t)
	id := idIn(t, e.L.MustRedirect("/templates", url.Values{"name": {"Edit me"}, "slug": {"edit-me"}}, "/templates/*"))
	base := "/templates/" + sid(id)
	body := e.L.MustGet(base + "/edit")
	has(t, body, `name="file[manifest.yaml]"`, `name="file[compose.yaml]"`, `name="revision"`, `value="1"`,
		"services:", "Save draft", "Validate", "Preview", "Publish v1", `src="/static/`, "editor.bundle.js", `type="module"`,
		`<aside class="ed-side" id="ed-side" aria-live="polite" tabindex="-1">`,
		`class="ed code-fill"`, `data-code-wrap`, `data-code-full`, ">Full screen<", "In a code editor", "Indent two spaces")
	if !regexp.MustCompile(`data-action="tpl.validate"[^>]*hx-target="#ed-side"[^>]*data-reveal`).MatchString(body) {
		t.Error("Validate does not bring its results into view")
	}

	d, _ := e.Svc.Draft(bg, id)
	compose := strings.Replace(string(d.Files["compose.yaml"]), "nginx:stable-alpine", "nginx:latest", 1)
	f := edForm(1, map[string]string{"manifest.yaml": string(d.Files["manifest.yaml"]), "compose.yaml": strings.ReplaceAll(compose, "\n", "\r\n")})
	f.Set("active", "compose.yaml")
	has(t, e.L.MustRedirect(base+"/draft", f, ""), "saved=1", "file=compose.yaml")
	if d, _ = e.Svc.Draft(bg, id); d.Revision != 2 || string(d.Files["compose.yaml"]) != compose || bytes.Contains(d.Files["compose.yaml"], []byte("\r")) {
		t.Errorf("revision %d, compose %q", d.Revision, d.Files["compose.yaml"])
	}
	has(t, e.L.MustGet(base+"/edit?saved=1"), "Draft saved.", `name="revision" id="ed-revision" value="2"`)

	man := strings.Replace(string(d.Files["manifest.yaml"]), "  - { path: compose.yaml, validate: compose }", "  - { path: compose.yaml, validate: compose }\n  - { path: bad.json, validate: json }", 1)
	has(t, e.L.MustPost(base+"/draft/validate", edForm(2, map[string]string{"manifest.yaml": man, "compose.yaml": compose, "bad.json": "{\n  \"a\": ,\n}\n"}), 200, sitetest.HX),
		"1 error", "1 warning", `data-path="bad.json"`, `data-line="2"`, `data-sev="error"`, "bad.json:2",
		`data-path="compose.yaml"`, `data-sev="warning"`, "nginx:latest", `id="ed-revision"`, `value="3"`, "hx-swap-oob")
	if d, _ = e.Svc.Draft(bg, id); d.Revision != 3 || string(d.Files["bad.json"]) == "" {
		t.Errorf("validate did not save first: revision %d", d.Revision)
	}
	skel := templates.Skeleton("Edit me", "edit-me", "")
	clean := e.draftForm(id, map[string]string{"manifest.yaml": string(skel["manifest.yaml"]), "compose.yaml": string(skel["compose.yaml"])})
	delete(clean, "file[bad.json]")
	has(t, e.L.MustPost(base+"/draft/validate", clean, 200, sitetest.HX), "No problems found")
	has(t, e.L.MustPost(base+"/draft", edForm(4, map[string]string{"manifest.yaml": "x", "../evil": "x"}), 422), "must be relative")
}

func TestEditorStaleSave(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("stale")
	base := "/templates/" + sid(id)
	d, _ := e.Svc.Draft(bg, id)
	man, comp := string(d.Files["manifest.yaml"]), string(d.Files["compose.yaml"])
	e.L.MustRedirect(base+"/draft", edForm(1, map[string]string{"manifest.yaml": man, "compose.yaml": comp + "# from tab A\n"}), "")
	tabB := edForm(1, map[string]string{"manifest.yaml": man, "compose.yaml": comp + "# from tab B\n"})
	body := e.L.MustPost(base+"/draft", tabB, 409)
	has(t, body, "The draft changed since you opened it", "Copy my version", "Reload", "from tab B", "data-copy-draft")
	lacks(t, body, "from tab A")
	if !regexp.MustCompile(`data-action="tpl.save" disabled`).MatchString(body) {
		t.Error("Save is not disabled in the stale editor")
	}
	if got, _ := e.Svc.Draft(bg, id); !strings.Contains(string(got.Files["compose.yaml"]), "from tab A") || strings.Contains(string(got.Files["compose.yaml"]), "from tab B") || got.Revision != 2 {
		t.Errorf("the draft was overwritten: revision %d", got.Revision)
	}
	has(t, e.L.MustPost(base+"/draft/validate", tabB, 200, sitetest.HX), "The draft changed since you opened it", "data-copy-draft")
	if got, _ := e.Svc.Draft(bg, id); got.Revision != 2 {
		t.Errorf("validate saved over a stale revision: %d", got.Revision)
	}
	e.L.MustPost(base+"/publish", url.Values{"revision": {"1"}, "notes": {"x"}}, 409)
	if n, _ := e.Svc.Versions(bg, id); len(n) != 0 {
		t.Error("a stale publish created a version")
	}
}

func TestPreviewUsesPostedFiles(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("preview")
	base := "/templates/" + sid(id)
	d, _ := e.Svc.Draft(bg, id)
	man, comp := string(d.Files["manifest.yaml"]), string(d.Files["compose.yaml"])
	body := e.L.MustPost(base+"/draft/preview", edForm(1, map[string]string{"manifest.yaml": man, "compose.yaml": comp + "# server {{ .Server.Name }} at {{ .Server.IP }}\n"}), 200, sitetest.HX)
	has(t, body, "# server xx-1 at 192.0.2.10", "compose.yaml", "sample server xx-1")
	lacks(t, body, "{{")
	if got, _ := e.Svc.Draft(bg, id); got.Revision != 1 || strings.Contains(string(got.Files["compose.yaml"]), "Server.Name") {
		t.Errorf("preview stored something: revision %d", got.Revision)
	}
	has(t, e.L.MustPost(base+"/draft/preview", edForm(1, map[string]string{"manifest.yaml": man, "compose.yaml": comp + "# {{ .Gen.nope }}\n"}), 200, sitetest.HX), "compose.yaml", "nope")
	f := edForm(1, map[string]string{"manifest.yaml": man})
	f.Set("server", "7")
	has(t, e.L.MustPost(base+"/draft/preview", f, 200, sitetest.HX), "not an active server of this template")
}

func TestPublishFlow(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("flow")
	base, pub := "/templates/"+sid(id), "/templates/"+sid(id)+"/publish"
	d, _ := e.Svc.Draft(bg, id)

	_, err := e.Svc.SaveDraft(bg, id, 1, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]}, templates.ByMember, "admin")
	must(t, err)
	has(t, e.L.MustGet(pub), "Publish v1", "Fix them in the editor", "compose.yaml", "disabled")
	e.L.MustPost(pub, url.Values{"revision": {"2"}, "notes": {"first"}}, 422)
	if v, _ := e.Svc.Versions(bg, id); len(v) != 0 {
		t.Fatal("a version was created with errors")
	}

	compose := strings.Replace(string(d.Files["compose.yaml"]), "nginx:stable-alpine", "nginx:latest", 1)
	_, err = e.Svc.SaveDraft(bg, id, 2, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"], "compose.yaml": []byte(compose)}, templates.ByMember, "admin")
	must(t, err)
	has(t, e.L.MustGet(pub), "Validation passed with 1 warnings", "Publish v1 with 1 warnings", `name="confirm_warnings" value="1"`, "nginx:latest", "Version notes")
	has(t, e.L.MustPost(pub, url.Values{"revision": {"3"}, "notes": {"first"}}, 422), "Publishing confirms them.")
	loc := e.L.MustRedirect(pub, url.Values{"revision": {"3"}, "notes": {"first release"}, "confirm_warnings": {"1"}}, base+"?saved=published&v=1")
	has(t, e.L.MustGet(loc), "Published version 1.", "first release", "default v1", "1 warning")

	e.L.MustGet(base + "/edit")
	nd, _ := e.Svc.Draft(bg, id)
	if nd.BasedOn != 1 {
		t.Errorf("based on %d", nd.BasedOn)
	}
	clean := strings.Replace(compose, "nginx:latest", "nginx:1.27-alpine", 1)
	_, err = e.Svc.SaveDraft(bg, id, nd.Revision, map[string][]byte{"manifest.yaml": nd.Files["manifest.yaml"], "compose.yaml": []byte(clean)}, templates.ByMember, "admin")
	must(t, err)
	has(t, e.L.MustGet(pub), "Validation passed.", "Publish v2", "New servers keep using v1 until you make v2 the default")
	e.L.MustRedirect(pub, url.Values{"revision": {fmt.Sprint(nd.Revision + 1)}, "notes": {"pinned"}}, "")
	has(t, e.L.MustGet(base), ">v2<", ">v1<", "pinned", "Make default", "Start a draft")

	_, err = e.Svc.EditDraft(bg, id, "admin")
	must(t, err)
	nd, _ = e.Svc.Draft(bg, id)
	f := e.draftForm(id, map[string]string{"compose.yaml": clean + "# more\n"})
	f.Set("next", "publish")
	e.L.MustRedirect(base+"/draft", f, pub)
	if got, _ := e.Svc.Draft(bg, id); got.Revision != nd.Revision+1 {
		t.Errorf("not saved first: %d", got.Revision)
	}
}

func TestVersionPagesAndActions(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("vers")
	base := "/templates/" + sid(id)
	e.publish(id, nil, "one")
	e.publish(id, map[string]string{"compose.yaml": "services:\n  web:\n    image: nginx:1.27\n"}, "two")

	has(t, e.L.MustGet(base), `<span class="wrap clamp" title="two">two</span>`)
	v1 := e.L.MustGet(base + "/versions/1")
	has(t, v1, `title="compose.yaml"><span class="ed-name">compose.yaml</span></a>`, "Stack vers v1", "manifest.yaml", "compose.yaml", `class="cl`, `id="code-L1"`, "read-only", "Export")
	lacks(t, v1, "Make default")
	has(t, e.L.MustGet(base+"/versions/2?file=compose.yaml"), "nginx:1.27", "Diff", "Make default", `href="`+base+`/diff?a=1&amp;b=2"`)
	code(t, e.L.Get(base+"/versions/9"), 404)

	has(t, e.L.MustGet(e.L.MustRedirect(base+"/versions/2/default", nil, "")), "Version 2 is now the default")
	if info, _ := e.Svc.Get(bg, id); info.DefaultVersion != 2 {
		t.Errorf("default %d", info.DefaultVersion)
	}
	if err := e.Svc.DiscardDraft(bg, id, "admin"); err != nil && !errors.Is(err, templates.ErrNoDraft) {
		t.Fatal(err)
	}
	e.L.MustRedirect(base+"/versions/1/draft", nil, "")
	if d, _ := e.Svc.Draft(bg, id); d.BasedOn != 1 || d.Source.Kind != "version" {
		t.Errorf("draft %+v", d)
	}
	has(t, e.L.MustGet(base), "Replace the draft with v1?", "Publishing the new draft makes v3.", "based on v1", "Discard draft…", "Discard the draft?")
	has(t, e.L.MustGet(e.L.MustRedirect(base+"/draft/discard", nil, "")), "Draft discarded.")
	if _, err := e.Svc.Draft(bg, id); err == nil {
		t.Error("the draft survived")
	}

	has(t, e.L.MustGet(base), `name="slug" value="vers" autocomplete="off" spellcheck="false" readonly`)
	e.L.MustRedirect(base, url.Values{"name": {"Renamed"}, "slug": {"other"}, "description": {"d"}}, "")
	if info, _ := e.Svc.Get(bg, id); info.Name != "Renamed" || info.Slug != "vers" {
		t.Errorf("after rename: %+v", info)
	}
}

func TestDiffPage(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("diffs")
	base := "/templates/" + sid(id)
	e.publish(id, nil, "one")
	d, _ := e.Svc.EditDraft(bg, id, "admin")
	withExtra := strings.Replace(string(d.Files["manifest.yaml"]), "  - { path: compose.yaml, validate: compose }", "  - { path: compose.yaml, validate: compose }\n  - { path: extra.txt }", 1)
	e.publish(id, map[string]string{"manifest.yaml": withExtra, "compose.yaml": "services:\n  web:\n    image: nginx:1.27\n", "extra.txt": "hello\n"}, "two")

	u := e.L.MustGet(base + "/diff?a=1&b=2")
	has(t, u, `class="diff"`, `class="dl add"`, `class="dl del"`, "@@", "nginx:1.27", "extra.txt", "added", "changed", "−", "3 files differ", `aria-pressed="true">Unified`)
	lacks(t, u, `class="drow"`)
	has(t, e.L.MustGet(base+"/diff?a=1&b=2&view=split"), `class="diff split"`, `class="drow"`, `dl half add`, `dl half del`, `aria-pressed="true">Side by side`)
	has(t, e.L.MustGet(base+"/diff"), "nginx:1.27")
	has(t, e.L.MustGet(base+"/diff?a=2&b=2"), "Choose two different versions.")
	id2 := e.create("single")
	e.publish(id2, nil, "only")
	has(t, e.L.MustGet("/templates/"+sid(id2)+"/diff"), "A diff needs two versions.")
}

func TestExportDownload(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("export-me")
	e.publish(id, nil, "one")
	rec := e.L.Get("/templates/" + sid(id) + "/versions/1/export")
	code(t, rec, 200)
	if rec.Header().Get("Content-Type") != "application/zip" || rec.Header().Get("Content-Disposition") != `attachment; filename="export-me-v1.zip"` {
		t.Fatalf("headers %q %q", rec.Header().Get("Content-Type"), rec.Header().Get("Content-Disposition"))
	}
	zr, err := zip.NewReader(bytes.NewReader(rec.Body.Bytes()), int64(rec.Body.Len()))
	must(t, err)
	var names []string
	for _, f := range zr.File {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "compose.yaml,manifest.yaml" {
		t.Errorf("entries %v", names)
	}
	code(t, e.L.Get("/templates/"+sid(id)+"/versions/4/export"), 404)
}

func TestImportZipPages(t *testing.T) {
	e := newTplEnv(t)
	skel := templates.Skeleton("Zipped stack", "zipped", "from a zip")
	archive := zipOf(t, map[string]string{"zipped/manifest.yaml": string(skel["manifest.yaml"]), "zipped/compose.yaml": string(skel["compose.yaml"])})
	has(t, e.L.MustGet("/templates/import"), `type="file"`, `name="zip"`, `name="url"`, `name="ref"`, `name="path"`, "A new template")

	rec := e.L.PostMultipart("/templates/import", url.Values{"source": {"zip"}, "into": {"new"}}, map[string]sitetest.File{"zip": {Name: "stack.zip", Data: archive}})
	code(t, rec, 303)
	id := idIn(t, rec.Header().Get("Location"))
	if info, _ := e.Svc.Get(bg, id); info.Name != "Zipped stack" || info.Slug != "zipped-stack" {
		t.Errorf("template %+v", info)
	}
	if d, _ := e.Svc.Draft(bg, id); d.Source.Kind != "zip" || d.Source.Name != "stack.zip" || len(d.Files) != 2 {
		t.Errorf("draft %+v (%d files)", d.Source, len(d.Files))
	}
	has(t, e.L.MustGet(rec.Header().Get("Location")), "imported from stack.zip")

	other := e.create("has-draft")
	before, _ := e.Svc.Draft(bg, other)
	rec = e.L.PostMultipart("/templates/import", url.Values{"source": {"zip"}, "into": {sid(other)}}, map[string]sitetest.File{"zip": {Name: "stack.zip", Data: archive}})
	code(t, rec, 409)
	has(t, rec.Body.String(), "has a draft, and importing replaces it", "has a draft")
	if after, _ := e.Svc.Draft(bg, other); after.Revision != before.Revision {
		t.Error("the draft was replaced without confirmation")
	}
	code(t, e.L.PostMultipart("/templates/import", url.Values{"source": {"zip"}, "into": {sid(other)}, "confirm": {"1"}}, map[string]sitetest.File{"zip": {Name: "stack.zip", Data: archive}}), 303)
	if after, _ := e.Svc.Draft(bg, other); after.Revision != before.Revision+1 || after.Source.Kind != "zip" {
		t.Errorf("after confirmed import: %+v", after)
	}
	for _, c := range []struct {
		fields url.Values
		files  map[string]sitetest.File
		want   string
	}{
		{url.Values{"source": {"zip"}, "into": {"new"}}, map[string]sitetest.File{"zip": {Name: "deep.zip", Data: zipOf(t, map[string]string{"a/b/manifest.yaml": "x"})}}, "manifest.yaml not found at the root"},
		{url.Values{"source": {"zip"}, "into": {"new"}}, nil, "Choose a file."},
		{url.Values{"source": {"git"}, "into": {"new"}, "url": {"http://example.com/r.git"}}, nil, "Use an https:// repository URL"},
	} {
		rec = e.L.PostMultipart("/templates/import", c.fields, c.files)
		code(t, rec, 422)
		has(t, rec.Body.String(), c.want)
	}
}

func TestDraftUploadKeepsEdits(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("upload")
	base := "/templates/" + sid(id)
	d, _ := e.Svc.Draft(bg, id)
	f := edForm(1, map[string]string{"manifest.yaml": string(d.Files["manifest.yaml"]), "compose.yaml": "services: {}\n# unsaved edit\n"})
	f.Set("dir", "site")
	rec := e.L.PostMultipart(base+"/draft/upload", f, map[string]sitetest.File{"upload": {Name: "index.html", Data: []byte("<h1>hi</h1>\n")}})
	code(t, rec, 200)
	has(t, rec.Body.String(), `id="ed-files"`, `name="file[site/index.html]"`, "&lt;h1&gt;hi&lt;/h1&gt;", "# unsaved edit", `data-dir="site"`, `data-active="site/index.html"`)
	if got, _ := e.Svc.Draft(bg, id); got.Revision != 1 || len(got.Files) != 2 {
		t.Errorf("an upload saved something: revision %d, %d files", got.Revision, len(got.Files))
	}
	skel := templates.Skeleton("Z", "zz", "")
	z := zipOf(t, map[string]string{"manifest.yaml": string(skel["manifest.yaml"]), "nginx/site.conf": "server {}\n"})
	for _, c := range []struct {
		file  sitetest.File
		wants []string
	}{
		{sitetest.File{Name: "more.zip", Data: z}, []string{`name="file[nginx/site.conf]"`, `name="file[manifest.yaml]"`}},
		{sitetest.File{Name: "bad.zip", Data: []byte("nope")}, []string{`name="file[manifest.yaml]"`, "This is not a zip file.", `id="ed-msg"`}},
		{sitetest.File{Name: "logo.png", Data: []byte{0x89, 'P', 'N', 'G', 0, 1, 2}}, []string{`name="bin[logo.png]"`, `value="iVBORwABAg=="`}},
	} {
		has(t, e.L.PostMultipart(base+"/draft/upload", edForm(1, map[string]string{"manifest.yaml": "x"}), map[string]sitetest.File{"upload": c.file}).Body.String(), c.wants...)
	}
	save := edForm(1, map[string]string{"manifest.yaml": string(d.Files["manifest.yaml"]), "compose.yaml": string(d.Files["compose.yaml"])})
	save.Set("bin[logo.png]", "iVBORwABAg==")
	e.L.MustRedirect(base+"/draft", save, "")
	if got, _ := e.Svc.Draft(bg, id); !bytes.Equal(got.Files["logo.png"], []byte{0x89, 'P', 'N', 'G', 0, 1, 2}) {
		t.Errorf("the binary file: %v", got.Files["logo.png"])
	}
}

func TestDeleteUsedTemplatePage(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("in-use")
	base := "/templates/" + sid(id)
	e.publish(id, nil, "one")
	execDB(t, e.Site, `INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at, retired_at)
		VALUES ('NL', 1, 'nl-1', '203.0.113.7', 'h', 'h', 'retired', ?, 1, '2026-10-07T00:00:00.000Z', '2026-10-07T00:00:00.000Z')`, id)
	has(t, e.L.MustGet(base), `data-confirm-name="in-use"`, "Delete template Stack in-use?", "1 server built from it")
	has(t, e.L.MustPost(base+"/delete", nil, 409), "Archive it instead", `action="`+base+`/archive"`, "retired ones count")
	if _, err := e.Svc.Get(bg, id); err != nil {
		t.Errorf("the template is gone: %v", err)
	}
	free := e.create("unused")
	e.L.MustRedirect("/templates/"+sid(free)+"/delete", nil, "/templates?saved=deleted")
	if _, err := e.Svc.Get(bg, free); err == nil {
		t.Error("the unused template is still there")
	}
}

func TestTemplatePagesHaveNoInlineScriptOrStyle(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("csp")
	e.publish(id, nil, "one")
	e.publish(id, map[string]string{"compose.yaml": "services:\n  web:\n    image: nginx:1.27\n"}, "two")
	_, err := e.Svc.EditDraft(bg, id, "admin")
	must(t, err)
	other := e.create("bad")
	d, _ := e.Svc.Draft(bg, other)
	_, err = e.Svc.SaveDraft(bg, other, d.Revision, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]}, templates.ByMember, "admin")
	must(t, err)
	base, ob := "/templates/"+sid(id), "/templates/"+sid(other)
	for name, body := range map[string]string{
		"list": e.L.MustGet("/templates"), "archived": e.L.MustGet("/templates?archived=1"),
		"new": e.L.MustGet("/templates/new"), "template": e.L.MustGet(base),
		"version": e.L.MustGet(base + "/versions/2?file=compose.yaml"), "diff": e.L.MustGet(base + "/diff?a=1&b=2"),
		"diff split": e.L.MustGet(base + "/diff?a=1&b=2&view=split"), "editor": e.L.MustGet(base + "/edit"),
		"publish": e.L.MustGet(base + "/publish"), "publish error": e.L.MustGet(ob + "/publish"),
		"import":   e.L.MustGet("/templates/import"),
		"validate": e.L.MustPost(ob+"/draft/validate", e.draftForm(other, nil), 200, sitetest.HX),
		"preview":  e.L.MustPost(base+"/draft/preview", e.draftForm(id, nil), 200, sitetest.HX),
		"stale":    e.L.MustPost(base+"/draft", edForm(99, map[string]string{"manifest.yaml": "x"}), 409),
	} {
		if len(body) < 50 {
			t.Errorf("%s: empty page", name)
		}
		sitetest.AssertNoInline(t, name, body)
	}
}

func TestDraftSavesOfMembersAndOfTheOldAdminBothRead(t *testing.T) {
	e := newTplEnv(t)
	id := e.create("both")
	execDB(t, e.Site, `INSERT INTO events (time, module, type, subject_type, subject_id, actor, payload)
		VALUES ('2026-10-01T00:00:00.000Z', 'servers', 'template.draft_saved', 'template', ?, 'admin', '{"by":"admin","files":["compose.yaml"],"changed":1}')`, id)
	e.L.MustRedirect("/templates/"+sid(id)+"/draft", e.draftForm(id, map[string]string{"compose.yaml": "services: {}\n"}), "")
	saved, err := events.List(bg, e.Site.App.DB.R, events.Filter{Type: "template.draft_saved"})
	must(t, err)
	if len(saved) < 2 || fmt.Sprint(saved[0].Payload["by"]) != templates.ByMember || saved[0].Actor != events.MemberActor(1) || fmt.Sprint(saved[len(saved)-1].Payload["by"]) != "admin" {
		t.Fatalf("saved: %+v", saved)
	}
	if n := strings.Count(e.L.MustGet("/activity?subject=template:"+sid(id)), "Saved the draft of"); n != len(saved) {
		t.Errorf("Activity words %d of %d saves", n, len(saved))
	}
}

func TestHandOffDialog(t *testing.T) {
	h, tid := handOffEnv(t)
	base := "/templates/" + tid
	body := page(t, h, base+"/agent")
	has(t, body, "Hand off the draft to an agent", `name="problem"`, `name="agent"`, `name="for"`, "Validation report", "Diff against the base version", "It can", "It can&#39;t", "Claude Code", "Codex")
	lacks(t, body, "pxa_")
	has(t, page(t, h, base), base+"/agent")

	f := handOffForm(h, tid)
	f.Set("problem", "   ")
	has(t, h.Login.MustPost(base+"/agent", f, 422), "Say what the agent should do")
	if len(h.Events("template.agent_session_opened")) != 0 {
		t.Fatal("session opened for a refused form")
	}

	f = handOffForm(h, tid)
	rec := h.Login.Post(base+"/agent", f)
	code(t, rec, 200)
	has(t, rec.Header().Get("Cache-Control"), "no-store")
	opened := rec.Body.String()
	m := dataCopy.FindStringSubmatch(opened)
	if m == nil {
		t.Fatal("no Copy prompt button")
	}
	prompt := html.UnescapeString(m[1])
	token := tokenRe.FindString(prompt)
	if token == "" || !strings.Contains(prompt, "nginx will not start") || !strings.Contains(prompt, "/agent/v1") || !strings.Contains(prompt, "Never publish") {
		t.Fatalf("the copied prompt:\n%s", prompt)
	}
	visible := dataCopy.ReplaceAllString(opened, "")
	has(t, visible, "Copy prompt", "pxa_••••", "nginx will not start", "the token is shown once", "Anyone who has it can edit this draft")
	if strings.Contains(visible, token) || tokenRe.MatchString(visible) {
		t.Fatal("the page shows the token")
	}
	code(t, apiCall(h, token, "GET", "/draft", nil, nil), 200)

	again := h.Login.MustPost(base+"/agent", f, 200)
	has(t, again, "Already copied", "Open a new hand-off")
	lacks(t, again, "pxa_", "data-copy=")
	if len(h.Events("template.agent_session_opened")) != 1 {
		t.Fatal("repost opened a second session")
	}
	code(t, apiCall(h, token, "GET", "/draft", nil, nil), 200)
	lacks(t, page(t, h, base+"/agent"), "pxa_")

	second, _ := handOff(h, tid)
	code(t, apiCall(h, token, "GET", "/draft", nil, nil), 401)
	code(t, apiCall(h, second, "GET", "/draft", nil, nil), 200)
}

func TestSessionBand(t *testing.T) {
	h, tid := handOffEnv(t)
	base := "/templates/" + tid
	lacks(t, page(t, h, base), "Revoke access")
	token, _ := handOff(h, tid)
	var sessID int64
	must(t, h.App.DB.R.Get(&sessID, `SELECT id FROM servers_agent_sessions`))
	actor := "agent:" + sid(sessID)

	code(t, apiCall(h, token, "PUT", "/draft/files/notes.txt", map[string]string{"If-None-Match": "*"}, []byte("hi")), 201)
	code(t, apiCall(h, token, "POST", "/draft/validate", nil, nil), 200)
	for _, p := range []string{base, base + "/edit"} {
		has(t, page(t, h, p), "Handed to Claude Code", "nginx will not start", "1 saves · 1 validations", "expires", "What it changed", "/activity?module=servers&amp;actor="+actor, "Revoke access", base+"/agent/"+sid(sessID)+"/revoke")
	}
	act := page(t, h, "/activity?actor="+url.QueryEscape(actor))
	has(t, act, "agent #"+sid(sessID))
	lacks(t, act, "Handed the draft")

	h.Login.MustRedirect(base+"/agent/"+sid(sessID)+"/revoke", nil, "")
	code(t, apiCall(h, token, "GET", "/draft", nil, nil), 401)
	after := page(t, h, base+"?saved=revoked")
	has(t, after, "The agent&#39;s access was revoked.")
	lacks(t, after, "Revoke access", "Handed to")
	if d, err := h.Mod.Templates.Draft(bg, h.TemplateID); err != nil || string(d.Files["notes.txt"]) != "hi" {
		t.Fatalf("the agent's file is gone: %v", err)
	}
	code(t, h.Login.Post("/templates/9999/agent/"+sid(sessID)+"/revoke", nil), 404)
}

func TestEditorSeesAgentSave(t *testing.T) {
	h, tid := handOffEnv(t)
	base, poll := "/templates/"+tid, "/templates/"+tid+"/draft/revision"
	lacks(t, page(t, h, base+"/edit"), `id="ed-poll"`)

	token, _ := handOff(h, tid)
	body := page(t, h, base+"/edit")
	has(t, body, `id="ed-poll"`, `hx-get="`+poll+`"`, `hx-trigger="every 10s"`, `hx-include="#ed-revision"`)
	rev := revisionR.FindStringSubmatch(body)[1]

	got := page(t, h, poll+"?revision="+rev)
	has(t, got, `id="ed-poll"`, "every 10s")
	lacks(t, got, "changed since")

	code(t, apiCall(h, token, "PUT", "/draft/files/notes.txt", map[string]string{"If-None-Match": "*"}, []byte("hi")), 201)
	got = page(t, h, poll+"?revision="+rev)
	has(t, got, "The draft changed since you opened it", "data-ed-stale", "data-copy-draft", "data-ed-reload")
	lacks(t, got, "every 10s")
	has(t, h.Login.MustPost(base+"/draft", url.Values{"revision": {rev}, "active": {"manifest.yaml"}, "file[manifest.yaml]": {"name: mine\n"}}, 409),
		"The draft changed since you opened it", "name: mine")

	cur := revisionR.FindStringSubmatch(page(t, h, base+"/edit"))[1]
	var sessID int64
	must(t, h.App.DB.R.Get(&sessID, `SELECT id FROM servers_agent_sessions`))
	h.Login.MustRedirect(base+"/agent/"+sid(sessID)+"/revoke", nil, "")
	if body := page(t, h, poll+"?revision="+cur); strings.TrimSpace(body) != "" {
		t.Fatalf("the poll goes on after the session ended: %q", body)
	}
}
