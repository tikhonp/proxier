package templates_test

import (
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-billy/v5/memfs"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/go-git/go-git/v5/plumbing/transport/server"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/storetest"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

var (
	bg   = context.Background()
	tNow = time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
)

type env struct {
	*storetest.Env
	Svc *templates.Service
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{Env: storetest.New(t)}
	e.Svc = templates.New(e.DB, e.Events, e.Log)
	e.Svc.Now = func() time.Time { return tNow }
	return e
}
func must[T any](v T, err error) func(testing.TB) T {
	return func(t testing.TB) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}
func wantErr(t testing.TB, err, target error, what string) {
	t.Helper()
	if !errors.Is(err, target) {
		t.Errorf("%s: got %v, want %v", what, err, target)
	}
}
func ok(t testing.TB, cond bool, what string) {
	t.Helper()
	if !cond {
		t.Error(what)
	}
}
func (e *env) events(typ string, want int) {
	e.T.Helper()
	if got := len(e.Recorded(typ)); got != want {
		e.T.Errorf("%s events = %d, want %d", typ, got, want)
	}
}
func (e *env) create(slug string) int64 {
	return must(e.Svc.Create(bg, "Template "+slug, slug, "about "+slug, "admin"))(e.T)
}
func (e *env) draft(id int64) templates.Draft { return must(e.Svc.Draft(bg, id))(e.T) }
func (e *env) edit(id int64) templates.Draft  { return must(e.Svc.EditDraft(bg, id, "admin"))(e.T) }
func (e *env) save(id int64, rev int, files map[string][]byte, by string) int {
	return must(e.Svc.SaveDraft(bg, id, rev, files, by, "admin"))(e.T)
}
func (e *env) publish(id int64, note string) int {
	d := e.edit(id)
	files := maps.Clone(d.Files)
	files["compose.yaml"] = append(append([]byte(nil), files["compose.yaml"]...), []byte("# "+note+"\n")...)
	return must(e.Svc.Publish(bg, id, e.save(id, d.Revision, files, "member"), note, false, "admin"))(e.T)
}

func TestCreateDraftsAndDiff(t *testing.T) {
	e := newEnv(t)
	id := must(e.Svc.Create(bg, "My stack", "my-stack", "A stack", "admin"))(t)
	d := e.draft(id)
	ok(t, d.Revision == 1 && d.BasedOn == 0 && len(d.Files) == 2 && strings.Contains(string(d.Files["manifest.yaml"]), `name: "My stack"`) && strings.Contains(string(d.Files["manifest.yaml"]), "dir: /opt/proxier/my-stack"), "skeleton")
	ok(t, len(must(e.Svc.ValidateDraft(bg, id, "member", "admin"))(t).Findings) == 0, "skeleton valid")
	ev := e.Recorded("template.created")
	ok(t, len(ev) == 1 && ev[0].Subject.Type == "template" && ev[0].Payload["slug"] == "my-stack" && ev[0].Actor == "admin", "created event")
	id2 := must(e.Svc.Create(bg, `Tricky: "quoted" # name`, "tricky", "line one\nline two: #", "admin"))(t)
	ok(t, must(e.Svc.ValidateDraft(bg, id2, "member", "admin"))(t).OK(), "YAML punctuation")
	for _, c := range [][3]string{
		{"", "ok-slug", "name"}, {strings.Repeat("x", 81), "ok-slug", "name"}, {"N", "A", "slug"},
		{"N", "a", "slug"}, {"N", "1abc", "slug"}, {"N", "has_underscore", "slug"}, {"N", strings.Repeat("a", 41), "slug"},
	} {
		var fe store.FieldErrors
		_, err := e.Svc.Create(bg, c[0], c[1], "", "admin")
		ok(t, errors.As(err, &fe) && fe[c[2]] != "", c[0]+"/"+c[1])
	}
	_, err := e.Svc.Create(bg, "Again", "my-stack", "", "admin")
	wantErr(t, err, templates.ErrSlugTaken, "taken slug")
	_, err = e.Svc.Get(bg, 0)
	wantErr(t, err, templates.ErrNotFound, "zero id")
	e.events("template.created", 2)
	for in, want := range map[string]string{
		"VLESS XHTTP behind nginx": "vless-xhttp-behind-nginx", "  Hysteria 2!  ": "hysteria-2",
		"2fast": "t-2fast", "Привет": "", "a": "", "A--B": "a-b", "x" + strings.Repeat("y", 60): "x" + strings.Repeat("y", 39),
	} {
		got := templates.Slugify(in)
		ok(t, got == want && (got == "" || templates.ValidateNew("n", got) == nil), "Slugify "+in)
	}

	sid := e.create("stale")
	tabA := e.draft(sid)
	a := map[string][]byte{"manifest.yaml": tabA.Files["manifest.yaml"], "compose.yaml": []byte("a")}
	b := map[string][]byte{"manifest.yaml": tabA.Files["manifest.yaml"], "compose.yaml": []byte("b")}
	ok(t, e.save(sid, tabA.Revision, tabA.Files, "member") == tabA.Revision, "no-op rev")
	e.events("template.draft_saved", 0)
	ok(t, e.save(sid, tabA.Revision, a, "agent") == 2, "first save rev")
	ev = e.Recorded("template.draft_saved")
	f, _ := ev[0].Payload["files"].([]any)
	ok(t, len(ev) == 1 && ev[0].Payload["by"] == "agent" && ev[0].Payload["changed"] == float64(1) && len(f) == 1 && f[0] == "compose.yaml", "draft_saved event")
	_, err = e.Svc.SaveDraft(bg, sid, tabA.Revision, b, "member", "admin")
	wantErr(t, err, templates.ErrDraftChanged, "stale save")
	d = e.draft(sid)
	ok(t, string(d.Files["compose.yaml"]) == "a" && d.Revision == 2, "stale did not mutate")
	e.events("template.draft_saved", 1)
	ok(t, e.save(sid, 2, b, "member") == 3 && e.save(sid, 3, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]}, "member") == 4, "save/delete rev")
	_, err = e.Svc.SaveDraft(bg, 999, 1, a, "member", "admin")
	wantErr(t, err, templates.ErrNoDraft, "save missing draft")
	vr := must(e.Svc.ValidateDraft(bg, sid, "agent", "admin"))(t)
	ev = e.Recorded("template.draft_validated")
	ok(t, !vr.OK() && ev[0].Payload["by"] == "agent" && ev[0].Payload["errors"] == float64(len(vr.Errors())), "validate draft")
	_, err = e.Svc.ValidateDraft(bg, 999, "member", "admin")
	wantErr(t, err, templates.ErrNoDraft, "validate missing draft")

	got, order := map[string]templates.FileDiff{}, []string{}
	for _, fd := range templates.Diff(
		map[string][]byte{"same.txt": []byte("one\n"), "changed.txt": []byte("one\ntwo\nthree\n"), "removed.txt": []byte("gone\n"), "blob.bin": {0, 1, 2, 3}},
		map[string][]byte{"same.txt": []byte("one\n"), "changed.txt": []byte("one\n2\nthree\n"), "added.txt": []byte("new\n"), "blob.bin": {0, 1, 2, 3, 4, 5}},
	) {
		got[fd.Path], order = fd, append(order, fd.Path)
	}
	ok(t, strings.Join(order, " ") == "added.txt blob.bin changed.txt removed.txt same.txt" &&
		got["same.txt"].Change == templates.Unchanged && got["same.txt"].Unified == "" &&
		got["added.txt"].Change == templates.Added && strings.Contains(got["added.txt"].Unified, "+new") &&
		got["removed.txt"].Change == templates.Removed && strings.Contains(got["removed.txt"].Unified, "-gone") &&
		got["changed.txt"].Change == templates.Changed && strings.Contains(got["changed.txt"].Unified, "-two") && strings.Contains(got["changed.txt"].Unified, "+2") && strings.Contains(got["changed.txt"].Unified, "@@") &&
		got["blob.bin"].Change == templates.Changed && got["blob.bin"].Binary && got["blob.bin"].Unified == "" && got["blob.bin"].OldSize == 4 && got["blob.bin"].NewSize == 6, "diff")
}

