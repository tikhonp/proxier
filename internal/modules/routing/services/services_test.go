package services_test

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

func TestAddUpstreamSwitchAndRemove(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\nfull:api.anthropic.com\nregexp:x\n")
	h.Up.V2fly("odd", "regexp:^a$\nkeyword:b\nnot_valid\n")
	h.Up.Site("main", "ai", "claude.ai", "claude.ai")
	h.Up.Site("main", "video", "youtube.com", "youtube.com", "ytimg.com")
	h.Up.Site("beta", "apple", "apple.com", "apple.com")
	h.Up.Site("main", "apple", "apple", "apple.com")
	h.Up.Site("beta", "apple", "apple", "apple.com", "icloud.com")

	// Bare v2fly add, accepted snapshot, event, separate tag, duplicate tag skips resolve
	id, err := h.Mod.Services.Add(bg, "anthropic", "admin")
	sitetest.Must(t, err)
	it, _ := h.Mod.Services.Get(bg, id, access.All)
	acc, err := h.Mod.Services.Accepted(bg, id)
	if err != nil || it.Selector != "v2fly:anthropic" || !slices.Equal(acc.Set.Suffix, []string{"anthropic.com", "claude.ai"}) ||
		!slices.Equal(acc.Set.Exact, []string{"api.anthropic.com"}) || len(acc.Set.Skipped) != 1 {
		t.Fatalf("added: %+v %+v %v", it, acc, err)
	}
	if ev := h.Events("routing.service_added"); len(ev) != 1 || ev[0].Payload["selector"] != "v2fly:anthropic" || ev[0].Subject.String() != "service:1" {
		t.Fatalf("event: %+v", ev)
	}
	before := h.Up.Requests("/")
	var tt *services.TagTakenError
	if _, err := h.Mod.Services.Add(bg, "anthropic", "admin"); !errors.As(err, &tt) || tt.Existing.ID != id || h.Up.Requests("/") != before {
		t.Fatalf("dup tag: %v", err)
	}
	body := h.Login.MustPost("/routing/services", url.Values{"selector": {"anthropic"}}, 200)
	sitetest.MustContain(t, body, "anthropic already exists", `href="/routing/services/1"`)
	sitetest.MustNotContain(t, body, "/switch")

	// iplist resolution + pinning off main + separate tags
	if yt, _ := h.Mod.Services.Get(bg, h.Upstream("iplist:youtube.com"), access.All); yt.Selector != "iplist:youtube.com" {
		t.Errorf("main iplist: %+v", yt)
	}
	apID := h.Upstream("iplist:apple.com")
	ap, _ := h.Mod.Services.Get(bg, apID, access.All)
	apAcc, _ := h.Mod.Services.Accepted(bg, apID)
	if ap.Selector != "iplist:beta:apple.com" || apAcc.Portal != "beta" || apAcc.Kind != "site" {
		t.Errorf("beta pinned: %+v %+v", ap, apAcc)
	}
	if cl, _ := h.Mod.Services.Get(bg, h.Upstream("iplist:claude.ai"), access.All); cl.Tag != "claude.ai" {
		t.Errorf("separate tag: %+v", cl)
	}

	// Refusals: missing list, portal down, empty resolve
	if _, err := h.Mod.Services.Add(bg, "v2fly:nosuchlist", "admin"); !errors.Is(err, sources.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	h.Up.PortalDown("beta", true)
	var ue *sources.UnreachableError
	if _, err := h.Mod.Services.Add(bg, "iplist:example.org", "admin"); !errors.As(err, &ue) {
		t.Errorf("portal down: %v", err)
	}
	sitetest.MustContain(t, h.Login.MustPost("/routing/services", url.Values{"selector": {"iplist:example.org"}}, 422), "Not found on main, russia; beta unreachable.")
	h.Up.PortalDown("beta", false)
	var ee *services.EmptyResolveError
	if _, err := h.Mod.Services.Add(bg, "v2fly:odd", "admin"); !errors.Is(err, services.ErrEmptyResolve) || !errors.As(err, &ee) || ee.Skipped != 3 {
		t.Errorf("empty: %v", err)
	}

	// URL services + taken URL tag suggests rename & switch
	u := h.Up.File("share/x/tunneled-domains.txt", "example.com\n")
	l := h.Up.File("share/x/list.txt", "mine.example\n")
	if it, _ := h.Mod.Services.Get(bg, h.Upstream(u), access.All); it.Tag != "tunneled-domains" || it.Source != "url" {
		t.Errorf("url: %+v", it)
	}
	if it, _ := h.Mod.Services.Get(bg, h.Upstream("mine="+l), access.All); it.Tag != "mine" {
		t.Errorf("named url: %+v", it)
	}
	other := h.Up.File("elsewhere/tunneled-domains.txt", "other.example\n")
	sitetest.MustContain(t, h.Login.MustPost("/routing/services", url.Values{"selector": {other}}, 200), `value="tunneled-domains-2=`+other+`"`, "/switch")
	_, err = h.Mod.Services.Add(bg, "tunneled-domains-2="+other, "admin")
	sitetest.Must(t, err)

	// Switch source, idempotent switch, wrong tag, custom error
	apple := h.Upstream("iplist:apple")
	sitetest.Must(t, h.Mod.Services.Switch(bg, apple, access.All, "iplist:beta:apple", "admin"))
	if acc, _ := h.Mod.Services.Accepted(bg, apple); acc.Portal != "beta" || acc.Count() != 2 || acc.Added != 1 {
		t.Errorf("switched: %+v", acc)
	}
	if marks := h.Marks.Changes(); len(marks) != 1 || !slices.Equal(marks[0].Services, []int64{apple}) {
		t.Errorf("marks: %+v", marks)
	}
	sitetest.Must(t, h.Mod.Services.Switch(bg, apple, access.All, "iplist:beta:apple", "admin"))
	if len(h.Events("routing.service_updated")) != 1 {
		t.Error("same-selector switch recorded event")
	}
	var st *services.SwitchTagError
	if err := h.Mod.Services.Switch(bg, id, access.All, "iplist:claude.ai", "admin"); !errors.As(err, &st) || st.Want != "anthropic" || st.Got != "claude.ai" {
		t.Errorf("wrong switch tag: %v", err)
	}

	// Remove refused while in list, succeeds once removed from lists
	h.List("Main", id)
	var in *services.InListsError
	if err := h.Mod.Services.Remove(bg, id, access.All, "admin"); !errors.As(err, &in) || !slices.Equal(in.Lists, []string{"Main"}) {
		t.Fatalf("remove in list: %v", err)
	}
	h.Exec(`DELETE FROM routing_list_services WHERE service_id = ?`, id)
	sitetest.Must(t, h.Mod.Services.Remove(bg, id, access.All, "admin"))
	if _, err := h.Mod.Services.Get(bg, id, access.All); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("after remove: %v", err)
	}
	if err := h.Mod.Services.Remove(bg, id, access.All, "admin"); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("remove twice: %v", err)
	}
}

