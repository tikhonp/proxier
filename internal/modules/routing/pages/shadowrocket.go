package pages

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"github.com/aymanbagabas/go-udiff"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	sragent "github.com/tikhonp/proxier/internal/modules/routing/shadowrocket/agent"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	srPath      = "/routing/shadowrocket"
	srFetchPage = 50
)

func srHref(id int64) string      { return srPath + "/" + i64(id) }
func srAgentHref(id int64) string { return srHref(id) + "/agent" }

type srVerPair struct {
	C shadowrocket.Config
	V shadowrocket.Version
}

func (h *handler) registerShadowrocket(r web.Routes) {
	rt := r.Area(access.Routing)
	loadSR := entity("id", h.Shadowrocket.Get, shadowrocket.ErrNotFound)
	loadSRWrite := writable(h.Shadowrocket.Get, func(x shadowrocket.Config) int64 { return x.OwnerID }, shadowrocket.ErrNotFound)
	loadSRVer := func(load func(*echo.Context) (shadowrocket.Config, error)) func(*echo.Context) (srVerPair, error) {
		return func(c *echo.Context) (srVerPair, error) {
			cfg, err := load(c)
			if err != nil {
				return srVerPair{}, err
			}
			n, err := web.ParamInt(c, "n")
			if err != nil {
				return srVerPair{}, err
			}
			v, err := h.Shadowrocket.Version(c.Request().Context(), cfg.ID, n)
			return srVerPair{cfg, v}, web.NotFound(err, shadowrocket.ErrNoVersion)
		}
	}
	srAct := func(fn func(context.Context, int64, access.Scope, string) error, to func(int64) string) echo.HandlerFunc {
		return postAct(loadSRWrite, func(c *echo.Context, cfg shadowrocket.Config) (string, error) {
			ctx := c.Request().Context()
			return to(cfg.ID), fn(ctx, cfg.ID, scope(ctx), web.ActorOf(c))
		})
	}
	setEnabled := func(on bool) echo.HandlerFunc {
		return postAct(loadSRWrite, func(c *echo.Context, cfg shadowrocket.Config) (string, error) {
			ctx := c.Request().Context()
			return srHref(cfg.ID), h.Shadowrocket.SetEnabled(ctx, cfg.ID, scope(ctx), on, web.ActorOf(c))
		})
	}
	rt.View.GET(srPath, h.srList)
	rt.Manage.GET(srPath+"/new", func(c *echo.Context) error {
		listID, err := h.defaultListID(c.Request().Context())
		if err != nil {
			return err
		}
		return h.renderSRForm(c, http.StatusOK, srFormView{ListID: listID, Policy: shadowrocket.DefaultPolicy})
	})
	rt.Manage.POST(srPath, h.srCreate)
	rt.Manage.POST(srPath+"/import-base", h.srImportBase)
	rt.View.GET(srPath+"/:id", with(loadSR, h.srPage))
	rt.Manage.GET(srPath+"/:id/url", with(loadSR, h.srFrag(true)))
	rt.Manage.GET(srPath+"/:id/qr", with(loadSR, h.srFrag(false)))
	rt.View.GET(srPath+"/:id/output", with(loadSR, func(c *echo.Context, cfg shadowrocket.Config) error {
		ctx := c.Request().Context()
		out, err := h.Shadowrocket.Output(ctx, cfg.ID, scope(ctx))
		if err != nil {
			return err
		}
		web.NoStore(c)
		return web.Download(c, cfg.File(), "text/plain; charset=utf-8", out)
	}))
	rt.Manage.GET(srPath+"/:id/base", with(loadSRWrite, func(c *echo.Context, cfg shadowrocket.Config) error {
		cur, err := h.Shadowrocket.Version(c.Request().Context(), cfg.ID, 0)
		if err != nil {
			return err
		}
		return h.renderSRForm(c, http.StatusOK, srFormView{C: cfg, Base: cur.Content, Version: cur.Number})
	}))
	rt.Manage.POST(srPath+"/:id/base", with(loadSRWrite, h.srSaveBase))
	rt.View.GET(srPath+"/:id/versions/:n", with(loadSRVer(loadSR), func(c *echo.Context, p srVerPair) error {
		title := i18n.T(c.Request().Context(), "shadowrocket.version.title", i18n.Args{"name": p.C.Name, "version": p.V.Number})
		return web.Render(c, http.StatusOK, srVersionPage(h.shell(c, title, srPath), p.C, p.V, ui.Highlight("base.conf", []byte(p.V.Content))))
	}))
	rt.View.GET(srPath+"/:id/versions/:n/diff", with(loadSRVer(loadSR), h.srDiff))
	rt.Manage.POST(srPath+"/:id/versions/:n/restore", postAct(loadSRVer(loadSRWrite), func(c *echo.Context, p srVerPair) (string, error) {
		ctx := c.Request().Context()
		n, err := h.Shadowrocket.Restore(ctx, p.C.ID, scope(ctx), p.V.Number, web.ActorOf(c))
		return srHref(p.C.ID) + pick(n == p.C.Version, "?unchanged=1", "?saved="+strconv.Itoa(n)), err
	}))
	rt.Manage.GET(srPath+"/:id/edit", with(loadSRWrite, func(c *echo.Context, cfg shadowrocket.Config) error {
		return h.renderSREdit(c, http.StatusOK, cfg, cfg.ListID, cfg.Policy, nil)
	}))
	rt.Manage.POST(srPath+"/:id/edit", with(loadSRWrite, h.srEdit))
	rt.Manage.POST(srPath+"/:id/token", srAct(h.Shadowrocket.RegenerateToken, func(id int64) string { return srHref(id) + "?regenerated=1" }))
	rt.Manage.POST(srPath+"/:id/disable", setEnabled(false))
	rt.Manage.POST(srPath+"/:id/enable", setEnabled(true))
	rt.Manage.GET(srPath+"/:id/delete", with(loadSRWrite, func(c *echo.Context, cfg shadowrocket.Config) error {
		title := i18n.T(c.Request().Context(), "shadowrocket.delete.title", i18n.Args{"name": cfg.Name})
		return web.Render(c, http.StatusOK, srDeletePage(h.shell(c, title, srPath), cfg))
	}))
	rt.Manage.POST(srPath+"/:id/delete", srAct(h.Shadowrocket.Delete, func(int64) string { return srPath }))
	rt.Manage.GET(srPath+"/:id/base/version", with(loadSRWrite, h.srBaseVersion))
	rt.Manage.GET(srPath+"/:id/agent", with(loadSRWrite, func(c *echo.Context, cfg shadowrocket.Config) error {
		return h.renderSRAgentForm(c, http.StatusOK, cfg, "", "claude-code", "120", "")
	}))
	rt.Manage.POST(srPath+"/:id/agent", with(loadSRWrite, h.srAgentOpen))
	rt.Manage.POST(srPath+"/:id/agent/:sid/revoke", postAct(loadSRWrite, func(c *echo.Context, cfg shadowrocket.Config) (string, error) {
		sid, err := web.ParamID(c, "sid")
		if err != nil {
			return "", err
		}
		err = h.ShadowrocketAgent.Revoke(c.Request().Context(), cfg.ID, sid, web.ActorOf(c))
		if err != nil && !errors.Is(err, sragent.ErrNotOpen) {
			return "", web.NotFound(err, sragent.ErrNotFound)
		}
		return srHref(cfg.ID) + "?revoked=1", nil
	}))
}

