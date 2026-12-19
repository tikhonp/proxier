package scripts_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	ctx   = context.Background()
	check = rscriptstest.Check
)

func TestScriptsLifecyclePublishAndVersioning(t *testing.T) {
	h := rscriptstest.New(t)
	sc, today, end := h.Mod.Scripts, string(paramstest.Today()), paramstest.WithEnd(paramstest.Today())
	check(t, scripts.SuggestSlug("fresh-router.rsc") == "fresh-router" && scripts.SuggestSlug("  Router: Dacha (v2)  ") == "router-dacha-v2", "SuggestSlug")
	id := rscriptstest.Must(sc.Create(ctx, scripts.New{Name: "fresh-router.rsc", Body: today, Description: " bootstrap "}, "admin"))(t)
	s, d, evs := rscriptstest.Must(sc.Get(ctx, id))(t), rscriptstest.Must(sc.Draft(ctx, id))(t), h.Events("routerscript.created")
	check(t, s.Name == "fresh-router.rsc" && s.Slug == "fresh-router" && s.Description == "bootstrap" && s.Current == 0 && !s.Archived &&
		d.Body == today && d.BasedOn == 0 && d.Revision == 1 && d.UpdatedBy == "admin" &&
		len(evs) == 1 && evs[0].Payload["name"] == "fresh-router.rsc" && evs[0].Subject.String() == "router_script:1", "created")
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts", map[string][]string{"name": {"pasted"}, "body": {strings.ReplaceAll(today, "\n", "\r\n")}}, nil), 303)
	check(t, rscriptstest.Must(sc.Draft(ctx, 2))(t).Body == today, "pasted LF")
	for _, c := range []struct {
		f, k string
		n    scripts.New
	}{
		{"name", "scripts.err.name", scripts.New{Name: "  ", Slug: "x", Body: "x"}}, {"name", "scripts.err.name", scripts.New{Name: strings.Repeat("я", 61), Slug: "x", Body: "x"}},
		{"name", "scripts.err.name_taken", scripts.New{Name: "fresh-router.rsc", Slug: "x", Body: "x"}}, {"slug", "scripts.err.slug", scripts.New{Name: "a", Slug: "Fresh_Router", Body: "x"}},
		{"slug", "scripts.err.slug", scripts.New{Name: "a", Slug: "-a", Body: "x"}}, {"slug", "scripts.err.slug_taken", scripts.New{Name: "a", Slug: "fresh-router", Body: "x"}},
		{"description", "scripts.err.description", scripts.New{Name: "a", Body: "x", Description: strings.Repeat("d", 501)}}, {"body", "scripts.err.body_empty", scripts.New{Name: "a", Body: ""}},
		{"body", "scripts.err.body_binary", scripts.New{Name: "a", Body: "a\x00b"}}, {"body", "scripts.err.body_binary", scripts.New{Name: "a", Body: "a\xffb"}},
		{"body", "scripts.err.body_large", scripts.New{Name: "a", Body: strings.Repeat("x", 512<<10+1)}},
	} {
		var fe db.FieldErrors
		_, err := sc.Create(ctx, c.n, "admin")
		check(t, errors.As(err, &fe) && fe[c.f] == c.k, "%s/%s: %v", c.f, c.k, err)
	}
	rscriptstest.Must(sc.Create(ctx, scripts.New{Name: strings.Repeat("я", 60), Body: strings.Repeat("x", 512<<10), Slug: "big"}, "admin"))(t)
	check(t, !rscriptstest.Must(sc.Edit(ctx, id, scripts.Details{"fresh-router.rsc", "fresh-router", "bootstrap"}, "admin"))(t) && len(h.Events("routerscript.changed")) == 0, "no-op edit")
	check(t, rscriptstest.Must(sc.Edit(ctx, id, scripts.Details{"Draft only", "draft", "d"}, "admin"))(t) && h.Events("routerscript.changed")[0].Payload["fields"] == "name, slug, description", "edit pre-v1")
	sid := h.Script("published", paramstest.Today())
	var fe db.FieldErrors
	_, err := sc.Edit(ctx, sid, scripts.Details{Name: "published", Slug: "other"}, "admin")
	check(t, errors.As(err, &fe) && fe["slug"] == "scripts.err.slug_fixed", "slug fixed: %v", err)
	rscriptstest.Must(sc.Edit(ctx, sid, scripts.Details{"pub2", "published", "x"}, "admin"))(t)
	check(t, h.Events("routerscript.changed")[1].Payload["fields"] == "name, description", "edit post-v1")
	did := rscriptstest.Must(sc.Create(ctx, scripts.New{Name: "s", Body: "a\n"}, "admin"))(t)
	check(t, rscriptstest.Must(sc.SaveDraft(ctx, did, 1, "b\n", "admin"))(t) == 2 && rscriptstest.Must(sc.SaveDraft(ctx, did, 2, "b\n", "admin"))(t) == 2 && len(h.Events("routerscript.draft_saved")) == 1, "save/unchanged")
	_, err = sc.SaveDraft(ctx, did, 1, "c\n", "admin")
	check(t, errors.Is(err, scripts.ErrDraftChanged), "stale save")
	_, err = sc.SaveDraft(ctx, did, 2, "", "admin")
	check(t, err != nil && errors.Is(sc.DiscardDraft(ctx, did, "admin"), scripts.ErrNoVersion), "empty/discard")
	pub := h.Script("pub-draft", end)
	_, err = sc.Draft(ctx, pub)
	check(t, errors.Is(err, scripts.ErrNoDraft), "draft after publish")
	d = rscriptstest.Must(sc.EditDraft(ctx, pub, "admin"))(t)
	check(t, d.Body == string(end) && d.BasedOn == 1 && d.Revision == 1, "edit draft")
	rev := rscriptstest.Must(sc.SaveDraft(ctx, pub, 1, "changed\n", "admin"))(t)
	d2 := rscriptstest.Must(sc.EditDraft(ctx, pub, "admin"))(t)
	check(t, d2.Body == "changed\n" && d2.Revision == rev, "reopen draft")
	sitetest.Must(t, sc.DiscardDraft(ctx, pub, "admin"))
	_, err = sc.Draft(ctx, pub)
	check(t, len(h.Events("routerscript.draft_discarded")) == 1 && h.Events("routerscript.draft_discarded")[0].Payload["based_on"] == float64(1) && errors.Is(err, scripts.ErrNoDraft), "discarded")
	lf, crlf := string(end), strings.ReplaceAll(string(end), "\n", "\r\n")
	check(t, scripts.Normalize(crlf, lf) == lf && scripts.Normalize(lf, crlf) == crlf && scripts.Normalize(crlf, crlf) == crlf, "Normalize")
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts", map[string][]string{"name": {"crlf"}}, map[string]sitetest.File{"file": {Name: "f.rsc", Data: []byte(crlf)}}), 303)
	crlfID := pub + 1
	check(t, rscriptstest.Must(sc.Draft(ctx, crlfID))(t).Body == crlf, "upload CRLF")
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts/7/draft", map[string][]string{"revision": {"1"}, "body": {crlf}}, nil), 303)
	d = rscriptstest.Must(sc.Draft(ctx, crlfID))(t)
	check(t, d.Body == crlf && d.Revision == 1, "unchanged CRLF")
	edited := strings.Replace(crlf, `"10.20.1"`, `"10.40.1"`, 1)
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts/7/draft", map[string][]string{"revision": {"1"}, "body": {edited}}, nil), 303)
	d = rscriptstest.Must(sc.Draft(ctx, crlfID))(t)
	check(t, d.Body == edited && d.Revision == 2, "edited CRLF")
	lfID := rscriptstest.Must(sc.Create(ctx, scripts.New{Name: "lf", Body: lf}, "admin"))(t)
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts/8/draft", map[string][]string{"revision": {"1"}, "body": {strings.Replace(crlf, "ether1", "ether2", 1)}}, nil), 303)
	check(t, rscriptstest.Must(sc.Draft(ctx, lfID))(t).Body == strings.Replace(lf, "ether1", "ether2", 1), "LF stays LF")
	h2 := rscriptstest.New(t)
	sc2 := h2.Mod.Scripts
	pid := rscriptstest.Must(sc2.Create(ctx, scripts.New{Name: "fresh-router", Body: today}, "admin"))(t)
	var pe *scripts.PublishError
	_, err = sc2.Publish(ctx, pid, 1, "first", false, "admin")
	check(t, errors.As(err, &pe) && !pe.Blocked && len(pe.Findings) == 1 && pe.Findings[0].Key == "params.warn.no_end", "unconfirmed warn")
	check(t, rscriptstest.Must(sc2.Publish(ctx, pid, 1, " first ", true, "admin"))(t) == 1, "confirmed publish")
	v := rscriptstest.Must(sc2.Version(ctx, pid, 1))(t)
	evs, _, derr := h2.Events("routerscript.version_published"), 0, func() error { _, err := sc2.Draft(ctx, pid); return err }()
	check(t, v.Body == today && v.Notes == "first" && v.Current && len(v.SHA256) == 64 && len(v.Warnings.V) == 1 && v.Warnings.V[0].Line == 66 &&
		len(evs) == 1 && evs[0].Payload["parameters"] == float64(19) && evs[0].Payload["warnings"] == float64(1) && errors.Is(derr, scripts.ErrNoDraft), "v1 published")
	cleanID := rscriptstest.Must(sc2.Create(ctx, scripts.New{Name: "clean", Body: string(end)}, "admin"))(t)
	check(t, rscriptstest.Must(sc2.Publish(ctx, cleanID, 1, "", false, "admin"))(t) == 1, "clean publish")
	var rawWarn string
	sitetest.Must(t, h2.App.DB.R.Get(&rawWarn, `SELECT warnings FROM rscripts_versions WHERE script_id = ?`, cleanID))
	check(t, rawWarn == "[]", "warnings json: %q", rawWarn)
	for name, body := range map[string][]byte{
		"dup":     paramstest.Replace(end, ":local wanIface \"ether1\"\n", ":local wanIface \"ether1\"\n:local lanNet \"10.1.1\"\n"),
		"unknown": paramstest.Annotate(end, "subUrl", "@fil subscription-link"),
	} {
		bid := rscriptstest.Must(sc2.Create(ctx, scripts.New{Name: name, Body: string(body)}, "admin"))(t)
		_, err = sc2.Publish(ctx, bid, 1, "", true, "admin")
		check(t, errors.As(err, &pe) && pe.Blocked && len(pe.Findings) == 1 && pe.Findings[0].Severity == params.Error, "blocked %s", name)
	}
	okID := rscriptstest.Must(sc2.Create(ctx, scripts.New{Name: "ok", Body: string(end)}, "admin"))(t)
	_, err = sc2.Publish(ctx, okID, 1, strings.Repeat("n", 501), false, "admin")
	check(t, errors.As(err, &fe) && fe["notes"] == "scripts.err.notes", "long notes")
	rscriptstest.Must(sc2.SaveDraft(ctx, okID, 1, "# PARAMETERS\n:local a \"1\"\n# END PARAMETERS\n", "admin"))(t)
	_, err = sc2.Publish(ctx, okID, 1, "", true, "admin")
	check(t, errors.Is(err, scripts.ErrDraftChanged), "stale publish")
	h2.Publish(cleanID, paramstest.Replace(end, `"10.20.1"`, `"10.20.2"`))
	d = rscriptstest.Must(sc2.EditDraft(ctx, cleanID, "admin"))(t)
	rev = rscriptstest.Must(sc2.SaveDraft(ctx, cleanID, d.Revision, string(paramstest.Replace(end, ":local vethName \"vless\"\n", "")), "admin"))(t)
	_, fs, err := sc2.Report(ctx, cleanID)
	check(t, err == nil && len(fs) == 1 && fs[0].Key == "params.warn.gone" && fs[0].Args["name"] == "vethName" && fs[0].Args["version"] == 2, "gone report")
	_, err = sc2.Publish(ctx, cleanID, rev, "", false, "admin")
	check(t, errors.As(err, &pe) && !pe.Blocked && rscriptstest.Must(sc2.Publish(ctx, cleanID, rev, "drop vethName", true, "admin"))(t) == 3, "gone publish")
	h3 := rscriptstest.New(t)
	sc3 := h3.Mod.Scripts
	mid := h3.Script("fresh-router", end)
	for i := 2; i <= 4; i++ {
		h3.Publish(mid, paramstest.Replace(end, `"usb1"`, `"usb`+string(rune('0'+i))+`"`))
	}
	sitetest.Must(t, sc3.MakeCurrent(ctx, mid, 3, "admin"))
	evs, vs, curV := h3.Events("routerscript.current_changed"), rscriptstest.Must(sc3.Versions(ctx, mid))(t), rscriptstest.Must(sc3.Version(ctx, mid, 0))(t)
	check(t, len(evs) == 1 && evs[0].Payload["from"] == float64(4) && evs[0].Payload["to"] == float64(3) &&
		len(vs) == 4 && vs[0].Number == 4 && vs[1].Current && vs[0].Body == "" && curV.Number == 3 && strings.Contains(curV.Body, `"usb3"`), "versions/current")
	check(t, sc3.MakeCurrent(ctx, mid, 3, "admin") == nil && len(h3.Events("routerscript.current_changed")) == 1 && errors.Is(sc3.MakeCurrent(ctx, mid, 9, "admin"), scripts.ErrNoVersion), "make current edges")
	check(t, h3.Publish(mid, end) == 5, "next publish v5")
	sitetest.Must(t, sc3.MakeCurrent(ctx, mid, 2, "admin"))
	dr := rscriptstest.Must(sc3.EditDraft(ctx, mid, "admin"))(t)
	check(t, dr.BasedOn == 2 && strings.Contains(dr.Body, `"usb2"`), "draft based on current")
	diff := rscriptstest.Must(sc3.Diff(ctx, mid, "1", "2"))(t)
	check(t, strings.Contains(diff, `+:local containerDisk "usb2"`) && strings.Contains(diff, "fresh-router-v1.rsc"), "v1->v2 diff")
	rscriptstest.Must(sc3.SaveDraft(ctx, mid, dr.Revision, strings.Replace(dr.Body, "ether1", "ether9", 1), "admin"))(t)
	diff = rscriptstest.Must(sc3.Diff(ctx, mid, "2", scripts.DraftRef))(t)
	check(t, strings.Contains(diff, `+:local wanIface "ether9"`) && strings.Contains(diff, "fresh-router-draft.rsc") && rscriptstest.Must(sc3.Diff(ctx, mid, "2", "2"))(t) == "", "draft/same diff")
	for _, ref := range []string{"9", "x"} {
		_, err = sc3.Diff(ctx, mid, ref, "2")
		check(t, errors.Is(err, scripts.ErrNoVersion), "bad ref %q", ref)
	}
	other := h3.Script("other", []byte("# no block\n"))
	sitetest.Must(t, sc3.Archive(ctx, mid, true, "admin"))
	sitetest.Must(t, sc3.Archive(ctx, mid, true, "admin"))
	active, arch := rscriptstest.Must(sc3.List(ctx, access.All, false))(t), rscriptstest.Must(sc3.List(ctx, access.All, true))(t)
	check(t, len(h3.Events("routerscript.archived")) == 1 && len(active) == 1 && active[0].ID == other && len(arch) == 1 && arch[0].ID == mid && rscriptstest.Must(sc3.ArchivedCount(ctx))(t) == 1, "archive lists")
	sitetest.Must(t, sc3.Archive(ctx, mid, false, "admin"))
	h3.Exec(`INSERT INTO rscripts_generations (script_id, version, router_name, file_name, created_at, created_by) VALUES (?, 1, 'Dacha', 'x.rsc', '2026-10-09T12:00:00.000Z', 'admin')`, mid)
	check(t, errors.Is(sc3.Delete(ctx, mid, "admin"), scripts.ErrHasGenerations) &&
		rscriptstest.Must(sc3.List(ctx, access.All, false))(t)[0].Generations == 1 && rscriptstest.Must(sc3.Versions(ctx, mid))(t)[4].Generations == 1, "delete blocked/counts")
	h3.Exec(`DELETE FROM rscripts_generations`)
	sitetest.Must(t, sc3.Delete(ctx, mid, "admin"))
	_, err = sc3.Get(ctx, mid)
	check(t, h3.Count(`SELECT count(*) FROM rscripts_scripts WHERE id = ?`, mid)+h3.Count(`SELECT count(*) FROM rscripts_versions WHERE script_id = ?`, mid)+h3.Count(`SELECT count(*) FROM rscripts_drafts WHERE script_id = ?`, mid) == 0 && errors.Is(err, scripts.ErrNotFound), "deleted")
}
