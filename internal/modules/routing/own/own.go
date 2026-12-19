// Package own computes pure routing-list ownership (ADR 0013), server-hostname guarding,
// and coverage hints.
package own

import (
	"slices"
	"strings"

	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
)

type Member struct {
	ServiceID int64
	Tag       string
	Set       snapshot.Set
}

type Server struct {
	Name      string
	Hostnames []string
}

const (
	ReasonCovered = "covered"
	ReasonOwned   = "owned"
	ReasonGuarded = "guarded"
	ReasonPinned  = "pinned"
)

type Drop struct {
	Name, Reason, By, Via string
	Exact                 bool
}

type Owned struct {
	ServiceID     int64
	Tag           string
	Suffix, Exact []string
	Total         int
	Dropped       []Drop
}

func (o Owned) Count() int { return len(o.Suffix) + len(o.Exact) }

type Result struct {
	Services []Owned
}

func (r Result) Count() int {
	n := 0
	for _, o := range r.Services {
		n += o.Count()
	}
	return n
}

type Move struct {
	Name, From, To string
	Exact          bool
}

type Cover struct {
	Tag, Via string
	Exact    bool
}

func cmpName(aName string, aExact bool, bName string, bExact bool) int {
	if c := strings.Compare(aName, bName); c != 0 {
		return c
	}
	if aExact == bExact {
		return 0
	}
	if aExact {
		return 1
	}
	return -1
}

func Covering(name string, exact bool, servers []Server) (server, hostname string, ok bool) {
	for _, s := range servers {
		for _, h := range s.Hostnames {
			if h == name || (!exact && domain.Covers(name, h)) {
				return s.Name, h, true
			}
		}
	}
	return "", "", false
}

func Compute(members []Member, servers []Server, exclude map[string]string) Result {
	type entry struct{ suffix, exact []string }
	kept := make([]entry, len(members))
	res := Result{Services: make([]Owned, len(members))}
	suffixAt := map[string][]int{}
	for i, m := range members {
		o := Owned{ServiceID: m.ServiceID, Tag: m.Tag, Total: m.Set.Count()}
		take := func(names []string, exact bool) []string {
			var out []string
			for _, n := range names {
				if why, ok := exclude[n]; ok {
					o.Dropped = append(o.Dropped, Drop{Name: n, Exact: exact, Reason: ReasonPinned, Via: why})
					continue
				}
				if srv, host, ok := Covering(n, exact, servers); ok {
					o.Dropped = append(o.Dropped, Drop{Name: n, Exact: exact, Reason: ReasonGuarded, By: srv, Via: host})
					continue
				}
				out = append(out, n)
			}
			return out
		}
		kept[i] = entry{suffix: take(m.Set.Suffix, false), exact: take(m.Set.Exact, true)}
		for _, n := range kept[i].suffix {
			suffixAt[n] = append(suffixAt[n], i)
		}
		res.Services[i] = o
	}
	other := func(name string, i int) (int, bool) {
		for _, j := range suffixAt[name] {
			if j != i {
				return j, true
			}
		}
		return 0, false
	}
	ownerS, ownerE := map[string]string{}, map[string]string{}
	for i := range members {
		o := &res.Services[i]
		for _, n := range kept[i].suffix {
			if by, ok := ownerS[n]; ok {
				o.Dropped = append(o.Dropped, Drop{Name: n, Reason: ReasonOwned, By: by})
				continue
			}
			ownerS[n] = o.Tag
			o.Suffix = append(o.Suffix, n)
		}
		for _, n := range kept[i].exact {
			if j, ok := other(n, i); ok {
				o.Dropped = append(o.Dropped, Drop{Name: n, Exact: true, Reason: ReasonCovered, By: members[j].Tag, Via: n})
				continue
			}
			if by, ok := ownerE[n]; ok {
				o.Dropped = append(o.Dropped, Drop{Name: n, Exact: true, Reason: ReasonOwned, By: by})
				continue
			}
			ownerE[n] = o.Tag
			o.Exact = append(o.Exact, n)
		}
		slices.Sort(o.Suffix)
		slices.Sort(o.Exact)
		slices.SortFunc(o.Dropped, func(a, b Drop) int { return cmpName(a.Name, a.Exact, b.Name, b.Exact) })
	}
	return res
}

type key struct {
	name  string
	exact bool
}

func owners(r Result) map[key]string {
	m := map[key]string{}
	for _, o := range r.Services {
		for _, n := range o.Suffix {
			m[key{n, false}] = o.Tag
		}
		for _, n := range o.Exact {
			m[key{n, true}] = o.Tag
		}
	}
	return m
}

func Moved(before, after Result) []Move {
	a, b := owners(before), owners(after)
	var out []Move
	for k, from := range a {
		if to := b[k]; to != from {
			out = append(out, Move{Name: k.name, Exact: k.exact, From: from, To: to})
		}
	}
	for k, to := range b {
		if _, ok := a[k]; !ok {
			out = append(out, Move{Name: k.name, Exact: k.exact, To: to})
		}
	}
	slices.SortFunc(out, func(x, y Move) int { return cmpName(x.Name, x.Exact, y.Name, y.Exact) })
	return out
}

func CoveredBy(name string, exact bool, members []Member, except int64) []Cover {
	var out []Cover
	for _, m := range members {
		if m.ServiceID == except {
			continue
		}
		switch {
		case m.Set.Has(name, false):
			out = append(out, Cover{Tag: m.Tag, Via: name})
			continue
		case exact && m.Set.Has(name, true):
			out = append(out, Cover{Tag: m.Tag, Via: name, Exact: true})
			continue
		}
		parents := domain.Parents(name)
		for k := len(parents) - 1; k >= 0; k-- {
			if m.Set.Has(parents[k], false) {
				out = append(out, Cover{Tag: m.Tag, Via: parents[k]})
				break
			}
		}
	}
	return out
}

func Holder(name string, exact bool, members []Member, self int64) (Cover, bool) {
	if exact {
		for _, m := range members {
			if m.ServiceID != self && m.Set.Has(name, false) {
				return Cover{Tag: m.Tag, Via: name}, true
			}
		}
	}
	for _, m := range members {
		if m.ServiceID == self {
			break
		}
		if m.Set.Has(name, exact) {
			return Cover{Tag: m.Tag, Via: name, Exact: exact}, true
		}
	}
	return Cover{}, false
}
