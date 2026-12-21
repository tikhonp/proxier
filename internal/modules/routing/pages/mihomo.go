package pages

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/aymanbagabas/go-udiff"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/mihomo"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	mihomoPath    = "/routing/mihomo"
	mihomoTplPath = mihomoPath + "/templates"
	mihomoCfgPath = mihomoPath + "/configs"
)

func mihomoTplHref(id int64) string { return mihomoTplPath + "/" + i64(id) }
func mihomoCfgHref(id int64) string { return mihomoCfgPath + "/" + i64(id) }
func mihomoFileStem(name string) string {
	return cmp.Or(mihomo.CleanName(name), "mac-mini")
}
func mihomoCrumbs(ctx context.Context, section, kindLabel, itemBase string, id int64, name, last string) []ui.Crumb {
	out := []ui.Crumb{{Label: tr(ctx, "mihomo.title"), Href: mihomoPath}}
	if kindLabel != "" {
		out = append(out, ui.Crumb{Label: kindLabel, Href: cond(id != 0 || last != "", mihomoPath+"#"+section)})
	}
	if id != 0 {
		out = append(out, ui.Crumb{Label: name, Href: cond(last != "", itemBase+"/"+i64(id))})
	}
	if last != "" {
		out = append(out, ui.Crumb{Label: last})
	}
	return out
}
func mihomoLinkState(ctx context.Context, state string) string {
	switch state {
	case "active", "disabled", "expired", "deleted":
		return tr(ctx, "mihomo.link.state."+state)
	default:
		return state
	}
}
func mihomoLastFetch(ctx context.Context, c mihomo.Config) string {
	return pick(c.LastFetchAt.IsZero(), tr(ctx, "mihomo.never_fetched"), joinDot(i18n.From(ctx).Ago(c.LastFetchAt), c.LastFetchUA))
}
func mihomoURLView(ctx context.Context, id int64, full, masked string, revealed bool) ui.SecretURLView {
	return ui.SecretURLView{ID: "mh-url", Full: full, Masked: masked, Revealed: revealed, RevealHref: mihomoCfgHref(id) + "/url", HideHref: mihomoCfgHref(id) + "/url?hide=1", RevealAction: "mihomo.reveal", RevealLabel: tr(ctx, "mihomo.url.reveal"), HideLabel: tr(ctx, "mihomo.url.hide"), CopyLabel: tr(ctx, "mihomo.url.copy")}
}
func mihomoQRView(ctx context.Context, cfg mihomo.Config, full string, shown bool) ui.QRSlotView {
	return ui.QRSlotView{ID: "mh-qr", URL: full, Shown: shown, ShowHref: mihomoCfgHref(cfg.ID) + "/qr", HideHref: mihomoCfgHref(cfg.ID) + "/qr?hide=1", ShowAction: "mihomo.qr", ShowLabel: tr(ctx, "mihomo.qr.show"), HideLabel: tr(ctx, "mihomo.qr.hide"), Label: tr(ctx, "mihomo.qr.label", A{"name": cfg.Name})}
}

