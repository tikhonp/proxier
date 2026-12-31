package store_test

import (
	"slices"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/storetest"
	"github.com/tikhonp/proxier/internal/platform/db"
)

func TestCheckHistory(t *testing.T) {
	e := storetest.New(t)
	sid, other := e.AddServer("nl-1", "active"), e.AddServer("nl-2", "active")
	insert := func(id int64, kind, key, vantage string, sec int64, class string) {
		t.Helper()
		r := store.CheckResult{ServerID: id, Kind: kind, EndpointKey: key, Vantage: vantage,
			At: db.At(time.Unix(sec, 0)), Class: class}
		if err := store.InsertCheckResult(t.Context(), e.DB.W, r); err != nil {
			t.Fatal(err)
		}
	}
	insert(sid, "proxy", "b", "home", 4, "b")
	insert(sid, "proxy", "b", "home", 3, "older")
	insert(sid, "proxy", "a", "home", 3, "first")
	insert(sid, "proxy", "a", "home", 3, "second")
	insert(sid, "proxy", "a", "home", 1, "late arrival")
	insert(sid, "proxy", "a", "away", 8, "away")
	insert(sid, "external", "", "away", 1, "ok")
	insert(sid, "external", "", "away", 5, "ok")
	insert(sid, "external", "", "near", 5, "ok")
	insert(sid, "external", "", "check-host", 6, "skipped")
	insert(other, "proxy", "a", "home", 3, "other")
	insert(other, "external", "", "away", 5, "other")
	insert(other, "external", "", "away", 7, "other")

	classes := func(rows []store.CheckResult, err error) []string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, row := range rows {
			got = append(got, row.Class)
		}
		return got
	}
	latest := classes(store.LatestResults(t.Context(), e.DB.R, sid, "proxy"))
	if !slices.Equal(latest, []string{"away", "first", "second", "b"}) {
		t.Fatalf("latest results: %v", latest)
	}
	if empty := classes(store.LatestResults(t.Context(), e.DB.R, sid, "self")); len(empty) != 0 {
		t.Fatalf("no self-checks expected: %v", empty)
	}
	history := classes(store.ResultsSince(t.Context(), e.DB.R, sid, "proxy", db.At(time.Unix(3, 0))))
	if !slices.Equal(history, []string{"older", "first", "second", "b", "away"}) {
		t.Fatalf("history: %v", history)
	}
	if at, ok, err := store.LastExternal(t.Context(), e.DB.R, sid); err != nil || !ok || at.Unix() != 5 {
		t.Fatalf("last real external check: %v, %t, %v", at, ok, err)
	}
	if n, err := store.ExternalChecksSince(t.Context(), e.DB.R, db.At(time.Unix(5, 0))); err != nil || n != 3 {
		t.Fatalf("want one external check per server and time: %d, %v", n, err)
	}
}

func TestLatestSamplesPerServer(t *testing.T) {
	e := storetest.New(t)
	a, b := e.AddServer("nl-1", "active"), e.AddServer("nl-2", "active")
	e.AddServer("nl-3", "active")
	samples := []store.Sample{
		{ServerID: b, At: db.At(time.Unix(3, 0)), Load1: 2, Containers: "[]"},
		{ServerID: a, At: db.At(time.Unix(5, 0)), Load1: 1, Containers: "[]"},
		{ServerID: a, At: db.At(time.Unix(1, 0))},
	}
	for _, sample := range samples {
		if err := store.InsertSample(t.Context(), e.DB.W, sample); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := store.LatestSamples(t.Context(), e.DB.R)
	if err != nil || !slices.Equal(rows, samples[:2]) {
		t.Fatalf("latest samples: %+v, %v", rows, err)
	}
}
