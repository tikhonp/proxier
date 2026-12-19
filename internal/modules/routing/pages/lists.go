package pages

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const listsPath = "/routing/lists"

func listHref(id int64) string { return listsPath + "/" + i64(id) }

func (h *handler) registerLists(r web.Routes) {
	rt := r.Area(access.Routing)
	loadWrite := writable(h.Lists.Get, func(x lists.List) int64 { return x.OwnerID }, lists.ErrNotFound)
	rt.View.GET(listsPath, h.lists)
	rt.Manage.GET(listsPath+"/new", func(c *echo.Context) error { return h.renderListForm(c, http.StatusOK, lists.List{}, "", "", nil) })
	rt.Manage.POST(listsPath, h.saveList(false, loadWrite))
	rt.View.GET(listsPath+"/:id", with(h.loadList, h.listPage))
	rt.Manage.GET(listsPath+"/:id/edit", with(loadWrite, func(c *echo.Context, l lists.List) error {
		return h.renderListForm(c, http.StatusOK, l, l.Name, l.Description, nil)
	}))
	rt.Manage.POST(listsPath+"/:id/edit", h.saveList(true, loadWrite))
	rt.Manage.POST(listsPath+"/:id/default", postAct(loadWrite, func(c *echo.Context, l lists.List) (string, error) {
		ctx := c.Request().Context()
		return listHref(l.ID), h.Lists.MakeDefault(ctx, l.ID, scope(ctx), web.ActorOf(c))
	}))
	rt.Manage.GET(listsPath+"/:id/add", with(loadWrite, func(c *echo.Context, l lists.List) error {
		return h.renderAddToList(c, http.StatusOK, l, c.QueryParam("q"), nil, "")
	}))
	rt.Manage.POST(listsPath+"/:id/services", with(loadWrite, h.addToList))
	rt.Manage.POST(listsPath+"/:id/services/order", with(loadWrite, h.orderList))
	rt.Manage.POST(listsPath+"/:id/services/:service/remove", with(loadWrite, h.removeFromList))
	rt.Manage.POST(listsPath+"/:id/services/:service/move", with(loadWrite, h.moveInList))
	rt.Manage.GET(listsPath+"/:id/delete", with(loadWrite, func(c *echo.Context, l lists.List) error {
		return h.renderDeleteList(c, http.StatusOK, l, "")
	}))
	rt.Manage.POST(listsPath+"/:id/delete", with(loadWrite, h.deleteList))
	rt.Manage.GET(listPath+"/:id/lists", with(h.load, func(c *echo.Context, it services.Item) error {
		return h.renderServiceLists(c, http.StatusOK, it, "")
	}))
	rt.Manage.POST(listPath+"/:id/lists", with(h.load, h.serviceLists))
}

func (h *handler) loadList(c *echo.Context) (lists.List, error) {
	return loadEntity(c, "id", h.Lists.Get, lists.ErrNotFound)
}

type targetView struct{ Name, Kind, Word, Href, Note string }

func (h *handler) targetsOf(ctx context.Context, ts []lists.Target) ([]targetView, error) {
	out := make([]targetView, len(ts))
	for i, t := range ts {
		prefix := i18n.T(ctx, "lists.target."+t.Kind) + " · "
		tv := targetView{Name: t.Name, Kind: pick(t.State == "active" || t.State == "enabled", "ok", "off"), Word: prefix + t.State}
		if scope(ctx).Reads(t.OwnerID) {
			switch t.Kind {
			case "router":
				if h.Routers != nil {
					r, err := h.Routers.Get(ctx, t.ID, scope(ctx))
					if err != nil {
						return nil, err
					}
					k, w, _, err := h.routerWord(ctx, r)
					if err != nil {
						return nil, err
					}
					tv.Kind, tv.Word, tv.Href = k, prefix+w, routerHref(t.ID)
				}
			case "shadowrocket":
				tv.Href = srHref(t.ID)
				if t.State == "disabled" {
					tv.Word = prefix + i18n.T(ctx, "shadowrocket.disabled")
				} else if t.LastFetch.IsZero() {
					tv.Word, tv.Note = prefix+i18n.T(ctx, "shadowrocket.never_fetched"), i18n.T(ctx, "shadowrocket.target.note")
				} else {
					tv.Word, tv.Note = prefix+i18n.T(ctx, "shadowrocket.fetched", i18n.Args{"ago": i18n.From(ctx).Ago(t.LastFetch)}), i18n.T(ctx, "shadowrocket.target.note")
				}
			}
		}
		out[i] = tv
	}
	return out, nil
}