func (h *handler) registerMihomo(rt web.AreaRoutes) {
	loadT, loadTW := scoped(h.Mihomo.GetTemplate, mihomo.ErrTemplateNotFound), scopedW(h.Mihomo.GetTemplate, func(x mihomo.Template) int64 { return x.OwnerID }, mihomo.ErrTemplateNotFound)
	loadC, loadCW := scoped(h.Mihomo.GetConfig, mihomo.ErrConfigNotFound), scopedW(h.Mihomo.GetConfig, func(x mihomo.Config) int64 { return x.OwnerID }, mihomo.ErrConfigNotFound)
	cfgID := func(c mihomo.Config) int64 { return c.ID }
	cfgTo := func(s string) func(mihomo.Config) string {
		return func(c mihomo.Config) string { return mihomoCfgHref(c.ID) + s }
	}
	getVer := func(ctx context.Context, t mihomo.Template, n int64) (mihomo.Version, error) {
		return h.Mihomo.TemplateVersion(ctx, t.ID, int(n))
	}
	setEnabled := func(on bool) echo.HandlerFunc {
		return postScope(loadCW, cfgID, func(ctx context.Context, id int64, sc access.Scope, actor string) error {
			return h.Mihomo.SetConfigEnabled(ctx, id, sc, on, actor)
		}, cfgTo(""))
	}

	rt.View.GET(mihomoPath, h.mihomoIndex)

	rt.Manage.GET(mihomoTplPath+"/new", func(c *echo.Context) error {
		return h.renderMihomoTplForm(c, http.StatusOK, mihomoTplFormView{Content: mihomo.StarterTemplate})
	})
	rt.Manage.POST(mihomoTplPath, h.mihomoTplCreate)
	rt.View.GET(mihomoTplPath+"/:id", withID(loadT, h.mihomoTplPage))
	rt.Manage.GET(mihomoTplPath+"/:id/edit", withID(loadTW, func(c *echo.Context, t mihomo.Template) error {
		cur, err := h.Mihomo.TemplateVersion(c.Request().Context(), t.ID, t.Version)
		return pick(err != nil, func() error { return err }, func() error {
			return h.renderMihomoTplForm(c, http.StatusOK, mihomoTplFormView{T: t, Name: t.Name, Content: cur.Content})
		})()
	}))
	rt.Manage.GET(mihomoTplPath+"/:id/agent", withID(loadTW, h.mhAgent))
	rt.Manage.POST(mihomoTplPath+"/:id/agent", withID(loadTW, h.mhAgent))
	rt.Manage.POST(mihomoTplPath+"/:id/agent/:sid/revoke", postRedir(loadTW, h.mhAgentRevoke))
	rt.Manage.GET(mihomoTplPath+"/:id/version", withID(loadTW, h.mhAgentPoll))
	rt.Manage.POST(mihomoTplPath+"/:id/edit", withID(loadTW, h.mihomoTplSave))
	rt.View.GET(mihomoTplPath+"/:id/versions/:n", withSubID("n", loadT, getVer, mihomo.ErrNoVersion, func(c *echo.Context, t mihomo.Template, ver mihomo.Version) error {
		return web.Render(c, http.StatusOK, mihomoTplVersionPage(h.sh(c, mihomoPath, "mihomo.version.title", A{"name": t.Name, "version": ver.Number}), t, ver, ui.Highlight("config.yaml", []byte(ver.Content))))
	}))
	rt.View.GET(mihomoTplPath+"/:id/versions/:n/diff", withSubID("n", loadT, getVer, mihomo.ErrNoVersion, h.mihomoTplDiff))
	rt.Manage.POST(mihomoTplPath+"/:id/versions/:n/restore", withSubID("n", loadTW, getVer, mihomo.ErrNoVersion, func(c *echo.Context, t mihomo.Template, ver mihomo.Version) error {
		ctx := c.Request().Context()
		n, err := h.Mihomo.RestoreTemplate(ctx, t.ID, scope(ctx), ver.Number, web.ActorOf(c))
		return redirIf(c, err, mihomoTplHref(t.ID)+pick(n == t.Version, "?unchanged=1", "?saved="+strconv.Itoa(n)))
	}))
	rt.Manage.GET(mihomoTplPath+"/:id/delete", withID(loadTW, func(c *echo.Context, t mihomo.Template) error {
		return h.renderMihomoTplDelete(c, http.StatusOK, t, "")
	}))
	rt.Manage.POST(mihomoTplPath+"/:id/delete", withID(loadTW, func(c *echo.Context, t mihomo.Template) error {
		ctx := c.Request().Context()
		err := h.Mihomo.DeleteTemplate(ctx, t.ID, scope(ctx), web.ActorOf(c))
		if errors.Is(err, mihomo.ErrTemplateInUse) {
			return h.renderMihomoTplDelete(c, http.StatusConflict, t, tr(ctx, "mihomo.template.delete.in_use"))
		}
		return redirIf(c, err, mihomoPath)
	}))

	rt.Manage.GET(mihomoCfgPath+"/new", func(c *echo.Context) error {
		ctx := c.Request().Context()
		tplID := web.QueryID(c, "template")
		if tplID != 0 {
			if _, err := loadTW(ctx, tplID); err != nil {
				return err
			}
		}
		listID, err := h.defaultListID(ctx)
		if err != nil {
			return err
		}
		return h.renderMihomoCfgNew(c, http.StatusOK, mihomoCfgFormView{ListID: listID, TemplateID: tplID})
	})
	rt.Manage.POST(mihomoCfgPath, h.mihomoCfgCreate)
	rt.View.GET(mihomoCfgPath+"/:id", withID(loadC, h.mihomoCfgPage))
	rt.Manage.GET(mihomoCfgPath+"/:id/url", withID(loadC, h.mihomoCfgFrag(true)))
	rt.Manage.GET(mihomoCfgPath+"/:id/qr", withID(loadC, h.mihomoCfgFrag(false)))
	rt.View.GET(mihomoCfgPath+"/:id/output", withID(loadC, func(c *echo.Context, cfg mihomo.Config) error {
		ctx := c.Request().Context()
		canSecret, err := h.canReadConfigSecret(ctx, cfg)
		if err != nil {
			return err
		}
		if !canSecret {
			return access.Forbidden(access.Subscriptions)
		}
		out, err := h.Mihomo.OutputConfig(ctx, cfg.ID, scope(ctx), false)
		if errors.Is(err, mihomo.ErrMissingUpstream) {
			return echo.NewHTTPError(http.StatusConflict, "the linked subscription or rule-provider is unavailable")
		}
		if err != nil {
			return err
		}
		web.NoStore(c)
		return web.Download(c, cfg.File(), "text/yaml; charset=utf-8", out)
	}))
	rt.Manage.GET(mihomoCfgPath+"/:id/edit", withID(loadCW, func(c *echo.Context, cfg mihomo.Config) error {
		return h.renderMihomoCfgEdit(c, http.StatusOK, cfg, cfg.TemplateID, cfg.ListID, cfg.LinkID, nil)
	}))
	rt.Manage.POST(mihomoCfgPath+"/:id/edit", withID(loadCW, h.mihomoCfgEdit))
	rt.Manage.POST(mihomoCfgPath+"/:id/token", postScope(loadCW, cfgID, h.Mihomo.RegenerateConfigToken, cfgTo("?regenerated=1")))
	rt.Manage.POST(mihomoCfgPath+"/:id/disable", setEnabled(false))
	rt.Manage.POST(mihomoCfgPath+"/:id/enable", setEnabled(true))
	rt.Manage.GET(mihomoCfgPath+"/:id/delete", withID(loadCW, func(c *echo.Context, cfg mihomo.Config) error {
		ctx := c.Request().Context()
		title := tr(ctx, "mihomo.config.delete.title", A{"name": cfg.Name})
		return web.Render(c, http.StatusOK, ui.DeletePage(h.shell(c, title, mihomoPath), ui.DeletePageView{
			Crumbs: mihomoCrumbs(ctx, "configs", tr(ctx, "mihomo.configs"), mihomoCfgPath, cfg.ID, cfg.Name, tr(ctx, "mihomo.delete")),
			Title:  title, Body: tr(ctx, "mihomo.config.delete.body", A{"name": cfg.Name}),
			Action: mihomoCfgHref(cfg.ID) + "/delete", SubmitLabel: tr(ctx, "mihomo.delete"), SubmitAction: "mihomo.config.delete_confirm", CancelHref: mihomoCfgHref(cfg.ID),
		}))
	}))
	rt.Manage.POST(mihomoCfgPath+"/:id/delete", postScope(loadCW, cfgID, h.Mihomo.DeleteConfig, func(mihomo.Config) string { return mihomoPath }))
}

