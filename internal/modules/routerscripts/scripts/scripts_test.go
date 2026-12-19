package scripts_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var ctx = context.Background()

func TestCreateRulesAndEditDetails(t *testing.T) {
	h := rscriptstest.New(t)
	sc, body := h.Mod.Scripts, string(paramstest.Today())
	for in, want := range map[string]string{"fresh-router.rsc": "fresh-router", "  Router: Dacha (v2)  ": "router-dacha-v2"} {
		if got := scripts.SuggestSlug(in); got != want {
			t.Errorf("SuggestSlug(%q) = %q, want %q", in, got, want)
		}
	}
	id, err := sc.Create(ctx, scripts.New{Name: "fresh-router.rsc", Body: body, Description: " bootstrap "}, "admin")
	sitetest.Must(t, err)
	s, err := sc.Get(ctx, id)
	if err != nil || s.Name != "fresh-router.rsc" || s.Slug != "fresh-router" || s.Description != "bootstrap" || s.Current != 0 || s.Archived {
		t.Fatalf("script: %+v %v", s, err)
	}
	if d, err := sc.Draft(ctx, id); err != nil || d.Body != body || d.BasedOn != 0 || d.Revision != 1 || d.UpdatedBy != "admin" {
		t.Errorf("draft: %+v %v", d, err)
	}
	if evs := h.Events("routerscript.created"); len(evs) != 1 || evs[0].Payload["name"] != "fresh-router.rsc" || evs[0].Subject.String() != "router_script:1" {
		t.Errorf("created events: %+v", evs)
	}
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts", map[string][]string{"name": {"pasted"}, "body": {strings.ReplaceAll(body, "\n", "\r\n")}}, nil), 303)
	if d, _ := sc.Draft(ctx, 2); d.Body != body {
		t.Error("pasted body did not normalize to LF")
	}

	for _, c := range []struct {
		field, key string
		n          scripts.New
	}{
		{"name", "scripts.err.name", scripts.New{Name: "  ", Slug: "x", Body: "x"}},
		{"name", "scripts.err.name", scripts.New{Name: strings.Repeat("я", 61), Slug: "x", Body: "x"}},
		{"name", "scripts.err.name_taken", scripts.New{Name: "fresh-router.rsc", Slug: "x", Body: "x"}},
		{"slug", "scripts.err.slug", scripts.New{Name: "a", Slug: "Fresh_Router", Body: "x"}},
		{"slug", "scripts.err.slug", scripts.New{Name: "a", Slug: "-a", Body: "x"}},
		{"slug", "scripts.err.slug_taken", scripts.New{Name: "a", Slug: "fresh-router", Body: "x"}},
		{"description", "scripts.err.description", scripts.New{Name: "a", Body: "x", Description: strings.Repeat("d", 501)}},
		{"body", "scripts.err.body_empty", scripts.New{Name: "a", Body: ""}},
		{"body", "scripts.err.body_binary", scripts.New{Name: "a", Body: "a\x00b"}},
		{"body", "scripts.err.body_binary", scripts.New{Name: "a", Body: "a\xffb"}},
		{"body", "scripts.err.body_large", scripts.New{Name: "a", Body: strings.Repeat("x", 512<<10+1)}},
	} {
		var fe store.FieldErrors
		if _, err := sc.Create(ctx, c.n, "admin"); !errors.As(err, &fe) || fe[c.field] != c.key {
			t.Errorf("%s/%s: %v", c.field, c.key, err)
		}
	}
	if _, err := sc.Create(ctx, scripts.New{Name: strings.Repeat("я", 60), Body: strings.Repeat("x", 512<<10), Slug: "big"}, "admin"); err != nil {
		t.Errorf("exact limits: %v", err)
	}

	if changed, err := sc.Edit(ctx, id, scripts.Details{"fresh-router.rsc", "fresh-router", "bootstrap"}, "admin"); err != nil || changed || len(h.Events("routerscript.changed")) != 0 {
		t.Fatalf("no-op edit: %v %v", changed, err)
	}
	if changed, err := sc.Edit(ctx, id, scripts.Details{"Draft only", "draft", "d"}, "admin"); err != nil || !changed {
		t.Fatalf("edit pre-v1: %v", err)
	}
	if evs := h.Events("routerscript.changed"); len(evs) != 1 || evs[0].Payload["fields"] != "name, slug, description" {
		t.Errorf("changed pre-v1: %+v", evs)
	}
	sid := h.Script("published", paramstest.Today())
	var fe store.FieldErrors
	if _, err := sc.Edit(ctx, sid, scripts.Details{Name: "published", Slug: "other"}, "admin"); !errors.As(err, &fe) || fe["slug"] != "scripts.err.slug_fixed" {
		t.Errorf("slug fixed after v1: %v", err)
	}
	if _, err := sc.Edit(ctx, sid, scripts.Details{"pub2", "published", "x"}, "admin"); err != nil {
		t.Errorf("name/desc after v1: %v", err)
	}
	if evs := h.Events("routerscript.changed"); len(evs) != 2 || evs[1].Payload["fields"] != "name, description" {
		t.Errorf("changed post-v1: %+v", evs)
	}
}

