package pages

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type chip struct{ Kind, Word, Name string }

type rowView struct {
	ID                         int64
	Name, Title, Formats, Hide string
	Servers                    []chip
	HiddenNow                  []string
	Links                      int
}

func (h *handler) list(c *echo.Context) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	rows, err := h.Subs.List(ctx, scope(ctx))
	if err != nil {
		return err
	}
	v := make([]rowView, 0, len(rows))
	for _, r := range rows {
		rv := rowView{ID: r.ID, Name: r.Name, Title: r.Title, Links: r.Links, Formats: formatsText(ctx, r.Subscription), Hide: i18n.T(ctx, "subs.hide.off")}
		if r.Hide.On {
			if r.Hide.Grace == 0 {
				rv.Hide = i18n.T(ctx, "subs.hide.on_now")
			} else {
				rv.Hide = i18n.T(ctx, "subs.hide.on", i18n.Args{"grace": loc.Duration(r.Hide.Grace)})
			}
		}
		for _, m := range r.Members {
			if !m.InService {
				rv.Servers = append(rv.Servers, chip{"gone", i18n.T(ctx, "subs.member.out"), m.Name})
			} else {
				rv.Servers = append(rv.Servers, chip{healthKinds[m.Server.Health], i18n.T(ctx, "subs.health."+m.Server.Health), m.Name})
			}
		}
		_, hidden, _ := output.Select(subs.InService(r.Members), r.Hide, h.Now())
		for _, hd := range hidden {
			rv.HiddenNow = append(rv.HiddenNow, hd.Server.Name)
		}
		v = append(v, rv)
	}
	return h.render(c, http.StatusOK, i18n.T(ctx, "subs.title"), "/subscriptions", func(s ui.Shell) templ.Component { return listPage(s, v) })
}

func formatsText(ctx context.Context, s subs.Subscription) string {
	parts := make([]string, len(s.Formats))
	for i, f := range s.Formats {
		if parts[i] = f; f == s.DefaultFormat {
			parts[i] += " " + i18n.T(ctx, "subs.formats.default_mark")
		}
	}
	return strings.Join(parts, ", ")
}

func (h *handler) newPage(c *echo.Context) error {
	return h.render(c, http.StatusOK, i18n.T(c.Request().Context(), "subs.new"), "/subscriptions", func(s ui.Shell) templ.Component { return newPage(s, formView{}, nil) })
}

func (h *handler) create(c *echo.Context) error {
	ctx := c.Request().Context()
	v := formView{Name: c.FormValue("name"), Title: c.FormValue("title"), Description: c.FormValue("description")}
	id, err := h.Subs.Create(ctx, web.Who(ctx).Member, v.Name, v.Title, v.Description, web.ActorOf(c))
	if errs, ok := fieldErrs(ctx, err); ok {
		return h.render(c, http.StatusUnprocessableEntity, i18n.T(ctx, "subs.new"), "/subscriptions", func(s ui.Shell) templ.Component { return newPage(s, v, errs) })
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, subHref(id))
}

type memberRow struct {
	ID, Pos                               int64
	Name, Flag, Kind, Word, Out, OutClass string
	First, Last, Cursor                   bool
}

type serversView struct {
	SubID                             int64
	Name, AddWhy, OrderCSV            string
	Rows                              []memberRow
	CanAdd, ShowAdd, Stale, CanChange bool
}

type formView struct {
	Name, Title, Description, Default, ScoreNames, UpdateHours, Grace string
	Formats, States                                                   map[string]bool
	HideOn, AutoAdd                                                   bool
}

type pageView struct {
	S             subs.Subscription
	Status, Saved string
	Servers       serversView
	Form          formView
	Errs          map[string]string
	Preview       previewView
	Links         int
	LinkRows      []linkSummaryRow
	Activity      []ui.EventLine
}

func formOf(s subs.Subscription) formView {
	return formView{
		s.Name, s.Title, s.Description, s.DefaultFormat, s.ScoreNames, strconv.Itoa(s.UpdateHours), strconv.Itoa(int(s.Hide.Grace / time.Minute)),
		toSet(s.Formats), toSet(s.Hide.States), s.Hide.On, s.AutoAdd,
	}
}