type (
	mihomoTplFormView struct {
		Agent               *ui.AgentBandView
		Stale               bool
		T                   mihomo.Template
		Name, Content, Note string
		Errs                map[string]string
	}
	mihomoTplView struct {
		Agent      *ui.AgentBandView
		T          mihomo.Template
		Line, Band string
		Code       []ui.CodeLine
		Versions   []mihomo.Version
		Configs    []mihomo.Config
		Activity   []ui.EventLine
	}
	mihomoCfgFormView struct {
		Name, LinkMode, LinkName string
		TemplateID, ListID       int64
		LinkID, SubscriptionID   int64
		Templates                []mihomo.Template
		Lists                    []lists.List
		Links                    []subscriptions.IssuedLink
		Subs                     []subscriptions.IssuerSubscription
		CanSubs                  bool
		Errs                     map[string]string
	}
	mihomoCfgView struct {
		C                                   mihomo.Config
		Line, Band, Kind, Warn, Masked, URL string
		Code                                []ui.CodeLine
		LinkName, LinkState                 string
		LinkGone, LinkFormatOff             bool
		ListRulesOff                        bool
		CanSecret, CanOpenLink              bool
		Activity                            []ui.EventLine
	}
)

func (h *handler) mihomoIndex(c *echo.Context) error {
	ctx, err := c.Request().Context(), error(nil)
	sc := scope(ctx)
	tpls, cfgs := ok1(&err, h.Mihomo.ListTemplates, ctx, sc), ok1(&err, h.Mihomo.ListConfigs, ctx, sc)
	if err == nil && len(cfgs) > 0 && h.Links != nil && web.Can(ctx, access.Subscriptions, access.LevelOwn) {
		var lnks []subscriptions.IssuedLink
		if lnks, err = h.Links.Links(ctx, web.Scope(ctx, access.Subscriptions)); err == nil {
			names := make(map[int64]string, len(lnks))
			for _, l := range lnks {
				names[l.ID] = l.Name
			}
			for i := range cfgs {
				if live, ok := names[cfgs[i].LinkID]; ok && live != "" {
					cfgs[i].LinkName = live
				}
			}
		}
	}
	return renderIf(c, err, mihomoIndexPage(h.sh(c, mihomoPath, "mihomo.title"), tpls, cfgs))
}

