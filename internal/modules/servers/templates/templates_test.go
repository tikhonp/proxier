package templates_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/storetest"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

type env struct {
	*storetest.Env
	Svc *templates.Service
	Now time.Time
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{Env: storetest.New(t), Now: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)}
	e.Svc = templates.New(e.DB, e.Events, e.Log)
	e.Svc.Now = func() time.Time { return e.Now }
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
func (e *env) wantEvents(typ string, want int) {
	e.T.Helper()
	if got := len(e.Recorded(typ)); got != want {
		e.T.Errorf("%s events = %d, want %d", typ, got, want)
	}
}
func (e *env) create(slug string) int64 {
	e.T.Helper()
	return must(e.Svc.Create(context.Background(), "Template "+slug, slug, "about "+slug, "admin"))(e.T)
}
func (e *env) save(id int64, rev int, files map[string][]byte, by string) int {
	e.T.Helper()
	return must(e.Svc.SaveDraft(context.Background(), id, rev, files, by, "admin"))(e.T)
}
func (e *env) publish(id int64, note string) int {
	e.T.Helper()
	ctx := context.Background()
	d := must(e.Svc.EditDraft(ctx, id, "admin"))(e.T)
	files := maps.Clone(d.Files)
	files["compose.yaml"] = append(append([]byte(nil), files["compose.yaml"]...), []byte("# "+note+"\n")...)
	rev := e.save(id, d.Revision, files, "member")
	return must(e.Svc.Publish(ctx, id, rev, note, false, "admin"))(e.T)
}
func (e *env) addServer(id int64, v int, state string) {
	e.T.Helper()
	n := dbtest.Count(e.T, e.DB, `SELECT count(*) FROM servers_servers`) + 1
	var retired, health any
	if state == "retired" {
		retired = "2026-10-07T00:00:00.000Z"
	} else if state == "active" {
		health = "healthy"
	}
	dbtest.MustExec(e.T, e.DB, `INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, health, template_id, template_version, created_at, retired_at) VALUES ('NL', ?, ?, ?, 'h', 'h', ?, ?, ?, ?, '2026-10-07T00:00:00.000Z', ?)`,
		n, fmt.Sprintf("nl-%d", n), fmt.Sprintf("203.0.113.%d", n), state, health, id, v, retired)
}

