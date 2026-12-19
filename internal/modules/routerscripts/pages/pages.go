// Package pages holds the router scripts module's handlers and templ files.
package pages

import (
	"context"
	"strconv"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/agent"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type Deps struct {
	Scripts     *scripts.Service
	Generations *generations.Service
	Agent       *agent.Service
	DB          *db.DB
	Now         func() time.Time
}

type handler struct {
	Deps
	shell func(c *echo.Context, title, path string) ui.Shell
	forms agentapi.Forms
}

const ListPath = "/router-scripts"

func ScriptHref(id int64) string             { return ListPath + "/" + i64(id) }
func GenerateHref(id int64) string           { return ScriptHref(id) + "/generate" }
func GenerationHref(id int64) string         { return ListPath + "/generations/" + i64(id) }
func i64(n int64) string                     { return strconv.FormatInt(n, 10) }
func itoa(n int) string                      { return strconv.Itoa(n) }
func scope(ctx context.Context) access.Scope { return web.Scope(ctx, access.RouterScripts) }

func Register(r web.Routes, d Deps) {
	rs := r.Area(access.RouterScripts)
	rsAll, h := rs.At(access.LevelManageAll), &handler{Deps: d, shell: r.Shell}
	rs.View.GET(ListPath, h.list)
	rsAll.GET(ListPath+"/new", func(c *echo.Context) error { return h.renderNew(c, 200, newView{}) })
	rsAll.POST(ListPath, h.create)
	rs.View.GET(ListPath+"/:id", h.withScript(h.page))
	rsAll.GET(ListPath+"/:id/details", h.withScript(func(c *echo.Context, s scripts.Script) error {
		return h.renderDetails(c, 200, detailsView{S: s, Name: s.Name, Slug: s.Slug, Description: s.Description})
	}))
	rsAll.POST(ListPath+"/:id/details", h.withScript(h.details))
	rsAll.POST(ListPath+"/:id/edit", h.withScript(h.edit))
	rsAll.POST(ListPath+"/:id/draft", h.withScript(h.saveDraft))
	rsAll.POST(ListPath+"/:id/draft/parameters", h.withScript(h.panel))
	rsAll.POST(ListPath+"/:id/draft/discard", h.withScript(h.discard))
	rsAll.GET(ListPath+"/:id/draft/revision", h.withScript(h.draftRevision))
	rsAll.GET(ListPath+"/:id/agent", h.withScript(func(c *echo.Context, s scripts.Script) error {
		return h.renderAgentForm(c, 200, s, "", "claude-code", "120", "", true)
	}))
	rsAll.POST(ListPath+"/:id/agent", h.withScript(h.agentOpen))
	rsAll.POST(ListPath+"/:id/agent/:sid/revoke", h.withScript(h.agentRevoke))
	rsAll.GET(ListPath+"/:id/publish", h.withScript(h.publishPage))
	rsAll.POST(ListPath+"/:id/publish", h.withScript(h.publish))
	rs.View.GET(ListPath+"/:id/versions/:n", h.withVersion(h.version))
	rs.View.GET(ListPath+"/:id/versions/:n/download", h.withVersion(func(c *echo.Context, s scripts.Script, ver scripts.Version) error {
		return web.Download(c, s.Slug+"-v"+itoa(ver.Number)+".rsc", "text/plain; charset=utf-8", []byte(ver.Body))
	}))
	rsAll.POST(ListPath+"/:id/versions/:n/current", h.withVersion(h.makeCurrent))
	rs.View.GET(ListPath+"/:id/diff", h.withScript(h.diff))
	rsAll.POST(ListPath+"/:id/archive", h.archive(true))
	rsAll.POST(ListPath+"/:id/unarchive", h.archive(false))
	rs.Manage.GET(ListPath+"/:id/generate", h.withScript(h.generatePage))
	rs.Manage.POST(ListPath+"/:id/generate/summary", h.withScript(h.generateSummary))
	rs.Manage.POST(ListPath+"/:id/generate", h.withScript(h.generate))
	rs.View.GET(ListPath+"/generations/:gid", h.withGen(h.generationPage))
	rs.View.GET(ListPath+"/generations/:gid/download", h.withGen(h.generationDownload))
	rs.View.GET(ListPath+"/generations/:gid/changes", h.withGen(h.generationChanges))
	rs.Manage.POST(ListPath+"/generations/:gid/fetch-url", h.withGen(h.fetchURLCreate))
	rs.Manage.GET(ListPath+"/generations/:gid/fetch-url/reveal", h.withGen(h.fetchURLReveal))
	rs.View.GET(ListPath+"/generations/:gid/after", h.withGen(h.afterArea))
	rsAll.GET(ListPath+"/:id/delete", h.withScript(func(c *echo.Context, s scripts.Script) error { return h.renderDelete(c, 200, deleteView{S: s}) }))
	rsAll.POST(ListPath+"/:id/delete", h.withScript(h.deletePost))
}