func lastFetch(ctx context.Context, c shadowrocket.Config) string {
	if c.LastFetchAt.IsZero() {
		return i18n.T(ctx, "shadowrocket.never_fetched")
	}
	return joinDot(i18n.From(ctx).Ago(c.LastFetchAt), c.LastFetchUA)
}

func srURLView(ctx context.Context, id int64, full, masked string, revealed bool) ui.SecretURLView {
	return ui.SecretURLView{
		ID: "sr-url", Full: full, Masked: masked, Revealed: revealed,
		RevealHref: srHref(id) + "/url", HideHref: srHref(id) + "/url?hide=1", RevealAction: "shadowrocket.reveal",
		RevealLabel: i18n.T(ctx, "shadowrocket.url.reveal"), HideLabel: i18n.T(ctx, "shadowrocket.url.hide"), CopyLabel: i18n.T(ctx, "shadowrocket.url.copy"),
	}
}

func srQRView(ctx context.Context, cfg shadowrocket.Config, full string, shown bool) ui.QRSlotView {
	return ui.QRSlotView{
		ID: "sr-qr", URL: full, Shown: shown,
		ShowHref: srHref(cfg.ID) + "/qr", HideHref: srHref(cfg.ID) + "/qr?hide=1", ShowAction: "shadowrocket.qr",
		ShowLabel: i18n.T(ctx, "shadowrocket.qr.show"), HideLabel: i18n.T(ctx, "shadowrocket.qr.hide"),
		Label: i18n.T(ctx, "shadowrocket.qr.label", i18n.Args{"name": cfg.Name}),
	}
}