func (h *handler) renderMihomoTplForm(c *echo.Context, status int, v mihomoTplFormView) error {
	if v.T.ID != 0 {
		var err error
		v.Agent, err = h.mhAgentBand(c.Request().Context(), v.T)
		if err != nil {
			return err
		}
	}
	s := h.sh(c, mihomoPath, pick(v.T.ID != 0, "mihomo.template.edit.title", "mihomo.template.new.title"), A{"name": v.T.Name})
	s.Scripts, s.PageKeys, s.Keys = []string{"js/editor.bundle.js"}, "ui.hints.code", append(s.Keys, ui.CodeKeys)
	return web.Render(c, status, mihomoTplFormPage(s, v))
}

func (h *handler) mihomoTplCreate(c *echo.Context) error {
	ctx := c.Request().Context()
	content, _, err := web.FormFileOrText(c, "content_file", "content", mihomo.MaxTemplate)
	if err != nil {
		return err
	}
	v := mihomoTplFormView{Name: c.FormValue("name"), Content: content, Note: c.FormValue("note")}
	id, err := h.Mihomo.CreateTemplate(ctx, web.Who(ctx), v.Name, v.Content, v.Note, web.ActorOf(c))
	return saveResult(c, err, mihomoTplHref(id)+"?created=1", func(errs map[string]string) error {
		v.Errs = errs
		return h.renderMihomoTplForm(c, http.StatusUnprocessableEntity, v)
	})
}