func (h *handler) serversView(ctx context.Context, s subs.Subscription, cursor int64) (serversView, error) {
	loc := i18n.From(ctx)
	members, err := h.Subs.Members(ctx, s.ID, scope(ctx))
	if err != nil {
		return serversView{}, err
	}
	v := serversView{SubID: s.ID, Name: s.Name, CanChange: scope(ctx).Writes(s.OwnerID)}
	if v.ShowAdd = h.Subs.HasCatalog() && v.CanChange; v.ShowAdd {
		addable, err := h.Subs.Addable(ctx, s.ID, scope(ctx))
		if err != nil {
			return v, err
		}
		if v.CanAdd = len(addable) > 0; !v.CanAdd {
			v.AddWhy = i18n.T(ctx, "subs.add.nothing")
		}
	}
	_, hidden, _ := output.Select(subs.InService(members), s.Hide, h.Now())
	since := map[int64]time.Time{}
	for _, hd := range hidden {
		since[hd.Server.ID] = hd.Server.HealthSince
	}
	order := make([]string, len(members))
	for i, m := range members {
		r := memberRow{ID: m.ServerID, Pos: int64(m.Position), Name: m.Name, Flag: m.Flag, First: i == 0, Last: i == len(members)-1, Cursor: m.ServerID == cursor}
		if !m.InService {
			r.Kind, r.Word, r.Out, r.OutClass = "gone", "—", i18n.T(ctx, "subs.member.out"), "muted"
		} else {
			r.Kind, r.Word = healthKinds[m.Server.Health], i18n.T(ctx, "subs.health."+m.Server.Health)
			if t, ok := since[m.ServerID]; ok {
				r.Out, r.OutClass = i18n.T(ctx, "subs.member.hidden_since", i18n.Args{"time": loc.Time(t)}), healthClasses[m.Server.Health]
			} else {
				r.Out, r.OutClass = i18n.T(ctx, "subs.member.served"), "subtle"
			}
		}
		order[i], v.Rows = i64(m.ServerID), append(v.Rows, r)
	}
	v.OrderCSV = strings.Join(order, ",")
	return v, nil
}

func (h *handler) pageView(c *echo.Context, s subs.Subscription) (pageView, error) {
	ctx, loc := c.Request().Context(), h.loc(c.Request().Context())
	v := pageView{S: s, Form: formOf(s), Saved: c.QueryParam("saved")}
	var err error
	if v.Servers, err = h.serversView(ctx, s, 0); err != nil {
		return v, err
	}
	if v.Preview, err = h.previewView(ctx, s, "", false); err != nil {
		return v, err
	}
	if v.LinkRows, err = h.subLinks(ctx, s.ID); err != nil {
		return v, err
	}
	v.Links = len(v.LinkRows)
	v.Status = i18n.T(ctx, "subs.status", i18n.Args{"title": s.Title}) + " · " +
		loc.N("subs.n_servers", int64(len(v.Servers.Rows))) + " · " + loc.N("subs.n_links", int64(v.Links)) + web.OwnerNote(ctx, s.OwnerID)
	v.Activity, err = web.RecentActivity(i18n.WithLocalizer(ctx, loc), h.DB.R, subs.Subject(s.ID), s.Name, 10, func(e events.Event, _ i18n.Args) (string, string) {
		if e.Type == "subscription.servers_changed" {
			return "", serversChanged(ctx, e.Payload)
		}
		return "", ""
	})
	return v, err
}

func (h *handler) page(c *echo.Context) error {
	s, err := h.load(c)
	if err != nil {
		return err
	}
	v, err := h.pageView(c, s)
	if err != nil {
		return err
	}
	return h.render(c, http.StatusOK, v.S.Name, "/subscriptions", func(sh ui.Shell) templ.Component { return subscriptionPage(sh, v) })
}

