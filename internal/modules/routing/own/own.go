// Package own computes pure routing-list ownership (ADR 0013), server-hostname guarding,
// and coverage hints.
package own

import (
	"cmp"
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
type Result struct{ Services []Owned }
type Move struct {
	Name, From, To string
	Exact          bool
}
type Cover struct {
	Tag, Via string
	Exact    bool
}

func (o Owned) Count() int { return len(o.Suffix) + len(o.Exact) }
func (r Result) Count() (n int) {
	for _, o := range r.Services {
		n += o.Count()
	}
	return n
}

// Prune drops every rule already covered by a suffix domain in r, for targets
// whose suffix matching covers all subdomains (Shadowrocket, Mihomo).
func Prune(r Result) Result {
	suffixes := map[string]bool{}
	for _, o := range r.Services {
		for _, n := range o.Suffix {
			suffixes[n] = true
		}
	}
	under := func(n string) bool {
		return slices.ContainsFunc(domain.Parents(n), func(p string) bool { return suffixes[p] })
	}
	out := Result{Services: make([]Owned, 0, len(r.Services))}
	for _, o := range r.Services {
		kept := Owned{ServiceID: o.ServiceID, Tag: o.Tag, Total: o.Total}
		for _, n := range o.Suffix {
			if !under(n) {
				kept.Suffix = append(kept.Suffix, n)
			}
		}
		for _, n := range o.Exact {
			if !suffixes[n] && !under(n) {
				kept.Exact = append(kept.Exact, n)
			}
		}
		if kept.Count() > 0 {
			out.Services = append(out.Services, kept)
		}
	}
	return out
}

func cmpName(aName string, aExact bool, bName string, bExact bool) int {
	return cmp.Or(strings.Compare(aName, bName), cmp.Compare(b2i(aExact), b2i(bExact)))
}
func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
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
	kept, res, suffixAt := make([]entry, len(members)), Result{Services: make([]Owned, len(members))}, map[string][]int{}
	for i, m := range members {
		o := Owned{ServiceID: m.ServiceID, Tag: m.Tag, Total: m.Set.Count()}
		take := func(names []string, exact bool) (out []string) {
			for _, n := range names {
				if why, ok := exclude[n]; ok {
					o.Dropped = append(o.Dropped, Drop{Name: n, Exact: exact, Reason: ReasonPinned, Via: why})
				} else if srv, host, ok := Covering(n, exact, servers); ok {
					o.Dropped = append(o.Dropped, Drop{Name: n, Exact: exact, Reason: ReasonGuarded, By: srv, Via: host})
				} else {
					out = append(out, n)
				}
			}
			return out
		}
		kept[i] = entry{suffix: take(m.Set.Suffix, false), exact: take(m.Set.Exact, true)}
		for _, n := range kept[i].suffix {
			suffixAt[n] = append(suffixAt[n], i)
		}
		res.Services[i] = o
	}
	ownerS, ownerE := map[string]string{}, map[string]string{}
	for i := range members {
		o := &res.Services[i]
		for _, n := range kept[i].suffix {
			if by, ok := ownerS[n]; ok {
				o.Dropped = append(o.Dropped, Drop{Name: n, Reason: ReasonOwned, By: by})
			} else {
				ownerS[n], o.Suffix = o.Tag, append(o.Suffix, n)
			}
		}
		for _, n := range kept[i].exact {
			if idx := slices.IndexFunc(suffixAt[n], func(j int) bool { return j != i }); idx >= 0 {
				o.Dropped = append(o.Dropped, Drop{Name: n, Exact: true, Reason: ReasonCovered, By: members[suffixAt[n][idx]].Tag, Via: n})
			} else if by, ok := ownerE[n]; ok {
				o.Dropped = append(o.Dropped, Drop{Name: n, Exact: true, Reason: ReasonOwned, By: by})
			} else {
				ownerE[n], o.Exact = o.Tag, append(o.Exact, n)
			}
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

func Moved(before, after Result) (out []Move) {
	a, b := owners(before), owners(after)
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

func CoveredBy(name string, exact bool, members []Member, except int64) (out []Cover) {
	parents := domain.Parents(name)
	for _, m := range members {
		if m.ServiceID == except {
			continue
		}
		if m.Set.Has(name, false) {
			out = append(out, Cover{Tag: m.Tag, Via: name})
		} else if exact && m.Set.Has(name, true) {
			out = append(out, Cover{Tag: m.Tag, Via: name, Exact: true})
		} else {
			for k := len(parents) - 1; k >= 0; k-- {
				if m.Set.Has(parents[k], false) {
					out = append(out, Cover{Tag: m.Tag, Via: parents[k]})
					break
				}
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