func (h *handler) srList(c *echo.Context) error {
	ctx := c.Request().Context()
	cs, err := h.Shadowrocket.List(ctx, scope(ctx))
	if err != nil {
		return err
	}
	return renderPage(h, c, http.StatusOK, i18n.T(ctx, "shadowrocket.title"), srPath, srListPage, cs)
}

type srFormView struct {
	C                                   shadowrocket.Config
	Name, Policy, Base, Note, ImportURL string
	ListID                              int64
	Lists                               []lists.List
	Errs                                map[string]string
	Version                             int
	Stale                               bool
	Agent                               *ui.AgentBandView
}

func readSRForm(c *echo.Context) srFormView {
	ver, _ := strconv.Atoi(c.FormValue("version"))
	return srFormView{
		Name: c.FormValue("name"), ListID: web.FormID(c, "list"), Policy: c.FormValue("policy"),
		Base: c.FormValue("base"), Note: c.FormValue("note"), ImportURL: strings.TrimSpace(c.FormValue("import_url")), Version: ver,
	}
}

func readSRFormBase(c *echo.Context) (srFormView, error) {
	base, _, err := web.FormFileOrText(c, "base_file", "base", shadowrocket.MaxBase)
	if err != nil {
		return srFormView{}, err
	}
	v := readSRForm(c)
	v.Base = base
	return v, nil
}

func (h *handler) renderSRForm(c *echo.Context, status int, v srFormView) error {
	ctx := c.Request().Context()
	all, err := h.writableLists(ctx)
	if err != nil {
		return err
	}
	v.Lists = all
	if v.ListID == 0 && len(all) > 0 {
		v.ListID = all[0].ID
	}
	title := pick(v.C.ID != 0, i18n.T(ctx, "shadowrocket.base.title", i18n.Args{"name": v.C.Name}), i18n.T(ctx, "shadowrocket.new.title"))
	if v.C.ID != 0 {
		if v.Agent, err = h.srAgentBand(ctx, v.C); err != nil {
			return err
		}
	}
	s := h.shell(c, title, srPath)
	s.Scripts, s.PageKeys, s.Keys = []string{"js/editor.bundle.js"}, "ui.hints.code", append(s.Keys, ui.CodeKeys)
	return web.Render(c, status, srFormPage(s, v))
}

func (h *handler) srCreate(c *echo.Context) error {
	ctx := c.Request().Context()
	v, err := readSRFormBase(c)
	if err != nil {
		return err
	}
	id, err := h.Shadowrocket.Create(ctx, web.Who(ctx), shadowrocket.New{Name: v.Name, ListID: v.ListID, Policy: v.Policy, Base: v.Base, Note: v.Note}, web.ActorOf(c))
	return saveResult(c, err, srHref(id)+"?created=1", func(errs map[string]string) error {
		v.Errs = errs
		return h.renderSRForm(c, http.StatusUnprocessableEntity, v)
	})
}