func TestCreateDraftsAndDiff(t *testing.T) {
	e, ctx := newEnv(t), context.Background()
	id := must(e.Svc.Create(ctx, "My stack", "my-stack", "A stack", "admin"))(t)
	d := must(e.Svc.Draft(ctx, id))(t)
	if d.Revision != 1 || d.BasedOn != 0 || len(d.Files) != 2 || !strings.Contains(string(d.Files["manifest.yaml"]), `name: "My stack"`) || !strings.Contains(string(d.Files["manifest.yaml"]), "dir: /opt/proxier/my-stack") {
		t.Fatalf("draft: %+v", d)
	}
	if r := must(e.Svc.ValidateDraft(ctx, id, "member", "admin"))(t); len(r.Findings) != 0 {
		t.Fatalf("skeleton findings: %v", r.Findings)
	}
	if ev := e.Recorded("template.created"); len(ev) != 1 || ev[0].Subject.Type != "template" || ev[0].Payload["slug"] != "my-stack" || ev[0].Actor != "admin" {
		t.Errorf("template.created: %+v", ev)
	}
	id2 := must(e.Svc.Create(ctx, `Tricky: "quoted" # name`, "tricky", "line one\nline two: #", "admin"))(t)
	if r, _ := e.Svc.ValidateDraft(ctx, id2, "member", "admin"); !r.OK() {
		t.Errorf("YAML punctuation failed: %v", r.Findings)
	}
	for _, c := range []struct{ name, slug, field string }{
		{"", "ok-slug", "name"}, {strings.Repeat("x", 81), "ok-slug", "name"},
		{"N", "A", "slug"}, {"N", "a", "slug"}, {"N", "1abc", "slug"}, {"N", "has_underscore", "slug"}, {"N", strings.Repeat("a", 41), "slug"},
	} {
		var fe store.FieldErrors
		if _, err := e.Svc.Create(ctx, c.name, c.slug, "", "admin"); !errors.As(err, &fe) || fe[c.field] == "" {
			t.Errorf("%q/%q must fail on %s: %v", c.name, c.slug, c.field, err)
		}
	}
	_, err := e.Svc.Create(ctx, "Again", "my-stack", "", "admin")
	wantErr(t, err, templates.ErrSlugTaken, "taken slug")
	e.wantEvents("template.created", 2)

	for in, want := range map[string]string{
		"VLESS XHTTP behind nginx": "vless-xhttp-behind-nginx", "  Hysteria 2!  ": "hysteria-2",
		"2fast": "t-2fast", "Привет": "", "a": "", "A--B": "a-b", "x" + strings.Repeat("y", 60): "x" + strings.Repeat("y", 39),
	} {
		if got := templates.Slugify(in); got != want || (got != "" && templates.ValidateNew("n", got) != nil) {
			t.Errorf("Slugify(%q) = %q, want %q", in, got, want)
		}
	}

	sid := e.create("stale")
	tabA, _ := e.Svc.Draft(ctx, sid)
	tabB, _ := e.Svc.Draft(ctx, sid)
	a := map[string][]byte{"manifest.yaml": tabA.Files["manifest.yaml"], "compose.yaml": []byte("a")}
	b := map[string][]byte{"manifest.yaml": tabB.Files["manifest.yaml"], "compose.yaml": []byte("b")}
	if e.save(sid, tabA.Revision, tabA.Files, "member") != tabA.Revision {
		t.Fatal("no-op changed rev")
	}
	e.wantEvents("template.draft_saved", 0)
	if e.save(sid, tabA.Revision, a, "agent") != 2 {
		t.Fatal("first save rev != 2")
	}
	if ev := e.Recorded("template.draft_saved"); len(ev) != 1 || ev[0].Payload["by"] != "agent" || ev[0].Payload["changed"] != float64(1) {
		t.Errorf("event: %+v", ev)
	} else if f, _ := ev[0].Payload["files"].([]any); len(f) != 1 || f[0] != "compose.yaml" {
		t.Errorf("files: %v", ev[0].Payload["files"])
	}
	_, err = e.Svc.SaveDraft(ctx, sid, tabB.Revision, b, "member", "admin")
	wantErr(t, err, templates.ErrDraftChanged, "stale save")
	if d, _ = e.Svc.Draft(ctx, sid); string(d.Files["compose.yaml"]) != "a" || d.Revision != 2 {
		t.Errorf("stale mutated draft: rev %d", d.Revision)
	}
	e.wantEvents("template.draft_saved", 1)
	if e.save(sid, 2, b, "member") != 3 || e.save(sid, 3, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]}, "member") != 4 {
		t.Error("save/delete rev mismatch")
	}
	_, err = e.Svc.SaveDraft(ctx, 999, 1, a, "member", "admin")
	wantErr(t, err, templates.ErrNoDraft, "save missing draft")
	if r := must(e.Svc.ValidateDraft(ctx, sid, "agent", "admin"))(t); r.OK() {
		t.Fatalf("missing compose.yaml must fail: %v", r.Findings)
	} else if ev := e.Recorded("template.draft_validated"); ev[0].Payload["by"] != "agent" || ev[0].Payload["errors"] != float64(len(r.Errors())) {
		t.Errorf("validate event: %+v", ev[0])
	}
	_, err = e.Svc.ValidateDraft(ctx, 999, "member", "admin")
	wantErr(t, err, templates.ErrNoDraft, "validate missing draft")

	da := map[string][]byte{"same.txt": []byte("one\n"), "changed.txt": []byte("one\ntwo\nthree\n"), "removed.txt": []byte("gone\n"), "blob.bin": {0, 1, 2, 3}}
	db := map[string][]byte{"same.txt": []byte("one\n"), "changed.txt": []byte("one\n2\nthree\n"), "added.txt": []byte("new\n"), "blob.bin": {0, 1, 2, 3, 4, 5}}
	got := map[string]templates.FileDiff{}
	var order []string
	for _, fd := range templates.Diff(da, db) {
		got[fd.Path], order = fd, append(order, fd.Path)
	}
	if strings.Join(order, " ") != "added.txt blob.bin changed.txt removed.txt same.txt" ||
		got["same.txt"].Change != templates.Unchanged || got["same.txt"].Unified != "" ||
		got["added.txt"].Change != templates.Added || !strings.Contains(got["added.txt"].Unified, "+new") ||
		got["removed.txt"].Change != templates.Removed || !strings.Contains(got["removed.txt"].Unified, "-gone") ||
		got["changed.txt"].Change != templates.Changed || !strings.Contains(got["changed.txt"].Unified, "-two") || !strings.Contains(got["changed.txt"].Unified, "+2") || !strings.Contains(got["changed.txt"].Unified, "@@") ||
		got["blob.bin"].Change != templates.Changed || !got["blob.bin"].Binary || got["blob.bin"].Unified != "" || got["blob.bin"].OldSize != 4 || got["blob.bin"].NewSize != 6 {
		t.Errorf("diff: order=%v got=%+v", order, got)
	}
}

