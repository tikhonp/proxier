package pages

import (
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type listRow struct {
	ID                                    int64
	Name, Description, Current, Published string
	Generations, Draft                    string
	DraftErrors                           bool
}

type listView struct {
	Rows     []listRow
	Archived bool
	NArch    int
}

func (h *handler) list(c *echo.Context) error {
	ctx := c.Request().Context()
	loc, v := i18n.From(ctx), listView{Archived: c.QueryParam("archived") == "1"}
	rows, err := h.Scripts.List(ctx, scope(ctx), v.Archived)
	if err != nil {
		return err
	}
	if v.NArch, err = h.Scripts.ArchivedCount(ctx); err != nil {
		return err
	}
	for _, r := range rows {
		cur := i18n.T(ctx, "scripts.no_version")
		if r.Current > 0 {
			cur = "v" + itoa(r.Current)
		}
		row := listRow{ID: r.ID, Name: r.Name, Description: r.Description, Current: cur, Generations: loc.Number(int64(r.Generations)), Draft: i18n.T(ctx, "scripts.draft.none")}
		if !r.PublishedAt.IsZero() {
			row.Published = loc.Date(r.PublishedAt)
		}
		if r.Generations > 0 {
			if n, err := h.Generations.AwaitingCount(ctx, r.ID, scope(ctx)); err != nil {
				return err
			} else if n > 0 {
				row.Generations += " · " + loc.N("generations.awaiting", int64(n))
			}
		}
		if r.Draft && r.DraftErrors > 0 {
			row.Draft, row.DraftErrors = loc.N("scripts.draft.problems", int64(r.DraftErrors)), true
		} else if r.Draft {
			row.Draft = loc.N("scripts.draft.params", int64(r.DraftParams))
		}
		v.Rows = append(v.Rows, row)
	}
	return web.Render(c, http.StatusOK, listPage(h.shell(c, i18n.T(ctx, "rscripts.title"), ListPath), v))
}

type newView struct {
	Name, Slug, Description, Body string
	Errs                          map[string]string
}

func (h *handler) renderNew(c *echo.Context, code int, v newView) error {
	title := i18n.T(c.Request().Context(), "scripts.new.title")
	return web.Render(c, code, newPage(h.shell(c, title, ListPath), v, title))
}

func (h *handler) create(c *echo.Context) error {
	ctx := c.Request().Context()
	body, err := formBody(c, "body", "")
	if err != nil {
		return err
	}
	v := newView{Name: c.FormValue("name"), Slug: c.FormValue("slug"), Description: c.FormValue("description"), Body: body}
	id, err := h.Scripts.Create(ctx, scripts.New{Name: v.Name, Slug: v.Slug, Description: v.Description, Body: body}, web.ActorOf(c))
	var fe store.FieldErrors
	if errors.As(err, &fe) {
		v.Errs = web.TranslateErrors(ctx, fe)
		return h.renderNew(c, http.StatusUnprocessableEntity, v)
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, ScriptHref(id)+"?created=1")
}

type detailsView struct {
	S                       scripts.Script
	Name, Slug, Description string
	Errs                    map[string]string
}

func (h *handler) renderDetails(c *echo.Context, code int, v detailsView) error {
	title := i18n.T(c.Request().Context(), "scripts.details.title", i18n.Args{"name": v.S.Name})
	return web.Render(c, code, detailsPage(h.shell(c, title, ListPath), v, title))
}

func (h *handler) details(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	v := detailsView{S: s, Name: c.FormValue("name"), Slug: c.FormValue("slug"), Description: c.FormValue("description")}
	_, err := h.Scripts.Edit(ctx, s.ID, scripts.Details{Name: v.Name, Slug: v.Slug, Description: v.Description}, web.ActorOf(c))
	var fe store.FieldErrors
	if errors.As(err, &fe) {
		if s.Current > 0 {
			v.Slug = s.Slug
		}
		v.Errs = web.TranslateErrors(ctx, fe)
		return h.renderDetails(c, http.StatusUnprocessableEntity, v)
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, ScriptHref(s.ID))
}

func (h *handler) archive(archived bool) echo.HandlerFunc {
	return h.withScript(func(c *echo.Context, s scripts.Script) error {
		if err := h.Scripts.Archive(c.Request().Context(), s.ID, archived, web.ActorOf(c)); err != nil {
			return err
		}
		return web.Redirect(c, ScriptHref(s.ID))
	})
}

type deleteView struct {
	S           scripts.Script
	Generations int
	Typed, Err  string
}

func (h *handler) renderDelete(c *echo.Context, code int, v deleteView) error {
	ctx := c.Request().Context()
	var err error
	if v.Generations, err = h.Scripts.Generations(ctx, v.S.ID); err != nil {
		return err
	}
	title := i18n.T(ctx, "scripts.delete.title", i18n.Args{"name": v.S.Name})
	return web.Render(c, code, deletePage(h.shell(c, title, ListPath), v, title))
}

func (h *handler) deletePost(c *echo.Context, s scripts.Script) error {
	ctx, v := c.Request().Context(), deleteView{S: s, Typed: c.FormValue("slug")}
	if strings.TrimSpace(v.Typed) != s.Slug {
		v.Err = i18n.T(ctx, "scripts.delete.mismatch", i18n.Args{"slug": s.Slug})
		return h.renderDelete(c, http.StatusUnprocessableEntity, v)
	}
	if err := h.Scripts.Delete(ctx, s.ID, web.ActorOf(c)); errors.Is(err, scripts.ErrHasGenerations) {
		return h.renderDelete(c, http.StatusConflict, v)
	} else if err != nil {
		return err
	}
	return web.Redirect(c, ListPath)
}
