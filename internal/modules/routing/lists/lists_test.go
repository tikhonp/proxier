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
	v, err := h.Mod.Lists.View(context.Background(), id, nil)
	sitetest.Must(t, err)
	return v
}

func order(t *testing.T, h *routingtest.Harness, id int64) string {
	t.Helper()
	v := viewOf(t, h, id)
	tags := make([]string, len(v.Members))
	for i, m := range v.Members {
		if m.Position != i+1 {
			t.Errorf("%s at position %d, not %d", m.Service.Tag, m.Position, i+1)
		}
		tags[i] = m.Service.Tag
	}
	return strings.Join(tags, ",")
}

func owner(t *testing.T, h *routingtest.Harness, id int64, name string, exact bool) string {
	t.Helper()
	for _, o := range viewOf(t, h, id).Result.Services {
		names := o.Suffix
		if exact {
			names = o.Exact
		}
		if slices.Contains(names, name) {
			return o.Tag
		}
	}
	return ""
}

func TestCreateEditDefaultDelete(t *testing.T) {
	h, bg := routingtest.New(t), context.Background()
	id, err := h.Mod.Lists.Create(bg, 1, "  Parents ", " for the router at my parents' ", "admin")
	sitetest.Must(t, err)
	if l, err := h.Mod.Lists.Get(bg, id, access.All); err != nil || l.Name != "Parents" || l.Description != "for the router at my parents'" || l.Default {
		t.Fatalf("created %+v %v", l, err)
	}
	if ev := h.Events("routing.list_created"); len(ev) != 1 || ev[0].Payload["name"] != "Parents" || ev[0].Subject.String() != "routing_list:2" {
		t.Fatalf("list_created: %+v", ev)
	}
	for name, want := range map[string]string{"Main": "lists.err.name_taken", "  ": "lists.err.name", strings.Repeat("x", 61): "lists.err.name"} {
		if fe, ok := errors.AsType[store.FieldErrors](func() error { _, err := h.Mod.Lists.Create(bg, 1, name, "", "admin"); return err }()); !ok || fe["name"] != want {
			t.Errorf("create %q: %v", name, fe)
		}
	}
	if _, err := h.Mod.Lists.Create(bg, 1, "Other", strings.Repeat("d", 1001), "admin"); err == nil {
		t.Error("long description accepted")
	}
	if _, err := h.Mod.Lists.Create(bg, 1, "main", "", "admin"); err != nil {
		t.Errorf("case-sensitive main: %v", err)
	}
	if changed, err := h.Mod.Lists.Edit(bg, id, access.All, "Family", "for the family", "admin"); err != nil || !changed {
		t.Fatalf("edit: %v %v", changed, err)
	}
	if ev := h.Events("routing.list_updated"); len(ev) != 1 || ev[0].Payload["changes"] != "name, description" || ev[0].Payload["from"] != "Parents" || ev[0].Payload["to"] != "Family" {
		t.Fatalf("list_updated: %+v", ev)
	}
	if changed, err := h.Mod.Lists.Edit(bg, id, access.All, " Family ", "for the family", "admin"); err != nil || changed || len(h.Events("routing.list_updated")) != 1 {
		t.Errorf("unchanged edit: %v %v", changed, err)
	}
	if _, err := h.Mod.Lists.Edit(bg, id, access.All, "Main", "", "admin"); err == nil {
		t.Error("rename to Main succeeded")
	}
	if _, err := h.Mod.Lists.Edit(bg, 99, access.All, "X", "", "admin"); !errors.Is(err, lists.ErrNotFound) || len(h.Marks.Changes()) != 0 {
		t.Errorf("missing edit / marks: %v %+v", err, h.Marks.Changes())
	}

	// Default + delete + moving targets.
	if err := h.Mod.Lists.Delete(bg, 1, 0, access.All, "admin"); !errors.Is(err, lists.ErrDefault) {
		t.Fatalf("delete Main: %v", err)
	}
	sitetest.Must(t, h.Mod.Lists.MakeDefault(bg, id, access.All, "admin"))
	if d, err := h.Mod.Lists.Default(bg); err != nil || d.ID != id {
		t.Fatalf("default: %+v %v", d, err)
	}
	if main, _ := h.Mod.Lists.Get(bg, 1, access.All); main.Default {
		t.Error("Main is still default")
	}
	if err := h.Mod.Lists.MakeDefault(bg, id, access.All, "admin"); err != nil || len(h.Events("routing.list_updated")) != 2 {
		t.Errorf("repeat default: %v", err)
	}
	if err := h.Mod.Lists.Delete(bg, id, 0, access.All, "admin"); !errors.Is(err, lists.ErrDefault) {
		t.Errorf("delete new default: %v", err)
	}
	mine := h.Custom("mine", "example.com")
	h.List("Main", mine)
	h.Exec(`INSERT INTO routing_routers (name, list_id, state, host, ssh_user, created_by, created_at)
		VALUES ('Home', 1, 'active', '192.168.88.1', 'proxier', 'admin', '2026-10-08T12:00:00.000Z')`)
	if he, ok := errors.AsType[*lists.HasTargetsError](h.Mod.Lists.Delete(bg, 1, 0, access.All, "admin")); !ok || len(he.Targets) != 1 || he.Targets[0] != "Home (router)" {
		t.Fatalf("delete with target: %v", he)
	}
	if err := h.Mod.Lists.Delete(bg, 1, 1, access.All, "admin"); !errors.Is(err, lists.ErrMoveTo) {
		t.Errorf("move to self: %v", err)
	}
	marks := len(h.Marks.Changes())
	sitetest.Must(t, h.Mod.Lists.Delete(bg, 1, id, access.All, "admin"))
	var list int64
	if err := h.App.DB.R.Get(&list, `SELECT list_id FROM routing_routers WHERE name = 'Home'`); err != nil || list != id {
		t.Errorf("Home follows %d: %v", list, err)
	}
	if ru := h.Events("routing.router_updated"); len(ru) != 1 || ru[0].Payload["from"] != "Main" || ru[0].Payload["to"] != "Family" || ru[0].Subject.String() != "router:1" {
		t.Errorf("router_updated: %+v", ru)
	}
	if ld := h.Events("routing.list_deleted"); len(ld) != 1 || ld[0].Payload["name"] != "Main" || ld[0].Payload["moved"] != "Home" {
		t.Errorf("list_deleted: %+v", ld)
	}
	if m := h.Marks.Changes(); len(m) != marks+1 || len(m[len(m)-1].Routers) != 1 || m[len(m)-1].Routers[0] != 1 {
		t.Errorf("marks: %+v", m)
	}
	if _, err := h.Mod.Lists.Get(bg, 1, access.All); !errors.Is(err, lists.ErrNotFound) {
		t.Errorf("Main still exists: %v", err)
	}
	if _, err := h.Mod.Services.Get(bg, mine, access.All); err != nil {
		t.Errorf("mine lost: %v", err)
	}
}

