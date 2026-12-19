package pages

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type listView struct {
	Empty                    bool
	Status, Band, Clear      string
	Chips                    []ui.Chip
	Form                     *ui.FilterForm
	Rows                     []services.Row
	Info, NextHref, PrevHref string
}

var (
	sourceFilters = []string{"", "v2fly", "iplist", "url", "custom"}
	stateFilters  = []string{store.StateOK, store.StateWaiting, store.StateFailing}
)

func (h *handler) list(c *echo.Context) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	src, state := oneOf(c.QueryParam("source"), sourceFilters...), oneOf(c.QueryParam("state"), stateFilters...)
	all, custom, err := h.Services.Counts(ctx, scope(ctx))
	if err != nil {
		return err
	}
	f, listParam := services.Filter{Source: src, State: state}, c.QueryParam("list")
	if listParam == "none" {
		f.NoList = true
	} else if n := web.QueryID(c, "list"); n > 0 {
		f.List = n
	} else {
		listParam = ""
	}
	rows, err := h.Services.List(ctx, scope(ctx), f)
	if err != nil {
		return err
	}
	states, err := h.Refresh.States(ctx)
	if err != nil {
		return err
	}
	byState := map[string]int{}
	for _, st := range states {
		byState[st]++
	}
	at, _ := h.Settings.Get(ctx, "routing.refresh_at")
	v := listView{
		Empty: all == 0,
		Status: joinDot(
			loc.N("services.status.services", int64(all)), loc.N("services.status.custom", int64(custom)),
			i18n.T(ctx, "refresh.status.daily", i18n.Args{"at": at}),
			cond(byState[store.StateWaiting] > 0, loc.N("refresh.status.waiting", int64(byState[store.StateWaiting]))),
			cond(byState[store.StateFailing] > 0, loc.N("refresh.status.failing", int64(byState[store.StateFailing]))),
		),
		Band:  cond(c.QueryParam("refreshed") != "", i18n.T(ctx, "refresh.queued_for", i18n.Args{"tag": c.QueryParam("refreshed")})),
		Clear: cond(src != "" || listParam != "" || state != "", listPath),
	}
	q := web.NewQuery("source", src, "list", listParam, "state", state)
	v.Chips = []ui.Chip{{Label: i18n.T(ctx, "services.filter.all"), Href: q.With("state", "").Href(listPath), On: state == ""}}
	for _, st := range stateFilters {
		v.Chips = append(v.Chips, ui.Chip{
			Label: i18n.T(ctx, "refresh.filter.state", i18n.Args{"state": stateWord(ctx, st), "n": byState[st]}),
			Href:  q.Toggle("state", st).Href(listPath), On: st == state,
		})
	}
	srcOpts := mapSlice(sourceFilters, func(s string) ui.FilterOption {
		return ui.FilterOption{Value: s, Label: i18n.T(ctx, "services.filter.source", i18n.Args{"source": cmp.Or(s, i18n.T(ctx, "services.filter.all"))})}
	})
	rls, err := h.writableLists(ctx)
	if err != nil {
		return err
	}
	free, err := h.Services.List(ctx, scope(ctx), services.Filter{NoList: true})
	if err != nil {
		return err
	}
	listOpts := []ui.FilterOption{{Value: "", Label: i18n.T(ctx, "services.col.lists") + ": " + i18n.T(ctx, "services.filter.all")}}
	for _, l := range rls {
		listOpts = append(listOpts, ui.FilterOption{Value: i64(l.ID), Label: i18n.T(ctx, "lists.filter.list", i18n.Args{"name": l.Name})})
	}
	listOpts = append(listOpts, ui.FilterOption{Value: "none", Label: i18n.T(ctx, "lists.filter.none", i18n.Args{"n": len(free)})})
	hidden := map[string]string{}
	if state != "" {
		hidden["state"] = state
	}
	v.Form = &ui.FilterForm{
		Action: listPath, Hidden: hidden, Apply: i18n.T(ctx, "jobs.filter.apply"),
		Selects: []ui.FilterSelect{
			{Name: "source", Label: i18n.T(ctx, "services.col.source"), Value: src, Options: srcOpts},
			{Name: "list", Label: i18n.T(ctx, "services.col.lists"), Value: listParam, Options: listOpts},
		},
	}
	var from, to int
	from, to, v.Info, v.PrevHref, v.NextHref = pagerOf(ctx, len(rows), pageOf(c), listPath, q)
	v.Rows = rows[from:to]
	return renderPage(h, c, http.StatusOK, i18n.T(ctx, "services.title"), listPath, listPage, v)
}

func svcSub(ctx context.Context, it services.Item) string {
	return cond(it.Source != selector.Custom || it.Origin != "", sourceWord(ctx, it))
}

func svcDomains(ctx context.Context, r services.Row) string {
	loc := i18n.From(ctx)
	return pick(r.Exact > 0, i18n.T(ctx, "services.col.domains_value", i18n.Args{"suffix": loc.Number(int64(r.Suffix)), "exact": loc.Number(int64(r.Exact))}), loc.Number(int64(r.Suffix)))
}

