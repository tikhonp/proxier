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

func New(suffix, exact []string, skipped []Skipped) Set {
	s := Set{Suffix: uniq(suffix), Skipped: skipped}
	for _, e := range uniq(exact) {
		if _, found := slices.BinarySearch(s.Suffix, e); !found {
			s.Exact = append(s.Exact, e)
		}
	}
	return s
}

func uniq(in []string) []string {
	out := slices.Clone(in)
	slices.Sort(out)
	return slices.Compact(out)
}

func (s Set) Count() int { return len(s.Suffix) + len(s.Exact) }

func (s Set) Hash() string {
	h := sha256.New()
	for _, n := range s.Suffix {
		_, _ = h.Write([]byte("s " + n + "\n"))
	}
	for _, n := range s.Exact {
		_, _ = h.Write([]byte("e " + n + "\n"))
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

type Diff struct{ AddedSuffix, AddedExact, RemovedSuffix, RemovedExact []string }

func Compare(old, new Set) Diff {
	var d Diff
	d.AddedSuffix, d.RemovedSuffix = sides(old.Suffix, new.Suffix)
	d.AddedExact, d.RemovedExact = sides(old.Exact, new.Exact)
	return d
}

func sides(old, new []string) (added, removed []string) {
	for i, j := 0, 0; i < len(old) || j < len(new); {
		switch {
		case j == len(new) || (i < len(old) && old[i] < new[j]):
			removed = append(removed, old[i])
			i++
		case i == len(old) || new[j] < old[i]:
			added = append(added, new[j])
			j++
		default:
			i++
			j++
		}
	}
	return added, removed
}

func (d Diff) Added() int   { return len(d.AddedSuffix) + len(d.AddedExact) }
func (d Diff) Removed() int { return len(d.RemovedSuffix) + len(d.RemovedExact) }
