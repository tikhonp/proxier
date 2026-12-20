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

	id := routingtest.Must(h.Mod.Services.Add(bg, "anthropic", "admin"))(t)
	it, acc := routingtest.Must(h.Mod.Services.Get(bg, id, access.All))(t), routingtest.Must(h.Mod.Services.Accepted(bg, id))(t)
	h.Check(it.Selector == "v2fly:anthropic" && slices.Equal(acc.Set.Suffix, []string{"anthropic.com", "claude.ai"}) && slices.Equal(acc.Set.Exact, []string{"api.anthropic.com"}) && len(acc.Set.Skipped) == 1, "added: %+v %+v", it, acc)
	ev := h.Events("routing.service_added")
	h.Check(len(ev) == 1 && ev[0].Payload["selector"] == "v2fly:anthropic" && ev[0].Subject.String() == "service:1", "event: %+v", ev)
	before := h.Up.Requests("/")
	_, err := h.Mod.Services.Add(bg, "anthropic", "admin")
	tt, ok := errors.AsType[*services.TagTakenError](err)
	h.Check(ok && tt.Existing.ID == id && h.Up.Requests("/") == before, "dup tag: %v", err)
	body := h.Login.MustPost("/routing/services", url.Values{"selector": {"anthropic"}}, 200)
	sitetest.MustContain(t, body, "anthropic already exists", `href="/routing/services/1"`)
	sitetest.MustNotContain(t, body, "/switch")

	h.Check(routingtest.Must(h.Mod.Services.Get(bg, h.Upstream("iplist:youtube.com"), access.All))(t).Selector == "iplist:youtube.com", "main iplist")
	apID := h.Upstream("iplist:apple.com")
	ap, apAcc := routingtest.Must(h.Mod.Services.Get(bg, apID, access.All))(t), routingtest.Must(h.Mod.Services.Accepted(bg, apID))(t)
	h.Check(ap.Selector == "iplist:beta:apple.com" && apAcc.Portal == "beta" && apAcc.Kind == "site" && routingtest.Must(h.Mod.Services.Get(bg, h.Upstream("iplist:claude.ai"), access.All))(t).Tag == "claude.ai", "iplist pinning/tag")

	_, err = h.Mod.Services.Add(bg, "v2fly:nosuchlist", "admin")
	h.Check(errors.Is(err, sources.ErrNotFound), "missing: %v", err)
	h.Up.PortalDown("beta", true)
	_, err = h.Mod.Services.Add(bg, "iplist:example.org", "admin")
	h.Check(errors.As(err, new(*sources.UnreachableError)), "portal down: %v", err)
	sitetest.MustContain(t, h.Login.MustPost("/routing/services", url.Values{"selector": {"iplist:example.org"}}, 422), "Not found on main, russia; beta unreachable.")
	h.Up.PortalDown("beta", false)
	_, err = h.Mod.Services.Add(bg, "v2fly:odd", "admin")
	ee, ok := errors.AsType[*services.EmptyResolveError](err)
	h.Check(errors.Is(err, services.ErrEmptyResolve) && ok && ee.Skipped == 3, "empty: %v", err)

	u, l := h.Up.File("share/x/tunneled-domains.txt", "example.com\n"), h.Up.File("share/x/list.txt", "mine.example\n")
	uIt := routingtest.Must(h.Mod.Services.Get(bg, h.Upstream(u), access.All))(t)
	h.Check(uIt.Tag == "tunneled-domains" && uIt.Source == "url" && routingtest.Must(h.Mod.Services.Get(bg, h.Upstream("mine="+l), access.All))(t).Tag == "mine", "url services")
	other := h.Up.File("elsewhere/tunneled-domains.txt", "other.example\n")
	sitetest.MustContain(t, h.Login.MustPost("/routing/services", url.Values{"selector": {other}}, 200), `value="tunneled-domains-2=`+other+`"`, "/switch")
	routingtest.Must(h.Mod.Services.Add(bg, "tunneled-domains-2="+other, "admin"))(t)

	apple := h.Upstream("iplist:apple")
	sitetest.Must(t, h.Mod.Services.Switch(bg, apple, access.All, "iplist:beta:apple", "admin"))
	acc = routingtest.Must(h.Mod.Services.Accepted(bg, apple))(t)
	h.Check(acc.Portal == "beta" && acc.Count() == 2 && acc.Added == 1 && len(h.Marks.Changes()) == 1 && slices.Equal(h.Marks.Changes()[0].Services, []int64{apple}), "switched")
	sitetest.Must(t, h.Mod.Services.Switch(bg, apple, access.All, "iplist:beta:apple", "admin"))
	h.Check(len(h.Events("routing.service_updated")) == 1, "idempotent switch")
	st, ok := errors.AsType[*services.SwitchTagError](h.Mod.Services.Switch(bg, id, access.All, "iplist:claude.ai", "admin"))
	h.Check(ok && st.Want == "anthropic" && st.Got == "claude.ai", "wrong switch tag")

	h.List("Main", id)
	in, ok := errors.AsType[*services.InListsError](h.Mod.Services.Remove(bg, id, access.All, "admin"))
	h.Check(ok && slices.Equal(in.Lists, []string{"Main"}), "remove in list")
	h.Exec(`DELETE FROM routing_list_services WHERE service_id = ?`, id)
	sitetest.Must(t, h.Mod.Services.Remove(bg, id, access.All, "admin"))
	_, err = h.Mod.Services.Get(bg, id, access.All)
	rmEv := h.Events("routing.service_removed")
	h.Check(errors.Is(err, services.ErrNotFound) && errors.Is(h.Mod.Services.Remove(bg, id, access.All, "admin"), services.ErrNotFound) && len(rmEv) == 1 && rmEv[0].Payload["tag"] == "anthropic" && rmEv[0].Payload["selector"] == "v2fly:anthropic", "after remove: %+v", rmEv)
}

