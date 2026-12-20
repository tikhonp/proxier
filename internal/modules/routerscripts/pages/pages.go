// Package pages holds the router scripts module's handlers and templ files.
package pages

import (
	"context"
	"errors"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/agent"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const ListPath = "/router-scripts"

type (
	Deps struct {
		Scripts     *scripts.Service
		Generations *generations.Service
		Agent       *agent.Service
		DB          *db.DB
		Now         func() time.Time
	}
	handler struct {
		Deps
		shell func(c *echo.Context, title, path string) ui.Shell
		forms agentapi.Forms
	}
	listRow struct {
		ID                                                 int64
		Name, Description, Current, Published, Gens, Draft string
		DraftErrors                                        bool
	}
	metaForm struct {
		Name, Slug, Description string
		Errs                    map[string]string
	}
	panelView struct {
		Live     bool
		P        params.Script
		Vals     map[string]string
		Findings []params.Finding
	}
	scriptView struct {
		S                             scripts.Script
		Line, Band, BodyErr, Body     string
		Stale, Draft, CanGenerate     bool
		BasedOn, Revision, Next, Gens int
		Panel                         panelView
		Versions                      []scripts.Version
		GenRows                       []generations.Row
		Activity                      []ui.EventLine
		Agent                         *ui.AgentBandView
	}
	publishView struct {
		S                        scripts.Script
		Next, Revision, Gens     int
		Errors, Warnings         []params.Finding
		Notes, NotesErr          string
		Confirm, Unticked, Stale bool
	}
	versionView struct {
		S        scripts.Script
		V        scripts.Version
		Info     string
		Lines    []ui.CodeLine
		Panel    panelView
		Others   []ui.FilterOption
		DiffFrom int
	}
	genField struct {
		P                                                        params.Param
		Desc, Value, Placeholder, Err, Lock, LockNote, LockValue string
		Lockable, Changed                                        bool
	}
	genView struct {
		V                                                generations.View
		HostPh, RouterLock, GoLabel, ListVal, SecretNote string
		Versions, Subs, Links, Lists, Routers, Jumps     []ui.FilterOption
		Fields                                           map[string]genField
		Errs                                             map[string]string
		Problems, Steps, Warnings                        []string
		FillsNote                                        bool
	}
	kvRow     struct{ Label, Href, Text, MetaClass, Meta, TailHref, TailText, TailAction string }
	afterItem struct{ Title, Href, Class, Text, Note, Code string }
	fetchView struct {
		GID                                                         int64
		Live, Revealed, Expired, CanChange                          bool
		URL, Masked, Fetch, Import, MFetch, Both, State, StateClass string
	}
	historyRow     struct{ Created, Expires, State, Class string }
	generationView struct {
		G                 generations.Generation
		Line              string
		Info              []kvRow
		Changed           []generations.Value
		CanGenerate, Poll bool
		Activity          []ui.EventLine
		Fetch             fetchView
		After             []afterItem
		History           []historyRow
	}
)

var (
	routerKinds = map[string]string{"awaiting": "unknown", "active": "ok", "paused": "paused", "removing": "gone", "removed": "gone"}
	bandKeys    = [][2]string{{"created", "scripts.band.created"}, {"saved", "scripts.band.saved"}, {"published", "scripts.band.published"}, {"current", "scripts.band.current"}, {"discarded", "scripts.band.discarded"}, {"revoked", "rscripts.agent.band.revoked"}}
	scriptNF    = []error{scripts.ErrNotFound, scripts.ErrNoVersion, scripts.ErrNoDraft}
)

func ScriptHref(id int64) string                              { return ListPath + "/" + i64(id) }
func GenerateHref(id int64) string                            { return ScriptHref(id) + "/generate" }
func GenerationHref(id int64) string                          { return ListPath + "/generations/" + i64(id) }
func agentHref(id int64) string                               { return ScriptHref(id) + "/agent" }
func i64(n int64) string                                      { return strconv.FormatInt(n, 10) }
func itoa(n int) string                                       { return strconv.Itoa(n) }
func scope(ctx context.Context) access.Scope                  { return web.Scope(ctx, access.RouterScripts) }
func tr(ctx context.Context, k string, a ...i18n.Args) string { return i18n.T(ctx, k, a...) }
func findingText(ctx context.Context, f params.Finding) string {
	return tr(ctx, f.Key, i18n.PlainArgs(f.Args))
}
func formInt(c *echo.Context, k string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(c.FormValue(k)))
	return n
}
func hm(loc *i18n.Localizer, t time.Time) string { return t.In(loc.TZ).Format("15:04") }
func (h *handler) sh(c *echo.Context, t string) ui.Shell {
	return h.shell(c, t, ListPath)
}
func (h *handler) shT(c *echo.Context, k string, a ...i18n.Args) ui.Shell {
	return h.shell(c, tr(c.Request().Context(), k, a...), ListPath)
}
func readMeta(c *echo.Context) metaForm {
	return metaForm{Name: c.FormValue("name"), Slug: c.FormValue("slug"), Description: c.FormValue("description")}
}
func opt(v, l string) ui.FilterOption          { return ui.FilterOption{Value: v, Label: l} }
func err1[T any](_ T, err error) error         { return err }
func err2[A, B any](_ A, _ B, err error) error { return err }
func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func grab[T any](ep *error, fn func() (T, error)) (v T) {
	if *ep == nil {
		v, *ep = fn()
	}
	return v
}
func find[T any](xs []T, ok func(T) bool) *T {
	if i := slices.IndexFunc(xs, ok); i >= 0 {
		return &xs[i]
	}
	return nil
}
func redirOr(c *echo.Context, err error, href string) error {
	if err != nil {
		return err
	}
	return web.Redirect(c, href)
}
func dlOr(c *echo.Context, name string, body []byte, err error) error {
	if err != nil {
		return err
	}
	return web.Download(c, name, "text/plain; charset=utf-8", body)
}
func nextVersion(vs []scripts.Version) int {
	if len(vs) > 0 {
		return vs[0].Number + 1
	}
	return 1
}
func mapOpts[T any](xs []T, first *ui.FilterOption, fn func(T) ui.FilterOption) (out []ui.FilterOption) {
	if first != nil {
		out = append(out, *first)
	}
	for _, x := range xs {
		out = append(out, fn(x))
	}
	return out
}
func rsCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	out := []ui.Crumb{{Label: tr(ctx, "rscripts.title"), Href: ListPath}}
	if id != 0 {
		out = append(out, ui.Crumb{Label: name, Href: pick(last != "", ScriptHref(id), "")})
	}
	if last != "" {
		out = append(out, ui.Crumb{Label: last})
	}
	return out
}
func formBody(c *echo.Context, field, stored string) (string, error) {
	val, uploaded, err := web.FormFileOrText(c, "file", field, scripts.MaxBody)
	return pick(err != nil || uploaded, val, scripts.Normalize(val, stored)), err
}
func makeCurrentAction(ctx context.Context, scriptID int64, ver, current int, id string, small bool) ui.Action {
	return ui.Action{
		ID: id, Label: "scripts.version.make_current", Method: "POST", Small: small, Href: ScriptHref(scriptID) + "/versions/" + itoa(ver) + "/current",
		Confirm: &ui.Confirm{Strength: 1, Title: tr(ctx, "scripts.current.title", i18n.Args{"version": itoa(ver)}), Body: tr(ctx, "scripts.current.body", i18n.Args{"version": itoa(ver), "current": itoa(current)})},
	}
}

