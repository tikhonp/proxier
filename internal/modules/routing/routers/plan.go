package routers

import (
	"cmp"
	"slices"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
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
		if d.Comment == "" {
			st.Untagged++
		} else if !strings.HasPrefix(d.Comment, routeros.InfraPrefix) {
			if st.Tags[d.Comment] == nil {
				st.Tags[d.Comment] = &TagState{}
			}
			st.Tags[d.Comment].DNS = append(st.Tags[d.Comment].DNS, d)
		}
	}
	for _, e := range list {
		if e.Comment == "" {
			st.Untagged++
		} else if strings.HasPrefix(e.Comment, routeros.InfraPrefix) {
			st.Pins[e.Address] = e.Comment
		} else if t := st.Tags[e.Comment]; t != nil {
			t.List = append(t.List, e.Address)
		}
	}
	return st
}

func Matches(t *TagState, want []routeros.Entry, n routeros.Names) bool {
	if t == nil {
		return len(want) == 0
	}
	if len(t.DNS) != len(want) || len(t.List) != len(want) || !fwdOK(t.DNS, n.Forwarder) || routeros.EntriesHash(dnsEntries(t.DNS)) != routeros.EntriesHash(want) {
		return false
	}
	got, need := slices.Clone(t.List), store.Map(want, func(e routeros.Entry) string { return e.Name })
	slices.Sort(got)
	slices.Sort(need)
	return slices.Equal(got, need)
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
		es := slices.Concat(
			store.Map(o.Suffix, func(n string) routeros.Entry { return routeros.Entry{Name: n} }),
			store.Map(o.Exact, func(n string) routeros.Entry { return routeros.Entry{Name: n, Exact: true} }),
		)
		out[i] = Want{Tag: m.Service.Tag, ServiceID: m.Service.ID, Selector: store.Pick(m.Service.Source == selector.Custom, "custom", m.Service.Selector), Position: m.Position, Entries: es}
	}
	return out
}

func MakePlan(want []Want, st State, applied map[string]Applied, x Extra) (out []TagPlan) {
	desired := map[string]bool{}
	if !x.RemoveAll {
		for i, w := range want {
			desired[w.Tag] = true
			t, app := st.Tags[w.Tag], applied[w.Tag]
			_, was := applied[w.Tag]
			p := TagPlan{Tag: w.Tag, Service: w.Selector, Want: len(w.Entries), Have: t.Entries(), Entries: w.Entries, pos: i}
			switch {
			case len(w.Entries) == 0:
				p.Action, p.Why = store.Pick(!t.empty(), Remove, store.Pick(was, Forget, Unchanged)), store.Pick(!t.empty(), WhyOwnsNothing, "")
			case Matches(t, w.Entries, st.Names):
				p.Action = store.Pick(was && app.Hash == routeros.EntriesHash(w.Entries), Unchanged, Record)
			default:
				p.Action, p.Why = Update, store.Pick(t.empty() && !was, WhyNew, store.Pick(was && app.Hash == routeros.EntriesHash(w.Entries), WhyDrift, WhyChanged))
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
	for tag, t := range st.Tags {
		if desired[tag] {
			continue
		}
		_, was := applied[tag]
		p := TagPlan{Tag: tag, Want: -1, Have: t.Entries(), pos: len(want)}
		switch {
		case !t.empty() && (was || slices.Contains(x.Remove, tag)):
			p.Action, p.Why = Remove, store.Pick(was, WhyLeftList, WhyAsked)
		case !t.empty():
			p.Action, p.Why = Unmanaged, WhyNeverInstalled
		case was:
			p.Action = Forget
		default:
			continue
		}
		out = append(out, p)
	}
	for tag := range applied {
		if !desired[tag] && st.Tags[tag] == nil {
			out = append(out, TagPlan{Tag: tag, Want: -1, Action: Forget, pos: len(want)})
		}
	}
	rank := func(p TagPlan) int {
		return store.Pick(p.Action == Update, store.Pick(p.Gains, 0, 1), store.Pick(p.Action == Remove, 2, 3))
	}
	slices.SortStableFunc(out, func(a, b TagPlan) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), store.Pick(rank(a) == 2 || a.pos == b.pos, strings.Compare(a.Tag, b.Tag), cmp.Compare(a.pos, b.pos)))
	})
	return out
}

func Blocks(plan []TagPlan) (out []routeros.Block) {
	for _, p := range plan {
		if p.Pushes() {
			out = append(out, routeros.Block{Tag: p.Tag, Remove: p.Action == Remove, Entries: p.Entries})
		}
	}
	return out
}

func Count(plan []TagPlan) (added, updated, removed, unchanged, recorded int) {
	for _, p := range plan {
		switch {
		case p.Action == Update && p.Why == WhyNew:
			added++
		case p.Action == Update:
			updated++
		case p.Action == Remove:
			removed++
		case p.Action == Unchanged:
			unchanged++
		case p.Action == Record:
			recorded++
		}
	}
	return
}
