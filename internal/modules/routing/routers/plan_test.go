package routers

import (
	"slices"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
)

func sfx(names ...string) []routeros.Entry {
	return store.Map(names, func(x string) routeros.Entry { return routeros.Entry{Name: x} })
}

func fakeState(tags map[string][]routeros.Entry) State {
	var dns []routeros.DNSEntry
	var list []routeros.ListEntry
	for tag, es := range tags {
		for _, e := range es {
			dns = append(dns, routeros.DNSEntry{Comment: tag, Name: e.Name, Type: "FWD", ForwardTo: routeros.Defaults.Forwarder, Subdomain: !e.Exact})
			list = append(list, routeros.ListEntry{Comment: tag, Address: e.Name})
		}
	}
	list = append(list, routeros.ListEntry{Comment: "mtvpn:doh", Address: "dns.google"}, routeros.ListEntry{Comment: "telegram-cidr", Address: "91.108.4.0/22"})
	return Interpret(dns, list, routeros.Defaults, time.Now())
}

func appHash(e []routeros.Entry) Applied { return Applied{Hash: routeros.EntriesHash(e)} }

func byTag(plan []TagPlan) map[string]TagPlan {
	m := make(map[string]TagPlan, len(plan))
	for _, p := range plan {
		m[p.Tag] = p
	}
	return m
}

func TestPlanMatchesAndOrder(t *testing.T) {
	want := []Want{
		{Tag: "a", Entries: sfx("a.com")}, {Tag: "b", Entries: sfx("b.com")}, {Tag: "c", Entries: sfx("c.com")},
		{Tag: "d", Entries: sfx("d-new.com")}, {Tag: "e", Entries: sfx("e.com")}, {Tag: "h"}, {Tag: "j"}, {Tag: "k"},
	}
	st := fakeState(map[string][]routeros.Entry{
		"a": sfx("a.com"), "b": sfx("b.com"), "d": sfx("d-old.com"), "f": sfx("f.com"), "g": sfx("g.com"), "h": sfx("h.com"), "x": sfx("x.com"),
	})
	app := map[string]Applied{
		"a": appHash(sfx("a.com")), "d": appHash(sfx("d-old.com")), "e": appHash(sfx("e.com")),
		"f": appHash(sfx("f.com")), "i": appHash(sfx("i.com")), "j": appHash(sfx("j.com")),
	}
	plan := MakePlan(want, st, app, Extra{Remove: []string{"x"}})
	got := byTag(plan)
	for tag, w := range map[string][2]string{
		"a": {Unchanged, ""}, "b": {Record, ""}, "c": {Update, WhyNew}, "d": {Update, WhyChanged},
		"e": {Update, WhyDrift}, "f": {Remove, WhyLeftList}, "g": {Unmanaged, WhyNeverInstalled},
		"h": {Remove, WhyOwnsNothing}, "i": {Forget, ""}, "j": {Forget, ""}, "k": {Unchanged, ""}, "x": {Remove, WhyAsked},
	} {
		if p, ok := got[tag]; !ok || p.Action != w[0] || p.Why != w[1] {
			t.Errorf("%s: %+v, want %v", tag, p, w)
		}
	}
	if len(got) != 12 || got["g"].Want != -1 || got["g"].Have != 1 || got["c"].Want != 1 || got["c"].Have != 0 || got["telegram-cidr"].Tag != "" {
		t.Fatalf("plan counts/telegram-cidr: %+v", got)
	}
	all := byTag(MakePlan(want, st, app, Extra{RemoveAll: true}))
	for tag, act := range map[string]string{"a": Remove, "d": Remove, "f": Remove, "b": Unmanaged, "g": Unmanaged, "h": Unmanaged, "x": Unmanaged, "e": Forget, "i": Forget} {
		if all[tag].Action != act {
			t.Errorf("RemoveAll %s = %s, want %s", tag, all[tag].Action, act)
		}
	}
	blocks := store.Map(Blocks(plan), func(b routeros.Block) string { return b.Tag })
	slices.Sort(blocks)
	if !slices.Equal(blocks, []string{"c", "d", "e", "f", "h", "x"}) {
		t.Fatalf("blocks: %v", blocks)
	}

	// Strict Matches + push order.
	mWant := []routeros.Entry{{Name: "a.com"}, {Name: "api.b.com", Exact: true}}
	good := func() *TagState {
		return &TagState{
			DNS:  []routeros.DNSEntry{{Comment: "t", Name: "a.com", Type: "FWD", ForwardTo: "vpn-doh", Subdomain: true}, {Comment: "t", Name: "api.b.com", Type: "FWD", ForwardTo: "vpn-doh"}},
			List: []string{"a.com", "api.b.com"},
		}
	}
	if !Matches(good(), mWant, routeros.Defaults) || !Matches(nil, nil, routeros.Defaults) || Matches(nil, mWant, routeros.Defaults) {
		t.Fatal("baseline Matches failed")
	}
	for what, spoil := range map[string]func(*TagState){
		"forward-to": func(s *TagState) { s.DNS[0].ForwardTo = "8.8.8.8" }, "type": func(s *TagState) { s.DNS[1].Type = "A" },
		"match-subdomain": func(s *TagState) { s.DNS[1].Subdomain = true }, "missing list": func(s *TagState) { s.List = s.List[:1] },
		"wrong list": func(s *TagState) { s.List[1] = "b.com" }, "dup dns": func(s *TagState) { s.DNS = append(s.DNS, s.DNS[0]) },
		"dup list": func(s *TagState) { s.List = append(s.List, "a.com") }, "missing dns": func(s *TagState) { s.DNS = s.DNS[:1] },
	} {
		s := good()
		spoil(s)
		if Matches(s, mWant, routeros.Defaults) {
			t.Errorf("%s matched", what)
		}
	}
	order := store.Map(MakePlan(
		[]Want{{Tag: "anthropic", Position: 1, Entries: sfx("anthropic.com")}, {Tag: "mine", Position: 2, Entries: sfx("claude.ai", "mine.org")}, {Tag: "zeta", Position: 3, Entries: sfx("zeta.com")}, {Tag: "same", Position: 4, Entries: sfx("same.com")}},
		fakeState(map[string][]routeros.Entry{"anthropic": sfx("anthropic.com", "claude.ai"), "mine": sfx("mine.org"), "same": sfx("same.com"), "old": sfx("old.com"), "older": sfx("older.com")}),
		map[string]Applied{"anthropic": appHash(sfx("anthropic.com", "claude.ai")), "mine": appHash(sfx("mine.org")), "same": appHash(sfx("same.com")), "old": appHash(sfx("old.com")), "older": appHash(sfx("older.com"))},
		Extra{},
	), func(p TagPlan) string { return p.Tag + ":" + p.Action })
	if !slices.Equal(order, []string{"mine:update", "zeta:update", "anthropic:update", "old:remove", "older:remove", "same:unchanged"}) {
		t.Fatalf("order: %v", order)
	}
}