func (h *handler) withScript(fn func(*echo.Context, scripts.Script) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id, err := web.ParamID(c, "id")
		if err != nil {
			return err
		}
		s, err := h.Scripts.Get(c.Request().Context(), id)
		if err != nil {
			return web.NotFound(err, scripts.ErrNotFound)
		}
		return fn(c, s)
	}
}

func (h *handler) withVersion(fn func(*echo.Context, scripts.Script, scripts.Version) error) echo.HandlerFunc {
	return h.withScript(func(c *echo.Context, s scripts.Script) error {
		n, err := web.ParamInt(c, "n")
		if err != nil {
			return err
		}
		v, err := h.Scripts.Version(c.Request().Context(), s.ID, n)
		if err != nil {
			return web.NotFound(err, scripts.ErrNotFound, scripts.ErrNoVersion)
		}
		return fn(c, s, v)
	})
}

func (h *handler) withGen(fn func(*echo.Context, generations.Generation) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id, err := web.ParamID(c, "gid")
		if err != nil {
			return err
		}
		ctx := c.Request().Context()
		g, err := h.Generations.Get(ctx, id, scope(ctx))
		if err != nil {
			return web.NotFound(err, generations.ErrNotFound)
		}
		return fn(c, g)
	}
}

func rsCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	out := []ui.Crumb{{Label: i18n.T(ctx, "rscripts.title"), Href: ListPath}}
	if id != 0 && last != "" {
		return append(out, ui.Crumb{Label: name, Href: ScriptHref(id)}, ui.Crumb{Label: last})
	}
	if id != 0 {
		return append(out, ui.Crumb{Label: name})
	}
	return append(out, ui.Crumb{Label: last})
}

func findingText(ctx context.Context, f params.Finding) string {
	return i18n.T(ctx, f.Key, i18n.PlainArgs(f.Args))
}

func formBody(c *echo.Context, field, stored string) (string, error) {
	val, uploaded, err := web.FormFileOrText(c, "file", field, scripts.MaxBody)
	if err != nil || uploaded {
		return val, err
	}
	return scripts.Normalize(val, stored), nil
}

func nextVersion(vs []scripts.Version) int {
	if len(vs) > 0 {
		return vs[0].Number + 1
	}
	return 1
}

func makeCurrentAction(ctx context.Context, scriptID int64, ver, current int, id string, small bool) ui.Action {
	return ui.Action{
		ID: id, Label: "scripts.version.make_current", Method: "POST", Small: small,
		Href: ScriptHref(scriptID) + "/versions/" + itoa(ver) + "/current",
		Confirm: &ui.Confirm{
			Strength: 1,
			Title:    i18n.T(ctx, "scripts.current.title", i18n.Args{"version": itoa(ver)}),
			Body:     i18n.T(ctx, "scripts.current.body", i18n.Args{"version": itoa(ver), "current": itoa(current)}),
		},
	}
}