func TestCustomPasteSaveIDNAndRename(t *testing.T) {
	h := routingtest.New(t)
	// Paste normalises, refuses IP/unsupported/invalid, merges duplicates (suffix wins), keeps subdomains (ADR 0016)
	rows, rep := h.Mod.Services.Paste("https://www.Example.com/path\n*.cdn.example.net\nfull:api.example.org\n1.2.3.4\nregexp:x\nexa mple.com\n# comment\n", nil)
	if len(rows) != 3 || len(rep.Added) != 3 || len(rep.Refused) != 3 ||
		rep.Refused[0].Reason != "services.paste.ip" || rep.Refused[1].Reason != "services.paste.unsupported" || rep.Refused[2].Reason != "services.paste.invalid" {
		t.Fatalf("paste: rows=%+v rep=%+v", rows, rep)
	}
	rows, rep = h.Mod.Services.Paste("full:example.net\napi.example.net\nexample.net\nпример.рф", nil)
	if len(rows) != 3 || rows[0].Exact || rows[1].Domain != "api.example.net" || rows[2].Domain != "xn--e1afmkfd.xn--p1ai" ||
		!slices.Equal(rep.Merged, []string{"example.net"}) || len(rep.Punycode) != 1 || rep.Punycode[0].Unicode != "пример.рф" {
		t.Fatalf("merge/idn: rows=%+v rep=%+v", rows, rep)
	}

	// CreateCustom slug, Cyrillic empty tag, duplicate name
	var fe store.FieldErrors
	if _, err := h.Mod.Services.CreateCustom(bg, services.Custom{Owner: 1, Name: "Мои сайты"}, "admin"); !errors.As(err, &fe) || fe["tag"] != "services.err.tag_empty" {
		t.Errorf("cyrillic slug: %v", err)
	}
	cid, err := h.Mod.Services.CreateCustom(bg, services.Custom{Owner: 1, Name: "My sites"}, "admin")
	sitetest.Must(t, err)
	if it, _ := h.Mod.Services.Get(bg, cid, access.All); it.Tag != "my-sites" {
		t.Errorf("slug: %+v", it)
	}
	if _, err := h.Mod.Services.CreateCustom(bg, services.Custom{Owner: 1, Name: "My sites", Tag: "x"}, "admin"); !errors.As(err, &fe) || fe["name"] != "services.err.name_taken" {
		t.Errorf("dup name: %v", err)
	}
	if err := h.Mod.Services.Switch(bg, cid, access.All, "my-sites=https://x/y", "admin"); !errors.Is(err, services.ErrCustom) {
		t.Errorf("switch custom: %v", err)
	}

	// SaveCustom: domains, unchanged no-op, note-only doesn't mark, IDN rendered, row error writes nothing, tag rename + validations
	edit := services.Edit{Name: "My sites", Tag: "my-sites", Rows: []services.DomainRow{{Domain: "a.com"}, {Domain: "пример.рф"}, {Domain: "full:c.com"}}}
	saved, err := h.Mod.Services.SaveCustom(bg, cid, access.All, edit, "admin")
	sitetest.Must(t, err)
	if !saved.Changed || len(h.Marks.Changes()) != 1 {
		t.Fatalf("save: %+v", saved)
	}
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1"), "xn--e1afmkfd.xn--p1ai", "пример.рф")
	if saved, err = h.Mod.Services.SaveCustom(bg, cid, access.All, edit, "admin"); err != nil || saved.Changed {
		t.Fatalf("unchanged save: %+v %v", saved, err)
	}
	edit.Rows[0].Note = "first"
	if saved, _ = h.Mod.Services.SaveCustom(bg, cid, access.All, edit, "admin"); !saved.Changed || len(h.Marks.Changes()) != 1 {
		t.Error("note change marked or not saved")
	}
	if _, err := h.Mod.Services.SaveCustom(bg, cid, access.All, services.Edit{Name: "My sites", Tag: "my-sites", Rows: []services.DomainRow{{Domain: "ok.com"}, {Domain: "1.2.3.4"}}}, "admin"); !errors.As(err, &fe) || fe["row.2"] != "services.paste.ip" {
		t.Errorf("row error: %v", err)
	}
	edit.Tag = "personal"
	if saved, err := h.Mod.Services.SaveCustom(bg, cid, access.All, edit, "admin"); err != nil || !saved.Changed || len(h.Marks.Changes()) != 2 {
		t.Fatalf("rename tag: %+v %v", saved, err)
	}
	h.Custom("other")
	for tag, key := range map[string]string{"other": "services.err.tag_taken", "telegram-cidr": "services.err.tag", "a b": "services.err.tag"} {
		if _, err := h.Mod.Services.SaveCustom(bg, cid, access.All, services.Edit{Name: "My sites", Tag: tag}, "admin"); !errors.As(err, &fe) || fe["tag"] != key {
			t.Errorf("tag %q: %v", tag, err)
		}
	}
	if _, err := h.Mod.Services.SaveCustom(bg, 999, access.All, edit, "admin"); !errors.Is(err, services.ErrNotFound) {
		t.Errorf("missing: %v", err)
	}
	h.Up.V2fly("x", "x.com\n")
	if _, err := h.Mod.Services.SaveCustom(bg, h.Upstream("x"), access.All, edit, "admin"); !errors.Is(err, services.ErrNotCustom) {
		t.Errorf("non-custom: %v", err)
	}
	if !strings.Contains(fe.Error(), "tag:") {
		t.Errorf("FieldErrors.Error: %s", fe.Error())
	}
}