type listsEntry struct {
	lists.Row
	Targets []targetView
}

func (h *handler) lists(c *echo.Context) error {
	ctx := c.Request().Context()
	rows, err := h.Lists.List(ctx, scope(ctx))
	if err != nil {
		return err
	}
	entries := make([]listsEntry, len(rows))
	for i, r := range rows {
		ts, err := h.targetsOf(ctx, r.Targets)
		if err != nil {
			return err
		}
		entries[i] = listsEntry{Row: r, Targets: ts}
	}
	return web.Render(c, http.StatusOK, listsPage(h.shell(c, i18n.T(ctx, "lists.title"), listsPath), entries, i18n.From(ctx).N("lists.status", int64(len(rows)))))
}

func (h *handler) renderListForm(c *echo.Context, status int, l lists.List, name, desc string, errs map[string]string) error {
	ctx := c.Request().Context()
	title := pick(l.ID != 0, i18n.T(ctx, "lists.edit.title", i18n.Args{"name": l.Name}), i18n.T(ctx, "lists.new.title"))
	return web.Render(c, status, listFormPage(h.shell(c, title, listsPath), l, name, desc, errs))
}

func (h *handler) saveList(editing bool, load func(*echo.Context) (lists.List, error)) echo.HandlerFunc {
	return func(c *echo.Context) error {
		ctx, name, desc := c.Request().Context(), c.FormValue("name"), c.FormValue("description")
		var l lists.List
		var id int64
		var err error
		if editing {
			if l, err = load(c); err != nil {
				return err
			}
			id = l.ID
			_, err = h.Lists.Edit(ctx, id, scope(ctx), name, desc, web.ActorOf(c))
		} else {
			id, err = h.Lists.Create(ctx, web.Who(ctx).Member, name, desc, web.ActorOf(c))
		}
		return saveResult(c, err, listHref(id), func(errs map[string]string) error {
			return h.renderListForm(c, http.StatusUnprocessableEntity, l, name, desc, errs)
		})
	}
}

type undoView struct{ Moved, Owners, Targets, Order, Expect string }

type membersView struct {
	CanChange, Stale bool
	View             lists.View
	States           map[int64]string
	Moved            int64
	OrderCSV         string
	Undo             *undoView
}

type listPageView struct {
	Line, Band string
	Members    membersView
	Targets    []targetView
	Warnings   []lists.Warning
	Activity   []ui.EventLine
}

func rowHref(href string) templ.Attributes {
	return pick(href != "", templ.Attributes{"data-href": href}, templ.Attributes{})
}

func memberHref(ctx context.Context, s services.Item) string {
	return cond(s.OwnerID == 0 || scope(ctx).Writable().Reads(s.OwnerID), svcHref(s.ID))
}

func csvIDs(ids []int64) string { return strings.Join(mapSlice(ids, i64), ",") }

func parseCSV(s string) ([]int64, bool) {
	var out []int64
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p == "" {
			continue
		}
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

func (h *handler) loadMembers(ctx context.Context, listID, moved int64) (membersView, error) {
	v, err := h.Lists.View(ctx, listID, nil)
	if err != nil {
		return membersView{}, err
	}
	states, err := h.Refresh.States(ctx)
	if err != nil {
		return membersView{}, err
	}
	return membersView{
		CanChange: scope(ctx).Writes(v.List.OwnerID), View: v, States: states, Moved: moved,
		OrderCSV: csvIDs(mapSlice(v.Members, func(m lists.Member) int64 { return m.Service.ID })),
	}, nil
}

func (h *handler) listPage(c *echo.Context, l lists.List) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	mv, err := h.loadMembers(ctx, l.ID, 0)
	if err != nil {
		return err
	}
	v := listPageView{
		Members: mv,
		Line: loc.N("lists.services_n", int64(len(mv.View.Members))) + " · " + loc.N("lists.domains_n", int64(mv.View.Result.Count())) +
			web.OwnerNote(ctx, l.OwnerID) + cond(l.Default, " · "+i18n.T(ctx, "lists.default_line")),
		Band: cond(web.QueryInt(c, "added") > 0, loc.N("lists.added_band", int64(web.QueryInt(c, "added")))),
	}
	if raw := c.QueryParam("refreshing"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			v.Band = loc.N("refresh.refreshing_band", int64(n))
		}
	}
	if ts, err := h.Lists.Targets(ctx, l.ID); err != nil {
		return err
	} else if v.Targets, err = h.targetsOf(ctx, ts); err != nil {
		return err
	}
	if v.Warnings, err = h.Lists.Warnings(ctx, l.ID); err != nil {
		return err
	}
	if v.Activity, err = h.recentActivity(ctx, lists.Subject(l.ID), l.Name, "routing.list_updated", func(p map[string]any) string {
		return "lists.event." + lists.Change(p)
	}); err != nil {
		return err
	}
	return renderPage(h, c, http.StatusOK, l.Name, listsPath, rlistPage, v)
}

