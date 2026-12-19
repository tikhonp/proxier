package access

import (
	"errors"
	"slices"
	"testing"
)

func TestParseAndGrantLadder(t *testing.T) {
	for _, a := range []string{"every_member", ""} {
		if _, err := ParseArea(a); !errors.Is(err, ErrInvalid) {
			t.Errorf("ParseArea(%q) = %v", a, err)
		}
	}
	if _, err := ParseLevel(Servers, "own"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("servers own: %v", err)
	}
	if _, err := ParseLevel(Activity, "manage"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("activity manage: %v", err)
	}
	if l, err := ParseLevel(Routing, "view_all"); err != nil || l != LevelViewAll {
		t.Fatalf("routing view_all: %v %v", l, err)
	}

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
		if got := g.Can(c.area, c.min); got != c.want {
			t.Errorf("Can(%s, %s) = %v, want %v", c.area, c.min, got, c.want)
		}
	}
	if (Grant{}).Level(Servers) != LevelNone || (Grant{}).With(Settings, LevelNone) != (Grant{}) ||
		PresetOf(PresetViewer.Grant().With(Settings, LevelNone)) != PresetViewer {
		t.Fatal("zero/none grant equality failed")
	}

	defer func() {
		if recover() == nil {
			t.Fatal("With did not panic on invalid level")
		}
	}()
	_ = Grant{}.With(Settings, LevelView)
}

func TestPresetsOverreachChangesAndWithin(t *testing.T) {
	owner, op, viewer := PresetOwner.Grant(), PresetOperator.Grant(), PresetViewer.Grant()
	for _, a := range Areas() {
		if owner.Level(a) != a.Top() {
			t.Errorf("owner %s = %s", a, owner.Level(a))
		}
	}
	if op.Level(Settings) != LevelNone || op.Level(Servers) != LevelManage || op.Level(Routing) != LevelManageAll ||
		viewer.String() != "servers=view,subscriptions=view_all,routing=view_all,routerscripts=view_all,activity=all,settings=none" ||
		PresetOf(op) != PresetOperator || PresetOf(op.With(Servers, LevelView)) != "" {
		t.Fatalf("presets: op=%s viewer=%s", op, viewer)
	}

	editor := Grant{}.With(Servers, LevelView).With(Settings, LevelManage)
	from := Grant{}.With(Servers, LevelManage)
	if len(Overreach(editor, from, from.With(Settings, LevelManage))) != 0 ||
		len(Overreach(editor, from, from.With(Servers, LevelView))) != 0 ||
		!slices.Equal(Overreach(editor, Grant{}, Grant{}.With(Servers, LevelView).With(Routing, LevelOwn)), []Area{Routing}) {
		t.Fatal("Overreach mismatch")
	}
	if got := Changes(viewer, viewer.With(Servers, LevelManage).With(Activity, LevelOwn)); !slices.Equal(got, []string{"servers: view → manage", "activity: all → own"}) {
		t.Fatalf("Changes = %v", got)
	}
	if got := viewer.Within(Grant{}.With(Servers, LevelView).With(Subscriptions, LevelManageAll)); got != (Grant{}.With(Servers, LevelView).With(Subscriptions, LevelViewAll)) {
		t.Fatalf("Within = %s", got)
	}
	for m, want := range map[string]Area{"servers": Servers, "routerscripts": RouterScripts, "platform": Settings} {
		if AreaOfModule(m) != want {
			t.Errorf("AreaOfModule(%s) = %s", m, AreaOfModule(m))
		}
	}
}

func TestScopesAndSQLValue(t *testing.T) {
	const me, other = 7, 9
	for _, c := range []struct {
		level                  Level
		readsOther, writeOther bool
	}{
		{LevelOwn, false, false}, {LevelViewAll, true, false}, {LevelManageAll, true, true},
	} {
		s := (Who{Member: me, Grant: Grant{}.With(Routing, c.level)}).Scope(Routing)
		w := s.Writable()
		if !s.Reads(me) || !s.Writes(me) || s.Reads(other) != c.readsOther || s.Writes(other) != c.writeOther ||
			!w.Reads(me) || w.Reads(other) != c.writeOther {
			t.Errorf("%s: scope mismatch", c.level)
		}
	}
	if s := (Who{Member: me, Grant: PresetViewer.Grant()}).Scope(Subscriptions); !s.Reads(other) || s.Writes(other) {
		t.Error("viewer subscriptions scope")
	}
	if (Who{Member: me}).Scope(Servers) != All || (Who{Member: me, Grant: Grant{}.With(Activity, LevelOwn)}).Scope(Activity).Reads(other) {
		t.Error("servers/activity scope")
	}
	for _, c := range []struct {
		s    Scope
		want int64
	}{
		{All, 0}, {Owner(7), 7}, {Scope{}, -1}, {Owner(0), -1},
		{Who{Member: 7, Grant: Grant{}.With(Routing, LevelViewAll)}.Scope(Routing), 0},
		{Who{Member: 7, Grant: Grant{}.With(Routing, LevelViewAll)}.Scope(Routing).Writable(), 7},
	} {
		if v, err := c.s.Value(); err != nil || v != c.want {
			t.Errorf("%s: %v %v, want %d", c.s, v, err, c.want)
		}
	}
	if (Scope{}).Reads(0) || (Scope{}).Writes(0) {
		t.Error("zero Scope reaches member 0")
	}
}