func (h *handler) srImportBase(c *echo.Context) error {
	ctx, v := c.Request().Context(), readSRForm(c)
	if id := web.FormID(c, "config"); id != 0 {
		cfg, err := h.Shadowrocket.Get(ctx, id, scope(ctx))
		if err = web.NotFound(err, shadowrocket.ErrNotFound); err != nil {
			return err
		}
		v.C = cfg
	}
	text, err := h.Shadowrocket.ImportBase(ctx, v.ImportURL)
	if err != nil {
		if ctx.Err() != nil {
			return err
		}
		v.Errs = map[string]string{"import_url": importBaseError(ctx, err)}
		return h.renderSRForm(c, http.StatusUnprocessableEntity, v)
	}
	v.Base = text
	return h.renderSRForm(c, http.StatusOK, v)
}

func importBaseError(ctx context.Context, err error) string {
	var he *shadowrocket.HTTPError
	switch {
	case errors.Is(err, shadowrocket.ErrBadURL):
		return i18n.T(ctx, "shadowrocket.err.import_url")
	case errors.Is(err, shadowrocket.ErrTooBig):
		return i18n.T(ctx, "shadowrocket.err.too_big")
	case errors.Is(err, shadowrocket.ErrNotUTF8):
		return i18n.T(ctx, "shadowrocket.err.utf8")
	case errors.As(err, &he):
		return i18n.T(ctx, "shadowrocket.err.import", i18n.Args{"error": "HTTP " + strconv.Itoa(he.Status)})
	}
	return i18n.T(ctx, "shadowrocket.err.import", i18n.Args{"error": sources.ErrorText(err)})
}

func (h *handler) srSaveBase(c *echo.Context, cfg shadowrocket.Config) error {
	ctx := c.Request().Context()
	v, err := readSRFormBase(c)
	if err != nil {
		return err
	}
	v.C = cfg
	n, changed, err := h.Shadowrocket.SaveBase(ctx, cfg.ID, scope(ctx), v.Version, v.Base, v.Note, web.ActorOf(c))
	if errs, ok := fieldErrs(ctx, err); ok {
		v.Errs = errs
		return h.renderSRForm(c, http.StatusUnprocessableEntity, v)
	}
	if errors.Is(err, shadowrocket.ErrBaseChanged) {
		v.Stale = true
		return h.renderSRForm(c, http.StatusConflict, v)
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, srHref(cfg.ID)+pick(changed, "?saved="+strconv.Itoa(n), "?unchanged=1"))
}

type srLine struct {
	N, Text string
	Ours    bool
}

type srView struct {
	C                                        shadowrocket.Config
	Agent                                    *ui.AgentBandView
	Line, Band, Kind, Masked, URL, OlderHref string
	Preview                                  []srLine
	Versions                                 []shadowrocket.Version
	Fetches                                  []shadowrocket.Fetch
	Activity                                 []ui.EventLine
}

func splitLines(s string) []string {
	if s == "" {
		return nil
	}
	lines := strings.SplitAfter(s, "\n")
	if lines[len(lines)-1] == "" {
		return lines[:len(lines)-1]
	}
	return lines
}

func previewLines(base, out string) []srLine {
	b, o := splitLines(base), splitLines(out)
	p, q := 0, 0
	for p < len(b) && p < len(o) && b[p] == o[p] {
		p++
	}
	for q < len(b)-p && q < len(o)-p && b[len(b)-1-q] == o[len(o)-1-q] {
		q++
	}
	lines := make([]srLine, len(o))
	for i, l := range o {
		lines[i] = srLine{N: strconv.Itoa(i + 1), Text: strings.TrimRight(l, "\r\n"), Ours: i >= p && i < len(o)-q}
	}
	return lines
}