func TestMembersOwnershipAndMarks(t *testing.T) {
	h, bg := routingtest.New(t), context.Background()
	c, a, b := h.Custom("c", "c.com"), h.Custom("a", "a.com"), h.Custom("b", "b.com")
	const main = 1
	start := len(h.Marks.Changes())
	for _, ids := range [][]int64{{c, b}, {a, b}, {a}} {
		sitetest.Must(t, h.Mod.Lists.Add(bg, main, access.All, ids, "admin"))
	}
	if got := order(t, h, main); got != "b,c,a" {
		t.Fatalf("order %s", got)
	}
	if _, _, err := h.Mod.Lists.Move(bg, main, access.All, a, false, "admin"); err != nil || order(t, h, main) != "b,a,c" {
		t.Fatalf("move up: %v %s", err, order(t, h, main))
	}
	_, _, err := h.Mod.Lists.Move(bg, main, access.All, c, true, "admin")
	sitetest.Must(t, err)
	for _, seq := range [][]int64{{c, b, a}, {c, b, a}} {
		_, _, err := h.Mod.Lists.SetOrder(bg, main, access.All, seq, nil, "admin")
		sitetest.Must(t, err)
	}
	if got := order(t, h, main); got != "c,b,a" {
		t.Fatalf("set order: %s", got)
	}
	for _, bad := range [][]int64{{c, b}, {c, b, a, 99}, {c, c, a}} {
		if _, _, err := h.Mod.Lists.SetOrder(bg, main, access.All, bad, nil, "admin"); !errors.Is(err, lists.ErrStaleOrder) {
			t.Errorf("SetOrder(%v): %v", bad, err)
		}
	}
	if _, _, err := h.Mod.Lists.SetOrder(bg, main, access.All, []int64{a, b, c}, []int64{a, b, c}, "admin"); !errors.Is(err, lists.ErrStaleOrder) {
		t.Errorf("stale expect: %v", err)
	}
	if _, _, err := h.Mod.Lists.Move(bg, main, access.All, 99, true, "admin"); !errors.Is(err, lists.ErrStaleOrder) {
		t.Errorf("move non-member: %v", err)
	}
	if err := h.Mod.Lists.Remove(bg, main, access.All, b, "admin"); err != nil || order(t, h, main) != "c,a" {
		t.Fatalf("remove: %v", err)
	}
	if err := h.Mod.Lists.Remove(bg, main, access.All, b, "admin"); !errors.Is(err, lists.ErrNotMember) {
		t.Errorf("remove twice: %v", err)
	}
	var kinds []string
	for _, e := range h.Events("routing.list_updated") {
		k := lists.Change(e.Payload)
		if k == "removed" {
			k += ":" + e.Payload["removed"].(string)
		}
		kinds = append(kinds, k)
	}
	if got := strings.Join(kinds, " "); got != "added added reordered reordered removed:b" {
		t.Errorf("events: %s", got)
	}
	if marks := h.Marks.Changes()[start:]; len(marks) != 5 {
		t.Fatalf("marks: %+v", marks)
	}

	// Removing an earlier service hands overlapping domains over to the next one.
	h.Up.V2fly("anthropic", "anthropic.com\nclaude.ai\n")
	anthropic, mine := h.Upstream("anthropic"), h.Custom("mine", "claude.ai", "example.com")
	p := h.List("Parents", anthropic, mine)
	if o := viewOf(t, h, p).Members[1].Owned; owner(t, h, p, "claude.ai", false) != "anthropic" || o.Count() != 1 || o.Total != 2 || len(o.Dropped) != 1 || o.Dropped[0].By != "anthropic" {
		t.Fatalf("ownership before remove: %+v", o)
	}
	before := len(h.Marks.Changes())
	sitetest.Must(t, h.Mod.Lists.Remove(bg, p, access.All, anthropic, "admin"))
	if marks := h.Marks.Changes(); len(marks) != before+1 || marks[len(marks)-1].Lists[0] != p || owner(t, h, p, "claude.ai", false) != "mine" {
		t.Errorf("handover failed: owner=%q marks=%d", owner(t, h, p, "claude.ai", false), len(marks))
	}
}

