// Package alerts detects shared links from distinct networks and apps,
// manages per-link thresholds/mute, and looks up fetching network countries.
package alerts

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

const (
	Window        = 24 * time.Hour
	MaxLimit      = 1000
	JobSharedScan = "subscriptions.shared_scan"
	JobCountries  = "subscriptions.network_countries"
	lookupSince   = 7 * 24 * time.Hour
	lookupBatch   = 50
)

type Deps struct {
	DB       *db.DB
	Events   *events.Catalog
	Settings *settings.Store
	Jobs     *jobs.System
	Now      func() time.Time
	Log      *slog.Logger
}

type Service struct{ d Deps }

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}

type Limits struct {
	Networks, Apps int
	Muted, Default bool
}

type Count = store.Group
type Counts struct{ Networks, Apps []Count }

func (s *Service) Counts(ctx context.Context, linkID int64, since time.Time) (Counts, error) {
	at := db.At(since)
	nets, err := store.FetchNetworks(ctx, s.d.DB.R, linkID, at)
	if err != nil {
		return Counts{}, err
	}
	apps, err := store.FetchApps(ctx, s.d.DB.R, linkID, at)
	return Counts{Networks: nets, Apps: apps}, err
}

func (s *Service) defaults(ctx context.Context) (int, int, error) {
	n, err := s.d.Settings.GetInt(ctx, conf.AlertNetworks)
	if err != nil {
		return 0, 0, err
	}
	a, err := s.d.Settings.GetInt(ctx, conf.AlertApps)
	return int(n), int(a), err
}

func limitsOf(networks, apps db.NullInt64, muted bool, defNetworks, defApps int) Limits {
	l := Limits{Networks: defNetworks, Apps: defApps, Muted: muted, Default: networks == 0 && apps == 0}
	if networks != 0 {
		l.Networks = int(networks)
	}
	if apps != 0 {
		l.Apps = int(apps)
	}
	return l
}

func (s *Service) Limits(ctx context.Context, l links.Link) (Limits, error) {
	n, a, err := s.defaults(ctx)
	return limitsOf(db.NullInt64(l.AlertNetworks), db.NullInt64(l.AlertApps), l.AlertsMuted, n, a), err
}

func (s *Service) HasAlert(l links.Link, now time.Time) bool {
	return !l.AlertsMuted && !l.AlertedAt.IsZero() && now.Sub(l.AlertedAt) < Window
}

func (s *Service) SetLimits(ctx context.Context, linkID int64, scope access.Scope, networks, apps int, muted bool, actor string) error {
	fe := store.FieldErrors{}
	if networks < 0 || networks > MaxLimit {
		fe["networks"] = "alerts.err.limit"
	}
	if apps < 0 || apps > MaxLimit {
		fe["apps"] = "alerts.err.limit"
	}
	if len(fe) > 0 {
		return fe
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		l, err := links.ToChange(ctx, tx, linkID, scope)
		if err != nil {
			return err
		}
		n, a := db.NullInt64(networks), db.NullInt64(apps)
		var fields []string
		if n != l.AlertNetworks || a != l.AlertApps {
			fields = append(fields, "alert limits")
		}
		if muted != l.AlertsMuted {
			fields = append(fields, "alerts muted")
		}
		if len(fields) == 0 {
			return nil
		}
		if err := store.SetAlertLimits(ctx, tx, linkID, n, a, muted); err != nil {
			return err
		}
		_, err = s.d.Events.Record(ctx, tx, events.Event{
			Time: db.At(s.d.Now()), Type: "link.changed", Subject: links.Subject(linkID), Actor: actor,
			Payload: map[string]any{"fields": strings.Join(fields, ", ")},
		})
		return err
	})
}

func (s *Service) Scan(ctx context.Context, now time.Time, actor string) error {
	at := db.At(now)
	counts, err := store.WindowCounts(ctx, s.d.DB.R, db.At(now.Add(-Window)), at, 0)
	if err != nil || len(counts) == 0 {
		return err
	}
	defNetworks, defApps, err := s.defaults(ctx)
	if err != nil {
		return err
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, c := range counts {
			l, err := store.GetLink(ctx, tx, c.LinkID, access.All)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			lim := limitsOf(l.AlertNetworks, l.AlertApps, l.AlertsMuted, defNetworks, defApps)
			if lim.Muted || (c.Networks <= lim.Networks && c.Apps <= lim.Apps) || (!l.AlertedAt.IsZero() && now.Sub(l.AlertedAt.Time) < Window) {
				continue
			}
			if err := store.SetAlertedAt(ctx, tx, l.ID, at); err != nil {
				return err
			}
			if _, err := s.d.Events.Record(ctx, tx, events.Event{
				Time: at, Type: "link.shared_suspected", Subject: links.Subject(l.ID), Actor: actor,
				Payload: map[string]any{"networks": c.Networks, "apps": c.Apps, "window": "24h"},
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) QueueCountry(ctx context.Context, tx *sqlx.Tx, network string) error {
	pattern, err := s.d.Settings.Get(ctx, conf.NetworkCountryURL)
	if err != nil || pattern == "" || network == "" {
		return err
	}
	if has, err := store.HasNetworkCountry(ctx, tx, network); err != nil || has {
		return err
	}
	_, err = s.d.Jobs.Enqueue(ctx, tx, jobs.Request{Type: JobCountries, CoalescingKey: "network-countries", CreatedBy: events.ActorSystem})
	return err
}

func FirstAddress(network string) (string, bool) {
	p, err := netip.ParsePrefix(network)
	if err != nil {
		return "", false
	}
	return p.Masked().Addr().String(), true
}

func (s *Service) LookupCountries(ctx context.Context, now time.Time) error {
	pattern, err := s.d.Settings.Get(ctx, conf.NetworkCountryURL)
	if err != nil || pattern == "" {
		return err
	}
	nets, err := store.NetworksToLookUp(ctx, s.d.DB.R, db.At(now.Add(-lookupSince)), lookupBatch)
	if err != nil || len(nets) == 0 {
		return err
	}
	found := make([]string, len(nets))
	for i, n := range nets {
		if addr, ok := FirstAddress(n); ok {
			found[i] = geoip.Lookup(ctx, pattern, addr)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	at := db.At(now)
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for i, n := range nets {
			if err := store.PutNetworkCountry(ctx, tx, n, found[i], at); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{
		jobs.MaintenanceJob(JobSharedScan, jobs.Step{Name: "scan", Run: func(ctx context.Context, r *jobs.Run) error { return s.Scan(ctx, s.d.Now(), r.Info().Actor()) }}),
		jobs.MaintenanceJob(JobCountries, jobs.Step{Name: "lookup", Run: func(ctx context.Context, _ *jobs.Run) error { return s.LookupCountries(ctx, s.d.Now()) }}),
	}
}

func (s *Service) Schedules() []jobs.Schedule {
	return []jobs.Schedule{jobs.Periodic(JobSharedScan, 15*time.Minute, time.Minute, "shared_scan")}
}
