package snapshot

import (
	"slices"
	"testing"
)

func TestSnapshotAndCompare(t *testing.T) {
	chk := func(ok bool, f string, a ...any) {
		if t.Helper(); !ok {
			t.Fatalf(f, a...)
		}
	}
	s := New([]string{"b.com", "a.com", "b.com"}, []string{"a.com", "x.a.com", "c.com", "c.com"}, nil)
	chk(slices.Equal(s.Suffix, []string{"a.com", "b.com"}) && slices.Equal(s.Exact, []string{"c.com", "x.a.com"}) && s.Count() == 4, "%+v", s)
	chk(s.Has("a.com", false) && !s.Has("a.com", true) && s.Has("x.a.com", true), "Has")
	same := New([]string{"a.com", "b.com"}, []string{"x.a.com", "c.com"}, []Skipped{{Entry: "regexp:x", Reason: "services.skip.unsupported"}})
	moved := New([]string{"a.com", "b.com", "c.com"}, []string{"x.a.com"}, nil)
	chk(s.Hash() == same.Hash() && moved.Hash() != s.Hash() && New(nil, nil, nil).Hash() != s.Hash(), "hash invariants")
	chk(slices.Equal(Decode(Encode(s.Suffix)), s.Suffix) && Decode("") == nil, "encode/decode")

	old := New([]string{"a.com", "b.com", "c.com"}, []string{"x.com"}, nil)
	d := Compare(old, New([]string{"b.com", "c.com", "d.com", "x.com"}, []string{"y.com"}, nil))
	chk(slices.Equal(d.AddedSuffix, []string{"d.com", "x.com"}) && slices.Equal(d.RemovedSuffix, []string{"a.com"}) &&
		slices.Equal(d.AddedExact, []string{"y.com"}) && slices.Equal(d.RemovedExact, []string{"x.com"}) && d.Added() == 3 && d.Removed() == 2, "%+v", d)
	d0 := Compare(Set{}, old)
	chk(d0.Added() == 4 && d0.Removed() == 0, "against nothing: %+v", d0)
}