func TestPublishLifecycleAndVersions(t *testing.T) {
	e := newEnv(t)
	id := e.create("errors")
	d := e.draft(id)
	rev := e.save(id, d.Revision, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]}, "member")
	var ve *templates.ValidationError
	_, err := e.Svc.Publish(bg, id, rev, "notes", true, "admin")
	ok(t, errors.As(err, &ve) && !ve.Report.OK() && must(e.Svc.Get(bg, id))(t).Latest == 0 && e.draft(id).Revision == rev, "ValidationError")
	e.events("template.version_published", 0)

	id2 := e.create("warn")
	d = e.draft(id2)
	rev = e.save(id2, d.Revision, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"], "compose.yaml": []byte(strings.Replace(string(d.Files["compose.yaml"]), "nginx:stable-alpine", "nginx:latest", 1))}, "member")
	var we *templates.WarningsError
	_, err = e.Svc.Publish(bg, id2, rev, "n", false, "admin")
	ok(t, errors.As(err, &we) && len(we.Report.Warnings()) == 1 && must(e.Svc.Get(bg, id2))(t).Latest == 0 && must(e.Svc.Publish(bg, id2, rev, "n", true, "admin"))(t) == 1, "WarningsError")
	gotV := must(e.Svc.Version(bg, id2, 1))(t)
	ok(t, len(gotV.Warnings) == 1 && strings.Contains(gotV.Warnings[0].Message, "nginx:latest") && e.Recorded("template.version_published")[0].Payload["warnings"] == float64(1), "stored warnings")

	id3 := e.create("again")
	d = e.draft(id3)
	ok(t, must(store.GetTemplate(bg, e.DB.R, id3))(t).DefaultVersion == 0 && must(e.Svc.Publish(bg, id3, d.Revision, "first", false, "admin"))(t) == 1, "v1 publish")
	_, err = e.Svc.Draft(bg, id3)
	wantErr(t, err, templates.ErrNoDraft, "draft after publish")
	pub := must(e.Svc.Version(bg, id3, 1))(t)
	ok(t, dbtest.Count(t, e.DB, `SELECT count(*) FROM servers_draft_files WHERE template_id = ?`, id3) == 0 && must(store.GetTemplate(bg, e.DB.R, id3))(t).DefaultVersion == 1 && pub.Notes == "first" && string(pub.Files["compose.yaml"]) == string(d.Files["compose.yaml"]) && pub.PublishedBy == "admin", "v1 state")
	nd := e.edit(id3)
	ok(t, nd.BasedOn == 1 && nd.Revision == 1 && nd.Source.Kind == "version" && nd.Source.Version == 1 && e.edit(id3).Revision == 1, "EditDraft")
	rev = e.save(id3, nd.Revision, map[string][]byte{"manifest.yaml": nd.Files["manifest.yaml"], "compose.yaml": append(nd.Files["compose.yaml"], '#')}, "member")
	ok(t, must(e.Svc.Publish(bg, id3, rev, "second", false, "admin"))(t) == 2 && must(store.GetTemplate(bg, e.DB.R, id3))(t).DefaultVersion == 1, "v2 keeps default")
	nd = e.edit(id3)
	_, err = e.Svc.Publish(bg, id3, nd.Revision+7, "x", false, "admin")
	wantErr(t, err, templates.ErrDraftChanged, "stale revision")
	_, err = e.Svc.Version(bg, id3, 9)
	wantErr(t, err, store.ErrNotFound, "unknown version")

	gid, other := e.create("gaps"), e.create("other")
	for want := 1; want <= 4; want++ {
		ok(t, e.publish(gid, "n") == want, "seq version")
		if want == 2 {
			e.publish(other, "x")
		}
	}
	rows := must(e.Svc.Versions(bg, gid))(t)
	ok(t, len(rows) == 4 && rows[0].Number == 4 && rows[3].Number == 1, "version order")
	d = e.edit(gid)
	rev = e.save(gid, d.Revision, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]}, "member")
	_, err = e.Svc.Publish(bg, gid, rev, "bad", true, "admin")
	ok(t, err != nil, "invalid draft published")
	rev = e.save(gid, rev, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"], "compose.yaml": []byte("services:\n  w:\n    image: nginx:1\n")}, "member")
	ok(t, must(e.Svc.Publish(bg, gid, rev, "ok", false, "admin"))(t) == 5, "v5 after failed publish")

	e2 := newEnv(t)
	vid := e2.create("dflt")
	e2.publish(vid, "one")
	e2.publish(vid, "two")
	e2.events("template.default_version_changed", 1)
	err1, err2 := e2.Svc.MakeDefault(bg, vid, 2, "admin"), e2.Svc.MakeDefault(bg, vid, 2, "admin")
	ok(t, err1 == nil && err2 == nil, "MakeDefault")
	e2.events("template.default_version_changed", 2)
	ok(t, e2.Recorded("template.default_version_changed")[0].Payload["from"] == float64(1) && e2.Recorded("template.default_version_changed")[0].Payload["to"] == float64(2), "default payload")
	wantErr(t, e2.Svc.MakeDefault(bg, vid, 9, "admin"), templates.ErrNotFound, "missing version")
	vs := must(e2.Svc.Versions(bg, vid))(t)
	ok(t, len(vs) == 2 && vs[0].Number == 2 && vs[0].Default && !vs[1].Default, "versions default")
	v1 := must(e2.Svc.Version(bg, vid, 1))(t)
	d = e2.edit(vid)
	rev = must(e2.Svc.DraftFromVersion(bg, vid, 1, "admin"))(t)
	gotD := e2.draft(vid)
	ok(t, d.BasedOn == 2 && rev == d.Revision+1 && gotD.BasedOn == 1 && gotD.Source.Kind == "version" && gotD.Source.Version == 1 && string(gotD.Files["compose.yaml"]) == string(v1.Files["compose.yaml"]), "DraftFromVersion")
	_, err = e2.Svc.SaveDraft(bg, vid, d.Revision, gotD.Files, "member", "admin")
	wantErr(t, err, templates.ErrDraftChanged, "stale after DraftFromVersion")
	ok(t, must(e2.Svc.Publish(bg, vid, rev, "back", false, "admin"))(t) == 3, "v3")
	_, err = e2.Svc.DraftFromVersion(bg, vid, 7, "admin")
	wantErr(t, err, templates.ErrNotFound, "missing version")

	did := e2.create("discard")
	ok(t, e2.Svc.DiscardDraft(bg, did, "admin") == nil, "DiscardDraft")
	_, err = e2.Svc.Draft(bg, did)
	wantErr(t, err, templates.ErrNoDraft, "after discard")
	wantErr(t, e2.Svc.DiscardDraft(bg, did, "admin"), templates.ErrNoDraft, "discard twice")
	e2.events("template.draft_discarded", 1)
	e2.publish(did, "one")
	e2.edit(did)
	ok(t, e2.Svc.Delete(bg, did, "admin") == nil, "Delete")
	_, err = store.GetTemplate(bg, e2.DB.R, did)
	wantErr(t, err, store.ErrNotFound, "deleted template")
	ok(t, dbtest.Count(t, e2.DB, `SELECT (SELECT count(*) FROM servers_template_versions WHERE template_id=?1)+(SELECT count(*) FROM servers_template_drafts WHERE template_id=?1)+(SELECT count(*) FROM servers_draft_files WHERE template_id=?1)`, did) == 0 && e2.Recorded("template.deleted")[0].Payload["slug"] == "discard", "delete cascade")

	used := e2.create("used")
	e2.publish(used, "one")
	dbtest.MustExec(t, e2.DB, `INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at, retired_at) VALUES ('NL', 1, 'nl-1', '203.0.113.1', 'h', 'h', 'retired', ?, 1, '2026-10-07T00:00:00.000Z', '2026-10-07T00:00:00.000Z')`, used)
	wantErr(t, e2.Svc.Delete(bg, used, "admin"), templates.ErrInUse, "delete in-use")
	info := must(e2.Svc.Get(bg, used))(t)
	ok(t, info.Servers == 1 && info.ServersByVersion[1]["retired"] == 1, "info servers")

	aid, _ := e2.create("old"), e2.create("new")
	has := func(arch bool, slug string) bool {
		for _, x := range must(e2.Svc.List(bg, arch))(t) {
			if x.Slug == slug {
				return true
			}
		}
		return false
	}
	a1, a2 := e2.Svc.Archive(bg, aid, true, "admin"), e2.Svc.Archive(bg, aid, true, "admin")
	ok(t, a1 == nil && a2 == nil && !has(false, "old") && has(true, "old") && must(e2.Svc.ArchivedCount(bg))(t) == 1, "archive")
	e2.events("template.archived", 1)
	ok(t, e2.Svc.Archive(bg, aid, false, "admin") == nil && has(false, "old"), "unarchive")
	e2.events("template.unarchived", 1)
	r1, r2 := e2.Svc.Rename(bg, aid, "Renamed", "after", "new text", "admin"), e2.Svc.Rename(bg, aid, "Renamed", "after", "new text", "admin")
	ok(t, r1 == nil && r2 == nil, "Rename")
	tpl := must(store.GetTemplate(bg, e2.DB.R, aid))(t)
	ok(t, tpl.Slug == "after" && tpl.Name == "Renamed" && tpl.Description == "new text", "renamed fields")
	wantErr(t, e2.Svc.Rename(bg, aid, "Renamed", "new", "new text", "admin"), templates.ErrSlugTaken, "taken slug")
	e2.events("template.changed", 1)
	e2.publish(aid, "one")
	wantErr(t, e2.Svc.Rename(bg, aid, "Renamed", "again", "new text", "admin"), templates.ErrSlugFrozen, "slug frozen")
	ok(t, e2.Svc.Rename(bg, aid, "Third name", "after", "new text", "admin") == nil && e2.Svc.Rename(bg, aid, "", "after", "x", "admin") != nil, "rename after publish")
}

