package pages

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/mtvpn"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	listsPath  = "/routing/lists"
	importPath = "/routing/import"
)

func listHref(id int64) string   { return listsPath + "/" + i64(id) }
func importHref(id int64) string { return importPath + "/" + i64(id) }
func memberHref(ctx context.Context, s services.Item) string {
	return cond(s.OwnerID == 0 || scope(ctx).Writable().Reads(s.OwnerID), svcHref(s.ID))
}

func (h *handler) registerLists(rt web.AreaRoutes, rtAll *echo.Group) {
	loadL, loadW, loadImp := scoped(h.Lists.Get, lists.ErrNotFound), scopedW(h.Lists.Get, func(x lists.List) int64 { return x.OwnerID }, lists.ErrNotFound), scoped(h.Import.Get, mtvpn.ErrNotFound)
	rt.View.GET(listsPath, h.lists)
	rt.Manage.GET(listsPath+"/new", func(c *echo.Context) error { return h.renderListForm(c, http.StatusOK, lists.List{}, "", "", nil) })
	rt.Manage.POST(listsPath, func(c *echo.Context) error { return h.saveList(c, lists.List{}) })
	rt.View.GET(listsPath+"/:id", withID(loadL, h.listPage))
	rtAll.POST(listsPath+"/:id/refresh", postRedir(loadL, func(c *echo.Context, l lists.List) (string, error) {
		n, err := h.Refresh.RefreshList(c.Request().Context(), l.ID, web.ActorOf(c))
		return listHref(l.ID) + "?refreshing=" + strconv.Itoa(n), web.NotFound(err, lists.ErrNotFound)
	}))
	rt.Manage.GET(listsPath+"/:id/edit", withID(loadW, func(c *echo.Context, l lists.List) error {
		return h.renderListForm(c, http.StatusOK, l, l.Name, l.Description, nil)
	}))
	rt.Manage.POST(listsPath+"/:id/edit", withID(loadW, h.saveList))
	rt.Manage.POST(listsPath+"/:id/default", postScope(loadW, func(l lists.List) int64 { return l.ID }, h.Lists.MakeDefault, func(l lists.List) string { return listHref(l.ID) }))
	rt.Manage.GET(listsPath+"/:id/add", withID(loadW, func(c *echo.Context, l lists.List) error {
		return h.renderAddToList(c, http.StatusOK, l, c.QueryParam("q"), nil, "")
	}))
	rt.Manage.POST(listsPath+"/:id/services", withID(loadW, h.addToList))
	rt.Manage.POST(listsPath+"/:id/services/order", withID(loadW, h.orderList))
	rt.Manage.POST(listsPath+"/:id/services/:service/remove", withID(loadW, h.removeFromList))
	rt.Manage.POST(listsPath+"/:id/services/:service/move", withID(loadW, h.moveInList))
	rt.Manage.GET(listsPath+"/:id/delete", withID(loadW, func(c *echo.Context, l lists.List) error { return h.renderDeleteList(c, http.StatusOK, l, "") }))
	rt.Manage.POST(listsPath+"/:id/delete", withID(loadW, h.deleteList))
	rt.View.GET(listsPath+"/:id/rules-url", withID(loadL, h.listRulesURLFrag))
	rt.Manage.POST(listsPath+"/:id/rules-token/enable", postScope(loadW, func(l lists.List) int64 { return l.ID }, h.Lists.EnableRulesToken, func(l lists.List) string { return listHref(l.ID) + "?rules_enabled=1" }))
	rt.Manage.POST(listsPath+"/:id/rules-token/regenerate", withID(loadW, func(c *echo.Context, l lists.List) error {
		ctx := c.Request().Context()
		err := h.Lists.RegenerateRulesToken(ctx, l.ID, scope(ctx), web.ActorOf(c))
		if errors.Is(err, lists.ErrRulesDisabled) {
			return web.Redirect(c, listHref(l.ID))
		}
		return redirIf(c, err, listHref(l.ID)+"?rules_regenerated=1")
	}))
	rt.Manage.POST(listsPath+"/:id/rules-token/disable", withID(loadW, func(c *echo.Context, l lists.List) error {
		ctx := c.Request().Context()
		err := h.Lists.DisableRulesToken(ctx, l.ID, scope(ctx), web.ActorOf(c))
		if errors.Is(err, lists.ErrRulesInUse) {
			return web.Redirect(c, listHref(l.ID)+"?rules_in_use=1")
		}
		return redirIf(c, err, listHref(l.ID)+"?rules_disabled=1")
	}))
	rt.Manage.GET(listPath+"/:id/lists", withID(h.loadSvc, func(c *echo.Context, it services.Item) error { return h.renderServiceLists(c, http.StatusOK, it, "") }))
	rt.Manage.POST(listPath+"/:id/lists", withID(h.loadSvc, h.serviceLists))
	rtAll.GET(importPath, func(c *echo.Context) error {
		return web.Render(c, http.StatusOK, importPastePage(h.sh(c, listsPath, "mtvpn.title"), "", ""))
	})
	rtAll.POST(importPath, h.importPreview)
	rtAll.GET(importPath+"/:id", withID(loadImp, func(c *echo.Context, im mtvpn.Import) error { return h.renderImport(c, http.StatusOK, im, nil) }))
	rtAll.POST(importPath+"/:id", withID(loadImp, h.importRun))
	rtAll.GET(importPath+"/:id/status", withID(loadImp, func(c *echo.Context, im mtvpn.Import) error {
		if im.State != "running" {
			c.Response().Header().Set("HX-Refresh", "true")
		}
		v, err := h.importView(c.Request().Context(), im)
		return renderIf(c, err, importProgress(v))
	}))
}

