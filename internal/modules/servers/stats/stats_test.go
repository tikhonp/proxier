package stats_test

import (
	"context"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/stats"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/storetest"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

var bg = context.Background()

type env struct {
	*storetest.Env
	Svc    *stats.Service
	Now    time.Time
	Server int64
}

func newEnv(t *testing.T) *env {
	t.Helper()
	e := &env{Env: storetest.New(t), Now: time.Date(2026, 10, 8, 12, 0, 0, 0, time.UTC)}
	e.Svc = stats.New(e.DB, e.Settings)
	e.Svc.Now = func() time.Time { return e.Now }
	e.Server = e.AddServer("nl-1", "active")
	return e
}

func reading(n int) remote.StatsReading {
	return remote.StatsReading{
		Load1: 0.5, CPUBusy: uint64(1000 + 100*n), CPUTotal: uint64(10000 + 1000*n),
		MemUsed: 1 << 29, MemTotal: 2 << 30, DiskUsed: 5 << 30, DiskTotal: 20 << 30,
		Iface: "eth0", RXBytes: uint64(1_000_000 + 500_000*n), TXBytes: uint64(2_000_000 + 100_000*n),
		Uptime: float64(100000 + 300*n),
	}
}

func (e *env) store(at time.Time, r remote.StatsReading) {
	e.T.Helper()
	if err := e.DB.Write(bg, func(tx *sqlx.Tx) error { return e.Svc.Store(bg, tx, e.Server, at, r) }); err != nil {
		e.T.Fatal(err)
	}
}

func (e *env) last() store.Sample {
	e.T.Helper()
	s, ok, err := store.LastSample(bg, e.DB.R, e.Server)
	if err != nil || !ok {
		e.T.Fatalf("no sample: %v", err)
	}
	return s
}

func TestSampleDeltasAndReboot(t *testing.T) {
	e := newEnv(t)
	// First sample has no deltas, but stores counters and resources.
	e.store(e.Now, reading(0))
	s := e.last()
	if s.CPUPct.Valid || s.RXBytes.Valid || s.TXBytes.Valid ||
		s.Load1 != 0.5 || s.MemTotal != 2<<30 || s.DiskUsed != 5<<30 || s.Uptime != 100000 || s.RXCounter != 1_000_000 || s.CPUTotal != 10000 {
		t.Fatalf("first sample: %+v", s)
	}
	// Second sample computes deltas (100/1000 = 10% CPU, +500k RX, +100k TX).
	e.store(e.Now.Add(5*time.Minute), reading(1))
	s = e.last()
	if !s.CPUPct.Valid || s.CPUPct.Float64 != 10 || s.RXBytes.Int64 != 500_000 || s.TXBytes.Int64 != 100_000 {
		t.Fatalf("second sample: %+v", s)
	}
	// Reboot resets uptime and counters -> NULL deltas.
	r := reading(0)
	r.Uptime = 20
	e.store(e.Now.Add(10*time.Minute), r)
	if s := e.last(); s.CPUPct.Valid || s.RXBytes.Valid || s.TXBytes.Valid {
		t.Fatalf("after reboot: %+v", s)
	}
	// Sample after reboot resumes normal deltas.
	r2 := reading(1)
	r2.Uptime = 320
	e.store(e.Now.Add(15*time.Minute), r2)
	if s := e.last(); !s.RXBytes.Valid || s.RXBytes.Int64 != 500_000 || !s.CPUPct.Valid {
		t.Fatalf("recovered after reboot: %+v", s)
	}
}

func TestGapsAndDisplayZoneTraffic(t *testing.T) {
	e := newEnv(t)
	start := e.Now.Add(-2 * time.Hour)
	for i, n := 0, 0; i <= 24; i++ {
		if i > 6 && i < 13 {
			continue // 30 min gap -> 6 missing samples
		}
		e.store(start.Add(time.Duration(i)*5*time.Minute), reading(n))
		n++
	}
	s, err := e.Svc.Series(bg, e.Server, stats.Range24h)
	if err != nil || len(s.Points) != 19 || s.Points[0].CPU != nil || s.Points[0].RX != nil {
		t.Fatalf("series: %d pts, first=%+v, err=%v", len(s.Points), s.Points[0], err)
	}
	broken := 0
	for i, p := range s.Points {
		if p.MemPct == 0 && p.Load1 == 0 {
			t.Errorf("zero-filled point at %s", p.At)
		}
		if i > 0 {
			if d := p.At.Sub(s.Points[i-1].At); d > s.Gap {
				broken++
				if d != 35*time.Minute {
					t.Errorf("gap = %s", d)
				}
			}
		}
	}
	if broken != 1 {
		t.Errorf("breaks = %d (gap %s), want 1", broken, s.Gap)
	}

	// TrafficToday / TrafficMonth in display timezone (Europe/Moscow = UTC+3).
	e = newEnv(t)
	if err := e.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": "Europe/Moscow"}); err != nil {
		t.Fatal(err)
	}
	e.Now = time.Date(2026, 10, 7, 21, 30, 0, 0, time.UTC) // 00:30 Moscow Oct 8
	for i, min := range []int{40, 50, 70, 80} {
		e.store(time.Date(2026, 10, 7, 20, min, 0, 0, time.UTC), reading(i))
	}
	rx, tx, err := e.Svc.TrafficToday(bg, e.Server)
	if err != nil || rx != 1_000_000 || tx != 200_000 {
		t.Fatalf("today rx=%d tx=%d err=%v", rx, tx, err)
	}
	if mrx, _, err := e.Svc.TrafficMonth(bg, e.Server); err != nil || mrx != 1_500_000 {
		t.Fatalf("month rx=%d err=%v", mrx, err)
	}
}

