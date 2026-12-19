package pages

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/ipchange"
	"github.com/tikhonp/proxier/internal/modules/servers/retire"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// ---- retire -----------------------------------------------------------------

type retireView struct {
	S                          store.Server
	Usage, Typed, Err          string
	DNS                        []string
	StackPossible, RemoveStack bool
}

func (h *handler) retireView(ctx context.Context, s store.Server) (retireView, error) {
	cons, err := h.Retire.Consequences(ctx, s.ID)
	if err != nil {
		return retireView{}, err
	}
	v := retireView{S: s, StackPossible: cons.StackPossible, RemoveStack: cons.StackDefault, Usage: i18n.T(ctx, "servers.retire.usage_unknown")}
	if cons.UsageKnown && (cons.Links > 0 || len(cons.Subscriptions) > 0) {
		v.Usage = i18n.T(ctx, "servers.retire.usage", i18n.Args{"links": cons.Links, "subs": len(cons.Subscriptions)})
	}
	for _, r := range cons.DNS {
		v.DNS = append(v.DNS, r.Name+" → "+r.Content)
	}
	return v, nil
}

func (h *handler) renderRetire(c *echo.Context, status int, v retireView) error {
	return web.Render(c, status, retirePageView(h.shell(c, i18n.T(c.Request().Context(), "servers.retire.title", i18n.Args{"name": v.S.Name}), "/servers"), v))
}

func (h *handler) retirePage(c *echo.Context, s store.Server) error {
	if s.State == "retired" || s.Retiring() {
		return web.Redirect(c, serverHref(s.ID))
	}
	v, err := h.retireView(c.Request().Context(), s)
	if err != nil {
		return err
	}
	return h.renderRetire(c, http.StatusOK, v)
}

func (h *handler) retirePost(c *echo.Context, s store.Server) error {
	ctx, remove := c.Request().Context(), c.FormValue("remove_stack") == "1"
	if _, err := h.Retire.Retire(ctx, s.ID, c.FormValue("name"), remove, web.ActorOf(c)); errors.Is(err, retire.ErrNameMismatch) {
		v, verr := h.retireView(ctx, s)
		if verr != nil {
			return verr
		}
		v.Typed, v.RemoveStack, v.Err = c.FormValue("name"), remove && v.StackPossible, i18n.T(ctx, "servers.retire.mismatch")
		return h.renderRetire(c, http.StatusUnprocessableEntity, v)
	} else if err != nil {
		return web.StatusError(err, http.StatusConflict, retire.ErrNotAllowed)
	}
	return web.Redirect(c, serverHref(s.ID))
}

func (h *handler) retireRetry(c *echo.Context, s store.Server) error {
	if _, err := h.Retire.RetryFailed(c.Request().Context(), s.ID, web.ActorOf(c), c.QueryParam("skip_stack") == "1"); err != nil {
		return web.StatusError(err, http.StatusConflict, retire.ErrNotRetiring)
	}
	return web.Redirect(c, serverHref(s.ID))
}

// ---- change IP & previous IPs -----------------------------------------------

const stackSample = "192.0.2.1"

type ipView struct {
	S                    store.Server
	DNS, Previous        []string
	NamesIP, Keep, Force bool
	IP                   string
	Errs                 map[string]string
}

func (h *handler) ipView(ctx context.Context, s store.Server) (ipView, error) {
	recs, err := store.DNSRecords(ctx, h.Store.DB.R, s.ID)
	if err != nil {
		return ipView{}, err
	}
	prevs, err := store.PreviousIPs(ctx, h.Store.DB.R, s.ID)
	if err != nil {
		return ipView{}, err
	}
	v := ipView{S: s, Keep: true}
	for _, r := range recs {
		v.DNS = append(v.DNS, r.Name+" → "+r.Content)
	}
	for _, p := range prevs {
		v.Previous = append(v.Previous, p.IP)
	}
	if names, err := h.Deploy.StackNamesIP(ctx, s.ID, stackSample); err != nil {
		h.Log.Warn("servers: does the stack name the IP", "server", s.Name, "error", err)
	} else {
		v.NamesIP = names
	}
	return v, nil
}