type (
	targetView struct{ Name, Kind, Word, Href, Note string }
	listsEntry struct {
		lists.Row
		Targets []targetView
	}
	undoView    struct{ Moved, Owners, Targets, Order, Expect string }
	membersView struct {
		CanChange, Stale bool
		View             lists.View
		States           map[int64]string
		Moved            int64
		OrderCSV         string
		Undo             *undoView
	}
	listPageView struct {
		Line, Band, BandKind      string
		RulesTxtURL, RulesYAMLURL string
		RulesMaskedTxt            string
		Members                   membersView
		Targets                   []targetView
		Warnings                  []lists.Warning
		Activity                  []ui.EventLine
	}
	importView struct {
		Im                                                      mtvpn.Import
		Counts, Ignored, ListName, Button, Base, Totals, Config string
		Lists                                                   []lists.List
		Errs                                                    map[string]string
		Steps                                                   []ui.JobStep
	}
)

func (h *handler) targetsOf(ctx context.Context, ts []lists.Target) ([]targetView, error) {
	out, err := make([]targetView, len(ts)), error(nil)
	for i, t := range ts {
		pfx := tr(ctx, "lists.target."+t.Kind) + " · "
		tv := targetView{Name: t.Name, Kind: pick(t.State == "active" || t.State == "enabled", "ok", "off"), Word: pfx + t.State}
		if scope(ctx).Reads(t.OwnerID) {
			if t.Kind == "router" && h.Routers != nil {
				r := ok2(&err, h.Routers.Get, ctx, t.ID, scope(ctx))
				if err == nil {
					var k, w string
					k, w, _, err = h.routerWord(ctx, r)
					tv.Kind, tv.Word, tv.Href = k, pfx+w, routerHref(t.ID)
				}
			} else if t.Kind == "shadowrocket" {
				tv.Href = srHref(t.ID)
				if t.State == "disabled" {
					tv.Word = pfx + tr(ctx, "shadowrocket.disabled")
				} else {
					tv.Note, tv.Word = tr(ctx, "shadowrocket.target.note"), pfx+pick(t.LastFetch.IsZero(), tr(ctx, "shadowrocket.never_fetched"), tr(ctx, "shadowrocket.fetched", A{"ago": i18n.From(ctx).Ago(t.LastFetch)}))
				}
			} else if t.Kind == "mihomo" {
				tv.Href = mihomoCfgHref(t.ID)
				if t.State == "disabled" {
					tv.Word = pfx + tr(ctx, "mihomo.disabled")
				} else {
					tv.Word = pfx + pick(t.LastFetch.IsZero(), tr(ctx, "mihomo.never_fetched"), tr(ctx, "mihomo.fetched", A{"ago": i18n.From(ctx).Ago(t.LastFetch)}))
				}
			}
		}
		out[i] = tv
	}
	return out, err
}
func (h *handler) lists(c *echo.Context) error {
	ctx := c.Request().Context()
	rows, err := h.Lists.List(ctx, scope(ctx))
	entries := mapSlice(rows, func(r lists.Row) listsEntry {
		return listsEntry{Row: r, Targets: ok1(&err, h.targetsOf, ctx, r.Targets)}
	})
	return renderIf(c, err, listsPage(h.sh(c, listsPath, "lists.title"), entries, trN(ctx, "lists.status", len(rows))))
}
func (h *handler) renderListForm(c *echo.Context, status int, l lists.List, name, desc string, errs map[string]string) error {
	return web.Render(c, status, listFormPage(h.sh(c, listsPath, pick(l.ID != 0, "lists.edit.title", "lists.new.title"), A{"name": l.Name}), l, name, desc, errs))
}
func (h *handler) saveList(c *echo.Context, l lists.List) error {
	ctx, name, desc, id, err := c.Request().Context(), c.FormValue("name"), c.FormValue("description"), l.ID, error(nil)
	if id != 0 {
		_, err = h.Lists.Edit(ctx, id, scope(ctx), name, desc, web.ActorOf(c))
	} else {
		id, err = h.Lists.Create(ctx, web.Who(ctx).Member, name, desc, web.ActorOf(c))
	}
	return saveResult(c, err, listHref(id), func(errs map[string]string) error {
		return h.renderListForm(c, http.StatusUnprocessableEntity, l, name, desc, errs)
	})
}
func parseCSV(s string) ([]int64, bool) {
	var out []int64
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			n, err := strconv.ParseInt(p, 10, 64)
			if err != nil {
				return nil, false
			}
			out = append(out, n)
		}
	}
	return out, true
}
func (h *handler) loadMembers(ctx context.Context, listID, moved int64) (membersView, error) {
	var err error
	v, states := ok2(&err, h.Lists.View, ctx, listID, nil), okC(&err, h.Refresh.States, ctx)
	return membersView{CanChange: scope(ctx).Writes(v.List.OwnerID), View: v, States: states, Moved: moved, OrderCSV: strings.Join(mapSlice(v.Members, func(m lists.Member) string { return i64(m.Service.ID) }), ",")}, err
}
func listRulesURLView(ctx context.Context, id int64, full, masked string, revealed bool) ui.SecretURLView {
	return ui.SecretURLView{ID: "list-rules-url", Full: full, Masked: masked, Revealed: revealed, RevealHref: listHref(id) + "/rules-url", HideHref: listHref(id) + "/rules-url?hide=1", RevealAction: "lists.rules.reveal", RevealLabel: tr(ctx, "lists.rules.reveal"), HideLabel: tr(ctx, "lists.rules.hide"), CopyLabel: tr(ctx, "lists.rules.copy_txt")}
}
func (h *handler) listRulesURLFrag(c *echo.Context, l lists.List) error {
	ctx := c.Request().Context()
	txt, _, ok, err := h.Lists.RulesURLs(ctx, l.ID, scope(ctx))
	if err != nil {
		return err
	}
	if !ok {
		return echo.ErrNotFound
	}
	web.NoStore(c)
	maskedTxt, _ := h.Lists.MaskedRulesURLs()
	return web.Render(c, http.StatusOK, ui.SecretURL(listRulesURLView(ctx, l.ID, txt, maskedTxt, c.QueryParam("hide") != "1")))
}
func (h *handler) listPage(c *echo.Context, l lists.List) error {
	ctx, err := c.Request().Context(), error(nil)
	mv, ts := ok2(&err, h.loadMembers, ctx, l.ID, int64(0)), ok1(&err, h.Lists.Targets, ctx, l.ID)
	maskedTxt, _ := h.Lists.MaskedRulesURLs()
	v := listPageView{
		RulesMaskedTxt: maskedTxt,
		Members:        mv, Targets: ok1(&err, h.targetsOf, ctx, ts), Warnings: ok1(&err, h.Lists.Warnings, ctx, l.ID),
		Activity: ok0(&err, func() ([]ui.EventLine, error) {
			return h.recentActivity(ctx, lists.Subject(l.ID), l.Name, "routing.list_updated", func(p map[string]any) string { return "lists.event." + lists.Change(p) })
		}),
		Line:     trN(ctx, "lists.services_n", len(mv.View.Members)) + " · " + trN(ctx, "lists.domains_n", mv.View.Result.Count()) + web.OwnerNote(ctx, l.OwnerID) + cond(l.Default, " · "+tr(ctx, "lists.default_line")),
		Band:     cond(web.QueryInt(c, "added") > 0, trN(ctx, "lists.added_band", web.QueryInt(c, "added"))),
		BandKind: "pine",
	}
	if l.HasRulesToken && err == nil {
		v.RulesTxtURL, v.RulesYAMLURL, _, err = h.Lists.RulesURLs(ctx, l.ID, scope(ctx))
	}
	if n, nerr := strconv.Atoi(c.QueryParam("refreshing")); nerr == nil && c.QueryParam("refreshing") != "" {
		v.Band = trN(ctx, "refresh.refreshing_band", n)
	} else if c.QueryParam("rules_in_use") == "1" {
		v.Band, v.BandKind = tr(ctx, "lists.rules.band.in_use"), "gold"
	} else if b := queryBand(c, [2]string{"rules_enabled", "lists.rules.band.enabled"}, [2]string{"rules_regenerated", "lists.rules.band.regenerated"}, [2]string{"rules_disabled", "lists.rules.band.disabled"}); b != "" {
		v.Band = b
	}
	return renderIf(c, err, rlistPage(h.shell(c, l.Name, listsPath), v))
}
func (h *handler) answerMembers(c *echo.Context, l lists.List, moved int64, stale bool, undo *undoView) error {
	if !web.HTMX(c) {
		return pick(stale, func() error {
			return echo.NewHTTPError(http.StatusConflict, "the services changed meanwhile; reload the page")
		}, func() error { return web.Redirect(c, listHref(l.ID)) })()
	}
	mv, err := h.loadMembers(c.Request().Context(), l.ID, moved)
	mv.Stale, mv.Undo = stale, undo
	return renderIf(c, err, membersArea(mv))
}
func (h *handler) removeFromList(c *echo.Context, l lists.List) error {
	sid, err := web.ParamID(c, "service")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if err = h.Lists.Remove(ctx, l.ID, scope(ctx), sid, web.ActorOf(c)); err != nil && !errors.Is(err, lists.ErrNotMember) {
		return err
	}
	return h.answerMembers(c, l, 0, errors.Is(err, lists.ErrNotMember), nil)
}
func (h *handler) answerReorder(c *echo.Context, l lists.List, moved int64, before, after own.Result, err error) error {
	if errors.Is(err, lists.ErrStaleOrder) {
		return h.answerMembers(c, l, 0, true, nil)
	}
	if err != nil {
		return err
	}
	idsOf := func(r own.Result) []int64 {
		return mapSlice(r.Services, func(o own.Owned) int64 { return o.ServiceID })
	}
	b, a, m := idsOf(before), idsOf(after), int64(0)
	for i := range min(len(a), len(b)) {
		if b[i] != a[i] {
			m = pick(slices.Index(b, a[i]) > i, a[i], b[i])
			break
		}
	}
	var undo *undoView
	if !slices.Equal(b, a) {
		ctx, tags := c.Request().Context(), make(map[int64]string, len(after.Services))
		for _, o := range after.Services {
			tags[o.ServiceID] = o.Tag
		}
		undo = &undoView{Order: strings.Join(mapSlice(b, i64), ","), Expect: strings.Join(mapSlice(a, i64), ","), Moved: tr(ctx, "lists.undo.reordered"), Owners: tr(ctx, "lists.undo.no_owner")}
		if i := slices.Index(a, m); slices.Index(b, m) > i && i+1 < len(a) {
			undo.Moved = tr(ctx, "lists.undo.above", A{"tag": tags[m], "other": tags[a[i+1]]})
		} else if i > 0 {
			undo.Moved = tr(ctx, "lists.undo.below", A{"tag": tags[m], "other": tags[a[i-1]]})
		}
		if moves := own.Moved(before, after); len(moves) > 0 {
			names := mapSlice(moves[:min(len(moves), 2)], func(mv own.Move) string { return mv.Name })
			undo.Owners = trN(ctx, "lists.undo.owners", len(moves), A{"names": strings.Join(names, ", ") + cond(len(moves) > len(names), "…")})
		}
		ts, err := h.Lists.Targets(ctx, l.ID)
		if err != nil {
			return err
		}
		if len(ts) > 0 {
			undo.Targets = tr(ctx, "lists.undo.targets", A{"targets": andList(ctx, mapSlice(ts, func(t lists.Target) string { return t.Name }))})
		}
	}
	return h.answerMembers(c, l, pick(moved != 0, moved, m), false, undo)
}
func (h *handler) moveInList(c *echo.Context, l lists.List) error {
	sid, err := web.ParamID(c, "service")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	before, after, err := h.Lists.Move(ctx, l.ID, scope(ctx), sid, c.FormValue("dir") == "down", web.ActorOf(c))
	return h.answerReorder(c, l, sid, before, after, err)
}
func (h *handler) orderList(c *echo.Context, l lists.List) error {
	ids, ok := parseCSV(c.FormValue("order"))
	expect, ok2 := parseCSV(c.FormValue("expect"))
	if !ok || !ok2 {
		return h.answerMembers(c, l, 0, true, nil)
	}
	ctx := c.Request().Context()
	before, after, err := h.Lists.SetOrder(ctx, l.ID, scope(ctx), ids, expect, web.ActorOf(c))
	return h.answerReorder(c, l, 0, before, after, err)
}
func (h *handler) renderAddToList(c *echo.Context, status int, l lists.List, q string, checked map[int64]bool, errMsg string) error {
	ctx, q, err := c.Request().Context(), strings.TrimSpace(q), error(nil)
	rows, in := ok2(&err, h.Services.List, ctx, scope(ctx), services.Filter{}), ok0(&err, func() (map[int64]bool, error) { return store.ServicesInList(ctx, h.DB.R, l.ID) })
	if err != nil {
		return err
	}
	lq := strings.ToLower(q)
	kept := slices.DeleteFunc(rows, func(r services.Row) bool {
		return in[r.ID] || (lq != "" && !strings.Contains(r.Tag, lq) && !strings.Contains(strings.ToLower(r.Selector), lq) && !strings.Contains(strings.ToLower(r.Name), lq))
	})
	return web.Render(c, status, addToListPage(h.sh(c, listsPath, "lists.add.title", A{"name": l.Name}), l, q, errMsg, kept, checked))
}
func (h *handler) addToList(c *echo.Context, l lists.List) error {
	ctx, ids := c.Request().Context(), web.FormIDs(c, "service")
	err := h.Lists.Add(ctx, l.ID, scope(ctx), ids, web.ActorOf(c))
	var ge *lists.GuardError
	if errors.As(err, &ge) {
		checked := make(map[int64]bool, len(ids))
		for _, id := range ids {
			checked[id] = true
		}
		return h.renderAddToList(c, http.StatusUnprocessableEntity, l, "", checked, guardText(ctx, ge))
	}
	return redirIf(c, web.NotFound(err, services.ErrNotFound), listHref(l.ID)+"?added="+strconv.Itoa(len(ids)))
}
func (h *handler) renderDeleteList(c *echo.Context, status int, l lists.List, errMsg string) error {
	ctx, err := c.Request().Context(), error(nil)
	targets, all, size := ok1(&err, h.targetsOf, ctx, ok1(&err, h.Lists.Targets, ctx, l.ID)), okC(&err, h.writableLists, ctx), ok1(&err, h.Lists.Size, ctx, l.ID)
	if err != nil {
		return err
	}
	others, moveTo := slices.DeleteFunc(all, func(o lists.List) bool { return o.ID == l.ID }), int64(0)
	for _, o := range others {
		if o.Default {
			moveTo = o.ID
		}
	}
	return web.Render(c, status, deleteListPage(h.sh(c, listsPath, "lists.delete.title", A{"name": l.Name}), l, targets, others, moveTo, size, errMsg))
}
func (h *handler) deleteList(c *echo.Context, l lists.List) error {
	ctx := c.Request().Context()
	err := h.Lists.Delete(ctx, l.ID, web.FormID(c, "move_to"), scope(ctx), web.ActorOf(c))
	var he *lists.HasTargetsError
	if key := matchErrKey(err, errKey{lists.ErrDefault, "lists.delete.default"}, errKey{lists.ErrMoveTo, "lists.delete.move_to"}); key != "" {
		return h.renderDeleteList(c, http.StatusConflict, l, tr(ctx, key))
	}
	if errors.As(err, &he) {
		return h.renderDeleteList(c, http.StatusConflict, l, tr(ctx, "lists.delete.targets_meanwhile"))
	}
	return redirIf(c, err, listsPath)
}
func (h *handler) renderServiceLists(c *echo.Context, status int, it services.Item, errMsg string) error {
	ctx, err := c.Request().Context(), error(nil)
	all, ms := okC(&err, h.writableLists, ctx), ok2(&err, h.Lists.Memberships, ctx, it.ID, scope(ctx))
	if err != nil {
		return err
	}
	in := make(map[int64]bool, len(ms))
	for _, m := range ms {
		in[m.List.ID] = true
	}
	avail := slices.DeleteFunc(all, func(l lists.List) bool { return in[l.ID] })
	return web.Render(c, status, serviceListsPage(h.sh(c, listPath, "lists.to_lists.title", A{"tag": it.Tag}), it, inLists(ctx, membershipNames(ms)), errMsg, avail))
}
func (h *handler) serviceLists(c *echo.Context, it services.Item) error {
	ctx := c.Request().Context()
	for _, l := range web.FormIDs(c, "list") {
		err := h.Lists.Add(ctx, l, scope(ctx), []int64{it.ID}, web.ActorOf(c))
		var ge *lists.GuardError
		if errors.As(err, &ge) {
			return h.renderServiceLists(c, http.StatusUnprocessableEntity, it, guardText(ctx, ge))
		}
		if err != nil && !errors.Is(err, lists.ErrNotFound) {
			return err
		}
	}
	return web.Redirect(c, svcHref(it.ID))
}

