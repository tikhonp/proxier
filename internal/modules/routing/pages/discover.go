package pages

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const discoverPath = "/routing/discover"

func runHref(id int64) string { return discoverPath + "/" + i64(id) }

func (h *handler) registerDiscover(r web.Routes) {
	rt, loadRun := r.Area(access.Routing), entity("id", h.Discovery.Get, discovery.ErrNotFound)
	rt.Manage.GET(discoverPath, func(c *echo.Context) error {
		return h.renderDiscoverForm(c, http.StatusOK, discoverForm{Website: c.QueryParam("website"), Via: discovery.ViaDirect})
	})
	rt.Manage.POST(discoverPath, h.discoverStart)
	rt.View.GET(discoverPath+"/:id", with(loadRun, func(c *echo.Context, r discovery.Run) error {
		return h.renderRun(c, http.StatusOK, r, nil)
	}))
	rt.View.GET(discoverPath+"/:id/status", with(loadRun, func(c *echo.Context, r discovery.Run) error {
		v, err := h.runView(c.Request().Context(), r)
		if err != nil {
			return err
		}
		return web.Render(c, http.StatusOK, runPoll(v))
	}))
	rt.View.GET(discoverPath+"/:id/screenshots/:file", with(loadRun, func(c *echo.Context, r discovery.Run) error {
		p, err := h.Discovery.Screenshot(r.ID, c.Param("file"))
		if err != nil {
			return echo.ErrNotFound
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return echo.ErrNotFound
		}
		c.Response().Header().Set("Cache-Control", "private, max-age=86400")
		return c.Blob(http.StatusOK, "image/jpeg", b)
	}))
	rt.Manage.POST(discoverPath+"/:id/create", with(loadRun, h.runCreate))
	rt.Manage.POST(discoverPath+"/:id/add", with(loadRun, h.runAdd))
	rt.Manage.POST(discoverPath+"/:id/again", with(loadRun, h.runAgain))
}

type viaOption struct {
	Value, Label, Note string
	Disabled           bool
}

type discoverForm struct {
	Website, Via, Chromium string
	Depth                  int
	ChromiumOK             bool
	Options                []viaOption
	Errs                   map[string]string
	Recent                 []discovery.Run
}

func (h *handler) viaOptions(ctx context.Context) ([]viaOption, error) {
	out := []viaOption{{Value: discovery.ViaDirect, Label: i18n.T(ctx, "discovery.via.direct"), Note: i18n.T(ctx, "discovery.via.direct.note")}}
	if !h.Discovery.ThroughServers() {
		return out, nil
	}
	out = append(out, viaOption{Value: discovery.ViaAuto, Label: i18n.T(ctx, "discovery.via.auto"), Note: i18n.T(ctx, "discovery.via.auto.note")})
	list, err := h.Discovery.Servers(ctx)
	if err != nil {
		return nil, err
	}
	for _, se := range list {
		o := viaOption{Value: "server:" + i64(se.ServerID), Label: i18n.T(ctx, "discovery.via.server", i18n.Args{"name": strings.TrimSpace(se.Flag + " " + se.Name)})}
		if se.Health != "healthy" {
			o.Disabled, o.Note = true, i18n.T(ctx, "discovery.via.unhealthy", i18n.Args{"health": se.Health})
		}
		out = append(out, o)
	}
	return out, nil
}

func parseVia(v string) (string, int64) {
	if id, ok := strings.CutPrefix(v, "server:"); ok {
		n, _ := strconv.ParseInt(id, 10, 64)
		return discovery.ViaServer, n
	}
	return v, 0
}

func (h *handler) renderDiscoverForm(c *echo.Context, status int, v discoverForm) error {
	ctx := c.Request().Context()
	var err error
	if v.Options, err = h.viaOptions(ctx); err != nil {
		return err
	}
	state, detail := h.Discovery.Chromium(ctx)
	v.Chromium, v.ChromiumOK = i18n.T(ctx, "discovery.chromium."+state, i18n.Args{"detail": detail}), state == discovery.ChromiumConnected
	if v.Recent, err = h.Discovery.Recent(ctx, scope(ctx), 20); err != nil {
		return err
	}
	return renderPage(h, c, status, i18n.T(ctx, "discovery.title"), discoverPath, discoverPage, v)
}

