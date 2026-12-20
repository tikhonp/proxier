package lists_test

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func enCtx(h *routingtest.Harness) context.Context {
	return i18n.WithLocalizer(context.Background(), h.App.I18n.Localizer(i18n.EN, time.UTC))
}
func viewOf(t *testing.T, h *routingtest.Harness, id int64) lists.View {
	t.Helper()
	return routingtest.Must(h.Mod.Lists.View(context.Background(), id, nil))(t)
}
func order(t *testing.T, h *routingtest.Harness, id int64) string {
	t.Helper()
	v := viewOf(t, h, id)
	tags := make([]string, len(v.Members))
	for i, m := range v.Members {
		h.Check(m.Position == i+1, "%s at pos %d, want %d", m.Service.Tag, m.Position, i+1)
		tags[i] = m.Service.Tag
	}
	return strings.Join(tags, ",")
}
func owner(t *testing.T, h *routingtest.Harness, id int64, name string, exact bool) string {
	t.Helper()
	for _, o := range viewOf(t, h, id).Result.Services {
		if slices.Contains(store.Pick(exact, o.Exact, o.Suffix), name) {
			return o.Tag
		}
	}
	return ""
}

func TestCreateEditDefaultDelete(t *testing.T) {
	h, bg := routingtest.New(t), context.Background()
	id := routingtest.Must(h.Mod.Lists.Create(bg, 1, "  Parents ", " for the router at my parents' ", "admin"))(t)
	l := routingtest.Must(h.Mod.Lists.Get(bg, id, access.All))(t)
	ev := h.Events("routing.list_created")
	h.Check(l.Name == "Parents" && l.Description == "for the router at my parents'" && !l.Default && len(ev) == 1 && ev[0].Payload["name"] == "Parents" && ev[0].Subject.String() == "routing_list:2", "created: %+v %+v", l, ev)
	for name, want := range map[string]string{"Main": "lists.err.name_taken", "  ": "lists.err.name", strings.Repeat("x", 61): "lists.err.name"} {
		_, err := h.Mod.Lists.Create(bg, 1, name, "", "admin")
		fe, ok := errors.AsType[store.FieldErrors](err)
		h.Check(ok && fe["name"] == want, "create %q: %v", name, err)
	}
	_, err := h.Mod.Lists.Create(bg, 1, "Other", strings.Repeat("d", 1001), "admin")
	h.Check(err != nil, "long description accepted")
	routingtest.Must(h.Mod.Lists.Create(bg, 1, "main", "", "admin"))(t)
	h.Check(routingtest.Must(h.Mod.Lists.Edit(bg, id, access.All, "Family", "for the family", "admin"))(t), "edit changed")
	ev = h.Events("routing.list_updated")
	h.Check(len(ev) == 1 && ev[0].Payload["changes"] == "name, description" && ev[0].Payload["from"] == "Parents" && ev[0].Payload["to"] == "Family", "list_updated: %+v", ev)
	h.Check(!routingtest.Must(h.Mod.Lists.Edit(bg, id, access.All, " Family ", "for the family", "admin"))(t) && len(h.Events("routing.list_updated")) == 1, "unchanged edit")
	_, err = h.Mod.Lists.Edit(bg, id, access.All, "Main", "", "admin")
	h.Check(err != nil, "rename to Main")
	_, err = h.Mod.Lists.Edit(bg, 99, access.All, "X", "", "admin")
	h.Check(errors.Is(err, lists.ErrNotFound) && len(h.Marks.Changes()) == 0, "missing edit")

	h.Check(errors.Is(h.Mod.Lists.Delete(bg, 1, 0, access.All, "admin"), lists.ErrDefault), "delete Main")
	sitetest.Must(t, h.Mod.Lists.MakeDefault(bg, id, access.All, "admin"))
	h.Check(routingtest.Must(h.Mod.Lists.Default(bg))(t).ID == id && !routingtest.Must(h.Mod.Lists.Get(bg, 1, access.All))(t).Default, "default switch")
	sitetest.Must(t, h.Mod.Lists.MakeDefault(bg, id, access.All, "admin"))
	h.Check(len(h.Events("routing.list_updated")) == 2 && errors.Is(h.Mod.Lists.Delete(bg, id, 0, access.All, "admin"), lists.ErrDefault), "repeat default / delete new default")

	mine := h.Custom("mine", "example.com")
	h.List("Main", mine)
	h.Exec(`INSERT INTO routing_routers (name, list_id, state, host, ssh_user, created_by, created_at) VALUES ('Home', 1, 'active', '192.168.88.1', 'proxier', 'admin', '2026-10-08T12:00:00.000Z')`)
	he, ok := errors.AsType[*lists.HasTargetsError](h.Mod.Lists.Delete(bg, 1, 0, access.All, "admin"))
	h.Check(ok && slices.Equal(he.Targets, []string{"Home (router)"}), "delete with target: %v", he)
	h.Check(errors.Is(h.Mod.Lists.Delete(bg, 1, 1, access.All, "admin"), lists.ErrMoveTo), "move to self")
	marks := len(h.Marks.Changes())
	sitetest.Must(t, h.Mod.Lists.Delete(bg, 1, id, access.All, "admin"))
	var list int64
	sitetest.Must(t, h.App.DB.R.Get(&list, `SELECT list_id FROM routing_routers WHERE name = 'Home'`))
	ru, ld, m := h.Events("routing.router_updated"), h.Events("routing.list_deleted"), h.Marks.Changes()
	h.Check(list == id && len(ru) == 1 && ru[0].Payload["from"] == "Main" && ru[0].Payload["to"] == "Family" && ru[0].Subject.String() == "router:1", "moved router: %+v", ru)
	h.Check(len(ld) == 1 && ld[0].Payload["name"] == "Main" && ld[0].Payload["moved"] == "Home" && len(m) == marks+1 && slices.Equal(m[len(m)-1].Routers, []int64{1}), "deleted/marks")
	_, err = h.Mod.Lists.Get(bg, 1, access.All)
	h.Check(errors.Is(err, lists.ErrNotFound), "Main survived")
	routingtest.Must(h.Mod.Services.Get(bg, mine, access.All))(t)
}