func (h *handler) save(c *echo.Context) error {
	s, err := h.load(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	st := subs.Settings{
		Name: c.FormValue("name"), Title: c.FormValue("title"), Description: c.FormValue("description"),
		Formats: form["format"], DefaultFormat: c.FormValue("default_format"), ScoreNames: c.FormValue("score_names"),
		UpdateHours: parseIntOr(c.FormValue("update_hours"), 0), GraceMinutes: parseIntOr(c.FormValue("grace"), -1),
		HideOn: c.FormValue("hide") == "1", HideStates: form["hide_state"], AutoAdd: c.FormValue("auto_add") == "1",
	}
	changed, err := h.Subs.Update(ctx, s.ID, scope(ctx), st, web.ActorOf(c))
	if errs, ok := fieldErrs(ctx, err); ok {
		v, verr := h.pageView(c, s)
		if verr != nil {
			return verr
		}
		v.Saved, v.Errs = "", errs
		v.Form = formView{st.Name, st.Title, st.Description, st.DefaultFormat, st.ScoreNames, c.FormValue("update_hours"), c.FormValue("grace"), toSet(st.Formats), toSet(st.HideStates), st.HideOn, st.AutoAdd}
		return h.render(c, http.StatusUnprocessableEntity, v.S.Name, "/subscriptions", func(sh ui.Shell) templ.Component { return subscriptionPage(sh, v) })
	}
	if err != nil {
		return err
	}
	if changed {
		return web.Redirect(c, subHref(s.ID)+"?saved=1")
	}
	return web.Redirect(c, subHref(s.ID)+"?saved=0")
}

func serversChanged(ctx context.Context, p map[string]any) string {
	str := func(k string) string { s, _ := p[k].(string); return s }
	var parts []string
	if a := str("added"); a != "" {
		k := "subs.event.added"
		if events.Bool(p, "auto") {
			k = "subs.event.added_auto"
		}
		parts = append(parts, i18n.T(ctx, k, i18n.Args{"names": a}))
	}
	if r := str("removed"); r != "" {
		k := "subs.event.removed"
		if str("reason") == "retired" {
			k = "subs.event.retired"
		}
		parts = append(parts, i18n.T(ctx, k, i18n.Args{"names": r}))
	}
	if events.Bool(p, "reordered") {
		parts = append(parts, i18n.T(ctx, "subs.event.reordered"))
	}
	return strings.Join(parts, "; ")
}

func (h *handler) answerServers(c *echo.Context, s subs.Subscription, moved int64, stale bool) error {
	if !web.HTMX(c) {
		if stale {
			return echo.NewHTTPError(http.StatusConflict, "the servers changed meanwhile; reload the page")
		}
		return web.Redirect(c, subHref(s.ID))
	}
	v, err := h.serversView(c.Request().Context(), s, moved)
	if err != nil {
		return err
	}
	v.Stale = stale
	return web.Render(c, http.StatusOK, serversArea(v))
}

func (h *handler) serverOp(c *echo.Context, fn func(subs.Subscription) (int64, error)) error {
	s, err := h.load(c)
	if err != nil {
		return err
	}
	moved, err := fn(s)
	if errors.Is(err, subs.ErrStaleOrder) {
		return h.answerServers(c, s, 0, true)
	}
	if err != nil {
		return web.NotFound(err, subs.ErrNotFound)
	}
	return h.answerServers(c, s, moved, false)
}

func (h *handler) remove(c *echo.Context) error {
	return h.serverOp(c, func(s subs.Subscription) (int64, error) {
		sid, err := web.ParamID(c, "server")
		if err != nil {
			return 0, err
		}
		return 0, h.Subs.RemoveServer(c.Request().Context(), s.ID, scope(c.Request().Context()), sid, web.ActorOf(c))
	})
}

func (h *handler) move(c *echo.Context) error {
	return h.serverOp(c, func(s subs.Subscription) (int64, error) {
		sid, err := web.ParamID(c, "server")
		if err != nil {
			return 0, err
		}
		return sid, h.Subs.Move(c.Request().Context(), s.ID, scope(c.Request().Context()), sid, c.FormValue("dir") == "down", web.ActorOf(c))
	})
}

func (h *handler) order(c *echo.Context) error {
	return h.serverOp(c, func(s subs.Subscription) (int64, error) {
		var ids []int64
		for _, p := range strings.Split(c.FormValue("order"), ",") {
			if p = strings.TrimSpace(p); p != "" {
				n, err := strconv.ParseInt(p, 10, 64)
				if err != nil {
					return 0, subs.ErrStaleOrder
				}
				ids = append(ids, n)
			}
		}
		return 0, h.Subs.SetOrder(c.Request().Context(), s.ID, scope(c.Request().Context()), ids, web.ActorOf(c))
	})
}

type addRow struct {
	ID                     int64
	Flag, Name, Kind, Word string
}
type addView struct {
	S       subs.Subscription
	Rows    []addRow
	Err     string
	Checked map[int64]bool
}

func (h *handler) addView(ctx context.Context, s subs.Subscription) (addView, error) {
	list, err := h.Subs.Addable(ctx, s.ID, scope(ctx))
	v := addView{S: s, Checked: map[int64]bool{}}
	for _, se := range list {
		v.Rows = append(v.Rows, addRow{se.ServerID, se.Flag, se.Name, healthKinds[se.Health], i18n.T(ctx, "subs.health."+se.Health)})
	}
	return v, err
}

func (h *handler) addPage(c *echo.Context) error {
	s, err := h.loadToChange(c)
	if err != nil {
		return err
	}
	if !h.Subs.HasCatalog() {
		return echo.ErrNotFound
	}
	v, err := h.addView(c.Request().Context(), s)
	if err != nil {
		return err
	}
	return h.render(c, http.StatusOK, i18n.T(c.Request().Context(), "subs.add.title", i18n.Args{"name": s.Name}), "/subscriptions", func(sh ui.Shell) templ.Component { return addPage(sh, v) })
}

func (h *handler) add(c *echo.Context) error {
	s, err := h.load(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	var ids []int64
	for _, p := range form["server"] {
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "bad server id")
		}
		ids = append(ids, n)
	}
	if err = h.Subs.AddServers(ctx, s.ID, scope(ctx), ids, web.ActorOf(c)); errors.Is(err, subs.ErrNotServed) {
		v, verr := h.addView(ctx, s)
		if verr != nil {
			return verr
		}
		v.Err = i18n.T(ctx, "subs.add.not_served")
		for _, id := range ids {
			v.Checked[id] = true
		}
		return h.render(c, http.StatusConflict, i18n.T(ctx, "subs.add.title", i18n.Args{"name": s.Name}), "/subscriptions", func(sh ui.Shell) templ.Component { return addPage(sh, v) })
	} else if err != nil {
		return err
	}
	return web.Redirect(c, subHref(s.ID))
}