func TestPublishLifecycleAndVersions(t *testing.T) {
	e, ctx := newEnv(t), context.Background()

	// Validation errors block publish; warnings require confirmation.
	id := e.create("errors")
	d, _ := e.Svc.Draft(ctx, id)
	rev := e.save(id, d.Revision, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]}, "member")
	var ve *templates.ValidationError
	if _, err := e.Svc.Publish(ctx, id, rev, "notes", true, "admin"); !errors.As(err, &ve) || ve.Report.OK() {
		t.Fatalf("want ValidationError, got %v", err)
	}
	if n, _ := store.LatestVersion(ctx, e.DB.R, id); n != 0 || must(e.Svc.Draft(ctx, id))(t).Revision != rev {
		t.Error("failed publish mutated state")
	}
	e.wantEvents("template.version_published", 0)

	id2 := e.create("warn")
	d, _ = e.Svc.Draft(ctx, id2)
	rev = e.save(id2, d.Revision, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"], "compose.yaml": []byte(strings.Replace(string(d.Files["compose.yaml"]), "nginx:stable-alpine", "nginx:latest", 1))}, "member")
	var we *templates.WarningsError
	if _, err := e.Svc.Publish(ctx, id2, rev, "n", false, "admin"); !errors.As(err, &we) || len(we.Report.Warnings()) != 1 {
		t.Fatalf("want WarningsError, got %v", err)
	}
	if n, _ := store.LatestVersion(ctx, e.DB.R, id2); n != 0 {
		t.Fatal("unconfirmed warnings published")
	}
	if v := must(e.Svc.Publish(ctx, id2, rev, "n", true, "admin"))(t); v != 1 {
		t.Fatalf("confirmed v = %d", v)
	}
	if got, _ := e.Svc.Version(ctx, id2, 1); len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0].Message, "nginx:latest") {
		t.Errorf("warnings: %+v", got.Warnings)
	}
	if ev := e.Recorded("template.version_published"); len(ev) != 1 || ev[0].Payload["warnings"] != float64(1) {
		t.Errorf("event: %+v", ev)
	}

	// Publish lifecycle: v1 sets default, removes draft; EditDraft clones v1 once; v2 keeps default=1.
	id3 := e.create("again")
	d, _ = e.Svc.Draft(ctx, id3)
	if tpl, _ := store.GetTemplate(ctx, e.DB.R, id3); tpl.DefaultVersion != 0 || must(e.Svc.Publish(ctx, id3, d.Revision, "first", false, "admin"))(t) != 1 {
		t.Fatal("v1 publish failed")
	}
	_, err := e.Svc.Draft(ctx, id3)
	wantErr(t, err, templates.ErrNoDraft, "draft after publish")
	if dbtest.Count(t, e.DB, `SELECT count(*) FROM servers_draft_files WHERE template_id = ?`, id3) != 0 {
		t.Error("draft files left")
	}
	if tpl, _ := store.GetTemplate(ctx, e.DB.R, id3); tpl.DefaultVersion != 1 {
		t.Fatalf("v1 default = %d", tpl.DefaultVersion)
	}
	if pub := must(e.Svc.Version(ctx, id3, 1))(t); pub.Notes != "first" || string(pub.Files["compose.yaml"]) != string(d.Files["compose.yaml"]) || pub.PublishedBy != "admin" {
		t.Fatalf("v1: %+v", pub)
	}
	nd := must(e.Svc.EditDraft(ctx, id3, "admin"))(t)
	if nd.BasedOn != 1 || nd.Revision != 1 || nd.Source.Kind != "version" || nd.Source.Version != 1 || must(e.Svc.EditDraft(ctx, id3, "admin"))(t).Revision != nd.Revision {
		t.Fatalf("EditDraft: %+v", nd)
	}
	rev = e.save(id3, nd.Revision, map[string][]byte{"manifest.yaml": nd.Files["manifest.yaml"], "compose.yaml": append(nd.Files["compose.yaml"], '#')}, "member")
	if must(e.Svc.Publish(ctx, id3, rev, "second", false, "admin"))(t) != 2 {
		t.Fatal("v2 != 2")
	}
	if tpl, _ := store.GetTemplate(ctx, e.DB.R, id3); tpl.DefaultVersion != 1 {
		t.Errorf("v2 changed default: %d", tpl.DefaultVersion)
	}
	nd = must(e.Svc.EditDraft(ctx, id3, "admin"))(t)
	_, err = e.Svc.Publish(ctx, id3, nd.Revision+7, "x", false, "admin")
	wantErr(t, err, templates.ErrDraftChanged, "stale revision")
	_, err = e.Svc.Version(ctx, id3, 9)
	wantErr(t, err, store.ErrNotFound, "unknown version")

	// Sequential version numbers across templates and after failed publish.
	gid, other := e.create("gaps"), e.create("other")
	for want := 1; want <= 4; want++ {
		if got := e.publish(gid, "n"); got != want {
			t.Errorf("v%d, want %d", got, want)
		}
		if want == 2 {
			e.publish(other, "x")
		}
	}
	if rows := must(store.ListVersions(ctx, e.DB.R, gid))(t); len(rows) != 4 || rows[0].Number != 4 || rows[3].Number != 1 {
		t.Fatalf("rows: %+v", rows)
	}
	d = must(e.Svc.EditDraft(ctx, gid, "admin"))(t)
	rev = e.save(gid, d.Revision, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"]}, "member")
	if _, err := e.Svc.Publish(ctx, gid, rev, "bad", true, "admin"); err == nil {
		t.Fatal("invalid draft published")
	}
	rev = e.save(gid, rev, map[string][]byte{"manifest.yaml": d.Files["manifest.yaml"], "compose.yaml": []byte("services:\n  w:\n    image: nginx:1\n")}, "member")
	if must(e.Svc.Publish(ctx, gid, rev, "ok", false, "admin"))(t) != 5 {
		t.Error("expected v5")
	}

	// MakeDefault, DraftFromVersion, DiscardDraft, Delete, Archive, Rename.
	e2 := newEnv(t)
	vid := e2.create("dflt")
	e2.publish(vid, "one")
	e2.publish(vid, "two")
	e2.wantEvents("template.default_version_changed", 1)
	if err := e2.Svc.MakeDefault(ctx, vid, 2, "admin"); err != nil {
		t.Fatal(err)
	}
	e2.wantEvents("template.default_version_changed", 2)
	if ev := e2.Recorded("template.default_version_changed")[0]; ev.Payload["from"] != float64(1) || ev.Payload["to"] != float64(2) {
		t.Errorf("payload %v", ev.Payload)
	}
	_ = e2.Svc.MakeDefault(ctx, vid, 2, "admin")
	e2.wantEvents("template.default_version_changed", 2)
	wantErr(t, e2.Svc.MakeDefault(ctx, vid, 9, "admin"), templates.ErrNotFound, "missing version")
	if vs, _ := e2.Svc.Versions(ctx, vid); len(vs) != 2 || vs[0].Number != 2 || !vs[0].Default || vs[1].Default {
		t.Errorf("versions: %+v", vs)
	}
	v1, _ := e2.Svc.Version(ctx, vid, 1)
	d = must(e2.Svc.EditDraft(ctx, vid, "admin"))(t)
	rev = must(e2.Svc.DraftFromVersion(ctx, vid, 1, "admin"))(t)
	if d.BasedOn != 2 || rev != d.Revision+1 {
		t.Errorf("basedOn=%d rev=%d", d.BasedOn, rev)
	}
	if got, _ := e2.Svc.Draft(ctx, vid); got.BasedOn != 1 || got.Source.Kind != "version" || got.Source.Version != 1 || string(got.Files["compose.yaml"]) != string(v1.Files["compose.yaml"]) {
		t.Errorf("reverted draft: %+v", got)
	} else {
		_, err := e2.Svc.SaveDraft(ctx, vid, d.Revision, got.Files, "member", "admin")
		wantErr(t, err, templates.ErrDraftChanged, "stale after DraftFromVersion")
	}
	if must(e2.Svc.Publish(ctx, vid, rev, "back", false, "admin"))(t) != 3 {
		t.Fatal("v3 != 3")
	}
	_, err = e2.Svc.DraftFromVersion(ctx, vid, 7, "admin")
	wantErr(t, err, templates.ErrNotFound, "missing version")

	did := e2.create("discard")
	if err := e2.Svc.DiscardDraft(ctx, did, "admin"); err != nil {
		t.Fatal(err)
	}
	_, err = e2.Svc.Draft(ctx, did)
	wantErr(t, err, templates.ErrNoDraft, "after discard")
	wantErr(t, e2.Svc.DiscardDraft(ctx, did, "admin"), templates.ErrNoDraft, "discard twice")
	e2.wantEvents("template.draft_discarded", 1)
	e2.publish(did, "one")
	must(e2.Svc.EditDraft(ctx, did, "admin"))(t)
	if err := e2.Svc.Delete(ctx, did, "admin"); err != nil {
		t.Fatal(err)
	}
	_, err = store.GetTemplate(ctx, e2.DB.R, did)
	wantErr(t, err, store.ErrNotFound, "deleted template")
	if dbtest.Count(t, e2.DB, `SELECT (SELECT count(*) FROM servers_template_versions WHERE template_id=?)+(SELECT count(*) FROM servers_template_drafts WHERE template_id=?)+(SELECT count(*) FROM servers_draft_files WHERE template_id=?)`, did, did, did) != 0 {
		t.Error("orphaned rows left")
	}
	if evs := e2.Recorded("template.deleted"); len(evs) != 1 || evs[0].Payload["slug"] != "discard" {
		t.Errorf("deleted event: %+v", evs)
	}
	used := e2.create("used")
	e2.publish(used, "one")
	e2.addServer(used, 1, "retired")
	wantErr(t, e2.Svc.Delete(ctx, used, "admin"), templates.ErrInUse, "delete in-use")
	if info, _ := e2.Svc.Get(ctx, used); info.Servers != 1 || info.ServersByVersion[1]["retired"] != 1 {
		t.Errorf("info servers: %+v", info)
	}

	aid, _ := e2.create("old"), e2.create("new")
	has := func(archived bool, slug string) bool {
		for _, x := range must(e2.Svc.List(ctx, archived))(t) {
			if x.Slug == slug {
				return true
			}
		}
		return false
	}
	if err := e2.Svc.Archive(ctx, aid, true, "admin"); err != nil || has(false, "old") || !has(true, "old") || must(e2.Svc.ArchivedCount(ctx))(t) != 1 {
		t.Errorf("archive: %v", err)
	}
	_ = e2.Svc.Archive(ctx, aid, true, "admin")
	e2.wantEvents("template.archived", 1)
	if err := e2.Svc.Archive(ctx, aid, false, "admin"); err != nil || !has(false, "old") {
		t.Errorf("unarchive: %v", err)
	}
	e2.wantEvents("template.unarchived", 1)
	if err := e2.Svc.Rename(ctx, aid, "Renamed", "after", "new text", "admin"); err != nil {
		t.Fatal(err)
	}
	if tpl, _ := store.GetTemplate(ctx, e2.DB.R, aid); tpl.Slug != "after" || tpl.Name != "Renamed" || tpl.Description != "new text" {
		t.Errorf("renamed: %+v", tpl)
	}
	wantErr(t, e2.Svc.Rename(ctx, aid, "Renamed", "new", "new text", "admin"), templates.ErrSlugTaken, "taken slug")
	_ = e2.Svc.Rename(ctx, aid, "Renamed", "after", "new text", "admin")
	e2.wantEvents("template.changed", 1)
	e2.publish(aid, "one")
	wantErr(t, e2.Svc.Rename(ctx, aid, "Renamed", "again", "new text", "admin"), templates.ErrSlugFrozen, "slug frozen")
	if err := e2.Svc.Rename(ctx, aid, "Third name", "after", "new text", "admin"); err != nil {
		t.Errorf("name change after publish: %v", err)
	}
	if err := e2.Svc.Rename(ctx, aid, "", "after", "x", "admin"); err == nil {
		t.Error("empty name accepted")
	}
}
