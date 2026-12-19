package pages

import (
	"context"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type generationView struct {
	G                                 generations.Generation
	Line, Changes                     string
	Changed                           []generations.Value
	CanGenerate, HasRouters, HasLinks bool
	Activity                          []ui.EventLine
	Fetch                             fetchView
	After                             afterView
	History                           []historyRow
}

func (h *handler) generationPage(c *echo.Context, g generations.Generation) error {
	ctx := c.Request().Context()
	v := generationView{
		G: g, HasRouters: h.Generations.HasRouters(), HasLinks: h.Generations.HasLinks(),
		CanGenerate: !g.Archived && g.Current > 0 && scope(ctx).Writes(g.OwnerID),
		Line:        i18n.T(ctx, "generations.page.line", i18n.Args{"script": g.Script, "version": g.Version, "time": i18n.From(ctx).Time(g.CreatedAt), "by": web.ActorName(ctx, g.CreatedBy)}) + web.OwnerNote(ctx, g.OwnerID),
		Changes:     changesText(ctx, g.Version, g.Changed),
	}
	for _, val := range g.Values {
		if val.Changed {
			v.Changed = append(v.Changed, val)
		}
	}
	var err error
	if v.Activity, err = web.RecentActivity(ctx, h.DB.R, generations.Subject(g.ID), g.RouterName, 10, nil); err != nil {
		return err
	}
	fv, list, err := h.fetchState(ctx, g, false)
	if err != nil {
		return err
	}
	v.Fetch, v.After, v.History = fv, h.after(ctx, g, fv, list), history(ctx, list)
	return web.Render(c, http.StatusOK, generationPage(h.shell(c, g.RouterName, ListPath), v))
}

func changesText(ctx context.Context, version int, changed []string) string {
	if len(changed) == 0 {
		return i18n.T(ctx, "generations.changes.none", i18n.Args{"version": version})
	}
	return i18n.N(ctx, "generations.changes", int64(len(changed)), i18n.Args{"version": version, "names": strings.Join(changed, ", ")})
}

func (h *handler) generationDownload(c *echo.Context, g generations.Generation) error {
	ctx := c.Request().Context()
	body, err := h.Generations.Body(ctx, g.ID, scope(ctx))
	if err != nil {
		return err
	}
	return web.Download(c, g.FileName, "text/plain; charset=utf-8", body)
}

type changesView struct {
	G              generations.Generation
	Title, Summary string
	Split, Same    bool
	Diff           ui.DiffView
}

func (h *handler) generationChanges(c *echo.Context, g generations.Generation) error {
	ctx := c.Request().Context()
	unified, err := h.Generations.Changes(ctx, g.ID, scope(ctx))
	if err != nil {
		return err
	}
	split := c.QueryParam("view") == "split"
	v := changesView{
		G: g, Split: split, Same: unified == "",
		Summary: changesText(ctx, g.Version, g.Changed),
		Title:   i18n.T(ctx, "generations.changes.title", i18n.Args{"file": g.FileName}),
		Diff:    ui.SingleFileDiff(g.FileName, unified, split),
	}
	return web.Render(c, http.StatusOK, changesPage(h.shell(c, v.Title, ListPath), v))
}

type fetchView struct {
	GID                                int64
	Live, Revealed, Expired, CanChange bool
	URL, Masked, Fetch, Import         string
	MFetch, Both, State, StateClass    string
}

type afterView struct {
	GID                             int64
	Poll                            bool
	Fetch, FetchClass, FetchNote    string
	KeyParam, KeyCommands           string
	Router, RouterClass, RouterHref string
	State                           fetchView
}

type historyRow struct{ Created, Expires, State, Class string }

func hm(loc *i18n.Localizer, t time.Time) string { return t.In(loc.TZ).Format("15:04") }

func fetchCmd(v fetchView) string {
	if v.Revealed {
		return v.Fetch
	}
	return v.MFetch
}

func (h *handler) fetchState(ctx context.Context, g generations.Generation, revealed bool) (fetchView, []generations.FetchURL, error) {
	loc := i18n.From(ctx)
	v := fetchView{GID: g.ID, Revealed: revealed, Masked: h.Generations.MaskedURL(), CanChange: scope(ctx).Writes(g.OwnerID)}
	u, link, live, err := h.Generations.Live(ctx, g.ID)
	if err != nil {
		return v, nil, err
	}
	list, err := h.Generations.FetchURLs(ctx, g.ID)
	if err != nil {
		return v, nil, err
	}
	switch {
	case live:
		v.Live, v.URL = true, link
		v.Fetch, v.Import = generations.Commands(link, g.Slug)
		v.MFetch, _ = generations.Commands(v.Masked, g.Slug)
		v.Both = v.Fetch + "\n" + v.Import
		mins := int64((u.ExpiresAt.Sub(h.Now()) + time.Minute - 1) / time.Minute)
		v.State = i18n.N(ctx, "generations.fetch.expires", mins, i18n.Args{"time": hm(loc, u.ExpiresAt.Time)})
	case len(list) == 0:
		v.State, v.StateClass = i18n.T(ctx, "generations.fetch.none"), "subtle"
	case list[0].State == generations.FetchUsed:
		v.State, v.StateClass = i18n.T(ctx, "generations.fetch.used", i18n.Args{"time": hm(loc, list[0].EndedAt.Time)}), "foam"
	default:
		v.State, v.StateClass, v.Expired = i18n.T(ctx, "generations.fetch.expired"), "gold", true
	}
	return v, list, nil
}

func (h *handler) after(ctx context.Context, g generations.Generation, state fetchView, list []generations.FetchURL) afterView {
	loc, now, a := i18n.From(ctx), h.Now(), afterView{GID: g.ID, State: state}
	t := func(k string, args ...i18n.Args) string { return i18n.T(ctx, "generations."+k, args...) }
	var used, ended *generations.FetchURL
	for i := range list {
		if list[i].State == generations.FetchUsed && used == nil {
			used = &list[i]
		}
		if ended == nil && list[i].State != generations.FetchReplaced {
			ended = &list[i]
		}
	}
	switch {
	case state.Live:
		a.Fetch, a.FetchClass, a.FetchNote, a.Poll = t("after.fetch.waiting"), "gold", t("after.fetch.waiting_note"), true
	case used != nil:
		a.Fetch, a.FetchClass = t("after.fetch.done", i18n.Args{"time": hm(loc, used.EndedAt.Time), "ip": used.IP}), "foam"
		if used.UserAgent != "" {
			a.Fetch += " · " + used.UserAgent
		}
	case ended != nil:
		a.Fetch, a.FetchClass = t("after.fetch.expired"), "subtle"
	default:
		a.Fetch, a.FetchClass = t("after.fetch.none"), "subtle"
	}
	for _, val := range g.Values {
		if val.Source == "key" {
			a.KeyParam = val.Name
		}
	}
	if a.KeyParam == "" && g.Router != nil {
		a.KeyCommands = g.Router.KeyCommands
	}
	switch r := g.Router; {
	case r == nil && g.RouterGone:
		a.Router, a.RouterClass = t("after.router.removed"), "subtle"
	case r == nil:
		a.Router, a.RouterClass = t("after.router.none"), "subtle"
	default:
		a.RouterHref = "/routing/routers/" + i64(r.ID)
		switch r.State {
		case "awaiting":
			if now.Before(r.AwaitingUntil) {
				key, args := "after.router.awaiting", i18n.Args{"name": r.Name, "date": loc.ShortDate(r.AwaitingUntil)}
				if r.Jump != "" {
					jump := r.Jump
					if host, port, err := net.SplitHostPort(jump); err == nil && port == "22" {
						jump = host
					}
					key, args["jump"] = "after.router.awaiting_jump", jump
				}
				a.Router, a.RouterClass, a.Poll = t(key, args), "gold", true
			} else {
				a.Router, a.RouterClass = t("after.router.never"), "love"
			}
		case "active":
			conn := t("after.router.connected", i18n.Args{"time": hm(loc, r.ConnectedAt)})
			switch r.LastResult {
			case "synced":
				a.Router, a.RouterClass = conn+" · "+t("after.router.synced", i18n.Args{"time": hm(loc, r.LastSyncAt)}), "foam"
			case "failed":
				a.Router, a.RouterClass = conn+" · "+t("after.router.failed", i18n.Args{"error": r.LastError}), "love"
			default:
				a.Router, a.RouterClass, a.Poll = conn+" · "+t("after.router.queued"), "gold", true
			}
		default:
			a.Router, a.RouterClass = t("router_state."+r.State), "subtle"
		}
	}
	return a
}

func history(ctx context.Context, list []generations.FetchURL) []historyRow {
	loc := i18n.From(ctx)
	t := func(k string, args ...i18n.Args) string { return i18n.T(ctx, "generations.history."+k, args...) }
	out := make([]historyRow, len(list))
	for i, u := range list {
		r := historyRow{
			Created: t("created", i18n.Args{"time": loc.Time(u.CreatedAt.Time), "by": web.ActorName(ctx, u.CreatedBy)}),
			Expires: t("expires", i18n.Args{"time": loc.Time(u.ExpiresAt.Time)}),
		}
		switch u.State {
		case generations.FetchUsed:
			r.State, r.Class = t("used", i18n.Args{"time": loc.Time(u.EndedAt.Time), "ip": u.IP}), "foam"
			if u.UserAgent != "" {
				r.State += " · " + u.UserAgent
			}
		case generations.FetchExpired, generations.FetchReplaced:
			r.State, r.Class = t(u.State, i18n.Args{"time": loc.Time(u.EndedAt.Time)}), "subtle"
		default:
			r.State, r.Class = t("waiting"), "gold"
		}
		out[i] = r
	}
	return out
}

func (h *handler) fetchURLCreate(c *echo.Context, g generations.Generation) error {
	ctx := c.Request().Context()
	if _, _, err := h.Generations.CreateFetchURL(ctx, g.ID, scope(ctx), web.ActorOf(c)); err != nil {
		return err
	}
	return web.Redirect(c, GenerationHref(g.ID)+"#fetch-url")
}

func (h *handler) fetchURLReveal(c *echo.Context, g generations.Generation) error {
	v, _, err := h.fetchState(c.Request().Context(), g, c.QueryParam("hide") != "1")
	if err != nil {
		return err
	}
	return web.Render(c, http.StatusOK, fetchURLBox(v))
}

func (h *handler) afterArea(c *echo.Context, g generations.Generation) error {
	ctx := c.Request().Context()
	v, list, err := h.fetchState(ctx, g, false)
	if err != nil {
		return err
	}
	return web.Render(c, http.StatusOK, afterFragment(h.after(ctx, g, v, list), true))
}
