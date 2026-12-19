// Package access is what a member may do: a level in each area
// (docs/processes/platform/members.md). Areas follow the module boundaries,
// and each has its own ladder of levels; a higher level includes the lower
// ones. Strings from forms and the database become an Area or a Level only
// through ParseArea and ParseLevel.
package access

import (
	"database/sql/driver"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
)

type Area string

const (
	Servers       Area = "servers"
	Subscriptions Area = "subscriptions"
	Routing       Area = "routing"
	RouterScripts Area = "routerscripts"
	Activity      Area = "activity"
	Settings      Area = "settings"
	EveryMember   Area = "every_member" // open to every member whatever their grant
)

type Level string

const (
	LevelNone      Level = "none"
	LevelView      Level = "view"
	LevelManage    Level = "manage"
	LevelOwn       Level = "own"
	LevelViewAll   Level = "view_all"
	LevelManageAll Level = "manage_all"
	LevelAll       Level = "all"
)

var ladders = []struct {
	area   Area
	levels []Level
}{
	{Servers, []Level{LevelNone, LevelView, LevelManage}},
	{Subscriptions, []Level{LevelNone, LevelOwn, LevelViewAll, LevelManageAll}},
	{Routing, []Level{LevelNone, LevelOwn, LevelViewAll, LevelManageAll}},
	{RouterScripts, []Level{LevelNone, LevelOwn, LevelViewAll, LevelManageAll}},
	{Activity, []Level{LevelNone, LevelOwn, LevelAll}},
	{Settings, []Level{LevelNone, LevelManage}},
}

const areaCount = 6

func Areas() []Area {
	out := make([]Area, len(ladders))
	for i, l := range ladders {
		out[i] = l.area
	}
	return out
}

func (a Area) index() int {
	for i, l := range ladders {
		if l.area == a {
			return i
		}
	}
	return -1
}

func (a Area) Valid() bool { return a.index() >= 0 }

func (a Area) Levels() []Level {
	if i := a.index(); i >= 0 {
		return slices.Clone(ladders[i].levels)
	}
	return nil
}

func (a Area) rank(l Level) int {
	if i := a.index(); i >= 0 {
		return slices.Index(ladders[i].levels, l)
	}
	return -1
}

func (a Area) Top() Level       { ls := ladders[a.index()].levels; return ls[len(ls)-1] }
func (a Area) ViewLevel() Level { return ladders[a.index()].levels[1] }

func (a Area) ManageLevel() Level {
	switch a {
	case Servers, Settings:
		return LevelManage
	case Subscriptions, Routing, RouterScripts:
		return LevelOwn
	}
	return a.Top()
}

func AreaOfModule(module string) Area {
	if a := Area(module); a.Valid() {
		return a
	}
	return Settings
}

var ErrInvalid = errors.New("access: invalid")

func ParseArea(s string) (Area, error) {
	if a := Area(s); a.Valid() {
		return a, nil
	}
	return "", fmt.Errorf("%w area %q", ErrInvalid, s)
}

func ParseLevel(a Area, s string) (Level, error) {
	if a.rank(Level(s)) < 0 {
		return "", fmt.Errorf("%w level %q for %s", ErrInvalid, s, a)
	}
	return Level(s), nil
}

// Grant is a member's level in every area. The zero Grant is none everywhere.
type Grant struct{ levels [areaCount]Level }

func (g Grant) Level(a Area) Level {
	i := a.index()
	if i < 0 || g.levels[i] == "" {
		return LevelNone
	}
	return g.levels[i]
}

func (g Grant) With(a Area, l Level) Grant {
	if a.rank(l) < 0 {
		panic(fmt.Sprintf("access: %q is not a level of %s", l, a))
	}
	if l == LevelNone {
		l = ""
	}
	g.levels[a.index()] = l
	return g
}

func (g Grant) Can(a Area, min Level) bool {
	if a == EveryMember {
		return true
	}
	need := a.rank(min)
	return need >= 0 && a.rank(g.Level(a)) >= need
}