func svcWhen(ctx context.Context, r services.Row) string {
	loc := i18n.From(ctx)
	return pick(r.Source == selector.Custom, i18n.T(ctx, "services.saved_on", i18n.Args{"date": loc.ShortDate(r.SavedAt)}), i18n.T(ctx, "services.added_on", i18n.Args{"date": loc.ShortDate(r.CreatedAt)}))
}

func rowHint(ctx context.Context, r services.Row) string {
	return i18n.T(ctx, pick(r.Source != selector.Custom, "refresh.hints.row", "services.hints.row"), i18n.Args{"tag": r.Tag})
}

type takenView struct {
	ID                                         int64
	Tag, Selector, Source, Lists, New, Suggest string
	Same                                       bool
}

type listCheck struct {
	ID            int64
	Name, Targets string
	Checked       bool
}

type addView struct {
	Selector, Err string
	Taken         *takenView
	Lists         []listCheck
	FromList      bool
}

func (h *handler) listChecks(ctx context.Context, checked []int64, first bool) ([]listCheck, error) {
	all, err := h.writableLists(ctx)
	if err != nil {
		return nil, err
	}
	return mapSlice(all, func(l lists.List) listCheck {
		return listCheck{ID: l.ID, Name: l.Name, Checked: first && l.Default || slices.Contains(checked, l.ID)}
	}), nil
}

func (h *handler) addPage(c *echo.Context) error {
	ctx := c.Request().Context()
	var checked []int64
	for _, s := range c.QueryParams()["lists"] {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			checked = append(checked, n)
		}
	}
	ls, err := h.listChecks(ctx, checked, len(checked) == 0)
	if err != nil {
		return err
	}
	return renderPage(h, c, http.StatusOK, i18n.T(ctx, "services.add.title"), listPath, addPage, addView{Selector: c.QueryParam("selector"), Lists: ls})
}

func (h *handler) add(c *echo.Context) error {
	ctx := c.Request().Context()
	raw, listIDs, fromList := strings.TrimSpace(c.FormValue("selector")), web.FormIDs(c, "lists"), c.FormValue("from_list") == "1"
	var id int64
	var err error
	if len(listIDs) > 0 {
		id, err = h.Lists.AddNew(ctx, raw, listIDs, scope(ctx), web.ActorOf(c))
	} else {
		id, err = h.Services.Add(ctx, raw, web.ActorOf(c))
	}
	if err == nil {
		if fromList && len(listIDs) == 1 {
			return web.Redirect(c, listHref(listIDs[0])+"?added=1")
		}
		return web.Redirect(c, svcHref(id)+"?added=1")
	}
	ls, lerr := h.listChecks(ctx, listIDs, false)
	if lerr != nil {
		return lerr
	}
	v, title := addView{Selector: raw, Lists: ls, FromList: fromList}, i18n.T(ctx, "services.add.title")
	var taken *services.TagTakenError
	var ge *lists.GuardError
	switch {
	case errors.As(err, &taken):
		if v.Taken, err = h.takenView(ctx, raw, taken); err != nil {
			return err
		}
		return renderPage(h, c, http.StatusOK, title, listPath, addPage, v)
	case errors.As(err, &ge):
		v.Err = guardText(ctx, ge)
	case errors.Is(err, lists.ErrNotFound):
		v.Err = i18n.T(ctx, "lists.err.gone")
	default:
		msg, ok := selectorError(ctx, raw, err)
		if !ok {
			return err
		}
		v.Err = msg
	}
	return renderPage(h, c, http.StatusUnprocessableEntity, title, listPath, addPage, v)
}

func (h *handler) takenView(ctx context.Context, raw string, e *services.TagTakenError) (*takenView, error) {
	ex := e.Existing
	ls, err := h.Services.ListsOf(ctx, ex.ID, scope(ctx))
	if err != nil {
		return nil, err
	}
	sel, _ := selector.Parse(raw)
	tv := &takenView{
		ID: ex.ID, Tag: ex.Tag, Selector: sourceWord(ctx, ex), Source: string(ex.Source), Lists: inLists(ctx, ls),
		Same: sel.String() == ex.Selector || ex.Source == selector.Custom, New: sel.String(),
	}
	if sel.Source == selector.URL {
		for n := 2; n < 100; n++ {
			tag := e.Tag + "-" + strconv.Itoa(n)
			if _, err := h.Services.ByTag(ctx, tag, scope(ctx)); errors.Is(err, services.ErrNotFound) {
				if selector.ValidTag(tag) == nil {
					tv.Suggest = tag + "=" + sel.URL
				}
				break
			} else if err != nil {
				return nil, err
			}
		}
	}
	return tv, nil
}

func (h *handler) create(c *echo.Context) error {
	ctx := c.Request().Context()
	name, tag, desc := c.FormValue("name"), c.FormValue("tag"), c.FormValue("description")
	id, err := h.Services.CreateCustom(ctx, services.Custom{Name: name, Tag: tag, Description: desc, Owner: web.Who(ctx).Member}, web.ActorOf(c))
	return saveResult(c, err, svcHref(id)+"/edit", func(errs map[string]string) error {
		return web.Render(c, http.StatusUnprocessableEntity, newPage(h.shell(c, i18n.T(ctx, "services.new.title"), listPath), name, tag, desc, errs))
	})
}
