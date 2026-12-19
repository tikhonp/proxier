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

// Sample is a stored raw sample.
type Sample = store.Sample

// Range is how far back a chart looks.
type Range string

const (
	Range24h Range = "24h"
	Range7d  Range = "7d"
	Range30d Range = "30d"

	RawKeep    = 7 * 24 * time.Hour
	HourlyKeep = 90 * 24 * time.Hour
	ResultKeep = 30 * 24 * time.Hour
	batchSize  = 5000
)

// ParseRange reads ?range=; anything unknown is 24 h.
func ParseRange(s string) Range {
	switch Range(s) {
	case Range7d, Range30d:
		return Range(s)
	}
	return Range24h
}

// Duration is how far back the range reaches.
func (r Range) Duration() time.Duration {
	switch r {
	case Range7d:
		return 7 * 24 * time.Hour
	case Range30d:
		return 30 * 24 * time.Hour
	}
	return 24 * time.Hour
}

// Point is one sample (or one hour) of a chart. Nil CPU/RX/TX means unknown.
type Point struct {
	At                  time.Time
	Load1               float64
	CPU                 *float64
	MemPct, DiskPct     float64
	RX, TX              *int64
	MemUsed, MemTotal   int64
	DiskUsed, DiskTotal int64
}

// Series is what the charts draw, oldest first; pairs further apart than Gap are broken.
type Series struct {
	Range    Range
	From, To time.Time
	Gap      time.Duration
	Hourly   bool
	Points   []Point
}

// Current is the newest sample of a server with its containers decoded.
type Current struct {
	Sample     store.Sample
	Point      Point
	Containers []remote.Container
}

// Next builds the sample for cur taken at at, computing deltas against prev
// only when prev exists, uptime grew and no counter went down.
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

// Service stores samples, rolls up history and answers queries.
type Service struct {
	DB       *db.DB
	Settings *settings.Store
	Now      func() time.Time
}

// New returns the service.
func New(d *db.DB, st *settings.Store) *Service {
	return &Service{DB: d, Settings: st, Now: time.Now}
}

// Store writes the sample for a reading inside tx against the previous sample.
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

// Series returns a server's samples for r (raw for 24h/7d, hourly for 30d).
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
			out.Points = append(out.Points, fromSample(sm))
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
		h := sm.At.Truncate(time.Hour)
		if seen[h] {
			continue
		}
		a := groups[h]
		if a == nil {
			a = &hourAcc{}
			groups[h] = a
		}
		a.add(sm)
	}
	for h, a := range groups {
		out.Points = append(out.Points, fromHourly(a.hourly(serverID, h)))
	}
	slices.SortFunc(out.Points, func(a, b Point) int { return a.At.Compare(b.At) })
	return out, nil
}

// TrafficToday is the traffic since local midnight in the display time zone.
func (s *Service) TrafficToday(ctx context.Context, serverID int64) (rx, tx int64, err error) {
	loc := s.Settings.Location(ctx, time.UTC)
	n := s.Now().In(loc)
	return s.trafficSince(ctx, serverID, time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc))
}

// TrafficMonth is the traffic since local midnight on the first of the month.
func (s *Service) TrafficMonth(ctx context.Context, serverID int64) (rx, tx int64, err error) {
	loc := s.Settings.Location(ctx, time.UTC)
	n := s.Now().In(loc)
	return s.trafficSince(ctx, serverID, time.Date(n.Year(), n.Month(), 1, 0, 0, 0, 0, loc))
}

func (s *Service) trafficSince(ctx context.Context, serverID int64, from time.Time) (int64, int64, error) {
	t, err := store.TrafficSince(ctx, s.DB.R, serverID, db.At(from))
	return t.RX, t.TX, err
}

// Latest returns the server's newest sample.
func (s *Service) Latest(ctx context.Context, serverID int64) (Current, bool, error) {
	sm, ok, err := store.LastSample(ctx, s.DB.R, serverID)
	if err != nil || !ok {
		return Current{}, false, err
	}
	c := Current{Sample: sm, Point: fromSample(sm)}
	_ = json.Unmarshal([]byte(sm.Containers), &c.Containers)
	return c, true, nil
}

// Rollup moves raw samples older than RawKeep into hourly rows in batches of
// 5000, then prunes hourly rows older than HourlyKeep and results older than ResultKeep.
func (s *Service) Rollup(ctx context.Context) error {
	now := s.Now().UTC()
	cutoff := db.At(now.Add(-RawKeep).Truncate(time.Hour))
	for {
		n := 0
		if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
			var err error
			n, err = rollBatch(ctx, tx, cutoff)
			return err
		}); err != nil {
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
	n                                  int
	load, cpu                          float64
	cpuN                               int
	mem, memTot, disk, diskTot, rx, tx int64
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
	a.rx += r.RXBytes.Int64
	a.tx += r.TXBytes.Int64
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
		last := rows[len(rows)-1].At.Truncate(time.Hour)
		cut := len(rows)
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
		k := key{r.ServerID, r.At.Truncate(time.Hour)}
		a := groups[k]
		if a == nil {
			a = &hourAcc{}
			groups[k] = a
		}
		a.add(r)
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

func fromSample(s store.Sample) Point {
	p := Point{At: s.At.Time, Load1: s.Load1, MemPct: pct(s.MemUsed, s.MemTotal), DiskPct: pct(s.DiskUsed, s.DiskTotal),
		MemUsed: s.MemUsed, MemTotal: s.MemTotal, DiskUsed: s.DiskUsed, DiskTotal: s.DiskTotal}
	if s.CPUPct.Valid {
		v := s.CPUPct.Float64
		p.CPU = &v
	}
	if s.RXBytes.Valid {
		v := s.RXBytes.Int64
		p.RX = &v
	}
	if s.TXBytes.Valid {
		v := s.TXBytes.Int64
		p.TX = &v
	}
	return p
}

func fromHourly(h store.Hourly) Point {
	p := Point{At: h.Hour.Time, Load1: h.Load1, MemPct: pct(h.MemUsed, h.MemTotal), DiskPct: pct(h.DiskUsed, h.DiskTotal),
		MemUsed: h.MemUsed, MemTotal: h.MemTotal, DiskUsed: h.DiskUsed, DiskTotal: h.DiskTotal}
	if h.CPUPct.Valid {
		v := h.CPUPct.Float64
		p.CPU = &v
	}
	rx, tx := h.RXBytes, h.TXBytes
	p.RX, p.TX = &rx, &tx
	return p
}
