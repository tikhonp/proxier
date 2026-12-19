// Package access defines per-area member permission ladders, grants, and scopes.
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
type Level string
type Preset string

const (
	Servers        Area   = "servers"
	Subscriptions  Area   = "subscriptions"
	Routing        Area   = "routing"
	RouterScripts  Area   = "routerscripts"
	Activity       Area   = "activity"
	Settings       Area   = "settings"
	EveryMember    Area   = "every_member"
	areaCount             = 6
	LevelNone      Level  = "none"
	LevelView      Level  = "view"
	LevelManage    Level  = "manage"
	LevelOwn       Level  = "own"
	LevelViewAll   Level  = "view_all"
	LevelManageAll Level  = "manage_all"
	LevelAll       Level  = "all"
	PresetOwner    Preset = "owner"
	PresetOperator Preset = "operator"
	PresetViewer   Preset = "viewer"
)

var (
	areas   = []Area{Servers, Subscriptions, Routing, RouterScripts, Activity, Settings}
	ladders = [areaCount][]Level{
		{LevelNone, LevelView, LevelManage},
		{LevelNone, LevelOwn, LevelViewAll, LevelManageAll},
		{LevelNone, LevelOwn, LevelViewAll, LevelManageAll},
		{LevelNone, LevelOwn, LevelViewAll, LevelManageAll},
		{LevelNone, LevelOwn, LevelAll},
		{LevelNone, LevelManage},
	}
	presetGrants = map[Preset]Grant{
		PresetOwner:    {levels: [areaCount]Level{LevelManage, LevelManageAll, LevelManageAll, LevelManageAll, LevelAll, LevelManage}},
		PresetOperator: {levels: [areaCount]Level{LevelManage, LevelManageAll, LevelManageAll, LevelManageAll, LevelAll, ""}},
		PresetViewer:   {levels: [areaCount]Level{LevelView, LevelViewAll, LevelViewAll, LevelViewAll, LevelAll, ""}},
	}
	All        = Scope{readsAll: true, writesAll: true}
	ErrInvalid = errors.New("access: invalid")
)

func Areas() []Area             { return slices.Clone(areas) }
func Presets() []Preset         { return []Preset{PresetOwner, PresetOperator, PresetViewer} }
func (a Area) index() int       { return slices.Index(areas, a) }
func (a Area) Valid() bool      { return a.index() >= 0 }
func (a Area) Top() Level       { ls := ladders[a.index()]; return ls[len(ls)-1] }
func (a Area) ViewLevel() Level { return ladders[a.index()][1] }
func (a Area) Levels() []Level {
	if i := a.index(); i >= 0 {
		return slices.Clone(ladders[i])
	}
	return nil
}
func (a Area) rank(l Level) int {
	if i := a.index(); i >= 0 {
		return slices.Index(ladders[i], l)
	}
	return -1
}
func (a Area) ManageLevel() Level {
	if a == Subscriptions || a == Routing || a == RouterScripts {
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

type Grant struct{ levels [areaCount]Level }

func (g Grant) Level(a Area) Level {
	if i := a.index(); i >= 0 && g.levels[i] != "" {
		return g.levels[i]
	}
	return LevelNone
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
func (g Grant) Sees(a Area) bool { return a == EveryMember || a.Valid() && g.Can(a, a.ViewLevel()) }
func (g Grant) Reaches(a Area, l Level) bool {
	if l == "" || a == EveryMember {
		return g.Sees(a)
	}
	return g.Can(a, l)
}
func (g Grant) Within(limit Grant) Grant {
	for _, a := range areas {
		if a.rank(limit.Level(a)) < a.rank(g.Level(a)) {
			g = g.With(a, limit.Level(a))
		}
	}
	return g
}
func Overreach(by, from, to Grant) (out []Area) {
	for _, a := range areas {
		if t := a.rank(to.Level(a)); t > a.rank(from.Level(a)) && t > a.rank(by.Level(a)) {
			out = append(out, a)
		}
	}
	return out
}
func (g Grant) String() string {
	parts := make([]string, areaCount)
	for i, a := range areas {
		parts[i] = string(a) + "=" + string(g.Level(a))
	}
	return strings.Join(parts, ",")
}
func Changes(from, to Grant) (out []string) {
	for _, a := range areas {
		if f, t := from.Level(a), to.Level(a); f != t {
			out = append(out, string(a)+": "+string(f)+" → "+string(t))
		}
	}
	return out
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