func (h *handler) discoverStart(c *echo.Context) error {
	ctx := c.Request().Context()
	via, sid := parseVia(c.FormValue("via"))
	depth, _ := strconv.Atoi(c.FormValue("depth"))
	id, err := h.Discovery.Start(ctx, discovery.Start{Owner: web.Who(ctx).Member, Website: c.FormValue("website"), Via: via, ServerID: sid, Depth: depth}, web.ActorOf(c))
	return saveResult(c, err, runHref(id), func(errs map[string]string) error {
		return h.renderDiscoverForm(c, http.StatusUnprocessableEntity, discoverForm{Website: c.FormValue("website"), Via: c.FormValue("via"), Depth: depth, Errs: errs})
	})
}

var runStateKinds = map[string]string{discovery.Queued: "unknown", discovery.Running: "running", discovery.Failed: "broken"}

func runState(ctx context.Context, state string) (string, string) {
	return cmp.Or(runStateKinds[state], "ok"), i18n.T(ctx, "discovery.state."+cmp.Or(state, discovery.Done))
}

func viaWord(ctx context.Context, r discovery.Run) string {
	return pick(r.Via == discovery.ViaServer, r.ServerName, i18n.T(ctx, "discovery.via."+r.Via))
}

func recentRunLine(ctx context.Context, r discovery.Run) string {
	return i18n.T(ctx, "discovery.recent.line", i18n.Args{"id": r.ID, "via": viaWord(ctx, r), "when": i18n.From(ctx).Ago(r.CreatedAt)})
}

type runView struct {
	KeepPicks, NoBrowser                       bool
	Run                                        discovery.Run
	Title, Line, IPs, Name, Tag, SaveNote, Err string
	Again                                      []viaOption
	Lists                                      []listCheck
	Customs                                    []services.Row
	Errs                                       map[string]string
	PickedHosts                                map[string]bool
}

func (v runView) hostTicked(g discovery.Group, h discovery.Host) bool {
	if v.KeepPicks {
		return v.PickedHosts[h.Host]
	}
	return !g.Ticked && h.Ticked()
}

func (v runView) picked() int {
	n := 0
	for _, g := range v.Run.Groups {
		if g.Ticked {
			n++
		}
		for _, h := range g.Hosts {
			if v.hostTicked(g, h) {
				n++
			}
		}
	}
	return n
}

func (h *handler) runView(ctx context.Context, r discovery.Run) (runView, error) {
	loc := i18n.From(ctx)
	v := runView{
		Run: r, NoBrowser: !h.Discovery.CanVisit(), Errs: map[string]string{}, Name: discovery.DefaultName(r), SaveNote: i18n.T(ctx, "discovery.save.note"),
		Title: pick(r.State == discovery.Done || r.State == discovery.Failed,
			i18n.T(ctx, "discovery.finished", i18n.Args{"at": loc.Time(r.FinishedAt), "took": loc.Duration(r.FinishedAt.Sub(r.CreatedAt).Round(time.Second))}),
			i18n.T(ctx, "discovery.started", i18n.Args{"at": loc.Time(r.CreatedAt)})),
		Line: i18n.T(ctx, "discovery.run.line", i18n.Args{
			"url": r.URL, "via": viaWord(ctx, r), "registrable": r.Registrable,
			"depth": i18n.T(ctx, pick(r.Depth > 0, "discovery.depth.links", "discovery.depth.home")),
		}) + web.OwnerNote(ctx, r.OwnerID),
	}
	v.Tag = selector.Slug(v.Name)
	var err error
	if v.Again, err = h.viaOptions(ctx); err != nil {
		return v, err
	}
	if len(r.IPs) > 0 {
		parts := mapSlice(r.IPs, func(ip discovery.Host) string {
			return ip.Host + " · " + loc.N("discovery.n.requests", int64(ip.Requests))
		})
		v.IPs = i18n.T(ctx, "discovery.ips", i18n.Args{"ips": strings.Join(parts, ", ")})
	}
	if v.Lists, err = h.listChecks(ctx, nil, true); err != nil {
		return v, err
	}
	var names []string
	for i := range v.Lists {
		ts, err := h.Lists.Targets(ctx, v.Lists[i].ID)
		if err != nil {
			return v, err
		}
		v.Lists[i].Targets = strings.Join(mapSlice(ts, func(t lists.Target) string { return t.Name }), ", ")
		if v.Lists[i].Checked && v.Lists[i].Targets != "" {
			names = append(names, v.Lists[i].Targets)
		}
	}
	if len(names) > 0 {
		v.SaveNote = i18n.T(ctx, "discovery.save.note_targets", i18n.Args{"targets": strings.Join(names, ", ")})
	}
	v.Customs, err = h.Services.List(ctx, scope(ctx), services.Filter{Source: string(selector.Custom)})
	return v, err
}