func TestZipExportAndSafety(t *testing.T) {
	type ze struct {
		name string
		body []byte
		mode fs.FileMode
	}
	makeZip := func(m map[string]string, extra ...ze) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		add := func(e ze) {
			h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
			if e.mode != 0 {
				h.SetMode(e.mode)
			}
			_, _ = must(zw.CreateHeader(h))(t).Write(e.body)
		}
		for k, v := range m {
			add(ze{name: k, body: []byte(v)})
		}
		for _, e := range extra {
			add(e)
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		return buf.Bytes()
	}
	readZip := func(b []byte) (map[string][]byte, error) { return templates.ReadZip(bytes.NewReader(b), int64(len(b))) }

	files := seed.Files()
	v := templates.Version{Number: 3, Files: files, PublishedAt: db.At(tNow)}
	zipped := must(templates.Export(v))(t)
	ok(t, reflect.DeepEqual(must(readZip(zipped))(t), files), "round-trip")
	zr, _ := zip.NewReader(bytes.NewReader(zipped), int64(len(zipped)))
	modes, names := map[string]fs.FileMode{}, []string{}
	for _, f := range zr.File {
		modes[f.Name], names = f.Mode().Perm(), append(names, f.Name)
		ok(t, f.Modified.Equal(tNow), "mtime "+f.Name)
	}
	again, _ := templates.Export(v)
	ok(t, modes["issue-cert.sh"] == 0o755 && modes[".env"] == 0o600 && modes["compose.yaml"] == 0o644 && names[0] == ".env" && names[len(names)-1] == "xray-config.json" && bytes.Equal(zipped, again), "export modes/order")
	stripped := must(readZip(makeZip(map[string]string{
		"my-stack/manifest.yaml": "name: x\n", "my-stack/nginx/site.conf": "server {}\n",
		"__MACOSX/my-stack/._x": "junk", "my-stack/.DS_Store": "junk", "my-stack/.git/config": "junk",
	})))(t)
	ok(t, reflect.DeepEqual(stripped, map[string][]byte{"manifest.yaml": []byte("name: x\n"), "nginx/site.conf": []byte("server {}\n")}), "stripped root")
	for _, tc := range []struct {
		entries map[string]string
		want    error
	}{
		{map[string]string{"a/b/manifest.yaml": "name: x\n", "a/b/compose.yaml": "services: {}\n"}, templates.ErrManifestNotFound},
		{map[string]string{"a/manifest.yaml": "x", "b/other": "x"}, templates.ErrManifestNotFound},
		{map[string]string{"a/manifest.yaml": "x", "README.md": "x"}, templates.ErrManifestNotFound},
		{map[string]string{"compose.yaml": "x"}, templates.ErrManifestNotFound},
		{map[string]string{}, templates.ErrManifestNotFound},
		{map[string]string{"manifest.yaml": "x", "../evil": "x"}, templates.ErrUnsafePath},
		{map[string]string{"manifest.yaml": "x", "a/../../evil": "x"}, templates.ErrUnsafePath},
		{map[string]string{"manifest.yaml": "x", "/etc/passwd": "x"}, templates.ErrUnsafePath},
		{map[string]string{"manifest.yaml": "x", `a\..\evil`: "x"}, templates.ErrUnsafePath},
		{map[string]string{"manifest.yaml": "x", `C:/evil`: "x"}, templates.ErrUnsafePath},
	} {
		_, err := readZip(makeZip(tc.entries))
		wantErr(t, err, tc.want, fmt.Sprint(tc.entries))
	}
	_, err := readZip(makeZip(map[string]string{"manifest.yaml": "x"}, ze{"link", []byte("/etc/passwd"), fs.ModeSymlink | 0o777}))
	wantErr(t, err, templates.ErrUnsafePath, "symlink")

	big := bytes.Repeat([]byte{'a'}, 4<<20)
	bomb := makeZip(nil, ze{name: "manifest.yaml", body: big}, ze{name: "a", body: big}, ze{name: "b", body: big})
	_, err = readZip(bomb)
	wantErr(t, err, templates.ErrTooLarge, "zip bomb")
	lied := bytes.Clone(bomb)
	for i := 0; i+28 < len(lied); i++ {
		if bytes.Equal(lied[i:i+4], []byte{'P', 'K', 1, 2}) {
			lied[i+24], lied[i+25], lied[i+26], lied[i+27] = 1, 0, 0, 0
		}
	}
	_, err = readZip(lied)
	ok(t, err != nil, "lying zip rejected")
	many := map[string]string{"manifest.yaml": "x"}
	for i := range templates.MaxImportFiles {
		many[fmt.Sprintf("f/%03d", i)] = "x"
	}
	_, err = readZip(makeZip(many))
	wantErr(t, err, templates.ErrTooManyFiles, "501 entries")
	_, err = readZip([]byte("hello"))
	wantErr(t, err, templates.ErrNotZip, "not zip")
}

