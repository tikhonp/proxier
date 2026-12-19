package pages

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/refresh"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	bandNames = 20
	diffMax   = 500
)

type domRow struct {
	Name, Note string
	Exact      bool
}

type domainsView struct {
	ID                          int64
	Q, Info, NextHref, PrevHref string
	Rows                        []domRow
}

type droppedView struct {
	List, Href string
	Drops      []own.Drop
}

type sourceView struct {
	ID, Job int64
	Rows    [][2]string
	Check   string
	Bad     bool
}

type rejectedView struct {
	SnapID                                              int64
	Title, Line, RemovedHead, AddedHead                 string
	Removed, Added                                      []domEntry
	MoreRemoved, MoreAdded, DiffHref, Keep, Footer      string
	AcceptTitle, AcceptBody, Cause, CauseSel, CauseHref string
}

type pageView struct {
	It                        services.Item
	State, Line, Band, Counts string
	Rejected                  *rejectedView
	Src                       sourceView
	Domains                   domainsView
	Skipped                   []snapshot.Skipped
	Dropped                   []droppedView
	History                   []services.Snapshot
	Activity                  []ui.EventLine
}

var (
	stateKinds = map[string]string{store.StateWaiting: "look", store.StateFailing: "broken"}
	snapKinds  = map[string]string{"accepted": "ok", "rejected": "look"}
)

func stateKind(state string) string { return cmp.Or(stateKinds[state], "ok") }
func snapKind(status string) string { return cmp.Or(snapKinds[status], "off") }
func stateWord(ctx context.Context, s string) string {
	return i18n.T(ctx, "services.state."+cmp.Or(s, store.StateOK))
}

func (h *handler) page(c *echo.Context, it services.Item) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	acc, err := h.Services.Accepted(ctx, it.ID)
	if err != nil {
		return err
	}
	ms, err := h.Lists.Memberships(ctx, it.ID, scope(ctx))
	if err != nil {
		return err
	}
	v := pageView{
		It: it, Skipped: acc.Set.Skipped,
		Line: joinDot(sourceWord(ctx, it), i18n.T(ctx, "services.tag_is", i18n.Args{"tag": it.Tag}), inLists(ctx, membershipNames(ms))) + web.OwnerNote(ctx, it.OwnerID),
		Counts: joinDot(loc.Number(int64(acc.Count())), i18n.T(ctx, "services.counts", i18n.Args{
			"suffix": loc.Number(int64(acc.SuffixCount)), "exact": loc.Number(int64(acc.ExactCount)),
		}), loc.N("services.skipped_n", int64(len(acc.Set.Skipped)))),
	}
	switch {
	case c.QueryParam("added") == "1":
		v.Band = i18n.N(ctx, "services.added_band", int64(acc.Count()), i18n.Args{"tag": it.Tag})
	case c.QueryParam("saved") == "1":
		v.Band = i18n.N(ctx, "services.saved_band", int64(acc.Count()), i18n.Args{"tag": it.Tag}) +
			cond(web.QueryInt(c, "merged") > 0, " "+loc.N("services.saved_merged", int64(web.QueryInt(c, "merged"))))
	case c.QueryParam("switched") == "1":
		v.Band = i18n.T(ctx, "services.switched_band", i18n.Args{"tag": it.Tag, "selector": it.Selector})
	case c.QueryParam("accepted") == "1":
		v.Band = loc.N("refresh.accepted_band", int64(acc.Count()), i18n.Args{"tag": it.Tag})
	default:
		v.Band = queryBand(c, [2]string{"dismissed", "refresh.dismissed_band"}, [2]string{"gone", "refresh.gone_band"})
	}
	if v.State, err = h.Refresh.State(ctx, it.ID); err != nil {
		return err
	}
	if v.Src, err = h.sourceOf(ctx, it, acc, ms); err != nil {
		return err
	}
	if it.Source != selector.Custom {
		if v.Rejected, err = h.rejectedOf(ctx, it, acc, ms); err != nil {
			return err
		}
	}
	if v.Domains, err = h.domainsView(ctx, it, acc, c.QueryParam("q"), pageOf(c)); err != nil {
		return err
	}
	if v.Dropped, err = h.droppedViews(ctx, it, ms); err != nil {
		return err
	}
	if v.History, err = h.Services.Snapshots(ctx, it.ID); err != nil {
		return err
	}
	if v.Activity, err = h.recentActivity(ctx, services.Subject(it.ID), it.Tag, "routing.service_updated", func(p map[string]any) string {
		return "services.event.updated." + firstChange(p)
	}); err != nil {
		return err
	}
	return renderPage(h, c, http.StatusOK, it.Tag, listPath, servicePage, v)
}