func suggestionParts(ctx context.Context, s catalog.Suggestion) (line, listText, href string) {
	line = joinDot(
		i18n.T(ctx, "discovery.match."+s.Match, i18n.Args{"name": s.Name}),
		i18n.From(ctx).N("catalog.line.list", int64(s.Domains)), s.Portal,
		cond(len(s.Via) > 0, i18n.T(ctx, "discovery.also_in", i18n.Args{"lists": strings.Join(s.Via, ", ")})),
	)
	switch {
	case s.Service == nil:
		return line, i18n.T(ctx, "catalog.not_a_service"), listPath + "/add?selector=" + url.QueryEscape(s.Selector)
	case len(s.Lists) == 0:
		return line, i18n.T(ctx, "discovery.in_no_list", i18n.Args{"tag": s.Service.Tag}), svcHref(s.Service.ID)
	default:
		return line, i18n.T(ctx, "discovery.in_lists", i18n.Args{"tag": s.Service.Tag, "lists": strings.Join(s.Lists, ", ")}), svcHref(s.Service.ID)
	}
}

func visitText(ctx context.Context, visits []discovery.VisitRecord, i int) (path, line, note string) {
	loc, vr := i18n.From(ctx), visits[i]
	path = pick(vr.Path == discovery.ViaDirect, i18n.T(ctx, "discovery.visit.direct"), i18n.T(ctx, "discovery.visit.through", i18n.Args{"name": vr.Path}))
	line = pick(vr.Loaded, i18n.T(ctx, "discovery.visit.loaded", i18n.Args{
		"pages": loc.N("discovery.n.pages", int64(vr.Pages)), "requests": loc.N("discovery.n.requests", int64(vr.Requests)), "hosts": loc.N("discovery.n.hosts", int64(vr.Hosts)),
	}), i18n.T(ctx, "discovery.visit.never", i18n.Args{"error": vr.Error}))
	note = cond(vr.Failed > 0, i18n.T(ctx, "discovery.visit.failed", i18n.Args{"failed": vr.Failed, "hosts": vr.Hosts}))
	if i == 0 && len(visits) == 2 && (!vr.Loaded || vr.Failed > 0) {
		note = strings.TrimSpace(note + " " + i18n.T(ctx, "discovery.visit.repeated", i18n.Args{"name": visits[1].Path}))
	}
	return path, line, note
}

func (h *handler) renderRun(c *echo.Context, status int, r discovery.Run, edit func(*runView)) error {
	ctx := c.Request().Context()
	v, err := h.runView(ctx, r)
	if err != nil {
		return err
	}
	if edit != nil {
		edit(&v)
	}
	s := h.shell(c, i18n.T(ctx, "discovery.run.title", i18n.Args{"host": r.Host}), discoverPath)
	s.PageKeys = "discovery.keys"
	return web.Render(c, status, runPage(s, v))
}

