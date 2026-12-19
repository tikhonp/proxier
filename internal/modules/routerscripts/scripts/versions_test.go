package scripts_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestPublishWarningsErrorsGoneAndStale(t *testing.T) {
	h := rscriptstest.New(t)
	sc, today := h.Mod.Scripts, paramstest.Today()
	end := paramstest.WithEnd(today)

	id, _ := sc.Create(ctx, scripts.New{Name: "fresh-router", Body: string(today)}, "admin")
	var pe *scripts.PublishError
	if _, err := sc.Publish(ctx, id, 1, "first", false, "admin"); !errors.As(err, &pe) || pe.Blocked || len(pe.Findings) != 1 || pe.Findings[0].Key != "params.warn.no_end" {
		t.Fatalf("unconfirmed warning: %v", err)
	}
	if n, err := sc.Publish(ctx, id, 1, " first ", true, "admin"); err != nil || n != 1 {
		t.Fatalf("confirmed publish: %d %v", n, err)
	}
	if v, err := sc.Version(ctx, id, 1); err != nil || v.Body != string(today) || v.Notes != "first" || !v.Current || len(v.SHA256) != 64 || len(v.Warnings.V) != 1 || v.Warnings.V[0].Line != 66 {
		t.Fatalf("v1: %+v %v", v, err)
	}
	if evs := h.Events("routerscript.version_published"); len(evs) != 1 || evs[0].Payload["parameters"] != float64(19) || evs[0].Payload["warnings"] != float64(1) {
		t.Errorf("published event: %+v", evs)
	}
	if _, err := sc.Draft(ctx, id); !errors.Is(err, scripts.ErrNoDraft) {
		t.Errorf("draft stayed: %v", err)
	}

	cleanID, _ := sc.Create(ctx, scripts.New{Name: "clean", Body: string(end)}, "admin")
	if n, err := sc.Publish(ctx, cleanID, 1, "", false, "admin"); err != nil || n != 1 {
		t.Fatalf("clean publish: %d %v", n, err)
	}
	var rawWarn string
	sitetest.Must(t, h.App.DB.R.Get(&rawWarn, `SELECT warnings FROM rscripts_versions WHERE script_id = ?`, cleanID))
	if rawWarn != "[]" {
		t.Errorf("clean warnings column: %q", rawWarn)
	}

	for name, body := range map[string][]byte{
		"dup":     paramstest.Replace(end, ":local wanIface \"ether1\"\n", ":local wanIface \"ether1\"\n:local lanNet \"10.1.1\"\n"),
		"unknown": paramstest.Annotate(end, "subUrl", "@fil subscription-link"),
	} {
		bid, _ := sc.Create(ctx, scripts.New{Name: name, Body: string(body)}, "admin")
		if _, err := sc.Publish(ctx, bid, 1, "", true, "admin"); !errors.As(err, &pe) || !pe.Blocked || len(pe.Findings) != 1 || pe.Findings[0].Severity != params.Error {
			t.Errorf("blocked %s: %v", name, err)
		}
	}
	okID, _ := sc.Create(ctx, scripts.New{Name: "ok", Body: string(end)}, "admin")
	var fe store.FieldErrors
	if _, err := sc.Publish(ctx, okID, 1, strings.Repeat("n", 501), false, "admin"); !errors.As(err, &fe) || fe["notes"] != "scripts.err.notes" {
		t.Errorf("long notes: %v", err)
	}
	_, err := sc.SaveDraft(ctx, okID, 1, "# PARAMETERS\n:local a \"1\"\n# END PARAMETERS\n", "admin")
	sitetest.Must(t, err)
	if _, err := sc.Publish(ctx, okID, 1, "", true, "admin"); !errors.Is(err, scripts.ErrDraftChanged) {
		t.Errorf("stale publish: %v", err)
	}

	h.Publish(cleanID, paramstest.Replace(end, `"10.20.1"`, `"10.20.2"`))
	d, _ := sc.EditDraft(ctx, cleanID, "admin")
	rev, _ := sc.SaveDraft(ctx, cleanID, d.Revision, string(paramstest.Replace(end, ":local vethName \"vless\"\n", "")), "admin")
	if _, fs, err := sc.Report(ctx, cleanID); err != nil || len(fs) != 1 || fs[0].Key != "params.warn.gone" || fs[0].Args["name"] != "vethName" || fs[0].Args["version"] != 2 {
		t.Fatalf("gone report: %+v %v", fs, err)
	}
	if _, err := sc.Publish(ctx, cleanID, rev, "", false, "admin"); !errors.As(err, &pe) || pe.Blocked {
		t.Fatalf("gone unconfirmed: %v", err)
	}
	if n, err := sc.Publish(ctx, cleanID, rev, "drop vethName", true, "admin"); err != nil || n != 3 {
		t.Fatalf("gone confirmed: %d %v", n, err)
	}
}