func TestMembersOwnershipAndMarks(t *testing.T) {
	h, bg := routingtest.New(t), context.Background()
	c, a, b := h.Custom("c", "c.com"), h.Custom("a", "a.com"), h.Custom("b", "b.com")
	const main = 1
	start := len(h.Marks.Changes())
	for _, ids := range [][]int64{{c, b}, {a, b}, {a}} {
		sitetest.Must(t, h.Mod.Lists.Add(bg, main, access.All, ids, "admin"))
	}
	h.Check(order(t, h, main) == "b,c,a", "order %s", order(t, h, main))
	_, _, err := h.Mod.Lists.Move(bg, main, access.All, a, false, "admin")
	h.Check(err == nil && order(t, h, main) == "b,a,c", "move up")
	_, _, err = h.Mod.Lists.Move(bg, main, access.All, c, true, "admin")
	sitetest.Must(t, err)
	for _, seq := range [][]int64{{c, b, a}, {c, b, a}} {
		_, _, err = h.Mod.Lists.SetOrder(bg, main, access.All, seq, nil, "admin")
		sitetest.Must(t, err)
	}
	h.Check(order(t, h, main) == "c,b,a", "set order")
	for _, bad := range [][]int64{{c, b}, {c, b, a, 99}, {c, c, a}} {
		_, _, err = h.Mod.Lists.SetOrder(bg, main, access.All, bad, nil, "admin")
		h.Check(errors.Is(err, lists.ErrStaleOrder), "SetOrder(%v): %v", bad, err)
	}
	_, _, err = h.Mod.Lists.SetOrder(bg, main, access.All, []int64{a, b, c}, []int64{a, b, c}, "admin")
	h.Check(errors.Is(err, lists.ErrStaleOrder), "stale expect")
	_, _, err = h.Mod.Lists.Move(bg, main, access.All, 99, true, "admin")
	h.Check(errors.Is(err, lists.ErrStaleOrder), "move non-member")
	sitetest.Must(t, h.Mod.Lists.Remove(bg, main, access.All, b, "admin"))
	h.Check(order(t, h, main) == "c,a" && errors.Is(h.Mod.Lists.Remove(bg, main, access.All, b, "admin"), lists.ErrNotMember), "remove")
	var kinds []string
	for _, e := range h.Events("routing.list_updated") {
		k := lists.Change(e.Payload)
		if k == "removed" {
			k += ":" + e.Payload["removed"].(string)
		}
		kinds = append(kinds, k)
	}
	h.Check(strings.Join(kinds, " ") == "added added reordered reordered removed:b" && len(h.Marks.Changes()[start:]) == 5, "events/marks: %v", kinds)

	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	anthropic, mine := h.Upstream("anthropic"), h.Custom("mine", "claude.ai", "example.com")
	p := h.List("Parents", anthropic, mine)
	o := viewOf(t, h, p).Members[1].Owned
	h.Check(owner(t, h, p, "claude.ai", false) == "anthropic" && o.Count() == 1 && o.Total == 2 && len(o.Dropped) == 1 && o.Dropped[0].By == "anthropic", "ownership: %+v", o)
	before := len(h.Marks.Changes())
	sitetest.Must(t, h.Mod.Lists.Remove(bg, p, access.All, anthropic, "admin"))
	m := h.Marks.Changes()
	h.Check(len(m) == before+1 && m[len(m)-1].Lists[0] == p && owner(t, h, p, "claude.ai", false) == "mine", "handover failed")
	h.Exec(`DELETE FROM routing_snapshots WHERE service_id = ?`, mine)
	_, err = h.Mod.Lists.View(bg, p, nil)
	h.Check(errors.Is(err, store.ErrNotFound), "missing snapshot: %v", err)
}

