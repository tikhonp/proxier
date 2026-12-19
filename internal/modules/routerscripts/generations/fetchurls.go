package generations

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	FetchURLLifetime = time.Hour
	ScanEvery        = 5 * time.Minute
	JobFetchURLs     = "routerscripts.fetch_urls"
	maxUserAgent     = 256

	FetchWaiting  = "waiting"
	FetchUsed     = "used"
	FetchExpired  = "expired"
	FetchReplaced = "replaced"
)

type FetchURL = store.FetchURL

var (
	tokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	errGone    = errors.New("generations: fetch URL already used")
)

func tokenAAD(id int64) string  { return "fetch_url:" + strconv.FormatInt(id, 10) + ":token" }
func timeText(t db.Time) string { return t.UTC().Format(db.TimeLayout) }

func (s *Service) base() string {
	if s.d.BaseURL == nil {
		return ""
	}
	return s.d.BaseURL.String()
}

func (s *Service) URL(token string) string { return s.base() + "/f/" + token }
func (s *Service) MaskedURL() string       { return s.base() + "/f/••••••••" }

func (s *Service) CreateFetchURL(ctx context.Context, generationID int64, scope access.Scope, actor string) (FetchURL, string, error) {
	if _, err := s.toChange(ctx, generationID, scope); err != nil {
		return FetchURL{}, "", err
	}
	now, token := db.At(s.d.Now()), vault.NewToken()
	out := FetchURL{GenerationID: generationID, State: FetchWaiting, CreatedAt: now, CreatedBy: actor, ExpiresAt: db.At(now.Add(FetchURLLifetime))}
	err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		replaced := false
		switch old, err := store.WaitingFetchURL(ctx, tx, generationID); {
		case errors.Is(err, store.ErrNotFound):
		case err != nil:
			return err
		case now.Before(old.ExpiresAt.Time):
			replaced = true
			if err := store.EndFetchURL(ctx, tx, old.ID, FetchReplaced, now); err != nil {
				return err
			}
		default:
			if err := s.expire(ctx, tx, old, now, actor); err != nil {
				return err
			}
		}
		id, err := store.InsertFetchURL(ctx, tx, out, s.d.Vault.Lookup(token))
		if err != nil {
			return err
		}
		out.ID = id
		if err := store.SetFetchToken(ctx, tx, id, s.d.Vault.SealString(token, tokenAAD(id))); err != nil {
			return err
		}
		_, err = s.d.Events.Record(ctx, tx, events.Event{Time: now, Type: "routerscript.fetch_url_created", Subject: Subject(generationID),
			Actor: actor, Payload: map[string]any{"expires": timeText(out.ExpiresAt), "replaced": replaced}})
		return err
	})
	if err != nil {
		return FetchURL{}, "", err
	}
	return out, s.URL(token), nil
}

func (s *Service) expire(ctx context.Context, tx *sqlx.Tx, u FetchURL, now db.Time, actor string) error {
	if err := store.EndFetchURL(ctx, tx, u.ID, FetchExpired, now); err != nil {
		return err
	}
	_, err := s.d.Events.Record(ctx, tx, events.Event{Time: now, Type: "routerscript.fetch_url_expired", Subject: Subject(u.GenerationID),
		Actor: actor, Payload: map[string]any{"expired": timeText(u.ExpiresAt)}})
	return err
}

func (s *Service) Live(ctx context.Context, generationID int64) (FetchURL, string, bool, error) {
	u, err := store.WaitingFetchURL(ctx, s.d.DB.R, generationID)
	if errors.Is(err, store.ErrNotFound) || (err == nil && !u.Live(s.d.Now())) {
		return FetchURL{}, "", false, nil
	}
	if err != nil {
		return FetchURL{}, "", false, err
	}
	blob, err := store.FetchToken(ctx, s.d.DB.R, u.ID)
	if errors.Is(err, store.ErrNotFound) {
		return FetchURL{}, "", false, nil
	}
	if err != nil {
		return FetchURL{}, "", false, err
	}
	token, err := s.d.Vault.OpenString(blob, tokenAAD(u.ID))
	if err != nil {
		return FetchURL{}, "", false, err
	}
	return u, s.URL(token), true, nil
}

func (s *Service) FetchURLs(ctx context.Context, generationID int64) ([]FetchURL, error) {
	return store.FetchURLs(ctx, s.d.DB.R, generationID)
}

// Register adds /f/:token to the public group (GET only; other methods 404 without spending it).
func (s *Service) Register(g *echo.Group) { g.Any("/f/:token", s.serve) }

func (s *Service) serve(c *echo.Context) error {
	ctx, token := c.Request().Context(), c.Param("token")
	if c.Request().Method != http.MethodGet || !tokenShape.MatchString(token) {
		return echo.ErrNotFound
	}
	u, err := store.FetchURLByLookup(ctx, s.d.DB.R, s.d.Vault.Lookup(token), db.At(s.d.Now()))
	if errors.Is(err, store.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	_, body, _, g, err := s.file(ctx, u.GenerationID, access.All)
	if err != nil {
		return err
	}
	ip, ua, now := c.RealIP(), i18n.Truncate(c.Request().UserAgent(), maxUserAgent, ""), db.At(s.d.Now())
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if ok, err := store.UseFetchURL(ctx, tx, u.ID, now, ip, ua); err != nil {
			return err
		} else if !ok {
			return errGone
		}
		_, err := s.d.Events.Record(ctx, tx, events.Event{Time: now, Type: "routerscript.fetched", Subject: Subject(u.GenerationID),
			Actor: events.ActorSystem, Payload: map[string]any{"ip": ip, "user_agent": ua}})
		return err
	})
	if errors.Is(err, errGone) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	return web.Download(c, g.FileName, "text/plain; charset=utf-8", body)
}

func (s *Service) Expire(ctx context.Context, actor string) (int, error) {
	now, n := db.At(s.d.Now()), 0
	err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		n = 0
		list, err := store.ExpiredFetchURLs(ctx, tx, now)
		if err != nil {
			return err
		}
		for _, u := range list {
			if err := s.expire(ctx, tx, u, now, actor); err != nil {
				return err
			}
			n++
		}
		return nil
	})
	return n, err
}

func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{jobs.MaintenanceJob(JobFetchURLs, jobs.Step{
		Name: "expire", Run: func(ctx context.Context, r *jobs.Run) error { _, err := s.Expire(ctx, r.Info().Actor()); return err },
	})}
}

func (s *Service) Schedules() []jobs.Schedule {
	return []jobs.Schedule{jobs.Periodic(JobFetchURLs, ScanEvery, 0, "fetch_urls")}
}