func (h *handler) srPage(c *echo.Context, cfg shadowrocket.Config) error {
	ctx, err := c.Request().Context(), error(nil)
	v := srView{C: cfg, Masked: h.Shadowrocket.MaskedURL(cfg.Name)}
	if v.URL, err = h.Shadowrocket.URL(ctx, cfg.ID, scope(ctx)); err != nil {
		return err
	}
	fetched := pick(!cfg.Enabled, i18n.T(ctx, "shadowrocket.disabled"),
		pick(cfg.LastFetchAt.IsZero(), i18n.T(ctx, "shadowrocket.never_fetched"), i18n.T(ctx, "shadowrocket.fetched", i18n.Args{"ago": i18n.From(ctx).Ago(cfg.LastFetchAt)})))
	v.Line = i18n.T(ctx, "shadowrocket.line", i18n.Args{"list": cfg.List, "policy": cfg.Policy, "version": cfg.Version, "fetched": fetched}) + web.OwnerNote(ctx, cfg.OwnerID)
	if sv := c.QueryParam("saved"); sv != "" {
		v.Band, v.Kind = i18n.T(ctx, "shadowrocket.band.saved", i18n.Args{"version": sv}), "pine"
	} else if v.Band = queryBand(c,
		[2]string{"created", "shadowrocket.band.created"}, [2]string{"regenerated", "shadowrocket.band.regenerated"},
		[2]string{"unchanged", "shadowrocket.band.unchanged"}, [2]string{"revoked", "shadowrocket.agent.band.revoked"},
	); v.Band != "" {
		v.Kind = "pine"
	} else if !cfg.Enabled {
		v.Band, v.Kind = i18n.T(ctx, "shadowrocket.band.disabled"), "gold"
	}
	if cur, err := h.Shadowrocket.Version(ctx, cfg.ID, 0); err != nil {
		return err
	} else if out, err := h.Shadowrocket.Output(ctx, cfg.ID, scope(ctx)); err != nil {
		return err
	} else {
		v.Preview = previewLines(cur.Content, string(out))
	}
	if v.Versions, err = h.Shadowrocket.Versions(ctx, cfg.ID); err != nil {
		return err
	}
	if fs, err := h.Shadowrocket.Fetches(ctx, cfg.ID, web.QueryID(c, "before"), srFetchPage+1); err != nil {
		return err
	} else {
		if len(fs) > srFetchPage {
			fs = fs[:srFetchPage]
			v.OlderHref = srHref(cfg.ID) + "?before=" + i64(fs[len(fs)-1].ID)
		}
		v.Fetches = fs
	}
	if v.Activity, err = h.recentActivity(ctx, shadowrocket.Subject(cfg.ID), cfg.Name, "routing.shadowrocket_updated", func(p map[string]any) string {
		return "shadowrocket.event." + firstComma(p)
	}); err != nil {
		return err
	}
	if v.Agent, err = h.srAgentBand(ctx, cfg); err != nil {
		return err
	}
	return renderPage(h, c, http.StatusOK, cfg.Name, srPath, srPage, v)
}

func (h *handler) srFrag(isURL bool) func(*echo.Context, shadowrocket.Config) error {
	return func(c *echo.Context, cfg shadowrocket.Config) error {
		ctx := c.Request().Context()
		u, err := h.Shadowrocket.URL(ctx, cfg.ID, scope(ctx))
		if err != nil {
			return err
		}
		web.NoStore(c)
		show := c.QueryParam("hide") != "1"
		if isURL {
			return web.Render(c, http.StatusOK, ui.SecretURL(srURLView(ctx, cfg.ID, u, h.Shadowrocket.MaskedURL(cfg.Name), show)))
		}
		return web.Render(c, http.StatusOK, ui.QRSlot(srQRView(ctx, cfg, u, show)))
	}
}