func formPick(c *echo.Context) discovery.Pick {
	f, _ := c.FormValues()
	return discovery.Pick{Suffix: f["group"], Exact: f["host"]}
}

func saveError(ctx context.Context, err error) (string, map[string]string, bool) {
	var ge *lists.GuardError
	var tt *services.TagTakenError
	if errs, ok := fieldErrs(ctx, err); ok {
		return "", errs, true
	}
	switch {
	case errors.As(err, &ge):
		return guardText(ctx, ge), nil, true
	case errors.As(err, &tt):
		return "", map[string]string{"tag": i18n.T(ctx, "services.err.tag_taken")}, true
	case errors.Is(err, discovery.ErrNoPicks):
		return i18n.T(ctx, "discovery.err.no_picks"), nil, true
	case errors.Is(err, discovery.ErrNotDone):
		return i18n.T(ctx, "discovery.err.not_done"), nil, true
	case errors.Is(err, discovery.ErrNotCustom), errors.Is(err, services.ErrNotFound):
		return i18n.T(ctx, "discovery.err.service"), nil, true
	case errors.Is(err, lists.ErrNotFound):
		return i18n.T(ctx, "lists.err.gone"), nil, true
	}
	return "", nil, false
}

func keepPicks(v *runView, p discovery.Pick) {
	v.KeepPicks, v.PickedHosts = true, make(map[string]bool, len(p.Exact))
	for _, h := range p.Exact {
		v.PickedHosts[h] = true
	}
	for i := range v.Run.Groups {
		v.Run.Groups[i].Ticked = slices.Contains(p.Suffix, v.Run.Groups[i].Registrable)
	}
}

func (h *handler) runCreate(c *echo.Context, r discovery.Run) error {
	ctx, listIDs, p := c.Request().Context(), web.FormIDs(c, "list"), formPick(c)
	name, tag := c.FormValue("name"), c.FormValue("tag")
	sid, err := h.Discovery.Create(ctx, r.ID, scope(ctx), services.Custom{Name: name, Tag: tag}, p, listIDs, web.ActorOf(c))
	if err == nil {
		return web.Redirect(c, svcHref(sid)+"?added=1")
	}
	msg, errs, ok := saveError(ctx, err)
	if !ok {
		return err
	}
	return h.renderRun(c, http.StatusUnprocessableEntity, r, func(v *runView) {
		v.Err, v.Name, v.Tag = msg, name, tag
		maps.Copy(v.Errs, errs)
		keepPicks(v, p)
		for i := range v.Lists {
			v.Lists[i].Checked = slices.Contains(listIDs, v.Lists[i].ID)
		}
	})
}

func (h *handler) runAdd(c *echo.Context, r discovery.Run) error {
	ctx, sid, p := c.Request().Context(), web.FormID(c, "service"), formPick(c)
	err := h.Discovery.AddTo(ctx, r.ID, scope(ctx), sid, p, web.ActorOf(c))
	if err == nil {
		return web.Redirect(c, svcHref(sid)+"?saved=1")
	}
	msg, errs, ok := saveError(ctx, err)
	if !ok {
		return err
	}
	return h.renderRun(c, http.StatusUnprocessableEntity, r, func(v *runView) {
		v.Err = cmp.Or(msg, firstErr(errs))
		keepPicks(v, p)
	})
}

func (h *handler) runAgain(c *echo.Context, r discovery.Run) error {
	ctx := c.Request().Context()
	via, sid := parseVia(c.FormValue("via"))
	id, err := h.Discovery.Again(ctx, r.ID, web.Who(ctx), via, sid, web.ActorOf(c))
	return saveResult(c, err, runHref(id), func(errs map[string]string) error {
		return h.renderRun(c, http.StatusUnprocessableEntity, r, func(v *runView) { v.Err = firstErr(errs) })
	})
}