func (h *handler) mihomoTplSave(c *echo.Context, t mihomo.Template) error {
	ctx := c.Request().Context()
	content, _, err := web.FormFileOrText(c, "content_file", "content", mihomo.MaxTemplate)
	if err != nil {
		return err
	}
	v := mihomoTplFormView{T: t, Name: c.FormValue("name"), Content: content, Note: c.FormValue("note")}
	expected, _ := strconv.Atoi(c.FormValue("version"))
	var ver int
	var changed bool
	if expected != t.Version {
		err = mihomo.ErrTemplateChanged
	} else {
		ver, changed, err = h.Mihomo.SaveTemplateVersion(ctx, t.ID, scope(ctx), expected, v.Name, v.Content, v.Note, web.ActorOf(c))
	}
	if errors.Is(err, mihomo.ErrTemplateChanged) {
		v.Stale = true
		v.T.Version = expected
		return h.renderMihomoTplForm(c, http.StatusConflict, v)
	}
	return saveResult(c, err, mihomoTplHref(t.ID)+pick(changed, "?saved="+strconv.Itoa(ver), "?unchanged=1"), func(errs map[string]string) error {
		v.Errs = errs
		return h.renderMihomoTplForm(c, http.StatusUnprocessableEntity, v)
	})
}

func (h *handler) mihomoTplPage(c *echo.Context, t mihomo.Template) error {
	ctx, err := c.Request().Context(), error(nil)
	cur := ok2(&err, h.Mihomo.TemplateVersion, ctx, t.ID, t.Version)
	agent := ok1(&err, h.mhAgentBand, ctx, t)
	vers := ok1(&err, h.Mihomo.TemplateVersions, ctx, t.ID)
	cfgs := ok2(&err, h.Mihomo.ConfigsOfTemplate, ctx, t.ID, scope(ctx))
	act := ok0(&err, func() ([]ui.EventLine, error) {
		return h.recentActivity(ctx, mihomo.TemplateSubject(t.ID), t.Name, "routing.mihomo_template_updated", firstCommaKey("mihomo.template.event."))
	})
	if err != nil {
		return err
	}
	band := ""
	if sv := c.QueryParam("saved"); sv != "" {
		band = tr(ctx, "mihomo.template.band.saved", A{"version": sv})
	} else {
		band = queryBand(c, [2]string{"created", "mihomo.template.band.created"}, [2]string{"unchanged", "mihomo.template.band.unchanged"}, [2]string{"revoked", "routing.agent.band.revoked"})
	}
	v := mihomoTplView{
		T: t, Agent: agent, Band: band, Code: ui.Highlight("config.yaml", []byte(cur.Content)), Versions: vers, Configs: cfgs, Activity: act,
		Line: trN(ctx, "mihomo.template.line", t.Configs, A{"version": t.Version}) + web.OwnerNote(ctx, t.OwnerID),
	}
	return web.Render(c, http.StatusOK, mihomoTplPage(h.shell(c, t.Name, mihomoPath), v))
}

func (h *handler) mihomoTplDiff(c *echo.Context, t mihomo.Template, ver mihomo.Version) error {
	ctx, prev := c.Request().Context(), mihomo.Version{}
	if ver.Number > 1 {
		var err error
		if prev, err = h.Mihomo.TemplateVersion(ctx, t.ID, ver.Number-1); err != nil && !errors.Is(err, mihomo.ErrNoVersion) {
			return err
		}
	}
	file := ui.DiffFile{Path: "config.yaml", Change: "changed", Note: cond(prev.Content == ver.Content, tr(ctx, "mihomo.diff.same"))}
	if prev.Content != ver.Content {
		file.Hunks = ui.ParseUnified(udiff.Unified("a/config.yaml", "b/config.yaml", prev.Content, ver.Content))
	}
	return web.Render(c, http.StatusOK, mihomoTplDiffPage(h.sh(c, mihomoPath, "mihomo.diff.title", A{"name": t.Name, "from": ver.Number - 1, "to": ver.Number}), t, ui.DiffView{Files: []ui.DiffFile{file}}))
}

func (h *handler) renderMihomoTplDelete(c *echo.Context, status int, t mihomo.Template, errMsg string) error {
	ctx := c.Request().Context()
	cfgs, err := h.Mihomo.ConfigsOfTemplate(ctx, t.ID, scope(ctx))
	return pick(err != nil, func() error { return err }, func() error {
		return web.Render(c, status, mihomoTplDeletePage(h.sh(c, mihomoPath, "mihomo.template.delete.title", A{"name": t.Name}), t, cfgs, errMsg))
	})()
}