func (h *handler) srDiff(c *echo.Context, p srVerPair) error {
	ctx, cfg, ver := c.Request().Context(), p.C, p.V
	var prev shadowrocket.Version
	if ver.Number > 1 {
		var err error
		if prev, err = h.Shadowrocket.Version(ctx, cfg.ID, ver.Number-1); err != nil && !errors.Is(err, shadowrocket.ErrNoVersion) {
			return err
		}
	}
	name := cfg.File()
	file := ui.DiffFile{Path: name, Change: "changed", Note: cond(prev.Content == ver.Content, i18n.T(ctx, "shadowrocket.diff.same"))}
	if prev.Content != ver.Content {
		file.Hunks = ui.ParseUnified(udiff.Unified("a/"+name, "b/"+name, prev.Content, ver.Content))
	}
	title := i18n.T(ctx, "shadowrocket.diff.title", i18n.Args{"name": cfg.Name, "from": ver.Number - 1, "to": ver.Number})
	return web.Render(c, http.StatusOK, srDiffPage(h.shell(c, title, srPath), cfg, ui.DiffView{Files: []ui.DiffFile{file}}))
}

func (h *handler) renderSREdit(c *echo.Context, status int, cfg shadowrocket.Config, listID int64, policy string, errs map[string]string) error {
	ctx := c.Request().Context()
	all, err := h.writableLists(ctx)
	if err != nil {
		return err
	}
	title := i18n.T(ctx, "shadowrocket.edit.title", i18n.Args{"name": cfg.Name})
	return web.Render(c, status, srEditPage(h.shell(c, title, srPath), cfg, listID, policy, all, errs))
}

func (h *handler) srEdit(c *echo.Context, cfg shadowrocket.Config) error {
	ctx, listID, policy := c.Request().Context(), web.FormID(c, "list"), c.FormValue("policy")
	_, err := h.Shadowrocket.Edit(ctx, cfg.ID, scope(ctx), listID, policy, web.ActorOf(c))
	return saveResult(c, err, srHref(cfg.ID), func(errs map[string]string) error {
		return h.renderSREdit(c, http.StatusUnprocessableEntity, cfg, listID, policy, errs)
	})
}

// ------------------------------------------------------------------ coding agent hand-off