func TestRollup(t *testing.T) {
	e := newEnv(t)
	hour := e.Now.Add(-8 * 24 * time.Hour).Truncate(time.Hour)
	for i := range 12 {
		r := reading(i)
		r.Load1 = float64(i)
		e.store(hour.Add(time.Duration(i)*5*time.Minute), r)
	}
	e.store(e.Now.Add(-time.Hour), reading(20))

	for _, at := range []time.Time{e.Now.Add(-31 * 24 * time.Hour), e.Now.Add(-time.Hour)} {
		if err := e.DB.Write(bg, func(tx *sqlx.Tx) error {
			return store.InsertCheckResult(bg, tx, store.CheckResult{ServerID: e.Server, Kind: "self", Vantage: "home", At: db.At(at), OK: true})
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := e.Svc.Rollup(bg); err != nil {
		t.Fatal(err)
	}
	rows, err := store.HourlyRows(bg, e.DB.R, e.Server, db.At(hour.Add(-time.Hour)), db.At(hour.Add(time.Hour)))
	if err != nil || len(rows) != 1 {
		t.Fatalf("hourly rows %v %v", rows, err)
	}
	h := rows[0]
	if h.Samples != 12 || h.Load1 != 5.5 || h.RXBytes != 11*500_000 || h.TXBytes != 11*100_000 || !h.CPUPct.Valid || h.CPUPct.Float64 != 10 {
		t.Errorf("hourly row: %+v", h)
	}
	if left, err := store.Samples(bg, e.DB.R, e.Server, db.At(hour.Add(-time.Hour)), db.At(e.Now)); err != nil || len(left) != 1 {
		t.Fatalf("raw left: %d %v", len(left), err)
	}
	if n := dbtest.Count(t, e.DB, `SELECT count(*) FROM servers_check_results`); n != 1 {
		t.Errorf("check results = %d, want 1", n)
	}
	if s, err := e.Svc.Series(bg, e.Server, stats.Range30d); err != nil || len(s.Points) != 2 || !s.Hourly {
		t.Fatalf("30d series: %+v %v", s.Points, err)
	}
	// Idempotent second rollup.
	if err := e.Svc.Rollup(bg); err != nil {
		t.Fatal(err)
	}
	if rows2, _ := store.HourlyRows(bg, e.DB.R, e.Server, db.At(hour.Add(-time.Hour)), db.At(hour.Add(time.Hour))); len(rows2) != 1 || rows2[0].Samples != 12 {
		t.Errorf("second rollup: %+v", rows2)
	}
}