func (h *handler) canReadConfigSecret(ctx context.Context, cfg mihomo.Config) (bool, error) {
	w := web.Who(ctx)
	if h.Links == nil || !w.Grant.Can(access.Subscriptions, access.LevelOwn) {
		return false, nil
	}
	_, err := h.Links.Link(ctx, cfg.LinkID, w.Scope(access.Subscriptions))
	if errors.Is(err, subscriptions.ErrLinkNotFound) {
		return false, nil
	}
	return err == nil, err
}

func (h *handler) loadLinkPickers(ctx context.Context) (canSubs bool, lnks []subscriptions.IssuedLink, subs []subscriptions.IssuerSubscription, err error) {
	w := web.Who(ctx)
	if h.Links == nil || !w.Grant.Can(access.Subscriptions, access.LevelOwn) {
		return false, nil, nil, nil
	}
	sc := w.Scope(access.Subscriptions).Writable()
	allLinks, err := h.Links.Links(ctx, sc)
	if err == nil {
		for _, l := range allLinks {
			if l.AllowsFormat("mihomo") {
				lnks = append(lnks, l)
			}
		}
		var allSubs []subscriptions.IssuerSubscription
		if allSubs, err = h.Links.Subscriptions(ctx, sc); err == nil {
			for _, s := range allSubs {
				if s.AllowsFormat("mihomo") {
					subs = append(subs, s)
				}
			}
		}
	}
	return true, lnks, subs, err
}

func (h *handler) renderMihomoCfgNew(c *echo.Context, status int, v mihomoCfgFormView) error {
	ctx, err := c.Request().Context(), error(nil)
	v.Templates = ok1(&err, h.Mihomo.ListTemplates, ctx, scope(ctx).Writable())
	v.Lists = okC(&err, h.writableLists, ctx)
	if err == nil {
		v.CanSubs, v.Links, v.Subs, err = h.loadLinkPickers(ctx)
	}
	if err != nil {
		return err
	}
	if v.TemplateID == 0 && len(v.Templates) > 0 {
		v.TemplateID = v.Templates[0].ID
	}
	if v.ListID == 0 && len(v.Lists) > 0 {
		v.ListID = v.Lists[0].ID
	}
	if v.LinkMode == "" {
		v.LinkMode = pick(len(v.Links) > 0, mihomo.LinkExisting, mihomo.LinkCreate)
	}
	if v.SubscriptionID == 0 && len(v.Subs) == 1 {
		v.SubscriptionID = v.Subs[0].ID
	}
	return web.Render(c, status, mihomoCfgNewPage(h.sh(c, mihomoPath, "mihomo.config.new.title"), v))
}

func (h *handler) mihomoCfgCreate(c *echo.Context) error {
	ctx := c.Request().Context()
	v := mihomoCfgFormView{
		Name: c.FormValue("name"), TemplateID: web.FormID(c, "template"), ListID: web.FormID(c, "list"),
		LinkMode: c.FormValue("link_mode"), LinkID: web.FormID(c, "link"), LinkName: c.FormValue("link_name"), SubscriptionID: web.FormID(c, "subscription"),
	}
	id, err := h.Mihomo.CreateConfig(ctx, web.Who(ctx), mihomo.NewConfig{
		Name: v.Name, TemplateID: v.TemplateID, ListID: v.ListID, LinkMode: v.LinkMode, LinkID: v.LinkID, LinkName: v.LinkName, SubscriptionID: v.SubscriptionID,
	}, web.ActorOf(c))
	return saveResult(c, err, mihomoCfgHref(id)+"?created=1", func(errs map[string]string) error {
		v.Errs = errs
		return h.renderMihomoCfgNew(c, http.StatusUnprocessableEntity, v)
	})
}