func (h *handler) renderIP(c *echo.Context, status int, v ipView) error {
	return web.Render(c, status, ipPageView(h.shell(c, i18n.T(c.Request().Context(), "servers.ip.title", i18n.Args{"name": v.S.Name}), "/servers"), v))
}

func (h *handler) ipPage(c *echo.Context, s store.Server) error {
	v, err := h.ipView(c.Request().Context(), s)
	if err != nil {
		return err
	}
	v.IP = c.QueryParam("ip")
	return h.renderIP(c, http.StatusOK, v)
}

func (h *handler) ipPost(c *echo.Context, s store.Server) error {
	ctx := c.Request().Context()
	f := ipchange.Form{IP: c.FormValue("ip"), Keep: c.FormValue("keep") == "1", Force: c.FormValue("force") == "1"}
	job, err := h.IPChange.Change(ctx, s.ID, f, web.ActorOf(c))
	var fe ipchange.FieldErrors
	if errors.As(err, &fe) {
		v, verr := h.ipView(ctx, s)
		if verr != nil {
			return verr
		}
		v.IP, v.Keep, v.Force, v.Errs = f.IP, f.Keep, f.Force, translateMsgs(ctx, fe)
		return h.renderIP(c, http.StatusUnprocessableEntity, v)
	}
	if err != nil {
		return notFound(web.StatusError(err, http.StatusConflict, ipchange.ErrNotActive))
	}
	return web.Redirect(c, serverHref(s.ID)+"?job="+i64(job))
}

func (h *handler) forgetPrevious(c *echo.Context, s store.Server) error {
	pid, err := web.ParamID(c, "pid")
	if err != nil {
		return err
	}
	if err := h.IPChange.Forget(c.Request().Context(), s.ID, pid, web.ActorOf(c)); err != nil {
		return web.NotFound(web.StatusError(err, http.StatusConflict, ipchange.ErrNotActive), ipchange.ErrNotFound)
	}
	return web.Redirect(c, serverHref(s.ID)+"/health")
}

type previousRow struct {
	ID                                            int64
	IP, Kind, Word, Since, Left, Detail, When, At string
	Strip                                         []string
}

func (h *handler) previousRows(ctx context.Context, s store.Server, now time.Time) ([]previousRow, error) {
	loc := i18n.From(ctx)
	prevs, err := store.PreviousIPs(ctx, h.Store.DB.R, s.ID)
	if err != nil {
		return nil, err
	}
	out := make([]previousRow, 0, len(prevs))
	for _, p := range prevs {
		row := previousRow{
			ID: p.ID, IP: p.IP, Word: i18n.T(ctx, "servers.previous.state."+p.State),
			Kind:  cmp.Or(map[string]string{store.PreviousWorks: "ok", store.PreviousFails: "blocked"}[p.State], "unknown"),
			Since: loc.Ago(p.StateSince.Time), Left: loc.Time(p.Since.Time), Detail: i18n.T(ctx, "servers.previous.untested"),
		}
		if last, ok, err := store.LatestPreviousResult(ctx, h.Store.DB.R, p.ID); err != nil {
			return nil, err
		} else if ok {
			row.When, row.At = loc.Ago(last.At.Time), loc.Time(last.At.Time)
			d := health.ParsePreviousDetail(last.Detail)
			switch {
			case last.Inconclusive:
				row.Detail = i18n.T(ctx, "servers.previous.inconclusive")
			case !last.OK:
				row.Detail = d.FirstError()
			case len(d.Endpoints) > 0:
				row.Detail = i18n.T(ctx, "servers.previous.passed", i18n.Args{"first": d.Endpoints[0].FirstByteMS, "kbps": d.Endpoints[0].Kbps})
			default:
				row.Detail = ""
			}
		}
		hist, err := store.PreviousResultsSince(ctx, h.Store.DB.R, p.ID, db.At(now.Add(-24*time.Hour)))
		if err != nil {
			return nil, err
		}
		rs := make([]store.CheckResult, len(hist))
		for i, r := range hist {
			rs[i] = store.CheckResult{At: r.At, OK: r.OK, Class: r.Class, Inconclusive: r.Inconclusive}
		}
		row.Strip = strip24h(rs, "", "", now)
		out = append(out, row)
	}
	return out, nil
}