func (h *handler) srAgentBand(ctx context.Context, cfg shadowrocket.Config) (*ui.AgentBandView, error) {
	sess, err := h.ShadowrocketAgent.Current(ctx, cfg.ID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ui.AgentBandView{
		ID: sess.ID, Agent: sess.Agent, Problem: agentapi.FirstLine(sess.Problem, 120),
		CountsText:   i18n.T(ctx, "shadowrocket.agent.band.counts", i18n.Args{"saves": sess.Saves}),
		ActivityHref: "/activity?module=routing&actor=agent:" + i64(sess.ID), ChangesAction: "sr.agent_changes",
		RevokeAction: "sr.agent_revoke", RevokeHref: srAgentHref(cfg.ID) + "/" + i64(sess.ID) + "/revoke",
		RevokeBody: i18n.T(ctx, "shadowrocket.agent.revoke.body"),
		ExpiresAt:  sess.ExpiresAt.Time, CanRevoke: scope(ctx).Writes(cfg.OwnerID),
	}, nil
}

func srStaleBand(ctx context.Context, id int64) templ.Component {
	return ui.DraftStaleBand(
		i18n.T(ctx, "shadowrocket.stale.title"), i18n.T(ctx, "shadowrocket.stale.body"),
		srHref(id)+"/base", "sr.reload", i18n.T(ctx, "shadowrocket.stale.reload"), "", false,
	)
}

func (h *handler) renderSRAgentForm(c *echo.Context, status int, cfg shadowrocket.Config, problem, agent, dur, errMsg string) error {
	ctx := c.Request().Context()
	cur, err := h.Shadowrocket.Version(ctx, cfg.ID, 0)
	if err != nil {
		return err
	}
	hidden := mapSlice(sragent.Spots(cur.Content), func(sp sragent.Spot) string { return "[" + sp.Section + "] " + sp.Key })
	title := i18n.T(ctx, "shadowrocket.agent.title")
	v := ui.AgentFormView{
		Crumbs:   srCrumbs(ctx, cfg.ID, cfg.Name, i18n.T(ctx, "agent.handoff.short")),
		Title:    title,
		Subtitle: cfg.File() + " · " + i18n.T(ctx, "shadowrocket.agent.line", i18n.Args{"version": cur.Number}) + " · " + i18n.T(ctx, "agent.for_whom"),
		Action:   srAgentHref(cfg.ID), FormID: agentapi.NewFormID(),
		Problem: problem, ProblemHelp: i18n.T(ctx, "shadowrocket.agent.problem.help"),
		Agent: agent, For: dur, Error: errMsg,
		Can:       []string{i18n.T(ctx, "shadowrocket.agent.can.1"), i18n.T(ctx, "shadowrocket.agent.can.2"), i18n.T(ctx, "shadowrocket.agent.can.3")},
		Cant:      []string{i18n.T(ctx, "shadowrocket.agent.cant.1"), i18n.T(ctx, "shadowrocket.agent.cant.2"), i18n.T(ctx, "shadowrocket.agent.cant.3")},
		LiveAlert: i18n.T(ctx, "shadowrocket.agent.live"), SubmitAction: "sr.agent_create", CancelHref: srHref(cfg.ID),
	}
	return web.Render(c, status, srAgentFormPage(h.shell(c, title, srPath), v, strings.Join(hidden, ", ")))
}

func (h *handler) srAgentOpen(c *echo.Context, cfg shadowrocket.Config) error {
	ctx, title := c.Request().Context(), i18n.T(c.Request().Context(), "shadowrocket.agent.title")
	res := ui.AgentResultView{
		Crumbs: srCrumbs(ctx, cfg.ID, cfg.Name, i18n.T(ctx, "agent.handoff.short")),
		Title:  title, AgainHref: srAgentHref(cfg.ID), AgainAction: "sr.agent_again",
	}
	if fid := c.FormValue("form_id"); fid != "" && !h.forms.Take(fid) {
		res.Repeated = true
		return renderPage(h, c, http.StatusOK, title, srPath, ui.AgentResultPage, res)
	}
	problem, agent, dur := c.FormValue("problem"), c.FormValue("agent"), c.FormValue("for")
	opened, err := h.ShadowrocketAgent.OpenSession(ctx, sragent.Open{ConfigID: cfg.ID, Problem: problem, Agent: agent, For: agentapi.FormDuration(dur)}, web.ActorOf(c))
	if key := agentapi.FormErrorKey(err); key != "" {
		return h.renderSRAgentForm(c, http.StatusUnprocessableEntity, cfg, problem, agent, dur, i18n.T(ctx, key))
	}
	if err = web.NotFound(err, sragent.ErrNotFound); err != nil {
		return err
	}
	web.NoStore(c)
	return renderPage(h, c, http.StatusOK, title, srPath, ui.AgentResultPage, ui.AgentResultView{
		Crumbs: res.Crumbs, Title: title, AgainHref: res.AgainHref, AgainAction: res.AgainAction,
		Masked: agentapi.Mask(opened.Prompt, opened.Token), Prompt: opened.Prompt, Size: agentapi.PromptSize(opened.Prompt),
		ExpiresAt: opened.ExpiresAt, ExpiresKey: "shadowrocket.agent.secret.expires", RevokeKey: "shadowrocket.agent.secret.revoke", CopyAction: "sr.agent_copy",
		Links: []ui.AgentResultLink{{Href: srHref(cfg.ID), Label: i18n.T(ctx, "shadowrocket.agent.to_config"), Action: "sr.agent_to_config"}},
	})
}

func (h *handler) srBaseVersion(c *echo.Context, cfg shadowrocket.Config) error {
	ctx := c.Request().Context()
	_, err := h.ShadowrocketAgent.Current(ctx, cfg.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return web.Render(c, http.StatusOK, agentapi.PollResponse(cfg.Version, web.QueryInt(c, "version"), err == nil,
		ui.DraftPoller(srHref(cfg.ID)+"/base/version"), srStaleBand(ctx, cfg.ID)))
}

func fileStem(name string) string { return cmp.Or(shadowrocket.CleanName(name), "iphone") }