func TestMakeCurrentDiffArchiveAndDelete(t *testing.T) {
	h := rscriptstest.New(t)
	sc, end := h.Mod.Scripts, paramstest.WithEnd(paramstest.Today())
	id := h.Script("fresh-router", end)
	for i := 2; i <= 4; i++ {
		h.Publish(id, paramstest.Replace(end, `"usb1"`, `"usb`+string(rune('0'+i))+`"`))
	}
	sitetest.Must(t, sc.MakeCurrent(ctx, id, 3, "admin"))
	if evs := h.Events("routerscript.current_changed"); len(evs) != 1 || evs[0].Payload["from"] != float64(4) || evs[0].Payload["to"] != float64(3) {
		t.Errorf("current_changed: %+v", evs)
	}
	if vs, _ := sc.Versions(ctx, id); len(vs) != 4 || vs[0].Number != 4 || !vs[1].Current || vs[0].Body != "" {
		t.Errorf("versions: %+v", vs)
	}
	if v, _ := sc.Version(ctx, id, 0); v.Number != 3 || !strings.Contains(v.Body, `"usb3"`) {
		t.Errorf("current version: v%d", v.Number)
	}
	if err := sc.MakeCurrent(ctx, id, 3, "admin"); err != nil || len(h.Events("routerscript.current_changed")) != 1 {
		t.Errorf("idempotent make current: %v", err)
	}
	if err := sc.MakeCurrent(ctx, id, 9, "admin"); !errors.Is(err, scripts.ErrNoVersion) {
		t.Errorf("v9: %v", err)
	}
	if n := h.Publish(id, end); n != 5 {
		t.Errorf("next publish: v%d", n)
	}
	sitetest.Must(t, sc.MakeCurrent(ctx, id, 2, "admin"))
	dr, _ := sc.EditDraft(ctx, id, "admin")
	if dr.BasedOn != 2 || !strings.Contains(dr.Body, `"usb2"`) {
		t.Errorf("draft based on current: %d", dr.BasedOn)
	}

	if d, err := sc.Diff(ctx, id, "1", "2"); err != nil || !strings.Contains(d, `+:local containerDisk "usb2"`) || !strings.Contains(d, "fresh-router-v1.rsc") {
		t.Errorf("v1→v2 diff: %q %v", d, err)
	}
	_, err := sc.SaveDraft(ctx, id, dr.Revision, strings.Replace(dr.Body, "ether1", "ether9", 1), "admin")
	sitetest.Must(t, err)
	if d, err := sc.Diff(ctx, id, "2", scripts.DraftRef); err != nil || !strings.Contains(d, `+:local wanIface "ether9"`) || !strings.Contains(d, "fresh-router-draft.rsc") {
		t.Errorf("draft diff: %q %v", d, err)
	}
	if d, err := sc.Diff(ctx, id, "2", "2"); err != nil || d != "" {
		t.Errorf("equal diff: %q %v", d, err)
	}
	for _, ref := range []string{"9", "x"} {
		if _, err := sc.Diff(ctx, id, ref, "2"); !errors.Is(err, scripts.ErrNoVersion) {
			t.Errorf("bad ref %q: %v", ref, err)
		}
	}

	other := h.Script("other", []byte("# no block\n"))
	sitetest.Must(t, sc.Archive(ctx, id, true, "admin"))
	sitetest.Must(t, sc.Archive(ctx, id, true, "admin"))
	if len(h.Events("routerscript.archived")) != 1 {
		t.Error("archive not idempotent")
	}
	if active, _ := sc.List(ctx, access.All, false); len(active) != 1 || active[0].ID != other {
		t.Errorf("active list: %+v", active)
	}
	if arch, _ := sc.List(ctx, access.All, true); len(arch) != 1 || arch[0].ID != id {
		t.Errorf("archived list: %+v", arch)
	}
	if n, _ := sc.ArchivedCount(ctx); n != 1 {
		t.Errorf("archived count: %d", n)
	}
	sitetest.Must(t, sc.Archive(ctx, id, false, "admin"))

	h.Exec(`INSERT INTO rscripts_generations (script_id, version, router_name, file_name, created_at, created_by) VALUES (?, 1, 'Dacha', 'x.rsc', '2026-10-09T12:00:00.000Z', 'admin')`, id)
	if err := sc.Delete(ctx, id, "admin"); !errors.Is(err, scripts.ErrHasGenerations) {
		t.Fatalf("delete with generation: %v", err)
	}
	if list, _ := sc.List(ctx, access.All, false); list[0].Generations != 1 {
		t.Errorf("list generation count: %+v", list)
	}
	if vs, _ := sc.Versions(ctx, id); vs[len(vs)-1].Generations != 1 {
		t.Errorf("version generation count: %+v", vs)
	}
	h.Exec(`DELETE FROM rscripts_generations`)
	sitetest.Must(t, sc.Delete(ctx, id, "admin"))
	if h.Count(`SELECT count(*) FROM rscripts_scripts WHERE id = ?`, id)+h.Count(`SELECT count(*) FROM rscripts_versions WHERE script_id = ?`, id)+h.Count(`SELECT count(*) FROM rscripts_drafts WHERE script_id = ?`, id) != 0 {
		t.Error("rows left after delete")
	}
	if _, err := sc.Get(ctx, id); !errors.Is(err, scripts.ErrNotFound) {
		t.Errorf("get deleted: %v", err)
	}
}