func (h *handler) answerMembers(c *echo.Context, l lists.List, moved int64, stale bool, undo *undoView) error {
	if !web.HTMX(c) {
		if stale {
			return echo.NewHTTPError(http.StatusConflict, "the services changed meanwhile; reload the page")
		}
		return web.Redirect(c, listHref(l.ID))
	}
	mv, err := h.loadMembers(c.Request().Context(), l.ID, moved)
	if err != nil {
		return err
	}
	mv.Stale, mv.Undo = stale, undo
	return web.Render(c, http.StatusOK, membersArea(mv))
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
	undo, err := h.undo(c.Request().Context(), l, before, after)
	if err != nil {
		return err
	}
	if moved == 0 {
		moved = movedOne(order(before), order(after))
	}
	return h.answerMembers(c, l, moved, false, undo)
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

func order(r own.Result) []int64 {
	return mapSlice(r.Services, func(o own.Owned) int64 { return o.ServiceID })
}

func movedOne(before, after []int64) int64 {
	for i := range after {
		if i < len(before) && before[i] != after[i] {
			if slices.Index(before, after[i]) > i {
				return after[i]
			}
			return before[i]
		}
	}
	return 0
}

func (h *handler) undo(ctx context.Context, l lists.List, before, after own.Result) (*undoView, error) {
	b, a := order(before), order(after)
	if slices.Equal(b, a) {
		return nil, nil
	}
	tags := make(map[int64]string, len(after.Services))
	for _, o := range after.Services {
		tags[o.ServiceID] = o.Tag
	}
	u, m := &undoView{Order: csvIDs(b), Expect: csvIDs(a)}, movedOne(b, a)
	i := slices.Index(a, m)
	switch {
	case slices.Index(b, m) > i && i+1 < len(a):
		u.Moved = i18n.T(ctx, "lists.undo.above", i18n.Args{"tag": tags[m], "other": tags[a[i+1]]})
	case i > 0:
		u.Moved = i18n.T(ctx, "lists.undo.below", i18n.Args{"tag": tags[m], "other": tags[a[i-1]]})
	default:
		u.Moved = i18n.T(ctx, "lists.undo.reordered")
	}
	if moves := own.Moved(before, after); len(moves) == 0 {
		u.Owners = i18n.T(ctx, "lists.undo.no_owner")
	} else {
		names := mapSlice(moves[:min(len(moves), 2)], func(mv own.Move) string { return mv.Name })
		u.Owners = i18n.N(ctx, "lists.undo.owners", int64(len(moves)), i18n.Args{"names": strings.Join(names, ", ") + cond(len(moves) > len(names), "…")})
	}
	ts, err := h.Lists.Targets(ctx, l.ID)
	if err != nil {
		return nil, err
	}
	if len(ts) > 0 {
		u.Targets = i18n.T(ctx, "lists.undo.targets", i18n.Args{"targets": andList(ctx, mapSlice(ts, func(t lists.Target) string { return t.Name }))})
	}
	return u, nil
}

type addToListView struct {
	L       lists.List
	Q, Err  string
	Rows    []services.Row
	Checked map[int64]bool
}

func (h *handler) renderAddToList(c *echo.Context, status int, l lists.List, q string, checked map[int64]bool, errMsg string) error {
	ctx := c.Request().Context()
	v := addToListView{L: l, Q: strings.TrimSpace(q), Err: errMsg, Checked: checked}
	rows, err := h.Services.List(ctx, scope(ctx), services.Filter{})
	if err != nil {
		return err
	}
	in, err := store.ServicesInList(ctx, h.DB.R, l.ID)
	if err != nil {
		return err
	}
	lq := strings.ToLower(v.Q)
	for _, r := range rows {
		if !in[r.ID] && (lq == "" || strings.Contains(r.Tag, lq) || strings.Contains(strings.ToLower(r.Selector), lq) || strings.Contains(strings.ToLower(r.Name), lq)) {
			v.Rows = append(v.Rows, r)
		}
	}
	return renderPage(h, c, status, i18n.T(ctx, "lists.add.title", i18n.Args{"name": l.Name}), listsPath, addToListPage, v)
}

func guardText(ctx context.Context, ge *lists.GuardError) string {
	return i18n.T(ctx, "lists.err.guard", i18n.Args{"domain": ge.Domain, "hostname": ge.Hostname, "server": ge.Server, "list": ge.List, "service": ge.Service})
}

func (h *handler) addToList(c *echo.Context, l lists.List) error {
	ctx, ids := c.Request().Context(), web.FormIDs(c, "service")
	err := h.Lists.Add(ctx, l.ID, scope(ctx), ids, web.ActorOf(c))
	if errors.Is(err, services.ErrNotFound) {
		return echo.ErrNotFound
	}
	var ge *lists.GuardError
	if errors.As(err, &ge) {
		checked := make(map[int64]bool, len(ids))
		for _, id := range ids {
			checked[id] = true
		}
		return h.renderAddToList(c, http.StatusUnprocessableEntity, l, "", checked, guardText(ctx, ge))
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, listHref(l.ID)+"?added="+strconv.Itoa(len(ids)))
}

type deleteListView struct {
	L       lists.List
	Targets []targetView
	Others  []lists.List
	MoveTo  int64
	Size    int
	Err     string
}

func (h *handler) renderDeleteList(c *echo.Context, status int, l lists.List, errMsg string) error {
	ctx, v := c.Request().Context(), deleteListView{L: l, Err: errMsg}
	if ts, err := h.Lists.Targets(ctx, l.ID); err != nil {
		return err
	} else if v.Targets, err = h.targetsOf(ctx, ts); err != nil {
		return err
	}
	all, err := h.writableLists(ctx)
	if err != nil {
		return err
	}
	for _, o := range all {
		if o.ID != l.ID {
			v.Others = append(v.Others, o)
			if o.Default {
				v.MoveTo = o.ID
			}
		}
	}
	if v.Size, err = h.Lists.Size(ctx, l.ID); err != nil {
		return err
	}
	return renderPage(h, c, status, i18n.T(ctx, "lists.delete.title", i18n.Args{"name": l.Name}), listsPath, deleteListPage, v)
}

func (h *handler) deleteList(c *echo.Context, l lists.List) error {
	ctx := c.Request().Context()
	err := h.Lists.Delete(ctx, l.ID, web.FormID(c, "move_to"), scope(ctx), web.ActorOf(c))
	var he *lists.HasTargetsError
	switch {
	case err == nil:
		return web.Redirect(c, listsPath)
	case errors.Is(err, lists.ErrDefault):
		return h.renderDeleteList(c, http.StatusConflict, l, i18n.T(ctx, "lists.delete.default"))
	case errors.As(err, &he):
		return h.renderDeleteList(c, http.StatusConflict, l, i18n.T(ctx, "lists.delete.targets_meanwhile"))
	case errors.Is(err, lists.ErrMoveTo):
		return h.renderDeleteList(c, http.StatusConflict, l, i18n.T(ctx, "lists.delete.move_to"))
	}
	return err
}

func (h *handler) renderServiceLists(c *echo.Context, status int, it services.Item, errMsg string) error {
	ctx := c.Request().Context()
	all, err := h.writableLists(ctx)
	if err != nil {
		return err
	}
	ms, err := h.Lists.Memberships(ctx, it.ID, scope(ctx))
	if err != nil {
		return err
	}
	var avail []lists.List
	for _, l := range all {
		if !slices.ContainsFunc(ms, func(m lists.Membership) bool { return m.List.ID == l.ID }) {
			avail = append(avail, l)
		}
	}
	title := i18n.T(ctx, "lists.to_lists.title", i18n.Args{"tag": it.Tag})
	return web.Render(c, status, serviceListsPage(h.shell(c, title, listPath), it, inLists(ctx, membershipNames(ms)), errMsg, avail))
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