func firstChange(p map[string]any) string {
	ch, _ := p["changes"].(string)
	return pick(ch == "source", "source", pick(strings.Contains(ch, "tag"), "tag", pick(strings.Contains(ch, "domains"), "domains", "fields")))
}

func (h *handler) sourceOf(ctx context.Context, it services.Item, acc services.Snapshot, ms []lists.Membership) (sourceView, error) {
	loc := i18n.From(ctx)
	var rows [][2]string
	if it.Source == selector.Custom {
		rows = append(rows, [2]string{i18n.T(ctx, "services.source.name"), it.Name})
		if it.Description != "" {
			rows = append(rows, [2]string{i18n.T(ctx, "services.source.description"), it.Description})
		}
	} else {
		rows = append(rows, [2]string{i18n.T(ctx, "services.source.selector"), it.Selector})
	}
	rows = append(rows, [2]string{i18n.T(ctx, "services.source.source"), string(it.Source)})
	if acc.Portal != "" {
		rows = append(rows, [2]string{i18n.T(ctx, "services.source.portal"), acc.Portal + " · " + i18n.T(ctx, "services.kind."+acc.Kind)})
	}
	parts := mapSlice(ms, func(m lists.Membership) string { return m.List.Name + " #" + strconv.Itoa(m.Position) })
	rows = append(rows,
		[2]string{i18n.T(ctx, "services.source.created"), loc.Time(it.CreatedAt)},
		[2]string{i18n.T(ctx, "services.source.accepted"), loc.Time(acc.AcceptedAt) + " · " + loc.Number(int64(acc.Count()))},
		[2]string{i18n.T(ctx, "services.source.lists"), cmp.Or(strings.Join(parts, " · "), i18n.T(ctx, "services.none"))},
	)
	v := sourceView{ID: it.ID, Rows: rows}
	if it.Source == selector.Custom {
		return v, nil
	}
	switch {
	case it.Failures > 0:
		v.Bad = true
		v.Check = joinDot(loc.N("refresh.check.failing", int64(it.Failures), i18n.Args{"error": it.LastError}),
			cond(!it.LastChecked.IsZero(), i18n.T(ctx, "refresh.check.last_good", i18n.Args{"time": loc.Time(it.LastChecked)})))
	case it.LastChecked.IsZero():
		v.Check = i18n.T(ctx, "refresh.check.never")
	default:
		v.Check = i18n.T(ctx, "refresh.check.ok", i18n.Args{"time": loc.Time(it.LastChecked)})
	}
	var err error
	v.Job, err = h.Refresh.ActiveJob(ctx, it.ID)
	return v, err
}