func TestCustomPasteSaveIDNAndRename(t *testing.T) {
	h := routingtest.New(t)
	rows, rep := h.Mod.Services.Paste("https://www.Example.com/path\n*.cdn.example.net\nfull:api.example.org\n1.2.3.4\nregexp:x\nexa mple.com\n# comment\n", nil)
	h.Check(len(rows) == 3 && len(rep.Added) == 3 && len(rep.Refused) == 3 &&
		rep.Refused[0].Reason == "services.paste.ip" && rep.Refused[1].Reason == "services.paste.unsupported" && rep.Refused[2].Reason == "services.paste.invalid", "paste: %+v %+v", rows, rep)
	rows, rep = h.Mod.Services.Paste("full:example.net\napi.example.net\nexample.net\nпример.рф", nil)
	h.Check(len(rows) == 3 && !rows[0].Exact && rows[1].Domain == "api.example.net" && rows[2].Domain == "xn--e1afmkfd.xn--p1ai" &&
		slices.Equal(rep.Merged, []string{"example.net"}) && len(rep.Punycode) == 1 && rep.Punycode[0].Unicode == "пример.рф", "merge/idn: %+v %+v", rows, rep)

	var fe store.FieldErrors
	_, err := h.Mod.Services.CreateCustom(bg, services.Custom{Owner: 1, Name: "Мои сайты"}, "admin")
	h.Check(errors.As(err, &fe) && fe["tag"] == "services.err.tag_empty", "cyrillic slug: %v", err)
	cid := routingtest.Must(h.Mod.Services.CreateCustom(bg, services.Custom{Owner: 1, Name: "My sites"}, "admin"))(t)
	h.Check(routingtest.Must(h.Mod.Services.Get(bg, cid, access.All))(t).Tag == "my-sites", "slug")
	_, err = h.Mod.Services.CreateCustom(bg, services.Custom{Owner: 1, Name: "My sites", Tag: "x"}, "admin")
	h.Check(errors.As(err, &fe) && fe["name"] == "services.err.name_taken", "dup name: %v", err)
	h.Check(errors.Is(h.Mod.Services.Switch(bg, cid, access.All, "my-sites=https://x/y", "admin"), services.ErrCustom), "switch custom")

	edit := services.Edit{Name: "My sites", Tag: "my-sites", Rows: []services.DomainRow{{Domain: "a.com"}, {Domain: "пример.рф"}, {Domain: "full:c.com"}}}
	h.Check(routingtest.Must(h.Mod.Services.SaveCustom(bg, cid, access.All, edit, "admin"))(t).Changed && len(h.Marks.Changes()) == 1, "save")
	sitetest.MustContain(t, h.Login.MustGet("/routing/services/1"), "xn--e1afmkfd.xn--p1ai", "пример.рф")
	h.Check(!routingtest.Must(h.Mod.Services.SaveCustom(bg, cid, access.All, edit, "admin"))(t).Changed, "unchanged save")
	edit.Rows[0].Note = "first"
	h.Check(routingtest.Must(h.Mod.Services.SaveCustom(bg, cid, access.All, edit, "admin"))(t).Changed && len(h.Marks.Changes()) == 1, "note-only save")
	_, err = h.Mod.Services.SaveCustom(bg, cid, access.All, services.Edit{Name: "My sites", Tag: "my-sites", Rows: []services.DomainRow{{Domain: "ok.com"}, {Domain: "1.2.3.4"}}}, "admin")
	h.Check(errors.As(err, &fe) && fe["row.2"] == "services.paste.ip", "row error: %v", err)
	edit.Tag = "personal"
	h.Check(routingtest.Must(h.Mod.Services.SaveCustom(bg, cid, access.All, edit, "admin"))(t).Changed && len(h.Marks.Changes()) == 2, "rename tag")
	h.Custom("other")
	for tag, key := range map[string]string{"other": "services.err.tag_taken", "telegram-cidr": "services.err.tag", "a b": "services.err.tag"} {
		_, err = h.Mod.Services.SaveCustom(bg, cid, access.All, services.Edit{Name: "My sites", Tag: tag}, "admin")
		h.Check(errors.As(err, &fe) && fe["tag"] == key, "tag %q: %v", tag, err)
	}
	_, err = h.Mod.Services.SaveCustom(bg, 999, access.All, edit, "admin")
	h.Check(errors.Is(err, services.ErrNotFound), "missing: %v", err)
	h.Up.V2fly("x", "x.com\n")
	_, err = h.Mod.Services.SaveCustom(bg, h.Upstream("x"), access.All, edit, "admin")
	h.Check(errors.Is(err, services.ErrNotCustom) && strings.Contains(fe.Error(), "tag:"), "non-custom / FieldErrors")
}