func TestGuard(t *testing.T) {
	t.Run("refuses add", func(t *testing.T) {
		h, bg := routingtest.New(t), context.Background()
		h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
		id, okSvc, parents := h.Custom("hosts", "hosts.proxier.test"), h.Custom("ok", "example.com"), h.List("Parents")
		before, marks := len(h.Events("")), len(h.Marks.Changes())
		ge, ok := errors.AsType[*lists.GuardError](h.Mod.Lists.Add(bg, 1, access.All, []int64{okSvc, id}, "admin"))
		h.Check(ok && ge.Server == "nl-1" && ge.Hostname == "nl-1.hosts.proxier.test" && ge.Domain == "hosts.proxier.test" && ge.Service == "hosts" && ge.List == "Main", "add: %v", ge)
		all := h.Events("")
		h.Check(order(t, h, 1) == "" && len(h.Marks.Changes()) == marks && len(all) == before+1 && all[len(all)-1].Type == "routing.list_refused_server_hostname" && all[len(all)-1].Subject.String() == "routing_list:1", "atomic refusal")
		w := routingtest.Must(h.Mod.Lists.Warnings(enCtx(h), 1))(t)
		h.Check(len(w) == 1 && w[0].Kind == "refused" && strings.Contains(w[0].Text, "nl-1.hosts.proxier.test") && len(routingtest.Must(h.Mod.Lists.Warnings(enCtx(h), parents))(t)) == 0, "warnings: %+v", w)
		h.Servers.Remove(1)
		sitetest.Must(t, h.Mod.Lists.Add(bg, 1, access.All, []int64{id}, "admin"))
	})

	t.Run("refuses custom save", func(t *testing.T) {
		h, bg := routingtest.New(t), context.Background()
		h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
		mine := h.Custom("mine", "example.com")
		h.List("Main", mine)
		parents := h.List("Parents", mine)
		save := func(rows ...services.DomainRow) error {
			_, err := h.Mod.Services.SaveCustom(bg, mine, access.All, services.Edit{Name: "mine", Tag: "mine", Rows: rows}, "admin")
			return err
		}
		ge, ok := errors.AsType[*lists.GuardError](save(services.DomainRow{Domain: "example.com"}, services.DomainRow{Domain: "proxier.test"}))
		rows := routingtest.Must(h.Mod.Services.CustomRows(bg, mine))(t)
		ev := h.Events("routing.list_refused_server_hostname")
		h.Check(ok && ge.Server == "nl-1" && ge.Domain == "proxier.test" && ge.List == "Main" && len(rows) == 1 && rows[0].Domain == "example.com" &&
			len(ev) == 2 && ev[0].Subject.String() == "routing_list:1" && ev[1].Subject.String() == "routing_list:"+strconv.FormatInt(parents, 10), "custom save guard")
		h.Servers.Put(2, "de-1", "de-1.example.net")
		ge, ok = errors.AsType[*lists.GuardError](save(services.DomainRow{Domain: "de-1.example.net", Exact: true}))
		h.Check(ok && ge.Server == "de-1", "exact guard")
		sitetest.Must(t, save(services.DomainRow{Domain: "api.proxier.test"}, services.DomainRow{Domain: "de-2.example.net", Exact: true}))
		h.Check(len(routingtest.Must(h.Mod.Services.CustomRows(bg, h.Custom("free", "proxier.test")))(t)) == 1, "free custom")
	})

	t.Run("refreshed guarded and covering", func(t *testing.T) {
		h, bg := routingtest.New(t), context.Background()
		h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
		h.Up.V2fly("foo", "foo.com\nfull:api.proxier.test\n")
		foo, other := h.Upstream("foo"), h.Custom("other", "full:www.proxier.test")
		main := h.List("Main", foo, other)
		h.Exec(`UPDATE routing_snapshots SET suffix = 'foo.com' || char(10) || 'proxier.test', suffix_count = 2 WHERE service_id = ? AND status = 'accepted'`, foo)
		o := viewOf(t, h, main).Members[0].Owned
		h.Check(strings.Join(o.Suffix, " ") == "foo.com" && strings.Join(o.Exact, " ") == "api.proxier.test" && len(o.Dropped) == 1 && o.Dropped[0].Reason == "guarded" && o.Dropped[0].By == "nl-1" && owner(t, h, main, "www.proxier.test", true) == "other", "foo: %+v", o)
		w := routingtest.Must(h.Mod.Lists.Warnings(enCtx(h), main))(t)
		h.Check(len(w) == 1 && w[0].Kind == "guarded" && w[0].Text == "v2fly:foo has proxier.test, which covers nl-1.hosts.proxier.test (nl-1): left out of what targets get." && len(h.Events("routing.list_refused_server_hostname")) == 0, "warnings: %+v", w)

		h.Servers.Remove(1)
		sites, exact := h.Custom("my-sites", "proxier.test", "example.com"), h.Custom("exact", "full:nl-5.hosts.proxier.test", "full:de-1.example.net")
		h.List("Main", sites)
		h.List("Parents", exact)
		got := routingtest.Must(h.Mod.Guard().Covering(bg, []string{"nl-3.hosts.proxier.test", "de-1.example.net", "fi-1.example.org"}))(t)
		h.Check(len(got) == 2 && got[0].List == "Main" && got[1].List == "Parents", "covering: %+v", got)
		h.Exec(`DELETE FROM routing_list_services WHERE service_id IN (?, ?)`, sites, foo)
		got = routingtest.Must(h.Mod.Lists.Covering(bg, []string{"nl-5.hosts.proxier.test", "x.nl-5.hosts.proxier.test"}))(t)
		h.Check(len(got) == 1 && got[0].Service == "exact" && got[0].List == "Parents", "exact covering: %+v", got)
	})
}