func (h *handler) rejectedOf(ctx context.Context, it services.Item, acc services.Snapshot, ms []lists.Membership) (*rejectedView, error) {
	w, ok, err := h.Refresh.Waiting(ctx, it.ID)
	if err != nil || !ok {
		return nil, err
	}
	loc, old, cnt, d := i18n.From(ctx), int64(acc.Count()), int64(w.Count()), snapshot.Compare(acc.Set, w.Set)
	v := &rejectedView{
		SnapID: w.ID, DiffHref: svcHref(it.ID) + "/snapshots/" + i64(w.ID),
		Keep: loc.N("refresh.band.keep", old), Footer: loc.N("refresh.band.footer", old),
		AcceptTitle: loc.N("refresh.accept.title", cnt, i18n.Args{"tag": it.Tag}),
		Title: pick(loc.Day(w.FetchedAt) == loc.Day(h.Now()), i18n.T(ctx, "refresh.band.title_today"),
			i18n.T(ctx, "refresh.band.title_day", i18n.Args{"date": loc.ShortDate(w.FetchedAt)})),
		RemovedHead: i18n.T(ctx, "refresh.band.removed", i18n.Args{"n": loc.Number(int64(d.Removed()))}),
		AddedHead:   i18n.T(ctx, "refresh.band.added", i18n.Args{"n": loc.Number(int64(d.Added()))}),
	}
	if w.Reason == refresh.ReasonEmpty {
		v.Line = i18n.T(ctx, "refresh.band.empty")
	} else if pct, err := h.Settings.GetInt(ctx, "routing.shrink_pct"); err != nil {
		return nil, err
	} else {
		v.Line = loc.N("refresh.band.shrink", cnt, i18n.Args{"old": loc.Number(old), "pct": w.LostPct, "limit": pct})
	}
	v.Removed, v.MoreRemoved = capDomains(ctx, d.RemovedSuffix, d.RemovedExact, bandNames)
	v.Added, v.MoreAdded = capDomains(ctx, d.AddedSuffix, d.AddedExact, bandNames)
	names := membershipNames(ms)
	switch {
	case len(names) == 0:
		v.AcceptBody = i18n.T(ctx, "refresh.accept.no_lists")
	case d.Removed() > 0:
		v.AcceptBody = loc.N("refresh.accept.lose", int64(d.Removed()), i18n.Args{"lists": andList(ctx, names)})
	default:
		v.AcceptBody = loc.N("refresh.accept.gain", int64(d.Added()), i18n.Args{"lists": andList(ctx, names)})
	}
	v.Cause, v.CauseSel, v.CauseHref, err = h.likelyCause(ctx, it, d.RemovedSuffix, d.RemovedExact, ms)
	return v, err
}

func capDomains(ctx context.Context, suffix, exact []string, limit int) ([]domEntry, string) {
	all := sortedDomains(suffix, exact)
	if len(all) > limit {
		return all[:limit], i18n.T(ctx, "services.diff.more", i18n.Args{"n": len(all) - limit})
	}
	return all, ""
}

func (h *handler) likelyCause(ctx context.Context, it services.Item, remSuffix, remExact []string, ms []lists.Membership) (line, sel, href string, err error) {
	removed := append(append([]string(nil), remSuffix...), remExact...)
	if len(removed) == 0 || (it.Source != selector.V2fly && it.Source != selector.Iplist) {
		return "", "", "", nil
	}
	holders, at, err := h.Catalog.WhereAre(ctx, removed, it.Selector)
	if err != nil || len(holders) == 0 || holders[0].Names*2 < len(removed) {
		return "", "", "", err
	}
	if ms == nil {
		if ms, err = h.Lists.Memberships(ctx, it.ID, scope(ctx)); err != nil {
			return "", "", "", err
		}
	}
	loc, top := i18n.From(ctx), holders[0]
	q := url.Values{"selector": {top.Selector}}
	for _, m := range ms {
		q.Add("lists", i64(m.List.ID))
	}
	return loc.N("refresh.cause", int64(len(removed)), i18n.Args{
		"held": loc.Number(int64(top.Names)), "selector": top.Selector, "date": loc.ShortDate(at),
	}), top.Selector, listPath + "/add?" + q.Encode(), nil
}

func (h *handler) droppedViews(ctx context.Context, it services.Item, ms []lists.Membership) ([]droppedView, error) {
	var out []droppedView
	for _, m := range ms {
		v, err := h.Lists.View(ctx, m.List.ID, nil)
		if err != nil {
			return nil, err
		}
		for _, mem := range v.Members {
			if mem.Service.ID == it.ID && len(mem.Owned.Dropped) > 0 {
				out = append(out, droppedView{List: m.List.Name, Href: listHref(m.List.ID), Drops: mem.Owned.Dropped[:min(len(mem.Owned.Dropped), diffMax)]})
			}
		}
	}
	return out, nil
}

func dropReason(ctx context.Context, d own.Drop, list string) string {
	return i18n.T(ctx, "lists.drop."+d.Reason, i18n.Args{"by": d.By, "via": d.Via, "list": list})
}