func Register(r web.Routes, d Deps) {
	rs := r.Area(access.RouterScripts)
	rsAll, h, id, gen := rs.At(access.LevelManageAll), &handler{Deps: d, shell: r.Shell}, ListPath+"/:id", ListPath+"/generations/:gid"
	ws := func(fn func(*echo.Context, scripts.Script) error) echo.HandlerFunc {
		return web.WithID("id", h.loadSc, fn)
	}
	wd := func(fn func(*echo.Context, scripts.Script, scripts.Draft) error) echo.HandlerFunc {
		return ws(h.withDraft(fn))
	}
	wg := func(fn func(*echo.Context, generations.Generation) error) echo.HandlerFunc {
		return web.WithID("gid", h.loadGn, fn)
	}
	wv := func(fn func(*echo.Context, scripts.Script, scripts.Version) error) echo.HandlerFunc {
		return ws(h.withVer(fn))
	}
	arch := func(on bool) echo.HandlerFunc {
		return web.PostAct("id", h.loadSc, func(ctx context.Context, s scripts.Script, a string) error {
			return h.Scripts.Archive(ctx, s.ID, on, a)
		}, func(s scripts.Script) string { return ScriptHref(s.ID) })
	}
	rs.View.GET(ListPath, h.list)
	rsAll.GET(ListPath+"/new", func(c *echo.Context) error {
		return web.Render(c, 200, newPage(h.shT(c, "scripts.new.title"), metaForm{}, ""))
	})
	rsAll.POST(ListPath, h.create)
	rs.View.GET(id, ws(h.page))
	rsAll.GET(id+"/details", ws(func(c *echo.Context, s scripts.Script) error {
		return web.Render(c, 200, detailsPage(h.shT(c, "scripts.details.title", i18n.Args{"name": s.Name}), s, metaForm{s.Name, s.Slug, s.Description, nil}))
	}))
	rsAll.POST(id+"/details", ws(h.details))
	rsAll.POST(id+"/edit", web.PostAct("id", h.loadSc, func(ctx context.Context, s scripts.Script, a string) error {
		return web.NotFound(err1(h.Scripts.EditDraft(ctx, s.ID, a)), scriptNF...)
	}, func(s scripts.Script) string { return ScriptHref(s.ID) + "#draft" }))
	rsAll.POST(id+"/draft", wd(h.saveDraft))
	rsAll.POST(id+"/draft/parameters", ws(h.panel))
	rsAll.POST(id+"/draft/discard", ws(h.discard))
	rsAll.GET(id+"/draft/revision", ws(h.draftRevision))
	rsAll.GET(id+"/agent", wd(func(c *echo.Context, s scripts.Script, d scripts.Draft) error {
		return h.renderAgentForm(c, 200, s, d, "", "claude-code", "120", "", true)
	}))
	rsAll.POST(id+"/agent", ws(h.agentOpen))
	rsAll.POST(id+"/agent/:sid/revoke", ws(h.agentRevoke))
	rsAll.GET(id+"/publish", wd(func(c *echo.Context, s scripts.Script, d scripts.Draft) error {
		return h.renderPublish(c, 200, publishView{S: s, Revision: d.Revision})
	}))
	rsAll.POST(id+"/publish", ws(h.publish))
	rs.View.GET(id+"/versions/:n", wv(h.version))
	rs.View.GET(id+"/versions/:n/download", wv(func(c *echo.Context, s scripts.Script, ver scripts.Version) error {
		return dlOr(c, s.Slug+"-v"+itoa(ver.Number)+".rsc", []byte(ver.Body), nil)
	}))
	rsAll.POST(id+"/versions/:n/current", wv(func(c *echo.Context, s scripts.Script, ver scripts.Version) error {
		return redirOr(c, web.NotFound(h.Scripts.MakeCurrent(c.Request().Context(), s.ID, ver.Number, web.ActorOf(c)), scripts.ErrNotFound, scripts.ErrNoVersion), ScriptHref(s.ID)+"?current="+itoa(ver.Number))
	}))
	rs.View.GET(id+"/diff", ws(h.diff))
	rsAll.POST(id+"/archive", arch(true))
	rsAll.POST(id+"/unarchive", arch(false))
	rs.Manage.GET(id+"/generate", ws(h.generatePage))
	rs.Manage.POST(id+"/generate/summary", ws(h.generateSummary))
	rs.Manage.POST(id+"/generate", ws(h.generate))
	rs.View.GET(gen, wg(h.generationPage))
	rs.View.GET(gen+"/download", wg(h.genDownload))
	rs.View.GET(gen+"/changes", wg(h.generationChanges))
	rs.Manage.POST(gen+"/fetch-url", web.PostAct("gid", h.loadGn, func(ctx context.Context, g generations.Generation, a string) error {
		return err2(h.Generations.CreateFetchURL(ctx, g.ID, scope(ctx), a))
	}, func(g generations.Generation) string { return GenerationHref(g.ID) + "#fetch-url" }))
	rs.Manage.GET(gen+"/fetch-url/reveal", wg(func(c *echo.Context, g generations.Generation) error { return h.fetchFrag(c, g, false) }))
	rs.View.GET(gen+"/after", wg(func(c *echo.Context, g generations.Generation) error { return h.fetchFrag(c, g, true) }))
	rsAll.GET(id+"/delete", ws(func(c *echo.Context, s scripts.Script) error { return h.renderDelete(c, 200, s, "", "") }))
	rsAll.POST(id+"/delete", ws(h.deletePost))
}
func (h *handler) loadSc(ctx context.Context, id int64) (scripts.Script, error) {
	s, err := h.Scripts.Get(ctx, id)
	return s, web.NotFound(err, scripts.ErrNotFound)
}
func (h *handler) loadGn(ctx context.Context, id int64) (generations.Generation, error) {
	g, err := h.Generations.Get(ctx, id, scope(ctx))
	return g, web.NotFound(err, generations.ErrNotFound)
}
func (h *handler) genDownload(c *echo.Context, g generations.Generation) error {
	b, err := h.Generations.Body(c.Request().Context(), g.ID, scope(c.Request().Context()))
	return dlOr(c, g.FileName, b, err)
}
func (h *handler) fetchFrag(c *echo.Context, g generations.Generation, isAfter bool) error {
	ctx := c.Request().Context()
	v, list, err := h.fetchState(ctx, g, !isAfter && c.QueryParam("hide") != "1")
	if err != nil {
		return err
	}
	if !isAfter {
		return web.Render(c, 200, fetchURLBox(v))
	}
	items, poll := h.after(ctx, g, v, list)
	return web.Render(c, 200, afterFragment(v, items, poll, true))
}
func (h *handler) withDraft(fn func(*echo.Context, scripts.Script, scripts.Draft) error) func(*echo.Context, scripts.Script) error {
	return func(c *echo.Context, s scripts.Script) error {
		d, err := h.Scripts.Draft(c.Request().Context(), s.ID)
		if errors.Is(err, scripts.ErrNoDraft) {
			return web.Redirect(c, ScriptHref(s.ID))
		}
		if err != nil {
			return err
		}
		return fn(c, s, d)
	}
}
func (h *handler) withVer(fn func(*echo.Context, scripts.Script, scripts.Version) error) func(*echo.Context, scripts.Script) error {
	return func(c *echo.Context, s scripts.Script) error {
		n, err := web.ParamInt(c, "n")
		v := grab(&err, func() (scripts.Version, error) { return h.Scripts.Version(c.Request().Context(), s.ID, n) })
		if err != nil {
			return web.NotFound(err, scripts.ErrNotFound, scripts.ErrNoVersion)
		}
		return fn(c, s, v)
	}
}
func (h *handler) list(c *echo.Context) error {
	ctx, err := c.Request().Context(), error(nil)
	loc, archived := i18n.From(ctx), c.QueryParam("archived") == "1"
	rows := grab(&err, func() ([]scripts.Summary, error) { return h.Scripts.List(ctx, scope(ctx), archived) })
	nArch := grab(&err, func() (int, error) { return h.Scripts.ArchivedCount(ctx) })
	out := make([]listRow, 0, len(rows))
	for _, r := range rows {
		row := listRow{
			ID: r.ID, Name: r.Name, Description: r.Description, Current: pick(r.Current > 0, "v"+itoa(r.Current), tr(ctx, "scripts.no_version")),
			Published: pick(r.PublishedAt.IsZero(), "", loc.Date(r.PublishedAt)), Gens: loc.Number(int64(r.Generations)), Draft: tr(ctx, "scripts.draft.none"),
		}
		if r.Generations > 0 {
			if n := grab(&err, func() (int, error) { return h.Generations.AwaitingCount(ctx, r.ID, scope(ctx)) }); n > 0 {
				row.Gens += " · " + loc.N("generations.awaiting", int64(n))
			}
		}
		if r.Draft {
			row.DraftErrors = r.DraftErrors > 0
			row.Draft = pick(row.DraftErrors, loc.N("scripts.draft.problems", int64(r.DraftErrors)), loc.N("scripts.draft.params", int64(r.DraftParams)))
		}
		out = append(out, row)
	}
	if err != nil {
		return err
	}
	return web.Render(c, 200, listPage(h.shT(c, "rscripts.title"), out, archived, nArch))
}
func (h *handler) create(c *echo.Context) error {
	ctx, err, m := c.Request().Context(), error(nil), readMeta(c)
	body := grab(&err, func() (string, error) { return formBody(c, "body", "") })
	id := grab(&err, func() (int64, error) {
		return h.Scripts.Create(ctx, scripts.New{Name: m.Name, Slug: m.Slug, Description: m.Description, Body: body}, web.ActorOf(c))
	})
	if fe := (db.FieldErrors{}); errors.As(err, &fe) {
		m.Errs = web.TranslateErrors(ctx, fe)
		return web.Render(c, 422, newPage(h.shT(c, "scripts.new.title"), m, body))
	}
	return redirOr(c, err, ScriptHref(id)+"?created=1")
}
func (h *handler) details(c *echo.Context, s scripts.Script) error {
	ctx, m := c.Request().Context(), readMeta(c)
	_, err := h.Scripts.Edit(ctx, s.ID, scripts.Details{Name: m.Name, Slug: m.Slug, Description: m.Description}, web.ActorOf(c))
	if fe := (db.FieldErrors{}); errors.As(err, &fe) {
		m.Slug, m.Errs = pick(s.Current > 0, s.Slug, m.Slug), web.TranslateErrors(ctx, fe)
		return web.Render(c, 422, detailsPage(h.shT(c, "scripts.details.title", i18n.Args{"name": s.Name}), s, m))
	}
	return redirOr(c, err, ScriptHref(s.ID))
}
func (h *handler) renderDelete(c *echo.Context, code int, s scripts.Script, typed, errMsg string) error {
	ctx := c.Request().Context()
	gens, err := h.Scripts.Generations(ctx, s.ID)
	if err != nil {
		return err
	}
	sh := h.shT(c, "scripts.delete.title", i18n.Args{"name": s.Name})
	if gens > 0 {
		return web.Render(c, code, deleteBlockedPage(sh, s, gens))
	}
	return web.Render(c, code, ui.DeletePage(sh, ui.DeletePageView{
		Crumbs: rsCrumbs(ctx, s.ID, s.Name, tr(ctx, "scripts.delete")), Title: sh.Title, Body: tr(ctx, "scripts.delete.body"),
		Action: ScriptHref(s.ID) + "/delete", SubmitLabel: tr(ctx, "scripts.delete.go", i18n.Args{"name": s.Name}), SubmitAction: "rs.delete_confirm",
		CancelHref: ScriptHref(s.ID), TypeName: s.Slug, TypeNameLabel: tr(ctx, "ui.type_name", i18n.Args{"name": s.Slug}), Typed: typed, Err: errMsg,
	}))
}
func (h *handler) deletePost(c *echo.Context, s scripts.Script) error {
	ctx, typed := c.Request().Context(), pick(c.FormValue("name") != "", c.FormValue("name"), c.FormValue("slug"))
	if strings.TrimSpace(typed) != s.Slug {
		return h.renderDelete(c, 422, s, typed, tr(ctx, "scripts.delete.mismatch", i18n.Args{"slug": s.Slug}))
	}
	if err := h.Scripts.Delete(ctx, s.ID, web.ActorOf(c)); errors.Is(err, scripts.ErrHasGenerations) {
		return h.renderDelete(c, 409, s, typed, "")
	} else {
		return redirOr(c, err, ListPath)
	}
}
func (h *handler) panel(c *echo.Context, s scripts.Script) error {
	ctx, basedOn := c.Request().Context(), 0
	if d, err := h.Scripts.Draft(ctx, s.ID); err == nil {
		basedOn = d.BasedOn
	} else if !errors.Is(err, scripts.ErrNoDraft) {
		return err
	}
	p, fs, err := h.Scripts.ReportFor(ctx, s.ID, c.FormValue("body"), basedOn)
	if err != nil {
		return err
	}
	return web.Render(c, 200, paramsPanel(panelView{true, p, params.Eval(p, nil), fs}))
}
func (h *handler) page(c *echo.Context, s scripts.Script) error {
	ctx, v := c.Request().Context(), scriptView{S: s}
	for _, b := range bandKeys {
		val := c.QueryParam(b[0])
		if b[0] == "published" || b[0] == "current" {
			if val != "" {
				v.Band = tr(ctx, b[1], i18n.Args{"version": val})
				break
			}
		} else if val == "1" {
			v.Band = tr(ctx, b[1])
			break
		}
	}
	if d, err := h.Scripts.Draft(ctx, s.ID); err == nil {
		v.Draft, v.BasedOn, v.Body, v.Revision = true, d.BasedOn, d.Body, d.Revision
	} else if !errors.Is(err, scripts.ErrNoDraft) {
		return err
	}
	return h.renderPage(c, 200, v)
}
func (h *handler) renderPage(c *echo.Context, code int, v scriptView) error {
	ctx, s, err := c.Request().Context(), v.S, error(nil)
	v.Versions = grab(&err, func() ([]scripts.Version, error) { return h.Scripts.Versions(ctx, s.ID) })
	v.Gens = grab(&err, func() (int, error) { return h.Scripts.Generations(ctx, s.ID) })
	v.GenRows = grab(&err, func() ([]generations.Row, error) { return h.Generations.OfScript(ctx, s.ID, scope(ctx)) })
	if err == nil && v.Draft {
		if p, fs, e := h.Scripts.ReportFor(ctx, s.ID, v.Body, v.BasedOn); e != nil {
			err = e
		} else {
			v.Panel, v.Agent = panelView{true, p, params.Eval(p, nil), fs}, grab(&err, func() (*ui.AgentBandView, error) { return h.agentBand(c, s.ID) })
		}
	}
	v.Activity = grab(&err, func() ([]ui.EventLine, error) {
		return web.RecentActivity(ctx, h.DB.R, scripts.Subject(s.ID), s.Name, 10, func(e events.Event, _ i18n.Args) (string, string) {
			return pick(e.Type == "routerscript.archived", pick(events.Bool(e.Payload, "archived"), "scripts.event.archived", "scripts.event.unarchived"), ""), ""
		})
	})
	if err != nil {
		return err
	}
	v.Next, v.CanGenerate = nextVersion(v.Versions), !s.Archived && s.Current > 0
	v.Line = strings.Join(slices.DeleteFunc([]string{
		pick(s.Current > 0, tr(ctx, "scripts.line.current", i18n.Args{"version": itoa(s.Current)}), tr(ctx, "scripts.no_version")),
		pick(v.Draft, pick(v.BasedOn > 0, tr(ctx, "scripts.line.draft_based", i18n.Args{"version": itoa(v.BasedOn)}), tr(ctx, "scripts.line.draft")), ""),
		pick(s.Current > 0, i18n.From(ctx).N("scripts.line.gens", int64(v.Gens)), ""), pick(s.Archived, tr(ctx, "scripts.archived"), ""),
	}, func(x string) bool { return x == "" }), " · ")
	sh := h.sh(c, s.Name)
	if v.Draft {
		sh.Scripts, sh.Keys = []string{"js/editor.bundle.js"}, append(sh.Keys, ui.CodeKeys)
	}
	return web.Render(c, code, scriptPage(sh, v))
}
func (h *handler) saveDraft(c *echo.Context, s scripts.Script, d scripts.Draft) error {
	ctx, rev := c.Request().Context(), formInt(c, "revision")
	body, err := formBody(c, "body", d.Body)
	if err == nil {
		_, err = h.Scripts.SaveDraft(ctx, s.ID, rev, body, web.ActorOf(c))
	}
	v := scriptView{S: s, Draft: true, BasedOn: d.BasedOn, Body: body, Revision: rev}
	if errors.Is(err, scripts.ErrDraftChanged) {
		v.Stale = true
		return h.renderPage(c, 409, v)
	}
	if fe := (db.FieldErrors{}); errors.As(err, &fe) {
		v.BodyErr = tr(ctx, fe["body"])
		return h.renderPage(c, 422, v)
	}
	return redirOr(c, err, ScriptHref(s.ID)+pick(c.FormValue("next") == "publish", "/publish", "?saved=1#draft"))
}
func (h *handler) discard(c *echo.Context, s scripts.Script) error {
	err := h.Scripts.DiscardDraft(c.Request().Context(), s.ID, web.ActorOf(c))
	if errors.Is(err, scripts.ErrNoVersion) {
		return echo.NewHTTPError(409, "the script has no version")
	}
	return redirOr(c, pick(errors.Is(err, scripts.ErrNoDraft), nil, err), ScriptHref(s.ID)+"?discarded=1")
}
func (h *handler) renderPublish(c *echo.Context, code int, v publishView) error {
	ctx, err := c.Request().Context(), error(nil)
	v.Next = nextVersion(grab(&err, func() ([]scripts.Version, error) { return h.Scripts.Versions(ctx, v.S.ID) }))
	v.Gens = grab(&err, func() (int, error) { return h.Scripts.Generations(ctx, v.S.ID) })
	if err == nil && !v.Stale {
		if _, fs, e := h.Scripts.Report(ctx, v.S.ID); e != nil {
			err = e
		} else {
			v.Errors, v.Warnings = params.SplitFindings(fs)
		}
	}
	if err != nil {
		return err
	}
	return web.Render(c, code, publishPage(h.shT(c, "scripts.publish.title", i18n.Args{"version": itoa(v.Next)}), v))
}
func (h *handler) publish(c *echo.Context, s scripts.Script) error {
	ctx, rev := c.Request().Context(), formInt(c, "revision")
	v := publishView{S: s, Revision: rev, Notes: c.FormValue("notes"), Confirm: c.FormValue("confirm") == "1"}
	n, err := h.Scripts.Publish(ctx, s.ID, rev, v.Notes, v.Confirm, web.ActorOf(c))
	var pe *scripts.PublishError
	var fe db.FieldErrors
	switch {
	case errors.Is(err, scripts.ErrNoDraft):
		return web.Redirect(c, ScriptHref(s.ID))
	case errors.Is(err, scripts.ErrDraftChanged):
		v.Stale = true
		return h.renderPublish(c, 409, v)
	case errors.As(err, &pe):
		v.Unticked = !pe.Blocked
		return h.renderPublish(c, 422, v)
	case errors.As(err, &fe):
		v.NotesErr = tr(ctx, fe["notes"])
		return h.renderPublish(c, 422, v)
	}
	return redirOr(c, err, ScriptHref(s.ID)+"?published="+itoa(n))
}
func (h *handler) version(c *echo.Context, s scripts.Script, ver scripts.Version) error {
	ctx := c.Request().Context()
	vs, err := h.Scripts.Versions(ctx, s.ID)
	if err != nil {
		return err
	}
	lines, unlined := ui.Highlight(s.Slug+".rsc", []byte(ver.Body)), []params.Finding(nil)
	for _, f := range ver.Warnings.V {
		if f.Line >= 1 && f.Line <= len(lines) {
			lines[f.Line-1].Marks = append(lines[f.Line-1].Marks, ui.CodeMark{Severity: f.Severity, Text: findingText(ctx, f)})
		} else {
			unlined = append(unlined, f)
		}
	}
	p := params.Parse([]byte(ver.Body))
	v := versionView{
		S: s, V: ver, Lines: lines, Panel: panelView{false, p, params.Eval(p, nil), unlined}, DiffFrom: ver.Number - 1,
		Info: tr(ctx, "scripts.version.published", i18n.Args{"day": i18n.From(ctx).Date(ver.PublishedAt.Time), "by": web.ActorName(ctx, ver.PublishedBy)}) +
			pick(ver.Current, " · "+tr(ctx, "scripts.version.current"), ""),
	}
	for _, o := range vs {
		if o.Number != ver.Number {
			v.Others = append(v.Others, opt(itoa(o.Number), "v"+itoa(o.Number)))
		}
	}
	if v.DiffFrom == 0 && len(v.Others) > 0 {
		v.DiffFrom, _ = strconv.Atoi(v.Others[0].Value)
	}
	return web.Render(c, 200, versionPage(h.sh(c, s.Name+" v"+itoa(ver.Number)), v))
}
func (h *handler) diff(c *echo.Context, s scripts.Script) error {
	ctx, from, to := c.Request().Context(), c.QueryParam("from"), c.QueryParam("to")
	d, derr := h.Scripts.Draft(ctx, s.ID)
	if derr != nil && !errors.Is(derr, scripts.ErrNoDraft) {
		return derr
	}
	if from == "" && to == "" {
		from, to = pick(s.Current == 1, "1", scripts.DraftRef), pick(s.Current == 1, "1", scripts.DraftRef)
		if derr == nil && d.BasedOn > 0 {
			from, to = itoa(d.BasedOn), scripts.DraftRef
		} else if s.Current > 1 {
			from, to = itoa(s.Current-1), itoa(s.Current)
		}
	}
	var err error
	unified := grab(&err, func() (string, error) { return h.Scripts.Diff(ctx, s.ID, from, to) })
	vs := grab(&err, func() ([]scripts.Version, error) { return h.Scripts.Versions(ctx, s.ID) })
	if err != nil {
		return web.NotFound(err, scriptNF...)
	}
	refName := func(ref string) string { return pick(ref == scripts.DraftRef, tr(ctx, "scripts.diff.draft"), "v"+ref) }
	opts := mapOpts(vs, pick(derr == nil, &ui.FilterOption{Value: scripts.DraftRef, Label: refName(scripts.DraftRef)}, nil), func(o scripts.Version) ui.FilterOption { return opt(itoa(o.Number), "v"+itoa(o.Number)) })
	split := c.QueryParam("view") == "split"
	return web.Render(c, 200, diffPage(h.shT(c, "scripts.diff.title", i18n.Args{"name": s.Name, "from": refName(from), "to": refName(to)}), s, from, to, split, unified == "", opts, ui.SingleFileDiff(s.Slug+".rsc", unified, split)))
}
func (h *handler) agentBand(c *echo.Context, scriptID int64) (*ui.AgentBandView, error) {
	ctx := c.Request().Context()
	sess, err := h.Agent.Current(ctx, scriptID)
	if err != nil {
		return nil, pick(errors.Is(err, agent.ErrNotFound), nil, err)
	}
	return &ui.AgentBandView{
		ID: sess.ID, Agent: sess.Agent, Problem: agentapi.FirstLine(sess.Problem, 120),
		CountsText: tr(ctx, "rscripts.agent.band.counts", i18n.Args{"saves": sess.Saves}), ActivityHref: "/activity?module=routerscripts&actor=agent:" + i64(sess.ID),
		ChangesAction: "rs.agent_changes", RevokeAction: "rs.agent_revoke", RevokeHref: agentHref(scriptID) + "/" + i64(sess.ID) + "/revoke",
		RevokeBody: tr(ctx, "agent.revoke.body"), ExpiresAt: sess.ExpiresAt.Time, CanRevoke: true,
	}, nil
}
func (h *handler) renderAgentForm(c *echo.Context, status int, s scripts.Script, d scripts.Draft, problem, ag, dur, errMsg string, diff bool) error {
	ctx, hidden := c.Request().Context(), []string(nil)
	for _, p := range params.Parse([]byte(d.Body)).Params {
		if agent.Hidden(p) {
			hidden = append(hidden, p.Name)
		}
	}
	sh, base := h.shT(c, "agent.title"), pick(d.BasedOn > 0, tr(ctx, "agent.based_on", i18n.Args{"v": d.BasedOn}), tr(ctx, "agent.no_base"))
	return web.Render(c, status, agentFormPage(sh, ui.AgentFormView{
		Crumbs: rsCrumbs(ctx, s.ID, s.Name, tr(ctx, "agent.handoff.short")), Title: sh.Title, Subtitle: s.Name + " · " + base + " · " + tr(ctx, "agent.for_whom"),
		Action: agentHref(s.ID), FormID: agentapi.NewFormID(), Problem: problem, ProblemHelp: tr(ctx, "agent.problem.help"),
		Agent: ag, For: dur, Error: errMsg, SubmitAction: "rs.agent_create", CancelHref: ScriptHref(s.ID) + "#draft",
		Can:  []string{tr(ctx, "rscripts.agent.can.1"), tr(ctx, "rscripts.agent.can.2"), tr(ctx, "rscripts.agent.can.3")},
		Cant: []string{tr(ctx, "rscripts.agent.cant.1"), tr(ctx, "rscripts.agent.cant.2"), tr(ctx, "rscripts.agent.cant.3"), tr(ctx, "rscripts.agent.cant.4")},
	}, d.BasedOn, strings.Join(hidden, ", "), diff))
}
func (h *handler) agentOpen(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	if fid := c.FormValue("form_id"); fid != "" && !h.forms.Take(fid) {
		sh := h.shT(c, "agent.title")
		return web.Render(c, 200, ui.AgentResultPage(sh, ui.AgentResultView{
			Crumbs: rsCrumbs(ctx, s.ID, s.Name, tr(ctx, "agent.handoff.short")), Title: sh.Title, Repeated: true, AgainHref: agentHref(s.ID), AgainAction: "rs.agent_again",
		}))
	}
	problem, ag, dur, diff := c.FormValue("problem"), c.FormValue("agent"), c.FormValue("for"), c.FormValue("diff") == "1"
	opened, err := h.Agent.OpenSession(ctx, agent.Open{ScriptID: s.ID, Problem: problem, Agent: ag, For: agentapi.FormDuration(dur), IncludeDiff: diff}, web.ActorOf(c))
	if key := agentapi.FormErrorKey(err); key != "" {
		return h.withDraft(func(c *echo.Context, s scripts.Script, d scripts.Draft) error {
			return h.renderAgentForm(c, 422, s, d, problem, ag, dur, tr(ctx, key), diff)
		})(c, s)
	}
	if errors.Is(err, agent.ErrNoDraft) {
		return web.Redirect(c, ScriptHref(s.ID))
	}
	if err != nil {
		return web.NotFound(err, scriptNF...)
	}
	sh := h.shT(c, "agent.title")
	return web.Render(c, 200, ui.AgentResultPage(sh, ui.AgentResultView{
		Crumbs: rsCrumbs(ctx, s.ID, s.Name, tr(ctx, "agent.handoff.short")), Title: sh.Title,
		Masked: agentapi.Mask(opened.Prompt, opened.Token), Prompt: opened.Prompt, Size: agentapi.PromptSize(opened.Prompt),
		ExpiresKey: "agent.secret.expires", RevokeKey: "rscripts.agent.secret.revoke", CopyAction: "rs.agent_copy", ExpiresAt: opened.ExpiresAt,
		Links: []ui.AgentResultLink{{Href: ScriptHref(s.ID) + "#draft", Label: tr(ctx, "rscripts.agent.to_editor"), Action: "rs.agent_to_draft"}},
	}))
}
func (h *handler) agentRevoke(c *echo.Context, s scripts.Script) error {
	sid, err := web.ParamID(c, "sid")
	if err == nil {
		err = h.Agent.Revoke(c.Request().Context(), s.ID, sid, web.ActorOf(c))
	}
	return redirOr(c, pick(errors.Is(err, agent.ErrNotOpen), nil, web.NotFound(err, agent.ErrNotFound)), ScriptHref(s.ID)+"?revoked=1#draft")
}
func (h *handler) draftRevision(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	d, err := h.Scripts.Draft(ctx, s.ID)
	if err != nil {
		return web.Render(c, 200, templ.NopComponent)
	}
	_, sessErr := h.Agent.Current(ctx, s.ID)
	if sessErr != nil && !errors.Is(sessErr, agent.ErrNotFound) {
		return sessErr
	}
	return web.Render(c, 200, agentapi.PollResponse(
		d.Revision, web.QueryInt(c, "revision"), sessErr == nil, ui.DraftPoller(ScriptHref(s.ID)+"/draft/revision"),
		ui.DraftStaleBand(tr(ctx, "rscripts.agent.stale.title"), tr(ctx, "scripts.stale.body"), ScriptHref(s.ID)+"#draft", "rs.reload", tr(ctx, "scripts.stale.reload"), "", false),
	))
}
func genForm(c *echo.Context) generations.Form {
	return generations.Form{
		Version: formInt(c, "version"), RouterName: c.FormValue("router_name"), Values: web.FormPrefixed(c, "p."), From: web.FormID(c, "from"),
		Link: generations.LinkChoice{Mode: c.FormValue("link_mode"), Name: c.FormValue("link_name"), SubscriptionID: web.FormID(c, "link_sub"), LinkID: web.FormID(c, "link_id")},
		Router: generations.RouterChoice{
			Mode: c.FormValue("router_mode"), RouterID: web.FormID(c, "router_id"), ListID: web.FormID(c, "router_list"),
			Host: c.FormValue("router_host"), Port: formInt(c, "router_port"), User: c.FormValue("router_user"),
			Jump: c.FormValue("router_jump"), JumpHost: c.FormValue("jump_host"), JumpPort: formInt(c, "jump_port"),
			JumpUser: c.FormValue("jump_user"), Tailnet: c.FormValue("router_tailnet") == "1",
		},
	}
}
func (h *handler) cantGenerate(c *echo.Context, s scripts.Script, err error) error {
	if !errors.Is(err, generations.ErrCantGenerate) && !errors.Is(err, scripts.ErrArchived) {
		return web.NotFound(err, append([]error{generations.ErrNotFound}, scriptNF...)...)
	}
	return web.Render(c, 409, cantPage(h.shT(c, "generations.form.title"), s, tr(c.Request().Context(), pick(errors.Is(err, scripts.ErrArchived), "generations.cant.archived", "generations.cant.no_version"))))
}
func (h *handler) renderGen(c *echo.Context, s scripts.Script, code int, v generations.View, err error, showErrs bool) error {
	if err != nil {
		return h.cantGenerate(c, s, err)
	}
	return web.Render(c, code, generatePage(h.shT(c, "generations.form.title"), h.genView(c.Request().Context(), v, showErrs)))
}
func (h *handler) generatePage(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	v, err := h.Generations.Form(ctx, web.Who(ctx), s.ID, web.QueryInt(c, "version"), web.QueryID(c, "from"))
	return h.renderGen(c, s, 200, v, err, false)
}
func (h *handler) generateSummary(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	v, err := h.Generations.Check(ctx, web.Who(ctx), s.ID, genForm(c))
	if err != nil {
		return h.cantGenerate(c, s, err)
	}
	gv, swap := h.genView(ctx, v, true), []genField(nil)
	for _, p := range v.Parsed.Params {
		if fd := gv.Fields[p.Name]; fd.Lockable && (fd.Lock != "" || c.FormValue("lock."+p.Name) != "") {
			swap = append(swap, fd)
		}
	}
	return web.Render(c, 200, summaryAnswer(gv, swap, gv.RouterLock != "" || c.FormValue("lock.router_name") != "", strings.TrimSpace(c.FormValue("router_host")) == "" && v.Form.Router.Mode != ""))
}
func (h *handler) generate(c *echo.Context, s scripts.Script) error {
	ctx, f := c.Request().Context(), genForm(c)
	id, err := h.Generations.Generate(ctx, web.Who(ctx), s.ID, f, web.ActorOf(c))
	if fe := (db.FieldErrors{}); errors.As(err, &fe) {
		v, cerr := h.Generations.Check(ctx, web.Who(ctx), s.ID, f)
		v.Plan.Errors = fe
		return h.renderGen(c, s, 422, v, cerr, true)
	}
	if err != nil {
		return h.cantGenerate(c, s, err)
	}
	return web.Redirect(c, GenerationHref(id))
}
func stepTexts(ctx context.Context, steps []generations.Step) []string {
	out := make([]string, len(steps))
	for i, st := range steps {
		if st.Key == "generations.sum.write" {
			n, _ := st.Args["n"].(int)
			out[i] = pick(n == 0, tr(ctx, "generations.sum.write_same", i18n.Args(st.Args)), i18n.N(ctx, st.Key, int64(n), i18n.Args(st.Args)))
		} else {
			out[i] = tr(ctx, st.Key, i18n.Args(st.Args))
		}
	}
	return out
}
func (h *handler) genView(ctx context.Context, v generations.View, showErrs bool) genView {
	loc, f, gt := i18n.From(ctx), v.Form, func(k string, a ...i18n.Args) string { return tr(ctx, "generations."+k, a...) }
	choose, rn := &ui.FilterOption{Value: "0", Label: gt("choose")}, strings.TrimSpace(f.RouterName)
	gv := genView{
		V: v, Fields: map[string]genField{}, Errs: map[string]string{}, SecretNote: "generations.sum.next", ListVal: i64(f.Router.ListID),
		HostPh:     pick(v.Plan.HostAuto != "", gt("host.auto", i18n.Args{"host": v.Plan.HostAuto}), "192.168.88.1"),
		RouterLock: pick(f.Router.Mode == generations.RouterExisting && v.Plan.Errors["router.id"] == "", rn, ""),
		GoLabel:    pick(rn != "", gt("form.go_for", i18n.Args{"name": rn}), gt("form.go")),
		Steps:      stepTexts(ctx, v.Plan.Steps), Warnings: stepTexts(ctx, v.Plan.Warnings),
	}
	for _, k := range slices.Sorted(maps.Keys(v.Plan.Errors)) {
		msg := tr(ctx, v.Plan.Errors[k])
		if showErrs {
			gv.Errs[k] = msg
		}
		lbl, ok := strings.CutPrefix(k, "param.")
		gv.Problems = append(gv.Problems, pick(ok, lbl, gt("field."+strings.ReplaceAll(k, ".", "_")))+": "+msg)
	}
	changed := make(map[string]bool, len(v.Plan.Changed))
	for _, c := range v.Plan.Changed {
		changed[c] = true
	}
	for _, g := range v.Parsed.Groups {
		for i, it := range g.Items {
			if it.Param == nil {
				continue
			}
			p := *it.Param
			fd := genField{P: p, Desc: pick(i == 0 && g.Heading != "", "", it.Description()), Lock: v.Locked[p.Name], Changed: changed[p.Name], Err: gv.Errs["param."+p.Name]}
			switch p.Annotations.Fill {
			case params.FillLink:
				gv.SecretNote, fd.Lockable = "generations.sum.secret", h.Generations.HasLinks() && v.HasLinkParam
			case params.FillList, params.FillForwarder:
				fd.Lockable = h.Generations.HasRouters()
				gv.FillsNote = gv.FillsNote || fd.Lockable
			}
			if p.Annotations.Secret && gv.SecretNote == "generations.sum.next" {
				gv.SecretNote = "generations.sum.secret_values"
			}
			if p.IsSecret() {
				fd.Placeholder = pick(v.Kept[p.Name], gt("field.kept", i18n.Args{"id": f.From}), gt("field.default"))
			} else {
				val, ok := f.Values[p.Name]
				fd.Value = pick(ok, val, p.Default)
			}
			if fd.Lock != "" {
				fd.LockValue = pick(fd.Lock == "link", "•••", v.LockedValues[p.Name])
				fd.LockNote = pick(fd.Lock == "router", pick(rn != "", gt("lock.router", i18n.Args{"name": rn}), gt("lock.router_new")), gt("lock."+fd.Lock))
			}
			gv.Fields[p.Name] = fd
		}
	}
	gv.Versions = mapOpts(v.Versions, nil, func(n int) ui.FilterOption {
		return opt(itoa(n), "v"+itoa(n)+pick(n == v.Script.Current, " · "+tr(ctx, "scripts.version.current"), ""))
	})
	gv.Subs = mapOpts(v.Subscriptions, choose, func(s subscriptions.IssuerSubscription) ui.FilterOption {
		return opt(i64(s.ID), s.Name+" · "+loc.N("generations.servers", int64(s.Servers)))
	})
	gv.Links = mapOpts(v.Links, choose, func(l subscriptions.IssuedLink) ui.FilterOption {
		return opt(i64(l.ID), l.Name+" · "+l.Subscription+" · "+gt("link_state."+l.State))
	})
	gv.Lists = mapOpts(v.Lists, nil, func(l routing.RegistrarList) ui.FilterOption {
		if l.Default && f.Router.ListID == 0 {
			gv.ListVal = i64(l.ID)
		}
		return opt(i64(l.ID), l.Name+pick(l.Default, " · "+gt("list_default"), ""))
	})
	gv.Routers = mapOpts(v.Routers, choose, func(r routing.RegisteredRouter) ui.FilterOption {
		return opt(i64(r.ID), r.Name+" · "+gt("router_state."+r.State)+" · "+r.List)
	})
	gv.Jumps = append(mapOpts(v.JumpHosts, &ui.FilterOption{Label: gt("jump.none")}, func(j routing.JumpHost) ui.FilterOption {
		val := net.JoinHostPort(j.Host, itoa(j.Port))
		return opt(val, gt("jump.known", i18n.Args{"address": val, "user": j.User})+pick(j.Tailnet, " · tailnet", ""))
	}), opt("other", gt("jump.other")))
	return gv
}
func changesText(ctx context.Context, version int, changed []string) string {
	return pick(len(changed) == 0, tr(ctx, "generations.changes.none", i18n.Args{"version": version}),
		i18n.N(ctx, "generations.changes", int64(len(changed)), i18n.Args{"version": version, "names": strings.Join(changed, ", ")}))
}
func (h *handler) generationPage(c *echo.Context, g generations.Generation) error {
	ctx, err := c.Request().Context(), error(nil)
	gt := func(k string, a ...i18n.Args) string { return tr(ctx, "generations."+k, a...) }
	info := []kvRow{{Label: gt("page.script"), Href: ScriptHref(g.ScriptID) + "/versions/" + itoa(g.Version), Text: g.Script + " v" + itoa(g.Version), MetaClass: "gold", Meta: pick(g.Current != g.Version, "· "+gt("page.newer", i18n.Args{"version": g.Current}), "")}}
	if h.Generations.HasRouters() {
		r := kvRow{Label: gt("page.router"), MetaClass: "subtle", Meta: pick(g.RouterGone, gt("page.router_removed"), gt("page.not_registered"))}
		if g.Router != nil {
			r.Href, r.Text, r.Meta = "/routing/routers/"+i64(g.Router.ID), g.Router.Name, "· "+gt("router_state."+g.Router.State)+" · "+g.Router.List
		}
		info = append(info, r)
	}
	if h.Generations.HasLinks() && (g.LinkID != 0 || g.LinkGone) {
		r := kvRow{Label: gt("page.link"), Text: g.LinkName, MetaClass: "love", Meta: "· " + gt("page.link_deleted")}
		if g.Link != nil {
			r.Href, r.Text, r.MetaClass, r.Meta = "/links/"+i64(g.Link.ID), g.Link.Name, "subtle", "· "+g.Link.Subscription+" · "+gt("link_state."+g.Link.State)
		}
		info = append(info, r)
	}
	info = append(info, kvRow{Label: gt("page.file"), Text: g.FileName, MetaClass: "subtle", Meta: "· " + changesText(ctx, g.Version, g.Changed), TailHref: GenerationHref(g.ID) + "/changes", TailText: gt("page.view_changes"), TailAction: "rs.gen_changes"})
	v := generationView{
		G: g, Info: info, CanGenerate: !g.Archived && g.Current > 0 && scope(ctx).Writes(g.OwnerID),
		Line: gt("page.line", i18n.Args{"script": g.Script, "version": g.Version, "time": i18n.From(ctx).Time(g.CreatedAt), "by": web.ActorName(ctx, g.CreatedBy)}) + web.OwnerNote(ctx, g.OwnerID),
	}
	for _, val := range g.Values {
		if val.Changed {
			v.Changed = append(v.Changed, val)
		}
	}
	v.Activity = grab(&err, func() ([]ui.EventLine, error) {
		return web.RecentActivity(ctx, h.DB.R, generations.Subject(g.ID), g.RouterName, 10, nil)
	})
	var list []generations.FetchURL
	if err == nil {
		v.Fetch, list, err = h.fetchState(ctx, g, false)
	}
	if err != nil {
		return err
	}
	v.After, v.Poll = h.after(ctx, g, v.Fetch, list)
	v.History = history(ctx, list)
	return web.Render(c, 200, generationPage(h.sh(c, g.RouterName), v))
}
func (h *handler) generationChanges(c *echo.Context, g generations.Generation) error {
	ctx, split := c.Request().Context(), c.QueryParam("view") == "split"
	unified, err := h.Generations.Changes(ctx, g.ID, scope(ctx))
	if err != nil {
		return err
	}
	return web.Render(c, 200, changesPage(h.shT(c, "generations.changes.title", i18n.Args{"file": g.FileName}), g, changesText(ctx, g.Version, g.Changed), split, unified == "", ui.SingleFileDiff(g.FileName, unified, split)))
}
func (h *handler) fetchState(ctx context.Context, g generations.Generation, revealed bool) (fetchView, []generations.FetchURL, error) {
	loc, v := i18n.From(ctx), fetchView{GID: g.ID, Revealed: revealed, Masked: h.Generations.MaskedURL(), CanChange: scope(ctx).Writes(g.OwnerID)}
	u, link, live, err := h.Generations.Live(ctx, g.ID)
	list := grab(&err, func() ([]generations.FetchURL, error) { return h.Generations.FetchURLs(ctx, g.ID) })
	if err != nil {
		return v, nil, err
	}
	switch {
	case live:
		v.Live, v.URL = true, link
		v.Fetch, v.Import = generations.Commands(link, g.Slug)
		v.MFetch, _ = generations.Commands(v.Masked, g.Slug)
		v.Both, v.State = v.Fetch+"\n"+v.Import, i18n.N(ctx, "generations.fetch.expires", int64((u.ExpiresAt.Sub(h.Now())+time.Minute-1)/time.Minute), i18n.Args{"time": hm(loc, u.ExpiresAt.Time)})
	case len(list) == 0:
		v.State, v.StateClass = tr(ctx, "generations.fetch.none"), "subtle"
	case list[0].State == generations.FetchUsed:
		v.State, v.StateClass = tr(ctx, "generations.fetch.used", i18n.Args{"time": hm(loc, list[0].EndedAt.Time)}), "foam"
	default:
		v.State, v.StateClass, v.Expired = tr(ctx, "generations.fetch.expired"), "gold", true
	}
	return v, list, nil
}
func (h *handler) after(ctx context.Context, g generations.Generation, state fetchView, list []generations.FetchURL) ([]afterItem, bool) {
	loc, poll, gt := i18n.From(ctx), false, func(k string, args ...i18n.Args) string { return tr(ctx, "generations."+k, args...) }
	used := find(list, func(u generations.FetchURL) bool { return u.State == generations.FetchUsed })
	ended := find(list, func(u generations.FetchURL) bool { return u.State != generations.FetchReplaced })
	fi := afterItem{Title: gt("after.fetch"), Class: "subtle", Text: pick(ended != nil, gt("after.fetch.expired"), gt("after.fetch.none"))}
	if state.Live {
		fi.Text, fi.Class, fi.Note, poll = gt("after.fetch.waiting"), "gold", gt("after.fetch.waiting_note"), true
	} else if used != nil {
		fi.Text, fi.Class = gt("after.fetch.done", i18n.Args{"time": hm(loc, used.EndedAt.Time), "ip": used.IP})+pick(used.UserAgent != "", " · "+used.UserAgent, ""), "foam"
	}
	ki := afterItem{Title: gt("after.key"), Class: "subtle", Text: gt("after.key.none")}
	if k := find(g.Values, func(v generations.Value) bool { return v.Source == "key" }); k != nil {
		ki.Class, ki.Text = "foam", gt("after.key.script", i18n.Args{"name": k.Name})
	} else if g.Router != nil && g.Router.KeyCommands != "" {
		ki.Title, ki.Code = gt("after.key.add"), g.Router.KeyCommands
	}
	ri := afterItem{Title: gt("after.router"), Class: "subtle", Text: pick(g.RouterGone, gt("after.router.removed"), gt("after.router.none"))}
	if r := g.Router; r != nil {
		ri.Href = "/routing/routers/" + i64(r.ID)
		switch r.State {
		case "awaiting":
			if !h.Now().Before(r.AwaitingUntil) {
				ri.Text, ri.Class = gt("after.router.never"), "love"
			} else {
				host, port, err := net.SplitHostPort(r.Jump)
				args := i18n.Args{"name": r.Name, "date": loc.ShortDate(r.AwaitingUntil), "jump": pick(err == nil && port == "22", host, r.Jump)}
				ri.Text, ri.Class, poll = gt(pick(r.Jump != "", "after.router.awaiting_jump", "after.router.awaiting"), args), "gold", true
			}
		case "active":
			conn := gt("after.router.connected", i18n.Args{"time": hm(loc, r.ConnectedAt)})
			switch r.LastResult {
			case "synced":
				ri.Text, ri.Class = conn+" · "+gt("after.router.synced", i18n.Args{"time": hm(loc, r.LastSyncAt)}), "foam"
			case "failed":
				ri.Text, ri.Class = conn+" · "+gt("after.router.failed", i18n.Args{"error": r.LastError}), "love"
			default:
				ri.Text, ri.Class, poll = conn+" · "+gt("after.router.queued"), "gold", true
			}
		default:
			ri.Text = gt("router_state." + r.State)
		}
	}
	return []afterItem{fi, ki, ri}, poll
}
func history(ctx context.Context, list []generations.FetchURL) []historyRow {
	loc, ht := i18n.From(ctx), func(k string, args ...i18n.Args) string { return tr(ctx, "generations.history."+k, args...) }
	out := make([]historyRow, len(list))
	for i, u := range list {
		r := historyRow{ht("created", i18n.Args{"time": loc.Time(u.CreatedAt.Time), "by": web.ActorName(ctx, u.CreatedBy)}), ht("expires", i18n.Args{"time": loc.Time(u.ExpiresAt.Time)}), ht("waiting"), "gold"}
		switch u.State {
		case generations.FetchUsed:
			r.State, r.Class = ht("used", i18n.Args{"time": loc.Time(u.EndedAt.Time), "ip": u.IP})+pick(u.UserAgent != "", " · "+u.UserAgent, ""), "foam"
		case generations.FetchExpired, generations.FetchReplaced:
			r.State, r.Class = ht(u.State, i18n.Args{"time": loc.Time(u.EndedAt.Time)}), "subtle"
		}
		out[i] = r
	}
	return out
}