func (h *handler) mihomoCfgPage(c *echo.Context, cfg mihomo.Config) error {
	ctx, err := c.Request().Context(), error(nil)
	canSecret := ok0(&err, func() (bool, error) { return h.canReadConfigSecret(ctx, cfg) })
	u := ""
	if err == nil && canSecret {
		u, err = h.Mihomo.ConfigURL(ctx, cfg.ID, scope(ctx))
	}
	out := ok0(&err, func() ([]byte, error) { return h.Mihomo.OutputConfig(ctx, cfg.ID, scope(ctx), true) })
	l := ok2(&err, h.Lists.Get, ctx, cfg.ListID, access.All)
	lnk, hasLink, lerr := h.Mihomo.LinkInfo(ctx, cfg.LinkID)
	if err == nil {
		err = lerr
	}
	act := ok0(&err, func() ([]ui.EventLine, error) {
		return h.recentActivity(ctx, mihomo.ConfigSubject(cfg.ID), cfg.Name, "routing.mihomo_config_updated", firstCommaKey("mihomo.config.event."))
	})
	if err != nil {
		return err
	}
	fetched := pick(!cfg.Enabled, tr(ctx, "mihomo.disabled"), pick(cfg.LastFetchAt.IsZero(), tr(ctx, "mihomo.never_fetched"), tr(ctx, "mihomo.fetched", A{"ago": i18n.From(ctx).Ago(cfg.LastFetchAt)})))
	linkGone := !hasLink || lnk.State == "deleted"
	linkName := cmp.Or(lnk.Name, cfg.LinkName)
	v := mihomoCfgView{
		C: cfg, Masked: h.Mihomo.MaskedConfigURL(cfg.Name), URL: u, Code: ui.Highlight("config.yaml", out),
		Line:          tr(ctx, "mihomo.config.line", A{"template": cfg.Template, "version": cfg.TemplateVersion, "list": cfg.List, "fetched": fetched}) + web.OwnerNote(ctx, cfg.OwnerID),
		LinkName:      linkName,
		LinkGone:      linkGone,
		LinkFormatOff: !linkGone && !lnk.AllowsFormat("mihomo"),
		LinkState:     lnk.State,
		ListRulesOff:  !l.HasRulesToken,
		CanSecret:     canSecret,
		CanOpenLink:   canSecret && !linkGone,
		Activity:      act,
	}
	if b := queryBand(c, [2]string{"created", "mihomo.config.band.created"}, [2]string{"regenerated", "mihomo.config.band.regenerated"}); b != "" {
		v.Band, v.Kind = b, "pine"
	} else if !cfg.Enabled {
		v.Band, v.Kind = tr(ctx, "mihomo.config.band.disabled"), "gold"
	}
	switch {
	case v.LinkGone:
		v.Warn = tr(ctx, "mihomo.config.warn.link_gone")
	case v.LinkFormatOff:
		v.Warn = tr(ctx, "mihomo.config.warn.format_off", A{"link": v.LinkName})
	case v.ListRulesOff:
		v.Warn = tr(ctx, "mihomo.config.warn.rules_off", A{"list": cfg.List})
	case lnk.State == "disabled" || lnk.State == "expired":
		v.Warn = tr(ctx, "mihomo.config.warn.link_"+lnk.State, A{"link": v.LinkName})
	}
	return web.Render(c, http.StatusOK, mihomoCfgPage(h.shell(c, cfg.Name, mihomoPath), v))
}

func (h *handler) mihomoCfgFrag(isURL bool) func(*echo.Context, mihomo.Config) error {
	return func(c *echo.Context, cfg mihomo.Config) error {
		ctx := c.Request().Context()
		canSecret, err := h.canReadConfigSecret(ctx, cfg)
		if err != nil {
			return err
		}
		if !canSecret {
			return access.Forbidden(access.Subscriptions)
		}
		u, err := h.Mihomo.ConfigURL(ctx, cfg.ID, scope(ctx))
		if err != nil {
			return err
		}
		web.NoStore(c)
		show := c.QueryParam("hide") != "1"
		return web.Render(c, http.StatusOK, pick(isURL, ui.SecretURL(mihomoURLView(ctx, cfg.ID, u, h.Mihomo.MaskedConfigURL(cfg.Name), show)), ui.QRSlot(mihomoQRView(ctx, cfg, u, show))))
	}
}