func TestDraftLifecycleAndLineEndings(t *testing.T) {
	h := rscriptstest.New(t)
	sc := h.Mod.Scripts
	id, _ := sc.Create(ctx, scripts.New{Name: "s", Body: "a\n"}, "admin")
	if rev, err := sc.SaveDraft(ctx, id, 1, "b\n", "admin"); err != nil || rev != 2 {
		t.Fatalf("save: %d %v", rev, err)
	}
	if rev, err := sc.SaveDraft(ctx, id, 2, "b\n", "admin"); err != nil || rev != 2 || len(h.Events("routerscript.draft_saved")) != 1 {
		t.Errorf("unchanged save: rev=%d err=%v", rev, err)
	}
	if _, err := sc.SaveDraft(ctx, id, 1, "c\n", "admin"); !errors.Is(err, scripts.ErrDraftChanged) {
		t.Errorf("stale save: %v", err)
	}
	if _, err := sc.SaveDraft(ctx, id, 2, "", "admin"); err == nil {
		t.Error("empty body accepted")
	}
	if err := sc.DiscardDraft(ctx, id, "admin"); !errors.Is(err, scripts.ErrNoVersion) {
		t.Errorf("discard without version: %v", err)
	}

	body := paramstest.WithEnd(paramstest.Today())
	pub := h.Script("fresh-router", body)
	if _, err := sc.Draft(ctx, pub); !errors.Is(err, scripts.ErrNoDraft) {
		t.Fatalf("draft after publish: %v", err)
	}
	d, err := sc.EditDraft(ctx, pub, "admin")
	if err != nil || d.Body != string(body) || d.BasedOn != 1 || d.Revision != 1 {
		t.Fatalf("edit draft: %+v %v", d, err)
	}
	rev, _ := sc.SaveDraft(ctx, pub, 1, "changed\n", "admin")
	if d2, err := sc.EditDraft(ctx, pub, "admin"); err != nil || d2.Body != "changed\n" || d2.Revision != rev {
		t.Errorf("re-open draft: %+v %v", d2, err)
	}
	sitetest.Must(t, sc.DiscardDraft(ctx, pub, "admin"))
	if evs := h.Events("routerscript.draft_discarded"); len(evs) != 1 || evs[0].Payload["based_on"] != float64(1) {
		t.Errorf("discarded event: %+v", evs)
	}
	if _, err := sc.Draft(ctx, pub); !errors.Is(err, scripts.ErrNoDraft) {
		t.Errorf("draft remained: %v", err)
	}

	lf := string(body)
	crlf := strings.ReplaceAll(lf, "\n", "\r\n")
	if scripts.Normalize(crlf, lf) != lf || scripts.Normalize(lf, crlf) != crlf || scripts.Normalize(crlf, crlf) != crlf {
		t.Error("Normalize mismatch")
	}
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts", map[string][]string{"name": {"crlf"}}, map[string]sitetest.File{"file": {Name: "f.rsc", Data: []byte(crlf)}}), 303)
	if d, _ := sc.Draft(ctx, 3); d.Body != crlf {
		t.Fatal("upload lost CRLF")
	}
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts/3/draft", map[string][]string{"revision": {"1"}, "body": {crlf}}, nil), 303)
	if d, _ := sc.Draft(ctx, 3); d.Body != crlf || d.Revision != 1 {
		t.Errorf("unchanged CRLF save: rev=%d", d.Revision)
	}
	edited := strings.Replace(crlf, `"10.20.1"`, `"10.40.1"`, 1)
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts/3/draft", map[string][]string{"revision": {"1"}, "body": {edited}}, nil), 303)
	if d, _ := sc.Draft(ctx, 3); d.Body != edited || d.Revision != 2 {
		t.Errorf("edited CRLF save: rev=%d", d.Revision)
	}
	lfID, _ := sc.Create(ctx, scripts.New{Name: "lf", Body: lf}, "admin")
	sitetest.ExpectCode(t, h.Login.PostMultipart("/router-scripts/4/draft", map[string][]string{"revision": {"1"}, "body": {strings.Replace(crlf, "ether1", "ether2", 1)}}, nil), 303)
	if d, _ := sc.Draft(ctx, lfID); d.Body != strings.Replace(lf, "ether1", "ether2", 1) {
		t.Error("LF draft got CRLF")
	}
}