func (h *handler) domainsView(ctx context.Context, it services.Item, acc services.Snapshot, q string, p int) (domainsView, error) {
	q, notes := strings.ToLower(strings.TrimSpace(q)), map[string]string{}
	if it.Source == selector.Custom {
		rows, err := h.Services.CustomRows(ctx, it.ID)
		if err != nil {
			return domainsView{}, err
		}
		for _, r := range rows {
			notes[r.Domain] = r.Note
		}
	}
	var kept []domEntry
	for _, n := range sortedDomains(acc.Set.Suffix, acc.Set.Exact) {
		if q == "" || strings.Contains(n.Name, q) || strings.Contains(domain.Unicode(n.Name), q) {
			kept = append(kept, n)
		}
	}
	v := domainsView{ID: it.ID, Q: q}
	var from, to int
	from, to, v.Info, v.PrevHref, v.NextHref = pagerOf(ctx, len(kept), p, svcHref(it.ID)+"/domains", web.NewQuery("q", q))
	if len(kept) == 0 && q != "" {
		v.Info = i18n.T(ctx, "services.domains.no_match")
	}
	for _, n := range kept[from:to] {
		note := notes[n.Name]
		if under := ownSuffix(acc.Set, n.Name, n.Exact); note == "" && under != "" {
			note = i18n.T(ctx, "services.under", i18n.Args{"name": under})
		}
		v.Rows = append(v.Rows, domRow{Name: n.Name, Exact: n.Exact, Note: note})
	}
	return v, nil
}

func ownSuffix(s snapshot.Set, name string, exact bool) string {
	if exact && s.Has(name, false) {
		return name
	}
	under := ""
	for _, p := range domain.Parents(name) {
		if s.Has(p, false) {
			under = p
		}
	}
	return under
}

func (h *handler) domains(c *echo.Context, it services.Item) error {
	ctx := c.Request().Context()
	acc, err := h.Services.Accepted(ctx, it.ID)
	if err != nil {
		return err
	}
	v, err := h.domainsView(ctx, it, acc, c.QueryParam("q"), pageOf(c))
	if err != nil {
		return err
	}
	if !web.HTMX(c) {
		p := pageOf(c)
		return web.Redirect(c, web.NewQuery("q", v.Q, "page", cond(p > 1, strconv.Itoa(p))).Href(svcHref(it.ID))+"#domains")
	}
	return web.Render(c, http.StatusOK, domainsList(v))
}

func (h *handler) sourceArea(c *echo.Context, it services.Item) error {
	if !web.HTMX(c) {
		return web.Redirect(c, svcHref(it.ID))
	}
	ctx := c.Request().Context()
	acc, err := h.Services.Accepted(ctx, it.ID)
	if err != nil {
		return err
	}
	ms, err := h.Lists.Memberships(ctx, it.ID, scope(ctx))
	if err != nil {
		return err
	}
	v, err := h.sourceOf(ctx, it, acc, ms)
	if err != nil {
		return err
	}
	if v.Job == 0 && c.QueryParam("polling") == "1" {
		c.Response().Header().Set("HX-Refresh", "true")
	}
	return web.Render(c, http.StatusOK, sourceAreaView(v))
}

func (h *handler) decide(act func(ctx context.Context, id, snap int64, actor string) error, band string) echo.HandlerFunc {
	return postAct(h.load, func(c *echo.Context, it services.Item) (string, error) {
		snap, err := web.ParamID(c, "snap")
		if err != nil {
			return "", err
		}
		err = act(c.Request().Context(), it.ID, snap, web.ActorOf(c))
		if errors.Is(err, refresh.ErrNotWaiting) {
			return svcHref(it.ID) + "?gone=1", nil
		}
		return svcHref(it.ID) + "?" + band + "=1", err
	})
}

func acceptAction(id int64, v *rejectedView) ui.Action {
	return ui.Action{
		ID: "refresh.accept", Label: "refresh.accept", Method: "POST", Small: true,
		Href:    svcHref(id) + "/snapshots/" + i64(v.SnapID) + "/accept",
		Confirm: &ui.Confirm{Strength: 2, Title: v.AcceptTitle, Body: v.AcceptBody},
	}
}