func TestGuard(t *testing.T) {
	t.Run("refuses add", func(t *testing.T) {
		h, bg := routingtest.New(t), context.Background()
		h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
		id, ok, parents := h.Custom("hosts", "hosts.proxier.test"), h.Custom("ok", "example.com"), h.List("Parents")
		before, marks := len(h.Events("")), len(h.Marks.Changes())
		if ge, ok := errors.AsType[*lists.GuardError](h.Mod.Lists.Add(bg, 1, access.All, []int64{ok, id}, "admin")); !ok ||
			ge.Server != "nl-1" || ge.Hostname != "nl-1.hosts.proxier.test" || ge.Domain != "hosts.proxier.test" || ge.Service != "hosts" || ge.List != "Main" {
			t.Fatalf("add: %v", ge)
		}
		if order(t, h, 1) != "" || len(h.Marks.Changes()) != marks {
			t.Fatal("partial add or mark")
		}
		if all := h.Events(""); len(all) != before+1 || all[len(all)-1].Type != "routing.list_refused_server_hostname" || all[len(all)-1].Subject.String() != "routing_list:1" {
			t.Fatalf("events: %+v", all[before:])
		}
		if w, err := h.Mod.Lists.Warnings(enCtx(h), 1); err != nil || len(w) != 1 || w[0].Kind != "refused" || !strings.Contains(w[0].Text, "nl-1.hosts.proxier.test") {
			t.Errorf("warnings: %+v %v", w, err)
		}
		if w, _ := h.Mod.Lists.Warnings(enCtx(h), parents); len(w) != 0 {
			t.Errorf("Parents warnings: %+v", w)
		}
		h.Servers.Remove(1)
		if err := h.Mod.Lists.Add(bg, 1, access.All, []int64{id}, "admin"); err != nil {
			t.Errorf("without server: %v", err)
		}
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
		if ge, ok := errors.AsType[*lists.GuardError](save(services.DomainRow{Domain: "example.com"}, services.DomainRow{Domain: "proxier.test"})); !ok || ge.Server != "nl-1" || ge.Domain != "proxier.test" || ge.List != "Main" {
			t.Fatalf("save: %v", ge)
		}
		if rows, _ := h.Mod.Services.CustomRows(bg, mine); len(rows) != 1 || rows[0].Domain != "example.com" {
			t.Errorf("rows: %+v", rows)
		}
		if ev := h.Events("routing.list_refused_server_hostname"); len(ev) != 2 || ev[0].Subject.String() != "routing_list:1" || ev[1].Subject.String() != "routing_list:"+strconv.FormatInt(parents, 10) {
			t.Errorf("refusals: %+v", ev)
		}
		h.Servers.Put(2, "de-1", "de-1.example.net")
		if ge, ok := errors.AsType[*lists.GuardError](save(services.DomainRow{Domain: "de-1.example.net", Exact: true})); !ok || ge.Server != "de-1" {
			t.Errorf("exact: %v", ge)
		}
		if err := save(services.DomainRow{Domain: "api.proxier.test"}, services.DomainRow{Domain: "de-2.example.net", Exact: true}); err != nil {
			t.Errorf("siblings: %v", err)
		}
		if rows, _ := h.Mod.Services.CustomRows(bg, h.Custom("free", "proxier.test")); len(rows) != 1 {
			t.Errorf("free: %+v", rows)
		}
	})

	t.Run("refreshed guarded and covering", func(t *testing.T) {
		h, bg := routingtest.New(t), context.Background()
		h.Servers.Put(1, "nl-1", "nl-1.hosts.proxier.test")
		h.Up.V2fly("foo", "foo.com\nfull:api.proxier.test\n")
		foo, other := h.Upstream("foo"), h.Custom("other", "full:www.proxier.test")
		main := h.List("Main", foo, other)
		h.Exec(`UPDATE routing_snapshots SET suffix = 'foo.com' || char(10) || 'proxier.test', suffix_count = 2 WHERE service_id = ? AND status = 'accepted'`, foo)

		if o := viewOf(t, h, main).Members[0].Owned; strings.Join(o.Suffix, " ") != "foo.com" || strings.Join(o.Exact, " ") != "api.proxier.test" || len(o.Dropped) != 1 || o.Dropped[0].Reason != "guarded" || o.Dropped[0].By != "nl-1" || owner(t, h, main, "www.proxier.test", true) != "other" {
			t.Fatalf("foo: %+v", o)
		}
		if w, err := h.Mod.Lists.Warnings(enCtx(h), main); err != nil || len(w) != 1 || w[0].Kind != "guarded" ||
			w[0].Text != "v2fly:foo has proxier.test, which covers nl-1.hosts.proxier.test (nl-1): left out of what targets get." || len(h.Events("routing.list_refused_server_hostname")) != 0 {
			t.Errorf("warnings: %+v %v", w, err)
		}

		// Covering for provisioning.
		h.Servers.Remove(1)
		sites, exact := h.Custom("my-sites", "proxier.test", "example.com"), h.Custom("exact", "full:nl-5.hosts.proxier.test", "full:de-1.example.net")
		h.List("Main", sites)
		h.List("Parents", exact)
		if got, err := h.Mod.Guard().Covering(bg, []string{"nl-3.hosts.proxier.test", "de-1.example.net", "fi-1.example.org"}); err != nil || len(got) != 2 || got[0].List != "Main" || got[1].List != "Parents" {
			t.Fatalf("covering: %+v %v", got, err)
		}
		h.Exec(`DELETE FROM routing_list_services WHERE service_id = ?`, sites)
		h.Exec(`DELETE FROM routing_list_services WHERE service_id = ?`, foo)
		if got, _ := h.Mod.Lists.Covering(bg, []string{"nl-5.hosts.proxier.test", "x.nl-5.hosts.proxier.test"}); len(got) != 1 || got[0].Service != "exact" || got[0].List != "Parents" {
			t.Errorf("exact covering: %+v", got)
		}
	})
}
