package routers

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
)

type State struct {
	Tags     map[string]*TagState
	Untagged int
	Pins     map[string]string
	ReadAt   time.Time
	Names    routeros.Names
	DNSTook  time.Duration
}

type TagState struct {
	DNS  []routeros.DNSEntry
	List []string
}

func (t *TagState) Entries() int {
	if t == nil {
		return 0
	}
	return len(t.DNS)
}

func (t *TagState) empty() bool { return t == nil || len(t.DNS)+len(t.List) == 0 }

func Interpret(dns []routeros.DNSEntry, list []routeros.ListEntry, n routeros.Names, at time.Time) State {
	st := State{Tags: map[string]*TagState{}, Pins: map[string]string{}, ReadAt: at, Names: n}
	for _, d := range dns {
		switch {
		case d.Comment == "":
			st.Untagged++
		case !strings.HasPrefix(d.Comment, routeros.InfraPrefix):
			if st.Tags[d.Comment] == nil {
				st.Tags[d.Comment] = &TagState{}
			}
			st.Tags[d.Comment].DNS = append(st.Tags[d.Comment].DNS, d)
		}
	}
	for _, e := range list {
		switch {
		case e.Comment == "":
			st.Untagged++
		case strings.HasPrefix(e.Comment, routeros.InfraPrefix):
			st.Pins[e.Address] = e.Comment
		default:
			if t := st.Tags[e.Comment]; t != nil {
				t.List = append(t.List, e.Address)
			}
		}
	}
	return st
}

func Matches(t *TagState, want []routeros.Entry, n routeros.Names) bool {
	if t == nil {
		return len(want) == 0
	}
	if len(t.DNS) != len(want) || len(t.List) != len(want) {
		return false
	}
	type key struct {
		name string
		sub  bool
	}
	need, names := map[key]int{}, map[string]int{}
	for _, e := range want {
		need[key{e.Name, !e.Exact}]++
		names[e.Name]++
	}
	for _, d := range t.DNS {
		k := key{d.Name, d.Subdomain}
		if d.Type != "FWD" || d.ForwardTo != n.Forwarder || need[k] == 0 {
			return false
		}
		need[k]--
	}
	for _, a := range t.List {
		if names[a] == 0 {
			return false
		}
		names[a]--
	}
	return true
}

type Want struct {
	Tag, Selector string
	ServiceID     int64
	Position      int
	Entries       []routeros.Entry
}
type Applied struct {
	Hash          string
	Suffix, Exact int
	At            time.Time
}
type Extra struct {
	Remove    []string
	RemoveAll bool
}

const (
	Unchanged = "unchanged"
	Record    = "record"
	Update    = "update"
	Remove    = "remove"
	Unmanaged = "unmanaged"
	Forget    = "forget"

	WhyNew            = "new"
	WhyChanged        = "changed"
	WhyDrift          = "drift"
	WhyLeftList       = "left-list"
	WhyOwnsNothing    = "owns-nothing"
	WhyNeverInstalled = "never-installed"
	WhyAsked          = "asked"
)

type TagPlan struct {
	Tag     string           `json:"tag"`
	Service string           `json:"service"`
	Want    int              `json:"want"`
	Have    int              `json:"have"`
	Action  string           `json:"action"`
	Why     string           `json:"why,omitempty"`
	Gains   bool             `json:"gains,omitempty"`
	Entries []routeros.Entry `json:"-"`
	pos     int
}

func (p TagPlan) Pushes() bool { return p.Action == Update || p.Action == Remove }

func Desired(v lists.View) []Want {
	out := make([]Want, len(v.Members))
	for i, m := range v.Members {
		o := v.Result.Services[i]
		w := Want{Tag: m.Service.Tag, ServiceID: m.Service.ID, Selector: m.Service.Selector, Position: m.Position}
		if m.Service.Source == selector.Custom {
			w.Selector = "custom"
		}
		for _, n := range o.Suffix {
			w.Entries = append(w.Entries, routeros.Entry{Name: n})
		}
		for _, n := range o.Exact {
			w.Entries = append(w.Entries, routeros.Entry{Name: n, Exact: true})
		}
		out[i] = w
	}
	return out
}

func MakePlan(want []Want, st State, applied map[string]Applied, x Extra) []TagPlan {
	desired, out := map[string]bool{}, []TagPlan(nil)
	if !x.RemoveAll {
		for i, w := range want {
			desired[w.Tag] = true
			t := st.Tags[w.Tag]
			app, was := applied[w.Tag]
			p := TagPlan{Tag: w.Tag, Service: w.Selector, Want: len(w.Entries), Have: t.Entries(), Entries: w.Entries, pos: i}
			switch {
			case len(w.Entries) == 0:
				switch {
				case !t.empty():
					p.Action, p.Why = Remove, WhyOwnsNothing
				case was:
					p.Action = Forget
				default:
					p.Action = Unchanged
				}
			case Matches(t, w.Entries, st.Names):
				p.Action = Record
				if was && app.Hash == routeros.EntriesHash(w.Entries) {
					p.Action = Unchanged
				}
			default:
				p.Action, p.Why = Update, WhyChanged
				if t.empty() && !was {
					p.Why = WhyNew
				} else if was && app.Hash == routeros.EntriesHash(w.Entries) {
					p.Why = WhyDrift
				}
				have := map[string]bool{}
				if t != nil {
					for _, d := range t.DNS {
						have[d.Name] = true
					}
				}
				p.Gains = slices.ContainsFunc(w.Entries, func(e routeros.Entry) bool { return !have[e.Name] })
			}
			out = append(out, p)
		}
	}
	others := map[string]bool{}
	for tag := range st.Tags {
		others[tag] = true
	}
	for tag := range applied {
		others[tag] = true
	}
	for tag := range others {
		if desired[tag] {
			continue
		}
		t := st.Tags[tag]
		_, was := applied[tag]
		p := TagPlan{Tag: tag, Want: -1, Have: t.Entries(), pos: len(want)}
		switch {
		case !t.empty() && (was || slices.Contains(x.Remove, tag)):
			p.Action, p.Why = Remove, WhyLeftList
			if !was {
				p.Why = WhyAsked
			}
		case !t.empty():
			p.Action, p.Why = Unmanaged, WhyNeverInstalled
		case was:
			p.Action = Forget
		default:
			continue
		}
		out = append(out, p)
	}
	rank := func(p TagPlan) int {
		switch {
		case p.Action == Update && p.Gains:
			return 0
		case p.Action == Update:
			return 1
		case p.Action == Remove:
			return 2
		}
		return 3
	}
	slices.SortStableFunc(out, func(a, b TagPlan) int {
		if c := cmp.Compare(rank(a), rank(b)); c != 0 {
			return c
		}
		if rank(a) == 2 || a.pos == b.pos {
			return strings.Compare(a.Tag, b.Tag)
		}
		return cmp.Compare(a.pos, b.pos)
	})
	return out
}

func Blocks(plan []TagPlan) []routeros.Block {
	var out []routeros.Block
	for _, p := range plan {
		if p.Pushes() {
			out = append(out, routeros.Block{Tag: p.Tag, Remove: p.Action == Remove, Entries: p.Entries})
		}
	}
	return out
}

func Count(plan []TagPlan) (added, updated, removed, unchanged, recorded int) {
	for _, p := range plan {
		switch p.Action {
		case Update:
			if p.Why == WhyNew {
				added++
			} else {
				updated++
			}
		case Remove:
			removed++
		case Unchanged:
			unchanged++
		case Record:
			recorded++
		}
	}
	return
}