func TestGitImport(t *testing.T) {
	const gm = "name: From git\nfiles:\n  - { path: compose.yaml }\n"
	fetcher := func(max int64) templates.GitFetcher {
		return templates.GitFetcher{Client: http.DefaultClient, AllowHTTP: true, MaxTransfer: max, Timeout: 20 * time.Second}
	}
	e, g := newEnv(t), newGitHost(t)
	c1 := g.commit("first", map[string][]byte{
		"stacks/web/manifest.yaml": []byte(gm), "stacks/web/compose.yaml": []byte("services: {web: {image: 'nginx:1'}}\n"),
		"docs/notes.md": []byte("hi\n"), "README.md": []byte("not part\n"),
	})
	c2 := g.commit("second", map[string][]byte{"stacks/web/compose.yaml": []byte("services: {web: {image: 'nginx:2'}}\n")})
	g.setRef(plumbing.NewBranchReferenceName("main"), c2)
	g.setRef(plumbing.NewTagReferenceName("v1"), c1)
	f, src := fetcher(0), templates.GitSource{URL: g.URL(), Path: "stacks/web", Ref: c1}

	files, commit, err := f.Fetch(bg, src)
	ok(t, err == nil && commit == c1 && string(files["compose.yaml"]) == "services: {web: {image: 'nginx:1'}}\n" && len(files) == 2 && g.posts.Load() == 1, "SHA fetch")
	id := must(e.Svc.Import(bg, templates.ImportTarget{Name: "From git", Slug: "from-git"}, files, templates.Source{Kind: "git", URL: src.URL, Ref: src.Ref, Commit: commit, Path: src.Path}, "admin"))(t)
	d := e.draft(id)
	ok(t, d.Source.Kind == "git" && d.Source.Commit == c1 && d.Source.Path == "stacks/web" && d.Revision == 1, "git draft source")
	for _, tc := range [][3]string{{"v1", c1, ""}, {"main", c2, "services: {web: {image: 'nginx:2'}}\n"}, {"", c2, ""}} {
		src.Ref = tc[0]
		fs, c, err := f.Fetch(bg, src)
		ok(t, err == nil && c == tc[1] && (tc[2] == "" || string(fs["compose.yaml"]) == tc[2]), "ref "+tc[0])
		if tc[0] == "main" {
			must(e.Svc.Import(bg, templates.ImportTarget{TemplateID: id}, fs, templates.Source{Kind: "git", URL: src.URL, Ref: src.Ref, Commit: c, Path: src.Path}, "admin"))(t)
			d = e.draft(id)
			ok(t, d.Source.Commit == c2 && d.Source.Ref == "main" && d.Revision == 2, "re-import")
		}
	}
	for _, tc := range []struct {
		f    templates.GitFetcher
		src  templates.GitSource
		want error
	}{
		{f, templates.GitSource{URL: g.URL(), Ref: "nope", Path: "stacks/web"}, templates.ErrGitRefNotFound},
		{f, templates.GitSource{URL: g.URL(), Ref: "master", Path: "docs"}, templates.ErrManifestNotFound},
		{f, templates.GitSource{URL: g.URL(), Ref: "master", Path: "nothing/here"}, templates.ErrGitPathNotFound},
		{f, templates.GitSource{URL: g.URL(), Ref: "master"}, templates.ErrManifestNotFound},
		{f, templates.GitSource{URL: g.URL(), Ref: "master", Path: "../x"}, templates.ErrUnsafePath},
		{templates.GitFetcher{}, templates.GitSource{URL: "http://example.com/r.git"}, templates.ErrGitURL},
		{templates.GitFetcher{}, templates.GitSource{URL: "https://user:pw@example.com/r.git"}, templates.ErrGitURL},
		{templates.GitFetcher{}, templates.GitSource{URL: "git@github.com:a/b.git"}, templates.ErrGitURL},
		{templates.GitFetcher{}, templates.GitSource{URL: "file:///tmp/r"}, templates.ErrGitURL},
	} {
		_, _, err := tc.f.Fetch(bg, tc.src)
		wantErr(t, err, tc.want, tc.src.URL+" "+tc.src.Ref+" "+tc.src.Path)
	}

	g2 := newGitHost(t)
	g2.refuseSHA = true
	a1 := g2.commit("first", map[string][]byte{"manifest.yaml": []byte(gm), "compose.yaml": []byte("services: {}\n")})
	a2 := g2.commit("second", map[string][]byte{"compose.yaml": []byte("services: {web: {image: 'nginx:2'}}\n")})
	g2.setRef(plumbing.NewBranchReferenceName("main"), a2)
	files, commit, err = f.Fetch(bg, templates.GitSource{URL: g2.URL(), Ref: a1})
	ok(t, err == nil && commit == a1 && string(files["compose.yaml"]) == "services: {}\n" && g2.refused.Load() == 1 && g2.posts.Load() == 2, "SHA fallback")
	g2.hideSHA = true
	g2.refused.Store(0)
	_, commit, err = f.Fetch(bg, templates.GitSource{URL: g2.URL(), Ref: a1})
	ok(t, err == nil && commit == a1 && g2.refused.Load() == 0, "hideSHA")
	g2.hideSHA = false
	_, _, err = f.Fetch(bg, templates.GitSource{URL: g2.URL(), Ref: "0123456789abcdef0123456789abcdef01234567"})
	wantErr(t, err, templates.ErrGitRefNotFound, "unknown commit")

	big := make([]byte, 256<<10)
	_, _ = rand.Read(big)
	a3 := g2.commit("big", map[string][]byte{"blob.bin": big})
	g2.setRef(plumbing.NewBranchReferenceName("main"), a3)
	for name, ref := range map[string]string{"branch": "main", "commit": a3, "old commit": a1} {
		_, _, err := fetcher(32<<10).Fetch(bg, templates.GitSource{URL: g2.URL(), Ref: ref})
		wantErr(t, err, templates.ErrGitTooLarge, name)
	}
	_, commit, err = fetcher(8<<20).Fetch(bg, templates.GitSource{URL: g2.URL(), Ref: "main"})
	ok(t, err == nil && commit == a3, "within cap")
}

