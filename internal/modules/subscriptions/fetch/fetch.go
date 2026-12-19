// Package fetch serves GET/HEAD /s/{token}, detects clients, and records each fetch.
package fetch

import (
	"bytes"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"regexp"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/alerts"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/linkpage"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

const (
	MaxUA             = 256
	pageFormat        = "page"
	allUnhealthyEvery = time.Hour
)

var (
	tokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{20,64}$`)
	apps       = []struct {
		Family   string
		Patterns []string
	}{
		{store.PreviewApp, []string{"google-read-aloud", "telegrambot", "whatsapp", "facebookexternalhit", "slackbot", "discordbot", "twitterbot", "linkedinbot", "skypeuripreview", "vkshare"}},
		{"Happ", []string{"happ"}}, {"v2RayTun", []string{"v2raytun"}}, {"Hiddify", []string{"hiddify"}},
		{"Shadowrocket", []string{"shadowrocket"}}, {"Streisand", []string{"streisand"}}, {"v2rayNG", []string{"v2rayng"}},
		{"v2rayN", []string{"v2rayn"}}, {"FoXray", []string{"foxray"}}, {"Throne", []string{"throne"}},
		{"NekoBox / NekoRay", []string{"nekobox", "nekoray"}}, {"Karing", []string{"karing"}}, {"INCY", []string{"incy"}},
		{"Stash", []string{"stash"}}, {"sing-box", []string{"sing-box", "sfi", "sfa", "sfm"}},
		{"Clash / mihomo", []string{"clash", "mihomo", "meta"}}, {"Browser", []string{"mozilla"}},
		{"curl / scripts", []string{"curl", "wget", "python", "go-http-client"}},
	}
)

func Detect(userAgent string) string {
	ua := strings.ToLower(userAgent)
	for _, a := range apps {
		for _, p := range a.Patterns {
			if strings.Contains(ua, p) {
				return a.Family
			}
		}
	}
	return ""
}

func TrimUA(ua string) string { return i18n.Truncate(ua, MaxUA, "") }

// Network returns ip's /24 (IPv4, unmapped) or /48 (IPv6) prefix.
func Network(ip netip.Addr) string {
	if !ip.IsValid() {
		return ""
	}
	ip = ip.Unmap()
	bits := 48
	if ip.Is4() {
		bits = 24
	}
	p, err := ip.Prefix(bits)
	if err != nil {
		return ""
	}
	return p.Masked().String()
}

type Deps struct {
	Links  *links.Service
	DB     *db.DB
	Events *events.Catalog
	Alerts *alerts.Service
	Log    *slog.Logger
	Now    func() time.Time
}

type Service struct{ d Deps }

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}

func (s *Service) Register(g *echo.Group) {
	g.GET("/s/:token", s.serve)
	g.HEAD("/s/:token", s.serve)
}

func (s *Service) serve(c *echo.Context) error {
	ctx, token := c.Request().Context(), c.Param("token")
	if !tokenShape.MatchString(token) {
		return echo.ErrNotFound
	}
	l, ok, err := s.d.Links.ByToken(ctx, token)
	if err != nil {
		return err
	}
	if !ok {
		return echo.ErrNotFound
	}
	if ended, err := s.d.Links.Ended(ctx, l); err != nil {
		return err
	} else if ended {
		return echo.ErrNotFound
	}
	query := c.QueryParam("format")
	sv, err := s.d.Links.Serve(ctx, l, query, false)
	if errors.Is(err, output.ErrBadFormat) {
		return echo.NewHTTPError(http.StatusBadRequest, http.StatusText(http.StatusBadRequest))
	}
	if err != nil {
		return err
	}
	h := c.Response().Header()
	if query == "" {
		h.Set("Vary", "Accept, User-Agent")
		if wantsPage(c.Request()) {
			return s.page(c, l, token, sv)
		}
	}
	head := c.Request().Method == http.MethodHead
	if !head {
		s.record(c, l, sv.Format, sv.Response)
	}
	for _, hd := range sv.Headers {
		h[hd.Name] = []string{hd.Value} // keep lowercase header names for apps
	}
	h.Set("Content-Type", "text/plain; charset=utf-8")
	if head {
		return c.NoContent(http.StatusOK)
	}
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", sv.Body)
}

func wantsPage(r *http.Request) bool {
	app := Detect(r.UserAgent())
	return app == store.PreviewApp || app == "Browser" && strings.Contains(strings.ToLower(strings.Join(r.Header.Values("Accept"), ",")), "text/html")
}

func (s *Service) page(c *echo.Context, l links.Link, token string, sv links.Served) error {
	if c.Request().Method == http.MethodHead {
		c.Response().Header().Set("Content-Type", "text/html; charset=utf-8")
		return c.NoContent(http.StatusOK)
	}
	v := linkpage.View{Outcome: sv.Outcome, Contact: sv.Contact}
	if v.Works() {
		v.Title, v.Expires, v.URL, v.Open = sv.Title, l.Expires, s.d.Links.URL(token), linkpage.PlatformOf(c.Request().UserAgent())
	} else {
		v.Message = output.StubText(sv.Loc, sv.Outcome, l.Expires, "")
	}
	var buf bytes.Buffer
	if err := linkpage.Page(v).Render(i18n.WithLocalizer(c.Request().Context(), sv.Loc), &buf); err != nil {
		return err
	}
	s.record(c, l, pageFormat, sv.Response)
	return c.Blob(http.StatusOK, "text/html; charset=utf-8", buf.Bytes())
}

func (s *Service) record(c *echo.Context, l links.Link, format string, resp output.Response) {
	if err := s.write(c, l, format, resp); err != nil {
		s.d.Log.Error("subscriptions: record fetch", "link", l.ID, "error", err)
	}
}

func (s *Service) write(c *echo.Context, l links.Link, format string, resp output.Response) error {
	ctx, ip := c.Request().Context(), c.RealIP()
	addr, _ := netip.ParseAddr(ip)
	network, ua := Network(addr), c.Request().UserAgent()
	app, now := Detect(ua), db.At(s.d.Now())
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := store.InsertFetch(ctx, tx, store.Fetch{
			LinkID: l.ID, At: now, IP: ip, Network: network, UserAgent: TrimUA(ua), App: app, Format: format, Outcome: resp.Outcome,
		}); err != nil {
			return err
		}
		if err := store.SetLastFetch(ctx, tx, l.ID, now, app, network); err != nil {
			return err
		}
		if s.d.Alerts != nil {
			if err := s.d.Alerts.QueueCountry(ctx, tx, network); err != nil {
				return err
			}
		}
		if !resp.AllHidden {
			return nil
		}
		sub, err := store.GetSubscription(ctx, tx, l.SubscriptionID, access.All)
		if err != nil || (!sub.AllUnhealthyAt.IsZero() && now.Sub(sub.AllUnhealthyAt.Time) < allUnhealthyEvery) {
			return err
		}
		if err := store.SetAllUnhealthy(ctx, tx, sub.ID, now); err != nil {
			return err
		}
		names := make([]string, len(resp.Served))
		for i, sv := range resp.Served {
			names[i] = sv.Name
		}
		_, err = s.d.Events.Record(ctx, tx, events.Event{
			Time: now, Type: "subscription.all_unhealthy", Subject: subs.Subject(sub.ID), Actor: events.ActorSystem,
			Payload: map[string]any{"servers": strings.Join(names, ", "), "count": len(names)},
		})
		return err
	})
}
