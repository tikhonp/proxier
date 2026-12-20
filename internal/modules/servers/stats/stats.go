// Package stats turns self-check readings into samples, rolls old samples up
// and answers the Stats tab (docs/processes/servers/server-stats.md).
package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

type (
	Sample = store.Sample
	Range  string
	Point  struct {
		At                  time.Time
		Load1               float64
		CPU                 *float64
		MemPct, DiskPct     float64
		RX, TX              *int64
		MemUsed, MemTotal   int64
		DiskUsed, DiskTotal int64
	}
	Series struct {
		Range    Range
		From, To time.Time
		Gap      time.Duration
		Hourly   bool
		Points   []Point
	}
	Current struct {
		Sample     store.Sample
		Point      Point
		Containers []remote.Container
	}
	Service struct {
		DB       *db.DB
		Settings *settings.Store
		Now      func() time.Time
	}
)

const (
	Range24h   Range = "24h"
	Range7d    Range = "7d"
	Range30d   Range = "30d"
	RawKeep          = 7 * 24 * time.Hour
	HourlyKeep       = 90 * 24 * time.Hour
	ResultKeep       = 30 * 24 * time.Hour
	batchSize        = 5000
)

func ParseRange(s string) Range {
	if r := Range(s); r == Range7d || r == Range30d {
		return r
	}
	return Range24h
}

func (r Range) Duration() time.Duration {
	switch r {
	case Range7d:
		return 7 * 24 * time.Hour
	case Range30d:
		return 30 * 24 * time.Hour
	default:
		return 24 * time.Hour
	}
}

func Next(prev *Sample, cur remote.StatsReading, at time.Time) Sample {
	s := Sample{
		At: db.At(at), Load1: cur.Load1, MemUsed: cur.MemUsed, MemTotal: cur.MemTotal, DiskUsed: cur.DiskUsed, DiskTotal: cur.DiskTotal,
		CPUBusy: int64(cur.CPUBusy), CPUTotal: int64(cur.CPUTotal), RXCounter: int64(cur.RXBytes), TXCounter: int64(cur.TXBytes),
		Uptime: cur.Uptime, Containers: "[]",
	}
	if b, err := json.Marshal(cur.Containers); err == nil && len(cur.Containers) > 0 {
		s.Containers = string(b)
	}
	if prev == nil || cur.Uptime <= prev.Uptime ||
		s.CPUTotal < prev.CPUTotal || s.CPUBusy < prev.CPUBusy || s.RXCounter < prev.RXCounter || s.TXCounter < prev.TXCounter {
		return s
	}
	if dt := s.CPUTotal - prev.CPUTotal; dt > 0 {
		s.CPUPct = sql.NullFloat64{Float64: float64(s.CPUBusy-prev.CPUBusy) / float64(dt) * 100, Valid: true}
	}
	s.RXBytes = sql.NullInt64{Int64: s.RXCounter - prev.RXCounter, Valid: true}
	s.TXBytes = sql.NullInt64{Int64: s.TXCounter - prev.TXCounter, Valid: true}
	return s
}

func New(d *db.DB, st *settings.Store) *Service { return &Service{DB: d, Settings: st, Now: time.Now} }

func (s *Service) Store(ctx context.Context, tx *sqlx.Tx, serverID int64, at time.Time, cur remote.StatsReading) error {
	var prev *Sample
	if p, ok, err := store.LastSample(ctx, tx, serverID); err != nil {
		return err
	} else if ok {
		prev = &p
	}
	sample := Next(prev, cur, at)
	sample.ServerID = serverID
	return store.InsertSample(ctx, tx, sample)
}