type previewView struct {
	SubID                                  int64
	Formats, Notes                         []string
	Format, Text                           string
	Revealed, Base64, AllHidden, BadFormat bool
}

func buildPreview(resp output.Response, format string, reveal bool) previewView {
	var b strings.Builder
	b.WriteString("200 OK\ncontent-type: text/plain; charset=utf-8\ncache-control: no-store\n")
	for _, hd := range resp.Headers {
		b.WriteString(hd.Name + ": " + hd.Value + "\n")
	}
	b.WriteByte('\n')
	if reveal {
		b.Write(resp.Body)
	} else {
		for _, l := range resp.Lines {
			b.WriteString(l + "\n")
		}
	}
	return previewView{Format: format, Revealed: reveal, Base64: !reveal && format == "uri-base64", Text: b.String(), AllHidden: resp.AllHidden}
}

func (h *handler) previewView(ctx context.Context, s subs.Subscription, format string, reveal bool) (previewView, error) {
	loc := i18n.From(ctx)
	resp, members, err := h.Subs.Preview(ctx, s.ID, scope(ctx), format, !reveal)
	if errors.Is(err, output.ErrBadFormat) {
		return previewView{SubID: s.ID, Formats: s.Formats, Revealed: reveal, BadFormat: true}, nil
	}
	if err != nil {
		return previewView{}, err
	}
	if format == "" {
		format = s.DefaultFormat
	}
	v := buildPreview(resp, format, reveal)
	v.SubID, v.Formats = s.ID, s.Formats
	for _, hd := range resp.Hidden {
		v.Notes = append(v.Notes, i18n.T(ctx, "subs.preview.hidden", i18n.Args{
			"name": hd.Server.Name, "state": i18n.T(ctx, "subs.state."+hd.Server.Health), "for": loc.Duration(hd.For), "grace": loc.Duration(s.Hide.Grace),
		}))
	}
	for _, m := range members {
		if !m.InService {
			v.Notes = append(v.Notes, i18n.T(ctx, "subs.preview.out", i18n.Args{"name": m.Name}))
		}
	}
	return v, nil
}

