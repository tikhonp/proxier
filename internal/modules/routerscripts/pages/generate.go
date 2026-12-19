package pages

import (
	"context"
	"errors"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type genField struct {
	P                             params.Param
	Desc, Value, Placeholder, Err string
	Lock, LockNote, LockValue     string
	Lockable, Changed             bool
}

type option struct {
	Value, Label string
	Selected     bool
}

type genView struct {
	V                                   generations.View
	Action, HostPh, RouterLock, GoLabel string
	SecretNote                          string
	Versions, Subs, Links, Lists        []option
	Routers, Jumps                      []option
	Fields                              map[string]genField
	Errs                                map[string]string
	Problems, Steps, Warnings           []string
	FillsNote                           bool
}

func formInt(c *echo.Context, k string) int {
	n, _ := strconv.Atoi(strings.TrimSpace(c.FormValue(k)))
	return n
}

func genForm(c *echo.Context) generations.Form {
	return generations.Form{
		Version: formInt(c, "version"), RouterName: c.FormValue("router_name"), Values: web.FormPrefixed(c, "p."), From: web.FormID(c, "from"),
		Link: generations.LinkChoice{
			Mode: c.FormValue("link_mode"), Name: c.FormValue("link_name"), SubscriptionID: web.FormID(c, "link_sub"), LinkID: web.FormID(c, "link_id"),
		},
		Router: generations.RouterChoice{
			Mode: c.FormValue("router_mode"), RouterID: web.FormID(c, "router_id"), ListID: web.FormID(c, "router_list"),
			Host: c.FormValue("router_host"), Port: formInt(c, "router_port"), User: c.FormValue("router_user"),
			Jump: c.FormValue("router_jump"), JumpHost: c.FormValue("jump_host"), JumpPort: formInt(c, "jump_port"),
			JumpUser: c.FormValue("jump_user"), Tailnet: c.FormValue("router_tailnet") == "1",
		},
	}
}

func (h *handler) cantGenerate(c *echo.Context, s scripts.Script, err error) error {
	ctx, reason := c.Request().Context(), ""
	switch {
	case errors.Is(err, scripts.ErrArchived):
		reason = i18n.T(ctx, "generations.cant.archived")
	case errors.Is(err, generations.ErrCantGenerate):
		reason = i18n.T(ctx, "generations.cant.no_version")
	default:
		return web.NotFound(err, generations.ErrNotFound, scripts.ErrNotFound, scripts.ErrNoVersion, scripts.ErrNoDraft)
	}
	title := i18n.T(ctx, "generations.form.title")
	return web.Render(c, http.StatusConflict, cantPage(h.shell(c, title, ListPath), s, title, reason))
}

func (h *handler) generatePage(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	v, err := h.Generations.Form(ctx, web.Who(ctx), s.ID, web.QueryInt(c, "version"), web.QueryID(c, "from"))
	if err != nil {
		return h.cantGenerate(c, s, err)
	}
	return h.renderGenerate(c, http.StatusOK, v, false)
}

func (h *handler) generateSummary(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	v, err := h.Generations.Check(ctx, web.Who(ctx), s.ID, genForm(c))
	if err != nil {
		return h.cantGenerate(c, s, err)
	}
	gv := h.genView(ctx, v, true)
	var swap []genField
	for _, p := range v.Parsed.Params {
		if fd := gv.Fields[p.Name]; fd.Lockable && (fd.Lock != "" || c.FormValue("lock."+p.Name) != "") {
			swap = append(swap, fd)
		}
	}
	return web.Render(c, http.StatusOK, summaryAnswer(gv, swap,
		gv.RouterLock != "" || c.FormValue("lock.router_name") != "",
		strings.TrimSpace(c.FormValue("router_host")) == "" && v.Form.Router.Mode != ""))
}

func (h *handler) generate(c *echo.Context, s scripts.Script) error {
	ctx, f := c.Request().Context(), genForm(c)
	id, err := h.Generations.Generate(ctx, web.Who(ctx), s.ID, f, web.ActorOf(c))
	var fe store.FieldErrors
	if errors.As(err, &fe) {
		v, cerr := h.Generations.Check(ctx, web.Who(ctx), s.ID, f)
		if cerr != nil {
			return h.cantGenerate(c, s, cerr)
		}
		v.Plan.Errors = fe
		return h.renderGenerate(c, http.StatusUnprocessableEntity, v, true)
	}
	if err != nil {
		return h.cantGenerate(c, s, err)
	}
	return web.Redirect(c, GenerationHref(id))
}

func (h *handler) renderGenerate(c *echo.Context, code int, v generations.View, showErrs bool) error {
	ctx := c.Request().Context()
	title := i18n.T(ctx, "generations.form.title")
	return web.Render(c, code, generatePage(h.shell(c, title, ListPath), h.genView(ctx, v, showErrs), title))
}

func (h *handler) genView(ctx context.Context, v generations.View, showErrs bool) genView {
	loc, f := i18n.From(ctx), v.Form
	t := func(k string, a ...i18n.Args) string { return i18n.T(ctx, "generations."+k, a...) }
	gv := genView{V: v, Action: GenerateHref(v.Script.ID), Fields: map[string]genField{}, Errs: map[string]string{}, HostPh: "192.168.88.1", GoLabel: t("form.go"), SecretNote: "generations.sum.next"}
	for _, n := range v.Versions {
		label := "v" + itoa(n)
		if n == v.Script.Current {
			label += " · " + i18n.T(ctx, "scripts.version.current")
		}
		gv.Versions = append(gv.Versions, option{itoa(n), label, n == f.Version})
	}
	for _, k := range slices.Sorted(maps.Keys(v.Plan.Errors)) {
		msg := i18n.T(ctx, v.Plan.Errors[k])
		if showErrs {
			gv.Errs[k] = msg
		}
		lbl, ok := strings.CutPrefix(k, "param.")
		if !ok {
			lbl = t("field." + strings.ReplaceAll(k, ".", "_"))
		}
		gv.Problems = append(gv.Problems, lbl+": "+msg)
	}
	for _, st := range v.Plan.Steps {
		gv.Steps = append(gv.Steps, stepText(ctx, st))
	}
	for _, w := range v.Plan.Warnings {
		gv.Warnings = append(gv.Warnings, stepText(ctx, w))
	}
	routerName := strings.TrimSpace(f.RouterName)
	if f.Router.Mode == generations.RouterExisting && v.Plan.Errors["router.id"] == "" {
		gv.RouterLock = routerName
	}
	if routerName != "" {
		gv.GoLabel = t("form.go_for", i18n.Args{"name": routerName})
	}
	for _, g := range v.Parsed.Groups {
		for i, it := range g.Items {
			if it.Param == nil {
				continue
			}
			p, desc := *it.Param, it.Description()
			if i == 0 && g.Heading != "" {
				desc = ""
			}
			fd := genField{P: p, Desc: desc, Lock: v.Locked[p.Name], Changed: slices.Contains(v.Plan.Changed, p.Name), Err: gv.Errs["param."+p.Name]}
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
			if !p.IsSecret() {
				if val, ok := f.Values[p.Name]; ok {
					fd.Value = val
				} else {
					fd.Value = p.Default
				}
			} else if v.Kept[p.Name] {
				fd.Placeholder = t("field.kept", i18n.Args{"id": f.From})
			} else {
				fd.Placeholder = t("field.default")
			}
			switch fd.Lock {
			case "key":
				fd.LockNote, fd.LockValue = t("lock.key"), v.LockedValues[p.Name]
			case "link":
				fd.LockNote, fd.LockValue = t("lock.link"), "•••"
			case "router":
				fd.LockValue, fd.LockNote = v.LockedValues[p.Name], t("lock.router_new")
				if routerName != "" {
					fd.LockNote = t("lock.router", i18n.Args{"name": routerName})
				}
			}
			gv.Fields[p.Name] = fd
		}
	}
	for _, sub := range v.Subscriptions {
		gv.Subs = append(gv.Subs, option{i64(sub.ID), sub.Name + " · " + loc.N("generations.servers", int64(sub.Servers)), sub.ID == f.Link.SubscriptionID})
	}
	for _, l := range v.Links {
		gv.Links = append(gv.Links, option{i64(l.ID), l.Name + " · " + l.Subscription + " · " + t("link_state."+l.State), l.ID == f.Link.LinkID})
	}
	for _, l := range v.Lists {
		label := l.Name
		if l.Default {
			label += " · " + t("list_default")
		}
		gv.Lists = append(gv.Lists, option{i64(l.ID), label, l.ID == f.Router.ListID || f.Router.ListID == 0 && l.Default})
	}
	for _, r := range v.Routers {
		gv.Routers = append(gv.Routers, option{i64(r.ID), r.Name + " · " + t("router_state."+r.State) + " · " + r.List, r.ID == f.Router.RouterID})
	}
	gv.Jumps = []option{{"", t("jump.none"), f.Router.Jump == ""}}
	for _, j := range v.JumpHosts {
		val := net.JoinHostPort(j.Host, itoa(j.Port))
		label := t("jump.known", i18n.Args{"address": val, "user": j.User})
		if j.Tailnet {
			label += " · tailnet"
		}
		gv.Jumps = append(gv.Jumps, option{val, label, f.Router.Jump == val})
	}
	gv.Jumps = append(gv.Jumps, option{"other", t("jump.other"), f.Router.Jump == "other"})
	if v.Plan.HostAuto != "" {
		gv.HostPh = t("host.auto", i18n.Args{"host": v.Plan.HostAuto})
	}
	return gv
}

func stepText(ctx context.Context, st generations.Step) string {
	args := i18n.Args(st.Args)
	if st.Key == "generations.sum.write" {
		if n, _ := st.Args["n"].(int); n == 0 {
			return i18n.T(ctx, "generations.sum.write_same", args)
		} else {
			return i18n.N(ctx, st.Key, int64(n), args)
		}
	}
	return i18n.T(ctx, st.Key, args)
}

func portText(n int) string {
	if n == 0 {
		return ""
	}
	return itoa(n)
}

func nameOr(s string) string {
	if s = strings.TrimSpace(s); s == "" {
		return "…"
	}
	return s
}