func (s *Service) Series(ctx context.Context, serverID int64, r Range) (Series, error) {
	now := s.Now().UTC()
	from := now.Add(-r.Duration())
	out := Series{Range: r, From: from, To: now}
	raw, err := store.Samples(ctx, s.DB.R, serverID, db.At(from), db.At(now))
	if err != nil {
		return out, err
	}
	if r != Range30d {
		every, err := s.Settings.GetDuration(ctx, conf.SelfcheckEvery)
		if err != nil || every <= 0 {
			every = 5 * time.Minute
		}
		out.Gap = 2 * every
		for _, sm := range raw {
			out.Points = append(out.Points, makePoint(sm.At.Time, sm.Load1, sm.CPUPct, sm.MemUsed, sm.MemTotal, sm.DiskUsed, sm.DiskTotal, sm.RXBytes, sm.TXBytes))
		}
		return out, nil
	}
	out.Hourly, out.Gap = true, 2*time.Hour
	hours, err := store.HourlyRows(ctx, s.DB.R, serverID, db.At(from.Truncate(time.Hour)), db.At(now))
	if err != nil {
		return out, err
	}
	seen := make(map[time.Time]bool, len(hours))
	for _, h := range hours {
		seen[h.Hour.Time] = true
		out.Points = append(out.Points, fromHourly(h))
	}
	groups := map[time.Time]*hourAcc{}
	for _, sm := range raw {
		if h := sm.At.Truncate(time.Hour); !seen[h] {
			acc(groups, h).add(sm)
		}
	}
	for h, a := range groups {
		p := fromHourly(a.hourly(serverID, h))
		p.MemPct, p.DiskPct = a.memPct/float64(a.n), a.diskPct/float64(a.n)
		p.MemUsed, p.MemTotal, p.DiskUsed, p.DiskTotal = a.last.MemUsed, a.last.MemTotal, a.last.DiskUsed, a.last.DiskTotal
		out.Points = append(out.Points, p)
	}
	slices.SortFunc(out.Points, func(a, b Point) int { return a.At.Compare(b.At) })
	return out, nil
}

func (s *Service) TrafficToday(ctx context.Context, serverID int64) (int64, int64, error) {
	return s.trafficBoundary(ctx, serverID, false)
}

func (s *Service) TrafficMonth(ctx context.Context, serverID int64) (int64, int64, error) {
	return s.trafficBoundary(ctx, serverID, true)
}

func (s *Service) trafficBoundary(ctx context.Context, serverID int64, month bool) (int64, int64, error) {
	loc := s.Settings.Location(ctx, time.UTC)
	n := s.Now().In(loc)
	day := n.Day()
	if month {
		day = 1
	}
	t, err := store.TrafficSince(ctx, s.DB.R, serverID, db.At(time.Date(n.Year(), n.Month(), day, 0, 0, 0, 0, loc)))
	return t.RX, t.TX, err
}

func (s *Service) Latest(ctx context.Context, serverID int64) (Current, bool, error) {
	sm, ok, err := store.LastSample(ctx, s.DB.R, serverID)
	if err != nil || !ok {
		return Current{}, false, err
	}
	c := Current{Sample: sm, Point: makePoint(sm.At.Time, sm.Load1, sm.CPUPct, sm.MemUsed, sm.MemTotal, sm.DiskUsed, sm.DiskTotal, sm.RXBytes, sm.TXBytes)}
	_ = json.Unmarshal([]byte(sm.Containers), &c.Containers)
	return c, true, nil
}

func (s *Service) Rollup(ctx context.Context) error {
	now := s.Now().UTC()
	cutoff := db.At(now.Add(-RawKeep).Truncate(time.Hour))
	for {
		n := 0
		if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error { var err error; n, err = rollBatch(ctx, tx, cutoff); return err }); err != nil {
			return err
		}
		if n == 0 {
			break
		}
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := store.PruneHourly(ctx, tx, db.At(now.Add(-HourlyKeep))); err != nil {
			return err
		}
		return store.PruneResults(ctx, tx, db.At(now.Add(-ResultKeep)))
	})
}

type hourAcc struct {
	n, cpuN                            int
	load, cpu, memPct, diskPct         float64
	mem, memTot, disk, diskTot, rx, tx int64
	last                               store.Sample
}

func acc[K comparable](m map[K]*hourAcc, k K) *hourAcc {
	if a := m[k]; a != nil {
		return a
	}
	a := &hourAcc{}
	m[k] = a
	return a
}

func (a *hourAcc) add(r store.Sample) {
	a.n++
	a.load += r.Load1
	if r.CPUPct.Valid {
		a.cpu += r.CPUPct.Float64
		a.cpuN++
	}
	a.mem += r.MemUsed
	a.memTot += r.MemTotal
	a.disk += r.DiskUsed
	a.diskTot += r.DiskTotal
	a.memPct += pct(r.MemUsed, r.MemTotal)
	a.diskPct += pct(r.DiskUsed, r.DiskTotal)
	a.rx += r.RXBytes.Int64
	a.tx += r.TXBytes.Int64
	a.last = r
}