func srText(ctx context.Context, s string) string {
	if key, arg, ok := strings.Cut(s, ":"); ok && strings.HasPrefix(key, "mtvpn.") && i18n.From(ctx).Has(key) {
		return tr(ctx, key, A{"line": arg})
	}
	return pick(i18n.From(ctx).Has(s), tr(ctx, s), s)
}
func (h *handler) importPreview(c *echo.Context) error {
	ctx := c.Request().Context()
	text, _, err := web.FormFileOrText(c, "file", "text", mtvpn.MaxFile)
	if err != nil {
		return err
	}
	id, err := h.Import.Preview(ctx, web.Who(ctx).Member, text, web.ActorOf(c))
	var pe *mtvpn.ParseError
	var msg string
	if errs, ok := fieldErrs(ctx, err); ok {
		msg = errs["file"]
	} else if errors.As(err, &pe) {
		msg = tr(ctx, pick(pe.NoKey, "mtvpn.err.no_key", "mtvpn.err.not_kv"), A{"line": pe.Line})
	} else {
		return redirIf(c, err, importHref(id))
	}
	return web.Render(c, http.StatusUnprocessableEntity, importPastePage(h.sh(c, listsPath, "mtvpn.title"), text, msg))
}
func importRowStatus(ctx context.Context, r mtvpn.Row) (string, string, string) {
	if r.Status == mtvpn.StatusNew || r.Status == mtvpn.StatusExists {
		return pick(r.Status == mtvpn.StatusNew, "ok", "off"), tr(ctx, "mtvpn.status."+r.Status), ""
	}
	return "broken", tr(ctx, "mtvpn.status.invalid"), srText(ctx, r.Problem)
}
func importRowOutcome(ctx context.Context, r mtvpn.Row) (string, string, string) {
	switch r.Outcome {
	case mtvpn.Created, mtvpn.Reused, mtvpn.Converted:
		return "ok", tr(ctx, "mtvpn.outcome."+r.Outcome), ""
	case mtvpn.Skipped:
		var errText string
		if r.Guard != nil {
			errText = tr(ctx, "lists.err.guard", A{"domain": r.Guard.Domain, "hostname": r.Guard.Hostname, "server": r.Guard.Server})
		}
		return "look", tr(ctx, "mtvpn.outcome.skipped"), errText
	case mtvpn.Failed:
		return "broken", tr(ctx, "mtvpn.outcome.failed"), srText(ctx, r.Error)
	}
	return "", "", ""
}
func (h *handler) importView(ctx context.Context, im mtvpn.Import) (importView, error) {
	var err error
	v := importView{Im: im, Lists: okC(&err, h.writableLists, ctx)}
	var steps []jobs.StepState
	if im.JobID != 0 {
		steps = ok1(&err, h.Jobs.Steps, ctx, im.JobID)
	}
	if err != nil {
		return v, err
	}
	for _, l := range v.Lists {
		if l.ID == im.ListID {
			v.ListName = l.Name
		}
	}
	byStatus, counts, ticked := map[string]int{}, map[string]int{}, 0
	for _, r := range im.Rows {
		byStatus[r.Status]++
		if r.Include {
			ticked++
		}
		if r.Outcome != "" {
			counts[r.Outcome]++
		}
	}
	fresh, exists, sr := byStatus[mtvpn.StatusNew], byStatus[mtvpn.StatusExists], im.Shadowrocket
	v.Counts = trN(ctx, "mtvpn.counts", len(im.Rows), A{"new": fresh, "exists": exists, "invalid": len(im.Rows) - fresh - exists})
	v.Ignored = cond(len(im.Ignored) > 0, tr(ctx, "mtvpn.ignored", A{"keys": strings.Join(im.Ignored, ", ")}))
	v.Base = pick(sr.Offered, trN(ctx, "mtvpn.base.found", sr.Lines), cond(sr.Problem != "", tr(ctx, "mtvpn.base.problem", A{"reason": srText(ctx, sr.Problem)})))
	v.Button = trN(ctx, "mtvpn.import_button", ticked, A{"configs": trN(ctx, "mtvpn.configs", pick(sr.Offered && sr.Create, 1, 0))})
	v.Steps = mapSlice(steps, func(st jobs.StepState) ui.JobStep {
		return ui.JobStep{Name: tr(ctx, "job."+mtvpn.JobImport+".step."+st.Name), State: string(st.State), Kind: ui.JobStepKind(string(st.State))}
	})
	v.Totals = tr(ctx, "mtvpn.totals", A{"created": counts[mtvpn.Created], "reused": counts[mtvpn.Reused], "converted": counts[mtvpn.Converted], "skipped": counts[mtvpn.Skipped] + counts[mtvpn.Failed]})
	if sr.Outcome == mtvpn.Created || sr.Outcome == mtvpn.Failed {
		v.Config = tr(ctx, "mtvpn.config."+sr.Outcome, A{"name": sr.Name, "error": srText(ctx, sr.Error)})
	}
	return v, nil
}
func (h *handler) renderImport(c *echo.Context, status int, im mtvpn.Import, errs map[string]string) error {
	v, err := h.importView(c.Request().Context(), im)
	v.Errs = errs
	return pick(err != nil, func() error { return err }, func() error { return web.Render(c, status, importStepPage(h.sh(c, listsPath, "mtvpn.title"), v)) })()
}
func (h *handler) importRun(c *echo.Context, im mtvpn.Import) error {
	ctx := c.Request().Context()
	form, err := c.FormValues()
	if err != nil {
		return err
	}
	ch := mtvpn.Choices{Include: map[int]bool{}, Convert: map[int]bool{}, ListID: web.FormID(c, "list"), CreateConfig: c.FormValue("config_create") == "1", ConfigName: c.FormValue("config_name"), ConfigList: web.FormID(c, "config_list")}
	for _, s := range form["include"] {
		if i, err := strconv.Atoi(s); err == nil {
			ch.Include[i] = true
		}
	}
	for i := range im.Rows {
		if c.FormValue("convert."+strconv.Itoa(i)) == "1" {
			ch.Convert[i] = true
		}
	}
	_, err = h.Import.Run(ctx, im.ID, scope(ctx), ch, web.ActorOf(c))
	if errs, ok := fieldErrs(ctx, err); ok {
		for i := range im.Rows {
			im.Rows[i].Include, im.Rows[i].Convert = ch.Include[i], ch.Convert[i]
		}
		im.Shadowrocket.Create, im.Shadowrocket.Name, im.Shadowrocket.ListID = ch.CreateConfig, ch.ConfigName, ch.ConfigList
		return h.renderImport(c, http.StatusUnprocessableEntity, im, errs)
	}
	return redirIf(c, pick(errors.Is(err, mtvpn.ErrNotPreview), error(nil), err), importHref(im.ID))
}
