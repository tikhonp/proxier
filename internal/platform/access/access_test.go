package access

import (
	"errors"
	"slices"
	"testing"
)

func check(t *testing.T, ok bool, msg string, args ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(msg, args...)
	}
}

func TestAccessGrantsPresetsAndScopes(t *testing.T) {
	for _, a := range []string{"every_member", ""} {
		_, err := ParseArea(a)
		check(t, errors.Is(err, ErrInvalid), "ParseArea(%q) = %v", a, err)
	}
	_, e1 := ParseLevel(Servers, "own")
	_, e2 := ParseLevel(Activity, "manage")
	l, e3 := ParseLevel(Routing, "view_all")
	check(t, errors.Is(e1, ErrInvalid) && errors.Is(e2, ErrInvalid) && e3 == nil && l == LevelViewAll, "ParseLevel")

	g := Grant{}.With(Subscriptions, LevelViewAll).With(Servers, LevelView)
	for _, c := range []struct {
		area Area
		min  Level
		want bool
	}{
		{Subscriptions, LevelOwn, true}, {Subscriptions, LevelViewAll, true}, {Subscriptions, LevelManageAll, false},
		{Servers, LevelView, true}, {Servers, LevelManage, false}, {Servers, LevelOwn, false},
		{Routing, LevelOwn, false}, {Settings, LevelManage, false}, {EveryMember, LevelNone, true}, {Area("nope"), LevelNone, false},
	} {
		check(t, g.Can(c.area, c.min) == c.want, "Can(%s,%s)", c.area, c.min)
	}
	check(t, (Grant{}).Level(Servers) == LevelNone && (Grant{}).With(Settings, LevelNone) == (Grant{}) && PresetOf(PresetViewer.Grant().With(Settings, LevelNone)) == PresetViewer, "zero/none")

	owner, op, viewer := PresetOwner.Grant(), PresetOperator.Grant(), PresetViewer.Grant()
	for _, a := range Areas() {
		check(t, owner.Level(a) == a.Top(), "owner %s", a)
	}
	editor, from := Grant{}.With(Servers, LevelView).With(Settings, LevelManage), Grant{}.With(Servers, LevelManage)
	check(t, op.Level(Settings) == LevelNone && op.Level(Servers) == LevelManage && op.Level(Routing) == LevelManageAll &&
		viewer.String() == "servers=view,subscriptions=view_all,routing=view_all,routerscripts=view_all,activity=all,settings=none" &&
		PresetOf(op) == PresetOperator && PresetOf(op.With(Servers, LevelView)) == "" &&
		len(Overreach(editor, from, from.With(Settings, LevelManage))) == 0 && len(Overreach(editor, from, from.With(Servers, LevelView))) == 0 &&
		slices.Equal(Overreach(editor, Grant{}, Grant{}.With(Servers, LevelView).With(Routing, LevelOwn)), []Area{Routing}) &&
		slices.Equal(Changes(viewer, viewer.With(Servers, LevelManage).With(Activity, LevelOwn)), []string{"servers: view → manage", "activity: all → own"}) &&
		viewer.Within(Grant{}.With(Servers, LevelView).With(Subscriptions, LevelManageAll)) == Grant{}.With(Servers, LevelView).With(Subscriptions, LevelViewAll), "presets/overreach/within")
	for m, want := range map[string]Area{"servers": Servers, "routerscripts": RouterScripts, "platform": Settings} {
		check(t, AreaOfModule(m) == want, "AreaOfModule(%s)", m)
	}

	const me, other = 7, 9
	for _, c := range []struct {
		level                  Level
		readsOther, writeOther bool
	}{{LevelOwn, false, false}, {LevelViewAll, true, false}, {LevelManageAll, true, true}} {
		s := (Who{Member: me, Grant: Grant{}.With(Routing, c.level)}).Scope(Routing)
		w := s.Writable()
		check(t, s.Reads(me) && s.Writes(me) && s.Reads(other) == c.readsOther && s.Writes(other) == c.writeOther && w.Reads(me) && w.Reads(other) == c.writeOther, "%s scope", c.level)
	}
	vs := (Who{Member: me, Grant: PresetViewer.Grant()}).Scope(Subscriptions)
	check(t, vs.Reads(other) && !vs.Writes(other) && (Who{Member: me}).Scope(Servers) == All &&
		!(Who{Member: me, Grant: Grant{}.With(Activity, LevelOwn)}).Scope(Activity).Reads(other) && !(Scope{}).Reads(0) && !(Scope{}).Writes(0), "scopes")
	for _, c := range []struct {
		s    Scope
		want int64
	}{
		{All, 0}, {Owner(7), 7}, {Scope{}, -1}, {Owner(0), -1},
		{Who{Member: 7, Grant: Grant{}.With(Routing, LevelViewAll)}.Scope(Routing), 0},
		{Who{Member: 7, Grant: Grant{}.With(Routing, LevelViewAll)}.Scope(Routing).Writable(), 7},
	} {
		v, err := c.s.Value()
		check(t, err == nil && v == c.want, "%s: %v %v", c.s, v, err)
	}

	defer func() { check(t, recover() != nil, "With did not panic") }()
	_ = Grant{}.With(Settings, LevelView)
}