type (
	gitHost struct {
		t                  *testing.T
		repo               *git.Repository
		wt                 *git.Worktree
		srv                *httptest.Server
		refuseSHA, hideSHA bool
		refused, posts     atomic.Int32
	}
	oneRepo struct{ s storer.Storer }
)

func (o oneRepo) Load(*transport.Endpoint) (storer.Storer, error) { return o.s, nil }
func (g *gitHost) URL() string                                    { return g.srv.URL + "/repo.git" }
func newGitHost(t *testing.T) *gitHost {
	repo := must(git.Init(memory.NewStorage(), memfs.New()))(t)
	wt, _ := repo.Worktree()
	g := &gitHost{t: t, repo: repo, wt: wt}
	g.srv = httptest.NewServer(http.HandlerFunc(g.serve))
	t.Cleanup(g.srv.Close)
	return g
}
func (g *gitHost) commit(msg string, files map[string][]byte) string {
	for p, c := range files {
		f := must(g.wt.Filesystem.Create(p))(g.t)
		_, _ = f.Write(c)
		_ = f.Close()
		must(g.wt.Add(p))(g.t)
	}
	return must(g.wt.Commit(msg, &git.CommitOptions{Author: &object.Signature{Name: "t", Email: "t@example.com", When: tNow}}))(g.t).String()
}
func (g *gitHost) setRef(ref plumbing.ReferenceName, sha string) {
	if err := g.repo.Storer.SetReference(plumbing.NewHashReference(ref, plumbing.NewHash(sha))); err != nil {
		g.t.Fatal(err)
	}
}
func (g *gitHost) serve(w http.ResponseWriter, r *http.Request) {
	fail := func(code int, err error) bool {
		if err != nil {
			http.Error(w, err.Error(), code)
		}
		return err != nil
	}
	ep, _ := transport.NewEndpoint(g.URL())
	sess, err := server.NewServer(oneRepo{g.repo.Storer}).NewUploadPackSession(ep, nil)
	if fail(500, err) {
		return
	}
	switch {
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/info/refs"):
		ar, err := sess.AdvertisedReferencesContext(r.Context())
		if fail(500, err) {
			return
		}
		if !g.hideSHA {
			_ = ar.Capabilities.Set(capability.AllowReachableSHA1InWant)
		}
		ar.Prefix = [][]byte{[]byte("# service=git-upload-pack"), pktline.Flush}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		_ = ar.Encode(w)
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
		g.posts.Add(1)
		body := r.Body
		if r.Header.Get("Content-Encoding") == "gzip" {
			if body, err = gzip.NewReader(r.Body); fail(400, err) {
				return
			}
		}
		req := packp.NewUploadPackRequest()
		if fail(400, req.Decode(body)) {
			return
		}
		shallow := req.Depth != nil && !req.Depth.IsZero()
		req.Depth = packp.DepthCommits(0)
		req.Capabilities.Delete(capability.Shallow)
		if g.refuseSHA && !g.allTips(req.Wants) {
			g.refused.Add(1)
			http.Error(w, "upload-pack: not our ref", http.StatusForbidden)
			return
		}
		resp, err := sess.UploadPack(r.Context(), req)
		if fail(500, err) {
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
		if shallow {
			_, _ = w.Write([]byte("0000"))
		}
		_ = resp.Encode(w)
	default:
		http.NotFound(w, r)
	}
}
func (g *gitHost) allTips(wants []plumbing.Hash) bool {
	refs, _ := g.repo.References()
	tips := map[plumbing.Hash]bool{}
	_ = refs.ForEach(func(r *plumbing.Reference) error { tips[r.Hash()] = true; return nil })
	for _, w := range wants {
		if !tips[w] {
			return false
		}
	}
	return true
}