func (h *handler) renderMihomoCfgEdit(c *echo.Context, status int, cfg mihomo.Config, templateID, listID, linkID int64, errs map[string]string) error {
	ctx, err := c.Request().Context(), error(nil)
	tpls := ok1(&err, h.Mihomo.ListTemplates, ctx, scope(ctx).Writable())
	allLists := okC(&err, h.writableLists, ctx)
	var canSubs bool
	var lnks []subscriptions.IssuedLink
	if err == nil {
		canSubs, lnks, _, err = h.loadLinkPickers(ctx)
	}
	lnk, _, lerr := h.Mihomo.LinkInfo(ctx, cfg.LinkID)
	if err == nil {
		err = lerr
	}
	if err != nil {
		return err
	}
	tplOptions := tplOpts(tpls)
	if !slices.ContainsFunc(tpls, func(t mihomo.Template) bool { return t.ID == cfg.TemplateID }) {
		tplOptions = append([]ui.FilterOption{{Value: i64(cfg.TemplateID), Label: cfg.Template + " · v" + strconv.Itoa(cfg.TemplateVersion)}}, tplOptions...)
	}
	listOptions := listOpts(allLists)
	if !slices.ContainsFunc(allLists, func(l lists.List) bool { return l.ID == cfg.ListID }) {
		listOptions = append([]ui.FilterOption{{Value: i64(cfg.ListID), Label: cfg.List}}, listOptions...)
	}
	linkOptions, linkVal := linkOpts(ctx, lnks), i64(linkID)
	if !slices.ContainsFunc(lnks, func(l subscriptions.IssuedLink) bool { return l.ID == cfg.LinkID }) {
		linkOptions = append([]ui.FilterOption{{Value: "", Label: tr(ctx, "mihomo.field.link.keep", A{"name": cmp.Or(lnk.Name, cfg.LinkName)})}}, linkOptions...)
		if linkID == cfg.LinkID {
			linkVal = ""
		}
	}
	return web.Render(c, status, mihomoCfgEditPage(h.sh(c, mihomoPath, "mihomo.config.edit.title", A{"name": cfg.Name}), cfg, templateID, listID, linkVal, tplOptions, listOptions, linkOptions, canSubs, errs))
}

func (h *handler) mihomoCfgEdit(c *echo.Context, cfg mihomo.Config) error {
	ctx := c.Request().Context()
	tplID, listID, linkID := web.FormID(c, "template"), web.FormID(c, "list"), web.FormID(c, "link")
	if linkID == 0 {
		linkID = cfg.LinkID
	}
	_, err := h.Mihomo.EditConfig(ctx, cfg.ID, web.Who(ctx), tplID, listID, linkID, web.ActorOf(c))
	return saveResult(c, err, mihomoCfgHref(cfg.ID), func(errs map[string]string) error {
		return h.renderMihomoCfgEdit(c, http.StatusUnprocessableEntity, cfg, tplID, listID, linkID, errs)
	})
}

func webOwnerName(ctx context.Context, id int64) string {
	if name, ok := web.MemberName(ctx, id); ok {
		return name
	}
	return ""
}
func tplOpts(all []mihomo.Template) []ui.FilterOption {
	return mapSlice(all, func(t mihomo.Template) ui.FilterOption {
		return ui.FilterOption{Value: i64(t.ID), Label: t.Name + " · v" + strconv.Itoa(t.Version)}
	})
}
func linkOpts(ctx context.Context, all []subscriptions.IssuedLink) []ui.FilterOption {
	return mapSlice(all, func(l subscriptions.IssuedLink) ui.FilterOption {
		return ui.FilterOption{Value: i64(l.ID), Label: joinDot(l.Name, l.Subscription, mihomoLinkState(ctx, l.State))}
	})
}
func issuerSubOpts(ctx context.Context, all []subscriptions.IssuerSubscription) []ui.FilterOption {
	return mapSlice(all, func(s subscriptions.IssuerSubscription) ui.FilterOption {
		return ui.FilterOption{Value: i64(s.ID), Label: s.Name + " · " + trN(ctx, "mihomo.servers_n", s.Servers)}
	})
}