func (h *handler) renderSwitch(c *echo.Context, status int, it services.Item, sel, errMsg string) error {
	title := i18n.T(c.Request().Context(), "services.switch.title", i18n.Args{"tag": it.Tag})
	return web.Render(c, status, switchPage(h.shell(c, title, listPath), it, sel, errMsg))
}

func (h *handler) switchPage(c *echo.Context, it services.Item) error {
	if it.Source == selector.Custom {
		return echo.ErrNotFound
	}
	return h.renderSwitch(c, http.StatusOK, it, cmp.Or(c.QueryParam("selector"), it.Selector), "")
}

func (h *handler) switchPost(c *echo.Context, it services.Item) error {
	ctx, raw := c.Request().Context(), strings.TrimSpace(c.FormValue("selector"))
	if err := h.Services.Switch(ctx, it.ID, scope(ctx), raw, web.ActorOf(c)); err == nil {
		return web.Redirect(c, svcHref(it.ID)+"?switched=1")
	} else if errors.Is(err, services.ErrCustom) {
		return echo.ErrNotFound
	} else if msg, ok := selectorError(ctx, raw, err); ok {
		return h.renderSwitch(c, http.StatusUnprocessableEntity, it, raw, msg)
	} else {
		return err
	}
}

type diffView struct {
	It                                             services.Item
	Cause, CauseHref, Title, Line                  string
	Added, Removed                                 []domEntry
	MoreAdded, MoreRemoved, AddedHead, RemovedHead string
}

func (h *handler) diff(c *echo.Context, it services.Item) error {
	snap, err := web.ParamID(c, "snap")
	if err != nil {
		return err
	}
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	s, prev, err := h.Services.Snapshot(ctx, it.ID, snap)
	if err = web.NotFound(err, services.ErrNotFound); err != nil {
		return err
	}
	d := snapshot.Compare(prev.Set, s.Set)
	v := diffView{
		It: it, Title: i18n.T(ctx, "services.diff.title", i18n.Args{"time": loc.Time(s.FetchedAt)}),
		Line: joinDot(
			i18n.T(ctx, "services.snap."+s.Status), loc.Number(int64(s.Set.Count())),
			"+"+loc.Number(int64(d.Added()))+" −"+loc.Number(int64(d.Removed())),
			pick(prev.ID == 0, i18n.T(ctx, "services.diff.first"), i18n.T(ctx, "services.diff.against", i18n.Args{"time": loc.Time(prev.FetchedAt)})),
		),
		AddedHead:   i18n.T(ctx, "services.diff.added", i18n.Args{"n": d.Added()}),
		RemovedHead: i18n.T(ctx, "services.diff.removed", i18n.Args{"n": d.Removed()}),
	}
	if prev.ID != 0 {
		if v.Cause, _, v.CauseHref, err = h.likelyCause(ctx, it, d.RemovedSuffix, d.RemovedExact, nil); err != nil {
			return err
		}
	}
	v.Added, v.MoreAdded = capDomains(ctx, d.AddedSuffix, d.AddedExact, diffMax)
	v.Removed, v.MoreRemoved = capDomains(ctx, d.RemovedSuffix, d.RemovedExact, diffMax)
	return renderPage(h, c, http.StatusOK, it.Tag, listPath, diffPage, v)
}

func (h *handler) renderRemove(c *echo.Context, status int, it services.Item, errMsg string) error {
	ctx := c.Request().Context()
	ms, err := h.Lists.Memberships(ctx, it.ID, scope(ctx))
	if err != nil {
		return err
	}
	title := i18n.T(ctx, "services.remove.title", i18n.Args{"tag": it.Tag})
	return web.Render(c, status, removePage(h.shell(c, title, listPath), it, ms, errMsg))
}

func (h *handler) removePost(c *echo.Context, it services.Item) error {
	ctx := c.Request().Context()
	err := h.Services.Remove(ctx, it.ID, scope(ctx), web.ActorOf(c))
	var in *services.InListsError
	if errors.As(err, &in) {
		return h.renderRemove(c, http.StatusConflict, it, i18n.T(ctx, "services.remove.in_lists"))
	}
	if err = web.NotFound(err, services.ErrNotFound); err != nil {
		return err
	}
	return web.Redirect(c, listPath)
}