func (a *hourAcc) hourly(serverID int64, hour time.Time) store.Hourly {
	h := store.Hourly{
		ServerID: serverID, Hour: db.At(hour), Samples: a.n, Load1: a.load / float64(a.n),
		MemUsed: a.mem / int64(a.n), MemTotal: a.memTot / int64(a.n), DiskUsed: a.disk / int64(a.n), DiskTotal: a.diskTot / int64(a.n),
		RXBytes: a.rx, TXBytes: a.tx,
	}
	if a.cpuN > 0 {
		h.CPUPct = sql.NullFloat64{Float64: a.cpu / float64(a.cpuN), Valid: true}
	}
	return h
}

func rollBatch(ctx context.Context, tx *sqlx.Tx, cutoff db.Time) (int, error) {
	rows, err := store.SamplesBefore(ctx, tx, cutoff, batchSize)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	if len(rows) == batchSize {
		last, cut := rows[len(rows)-1].At.Truncate(time.Hour), len(rows)
		for cut > 0 && !rows[cut-1].At.Truncate(time.Hour).Before(last) {
			cut--
		}
		if cut > 0 {
			rows = rows[:cut]
		}
	}
	type key struct {
		server int64
		hour   time.Time
	}
	groups := map[key]*hourAcc{}
	for _, r := range rows {
		acc(groups, key{r.ServerID, r.At.Truncate(time.Hour)}).add(r)
	}
	for k, a := range groups {
		h := a.hourly(k.server, k.hour)
		if old, ok, err := store.GetHourly(ctx, tx, k.server, h.Hour); err != nil {
			return 0, err
		} else if ok {
			h = merge(old, h)
		}
		if err := store.PutHourly(ctx, tx, h); err != nil {
			return 0, err
		}
	}
	return len(rows), store.DeleteSamples(ctx, tx, rows)
}

func merge(a, b store.Hourly) store.Hourly {
	n := a.Samples + b.Samples
	w := func(x, y float64) float64 { return (x*float64(a.Samples) + y*float64(b.Samples)) / float64(n) }
	wi := func(x, y int64) int64 { return int64(w(float64(x), float64(y))) }
	out := store.Hourly{
		ServerID: a.ServerID, Hour: a.Hour, Samples: n, Load1: w(a.Load1, b.Load1),
		MemUsed: wi(a.MemUsed, b.MemUsed), MemTotal: wi(a.MemTotal, b.MemTotal), DiskUsed: wi(a.DiskUsed, b.DiskUsed), DiskTotal: wi(a.DiskTotal, b.DiskTotal),
		RXBytes: a.RXBytes + b.RXBytes, TXBytes: a.TXBytes + b.TXBytes,
	}
	switch {
	case a.CPUPct.Valid && b.CPUPct.Valid:
		out.CPUPct = sql.NullFloat64{Float64: w(a.CPUPct.Float64, b.CPUPct.Float64), Valid: true}
	case a.CPUPct.Valid:
		out.CPUPct = a.CPUPct
	default:
		out.CPUPct = b.CPUPct
	}
	return out
}

func pct(used, total int64) float64 {
	if total <= 0 {
		return 0
	}
	return float64(used) / float64(total) * 100
}

func makePoint(at time.Time, load1 float64, cpu sql.NullFloat64, memU, memT, diskU, diskT int64, rx, tx sql.NullInt64) Point {
	p := Point{At: at, Load1: load1, MemPct: pct(memU, memT), DiskPct: pct(diskU, diskT), MemUsed: memU, MemTotal: memT, DiskUsed: diskU, DiskTotal: diskT}
	if cpu.Valid {
		v := cpu.Float64
		p.CPU = &v
	}
	if rx.Valid {
		v := rx.Int64
		p.RX = &v
	}
	if tx.Valid {
		v := tx.Int64
		p.TX = &v
	}
	return p
}

func fromHourly(h store.Hourly) Point {
	return makePoint(h.Hour.Time, h.Load1, h.CPUPct, h.MemUsed, h.MemTotal, h.DiskUsed, h.DiskTotal,
		sql.NullInt64{Int64: h.RXBytes, Valid: true}, sql.NullInt64{Int64: h.TXBytes, Valid: true})
}
