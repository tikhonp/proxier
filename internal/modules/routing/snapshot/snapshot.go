// Package snapshot holds canonical domain sets, text encoding, hashing, and set diffs.
package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
)

type Skipped struct {
	Entry  string `json:"entry"`
	Reason string `json:"reason"`
}
type Set struct {
	Suffix, Exact []string
	Skipped       []Skipped
}
type Diff struct{ AddedSuffix, AddedExact, RemovedSuffix, RemovedExact []string }

func New(suffix, exact []string, skipped []Skipped) Set {
	s := Set{Suffix: uniq(suffix), Skipped: skipped}
	for _, e := range uniq(exact) {
		if _, found := slices.BinarySearch(s.Suffix, e); !found {
			s.Exact = append(s.Exact, e)
		}
	}
	return s
}

func Build[T any](items []T, fn func(T) (string, bool), skipped []Skipped) Set {
	var suffix, exact []string
	for _, it := range items {
		if name, ex := fn(it); ex {
			exact = append(exact, name)
		} else {
			suffix = append(suffix, name)
		}
	}
	return New(suffix, exact, skipped)
}

func uniq(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

func (s Set) Count() int { return len(s.Suffix) + len(s.Exact) }

func (s Set) Hash() string {
	h := sha256.New()
	for _, grp := range []struct {
		p  string
		ns []string
	}{{"s ", s.Suffix}, {"e ", s.Exact}} {
		for _, n := range grp.ns {
			_, _ = h.Write([]byte(grp.p + n + "\n"))
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (s Set) Has(name string, exact bool) bool {
	list := s.Suffix
	if exact {
		list = s.Exact
	}
	_, found := slices.BinarySearch(list, name)
	return found
}

func Encode(names []string) string { return strings.Join(names, "\n") }
func Decode(text string) []string {
	if text == "" {
		return nil
	}
	return strings.Split(text, "\n")
}

func Compare(old, new Set) (d Diff) {
	d.AddedSuffix, d.RemovedSuffix = sides(old.Suffix, new.Suffix)
	d.AddedExact, d.RemovedExact = sides(old.Exact, new.Exact)
	return d
}

func sides(old, new []string) (added, removed []string) {
	for i, j := 0, 0; i < len(old) || j < len(new); {
		switch {
		case j == len(new) || (i < len(old) && old[i] < new[j]):
			removed, i = append(removed, old[i]), i+1
		case i == len(old) || new[j] < old[i]:
			added, j = append(added, new[j]), j+1
		default:
			i, j = i+1, j+1
		}
	}
	return added, removed
}

func (d Diff) Added() int   { return len(d.AddedSuffix) + len(d.AddedExact) }
func (d Diff) Removed() int { return len(d.RemovedSuffix) + len(d.RemovedExact) }