func previousActions(ctx context.Context, s store.Server, p previousRow) (back, forget ui.Action) {
	back = ui.Action{ID: "server.previous.back." + i64(p.ID), Label: "servers.previous.back", Method: "GET", Href: serverHref(s.ID) + "/ip?ip=" + p.IP, Small: true}
	forget = ui.Action{
		ID: "server.previous.forget." + i64(p.ID), Label: "servers.previous.forget", Method: "POST",
		Href: serverHref(s.ID) + "/previous/" + i64(p.ID) + "/forget", Small: true,
		Confirm: &ui.Confirm{Strength: 1, Title: i18n.T(ctx, "servers.previous.forget.title", i18n.Args{"ip": p.IP}), Body: i18n.T(ctx, "servers.previous.forget.body", i18n.Args{"name": s.Name})},
	}
	return back, forget
}

// ---- additional addresses ---------------------------------------------------

type addressView struct {
	S                     store.Server
	Addresses             []store.Address
	IP, Host, RedeployErr string
	Errs                  map[string]string
	Saved                 bool
}

func (h *handler) renderAddresses(c *echo.Context, status int, s store.Server, v addressView) error {
	addrs, err := h.Deploy.Addresses(c.Request().Context(), s.ID)
	if err != nil {
		return err
	}
	v.S, v.Addresses = s, addrs
	return web.Render(c, status, serverAddressPage(h.shell(c, i18n.T(c.Request().Context(), "servers.addr.title", i18n.Args{"name": s.Name}), "/servers"), v))
}

func (h *handler) addressesPage(c *echo.Context, s store.Server) error {
	return h.renderAddresses(c, http.StatusOK, s, addressView{Saved: c.QueryParam("saved") == "1"})
}

func (h *handler) addressesPost(c *echo.Context, s store.Server) error {
	ctx, ip, host := c.Request().Context(), c.FormValue("ip"), c.FormValue("hostname")
	if err := h.Deploy.AddAddress(ctx, s.ID, ip, host, web.ActorOf(c)); err != nil {
		var fe deploy.FieldErrors
		if errors.As(err, &fe) {
			return h.renderAddresses(c, http.StatusUnprocessableEntity, s, addressView{IP: ip, Host: host, Errs: translateMsgs(ctx, fe)})
		}
		return err
	}
	return h.redeployAddresses(c, s)
}

func (h *handler) addressDelete(c *echo.Context, s store.Server) error {
	aid, err := web.ParamID(c, "aid")
	if err != nil {
		return err
	}
	if err := h.Deploy.RemoveAddress(c.Request().Context(), s.ID, aid, web.ActorOf(c)); err != nil {
		var fe deploy.FieldErrors
		switch {
		case errors.Is(err, store.ErrNotFound):
			return echo.ErrNotFound
		case errors.As(err, &fe):
			if m, ok := fe["address"]; ok {
				return echo.NewHTTPError(http.StatusConflict, i18n.T(c.Request().Context(), m.Key, m.Args))
			}
		}
		return err
	}
	return h.redeployAddresses(c, s)
}

func (h *handler) redeployAddresses(c *echo.Context, s store.Server) error {
	if _, err := h.Deploy.Apply(c.Request().Context(), s.ID, deploy.Target{Force: true}, "", web.ActorOf(c)); err != nil && !errors.Is(err, deploy.ErrNothingToChange) {
		h.Log.Warn("redeploy after an address change did not start", "server", s.ID, "error", err)
		return h.renderAddresses(c, http.StatusOK, s, addressView{RedeployErr: err.Error()})
	}
	return web.Redirect(c, serverHref(s.ID)+"/addresses?saved=1")
}