func (g Grant) Sees(a Area) bool {
	return a == EveryMember || a.Valid() && g.Can(a, a.ViewLevel())
}

func (g Grant) Reaches(a Area, l Level) bool {
	if l == "" || a == EveryMember {
		return g.Sees(a)
	}
	return g.Can(a, l)
}

func (g Grant) Within(limit Grant) Grant {
	for _, a := range Areas() {
		if a.rank(limit.Level(a)) < a.rank(g.Level(a)) {
			g = g.With(a, limit.Level(a))
		}
	}
	return g
}

func Overreach(by, from, to Grant) []Area {
	var out []Area
	for _, a := range Areas() {
		t := a.rank(to.Level(a))
		if t > a.rank(from.Level(a)) && t > a.rank(by.Level(a)) {
			out = append(out, a)
		}
	}
	return out
}

func (g Grant) String() string {
	parts := make([]string, 0, areaCount)
	for _, a := range Areas() {
		parts = append(parts, string(a)+"="+string(g.Level(a)))
	}
	return strings.Join(parts, ",")
}

func Changes(from, to Grant) []string {
	var out []string
	for _, a := range Areas() {
		if f, t := from.Level(a), to.Level(a); f != t {
			out = append(out, string(a)+": "+string(f)+" → "+string(t))
		}
	}
	return out
}

type Preset string

const (
	PresetOwner    Preset = "owner"
	PresetOperator Preset = "operator"
	PresetViewer   Preset = "viewer"
)

func Presets() []Preset { return []Preset{PresetOwner, PresetOperator, PresetViewer} }

var presetGrants = map[Preset]Grant{
	PresetOwner:    {levels: [areaCount]Level{LevelManage, LevelManageAll, LevelManageAll, LevelManageAll, LevelAll, LevelManage}},
	PresetOperator: {levels: [areaCount]Level{LevelManage, LevelManageAll, LevelManageAll, LevelManageAll, LevelAll, ""}},
	PresetViewer:   {levels: [areaCount]Level{LevelView, LevelViewAll, LevelViewAll, LevelViewAll, LevelAll, ""}},
}

func (p Preset) Grant() Grant { return presetGrants[p] }

func PresetOf(g Grant) Preset {
	for _, p := range Presets() {
		if presetGrants[p] == g {
			return p
		}
	}
	return ""
}

type Who struct {
	Member int64
	Grant  Grant
}

func (w Who) Scope(a Area) Scope {
	s := Owner(w.Member)
	switch l := w.Grant.Level(a); {
	case l == LevelViewAll:
		s.readsAll = true
	case l == LevelManageAll, l == LevelAll, a == Servers, a == Settings:
		return All
	}
	return s
}

type Scope struct {
	member              int64
	readsAll, writesAll bool
}

var All = Scope{readsAll: true, writesAll: true}

func Owner(member int64) Scope          { return Scope{member: member} }
func (s Scope) Member() (int64, bool)   { return s.member, !s.readsAll }
func (s Scope) Reads(owner int64) bool  { return s.readsAll || s.member != 0 && owner == s.member }
func (s Scope) Writes(owner int64) bool { return s.writesAll || s.member != 0 && owner == s.member }
func (s Scope) Writable() Scope {
	return Scope{member: s.member, readsAll: s.writesAll, writesAll: s.writesAll}
}

func (s Scope) Value() (driver.Value, error) {
	if s.readsAll {
		return int64(0), nil
	}
	if s.member == 0 {
		return int64(-1), nil
	}
	return s.member, nil
}

func (s Scope) String() string {
	switch {
	case s.readsAll && s.writesAll:
		return "all"
	case s.readsAll:
		return "read all, owner:" + strconv.FormatInt(s.member, 10)
	}
	return "owner:" + strconv.FormatInt(s.member, 10)
}

type ForbiddenError struct{ Area Area }

func (e *ForbiddenError) Error() string   { return "access: " + string(e.Area) + " doesn't reach this" }
func (e *ForbiddenError) StatusCode() int { return 403 }
func Forbidden(area Area) error           { return &ForbiddenError{Area: area} }
