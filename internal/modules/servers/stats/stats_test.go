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

func (e *env) ok(cond bool, format string, args ...any) {
	e.T.Helper()
	if !cond {
		e.T.Fatalf(format, args...)
	}
}
func (e *env) put(at time.Time, r remote.StatsReading) store.Sample {
	e.T.Helper()
	e.ok(e.DB.Write(bg, func(tx *sqlx.Tx) error { return e.Svc.Store(bg, tx, e.Server, at, r) }) == nil, "store")
	s, has, err := store.LastSample(bg, e.DB.R, e.Server)
	e.ok(err == nil && has, "last: %v", err)
	return s
}

func TestDeltasGapsTrafficAndRollup(t *testing.T) {
	// Deltas & reboot reset.
	e := newEnv(t)
	s := e.put(e.Now, reading(0))
	e.ok(!s.CPUPct.Valid && !s.RXBytes.Valid && !s.TXBytes.Valid && s.Load1 == 0.5 && s.MemTotal == 2<<30 && s.DiskUsed == 5<<30 && s.Uptime == 100000 && s.RXCounter == 1_000_000 && s.CPUTotal == 10000, "first")
	s = e.put(e.Now.Add(5*time.Minute), reading(1))
	e.ok(s.CPUPct.Valid && s.CPUPct.Float64 == 10 && s.RXBytes.Int64 == 500_000 && s.TXBytes.Int64 == 100_000, "second")
	r, r2 := reading(0), reading(1)
	r.Uptime, r2.Uptime = 20, 320
	s = e.put(e.Now.Add(10*time.Minute), r)
	e.ok(!s.CPUPct.Valid && !s.RXBytes.Valid && !s.TXBytes.Valid, "reboot")
	s = e.put(e.Now.Add(15*time.Minute), r2)
	e.ok(s.RXBytes.Valid && s.RXBytes.Int64 == 500_000 && s.CPUPct.Valid, "recovered")

	// Series gap detection & non-zero-fill.
	e = newEnv(t)
	start := e.Now.Add(-2 * time.Hour)
	for i, n := 0, 0; i <= 24; i++ {
		if i <= 6 || i >= 13 {
			e.put(start.Add(time.Duration(i)*5*time.Minute), reading(n))
			n++
		}
	}
	ser, err := e.Svc.Series(bg, e.Server, stats.Range24h)
	e.ok(err == nil && len(ser.Points) == 19 && ser.Points[0].CPU == nil && ser.Points[0].RX == nil, "series: %v", err)
	broken := 0
	for i, p := range ser.Points {
		e.ok(p.MemPct != 0 || p.Load1 != 0, "zero-filled")
		if i > 0 {
			if d := p.At.Sub(ser.Points[i-1].At); d > ser.Gap {
				broken++
				e.ok(d == 35*time.Minute, "gap = %s", d)
			}
		}
	}
	e.ok(broken == 1, "breaks = %d", broken)

	// Display timezone traffic boundaries (Europe/Moscow = UTC+3).
	e = newEnv(t)
	e.ok(e.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": "Europe/Moscow"}) == nil, "tz")
	e.Now = time.Date(2026, 10, 7, 21, 30, 0, 0, time.UTC)
	for i, min := range []int{40, 50, 70, 80} {
		e.put(time.Date(2026, 10, 7, 20, min, 0, 0, time.UTC), reading(i))
	}
	rx, tx, err := e.Svc.TrafficToday(bg, e.Server)
	mrx, _, merr := e.Svc.TrafficMonth(bg, e.Server)
	e.ok(err == nil && rx == 1_000_000 && tx == 200_000 && merr == nil && mrx == 1_500_000, "traffic: %d/%d/%d", rx, tx, mrx)

	// Rollup, pruning, 30d series, idempotency.
	e = newEnv(t)
	hour := e.Now.Add(-8 * 24 * time.Hour).Truncate(time.Hour)
	for i := range 12 {
		rr := reading(i)
		rr.Load1 = float64(i)
		e.put(hour.Add(time.Duration(i)*5*time.Minute), rr)
	}
	rRecent1, rRecent2 := reading(20), reading(21)
	rRecent1.MemUsed, rRecent1.MemTotal, rRecent1.DiskUsed, rRecent1.DiskTotal = 50, 100, 50, 100
	rRecent2.MemUsed, rRecent2.MemTotal, rRecent2.DiskUsed, rRecent2.DiskTotal = 50, 200, 50, 200
	e.put(e.Now.Add(-time.Hour), rRecent1)
	e.put(e.Now.Add(-55*time.Minute), rRecent2)
	for _, at := range []time.Time{e.Now.Add(-31 * 24 * time.Hour), e.Now.Add(-time.Hour)} {
		e.ok(e.DB.Write(bg, func(tx *sqlx.Tx) error {
			return store.InsertCheckResult(bg, tx, store.CheckResult{ServerID: e.Server, Kind: "self", Vantage: "home", At: db.At(at), OK: true})
		}) == nil, "check result")
	}
	e.ok(e.Svc.Rollup(bg) == nil, "rollup")
	rows, err := store.HourlyRows(bg, e.DB.R, e.Server, db.At(hour.Add(-time.Hour)), db.At(hour.Add(time.Hour)))
	left, _ := store.Samples(bg, e.DB.R, e.Server, db.At(hour.Add(-time.Hour)), db.At(e.Now))
	s30, err30 := e.Svc.Series(bg, e.Server, stats.Range30d)
	e.ok(err == nil && len(rows) == 1 && rows[0].Samples == 12 && rows[0].Load1 == 5.5 && rows[0].RXBytes == 11*500_000 && rows[0].TXBytes == 11*100_000 &&
		rows[0].CPUPct.Valid && rows[0].CPUPct.Float64 == 10 && len(left) == 2 && dbtest.Count(t, e.DB, `SELECT count(*) FROM servers_check_results`) == 1 &&
		err30 == nil && len(s30.Points) == 2 && s30.Hourly &&
		s30.Points[1].MemPct == 37.5 && s30.Points[1].DiskPct == 37.5 && s30.Points[1].MemTotal == 200 && s30.Points[1].DiskTotal == 200 &&
		e.Svc.Rollup(bg) == nil, "rollup: %+v %+v", rows, s30.Points)
	rows2, _ := store.HourlyRows(bg, e.DB.R, e.Server, db.At(hour.Add(-time.Hour)), db.At(hour.Add(time.Hour)))
	e.ok(len(rows2) == 1 && rows2[0].Samples == 12, "idempotent rollup")
}