func (h *handler) preview(c *echo.Context) error {
	s, err := h.load(c)
	if err != nil {
		return err
	}
	reveal := c.QueryParam("reveal") == "1" && c.QueryParam("hide") != "1"
	v, err := h.previewView(c.Request().Context(), s, c.QueryParam("format"), reveal)
	if err != nil {
		return err
	}
	if v.BadFormat {
		return echo.NewHTTPError(http.StatusBadRequest, "format not allowed")
	}
	if reveal {
		web.NoStore(c)
	}
	return web.Render(c, http.StatusOK, subPreview(s.ID, v))
}

type deleteView struct {
	S       subs.Subscription
	Servers int
	Live    []string
	Others  []subs.Row
	Err     string
}

func (h *handler) deleteView(ctx context.Context, s subs.Subscription) (deleteView, error) {
	v := deleteView{S: s}
	members, err := h.Subs.Members(ctx, s.ID, scope(ctx))
	if err != nil {
		return v, err
	}
	holders, err := h.Subs.Holders(ctx, s.ID, scope(ctx))
	if err != nil {
		return v, err
	}
	v.Servers = len(members)
	for _, x := range holders {
		v.Live = append(v.Live, x.Name)
	}
	if len(v.Live) > 0 {
		all, err := h.Subs.List(ctx, scope(ctx).Writable())
		if err != nil {
			return v, err
		}
		for _, o := range all {
			if o.ID != s.ID {
				v.Others = append(v.Others, o)
			}
		}
	}
	return v, nil
}

func (h *handler) renderDelete(c *echo.Context, status int, v deleteView) error {
	return h.render(c, status, i18n.T(c.Request().Context(), "subs.delete.title", i18n.Args{"name": v.S.Name}), "/subscriptions", func(sh ui.Shell) templ.Component { return deletePage(sh, v) })
}

func (h *handler) deletePage(c *echo.Context) error {
	s, err := h.loadToChange(c)
	if err != nil {
		return err
	}
	v, err := h.deleteView(c.Request().Context(), s)
	if err != nil {
		return err
	}
	return h.renderDelete(c, http.StatusOK, v)
}

func (h *handler) deleteAction(c *echo.Context, target error, errKey string, status int, redir func(int64) string, fn func(context.Context, subs.Subscription) error) error {
	s, err := h.load(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if err = fn(ctx, s); errors.Is(err, target) {
		v, verr := h.deleteView(ctx, s)
		if verr != nil {
			return verr
		}
		v.Err = i18n.T(ctx, errKey)
		return h.renderDelete(c, status, v)
	} else if err != nil {
		return err
	}
	return web.Redirect(c, redir(s.ID))
}

func (h *handler) deletePost(c *echo.Context) error {
	return h.deleteAction(c, subs.ErrHasLinks, "subs.delete.refused", http.StatusConflict, func(int64) string { return "/subscriptions" }, func(ctx context.Context, s subs.Subscription) error {
		return h.Subs.Delete(ctx, s.ID, scope(ctx), web.ActorOf(c))
	})
}

func (h *handler) moveLinks(c *echo.Context) error {
	return h.deleteAction(c, subs.ErrNotFound, "links.err.subscription", http.StatusUnprocessableEntity, func(id int64) string { return subHref(id) + "/delete" }, func(ctx context.Context, s subs.Subscription) error {
		_, err := h.Links.MoveAll(ctx, s.ID, web.FormID(c, "to"), scope(ctx), web.ActorOf(c))
		return err
	})
}
