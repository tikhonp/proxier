package generations

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
)

const (
	LinkCreate     = "create"
	LinkExisting   = "existing"
	LinkType       = "type"
	RouterNew      = "new"
	RouterExisting = "existing"
	RouterNone     = "none"
	JumpOther      = "other"
	MaxName        = 60
	LanNet         = "lanNet"
	pendingLink    = "\x00link"
)

var threeOctets = regexp.MustCompile(`^\d{1,3}\.\d{1,3}\.\d{1,3}$`)

type LinkChoice struct {
	Mode, Name             string
	SubscriptionID, LinkID int64
}

type RouterChoice struct {
	Mode, Host, User, Jump, JumpHost, JumpUser string
	RouterID, ListID                           int64
	Port, JumpPort                             int
	Tailnet                                    bool
}

type Form struct {
	Version    int
	RouterName string
	Values     map[string]string
	Link       LinkChoice
	Router     RouterChoice
	From       int64
}

type Step struct {
	Key  string
	Args map[string]any
}

type Plan struct {
	Steps, Warnings          []Step
	FileName, Host, HostAuto string
	Changed                  []string
	Computed                 map[string]string
	Errors                   store.FieldErrors
}

type View struct {
	Script                  scripts.Script
	Versions                []int
	Parsed                  params.Script
	Form                    Form
	Locked, LockedValues    map[string]string
	Kept                    map[string]bool
	Subscriptions           []subscriptions.IssuerSubscription
	Links                   []subscriptions.IssuedLink
	Lists                   []routing.RegistrarList
	Routers                 []routing.RegisteredRouter
	JumpHosts               []routing.JumpHost
	TailnetUp, HasLinkParam bool
	Plan                    Plan

	values                 map[string]string
	who                    access.Who
	link                   *subscriptions.IssuedLink
	router                 *routing.RegisteredRouter
	reg                    routing.RouterRegistration
	linkSub                *subscriptions.IssuerSubscription
	linkNm, keyLine, keyFP string
}

func DefaultLinkName(router string) string  { return "Router — " + router }
func linkScope(w access.Who) access.Scope   { return w.Scope(access.Subscriptions).Writable() }
func routerScope(w access.Who) access.Scope { return w.Scope(access.Routing).Writable() }
func nameLen(s string) bool                 { n := utf8.RuneCountInString(s); return n >= 1 && n <= MaxName }

func find[T any](xs []T, ok func(T) bool) *T {
	if i := slices.IndexFunc(xs, ok); i >= 0 {
		return &xs[i]
	}
	return nil
}

func hostFrom(lanNet string) string {
	if threeOctets.MatchString(lanNet) && net.ParseIP(lanNet+".1") != nil {
		return lanNet + ".1"
	}
	return ""
}

func lock(p params.Param, f Form) string {
	switch p.Annotations.Fill {
	case params.FillKey:
		return "key"
	case params.FillLink:
		if f.Link.Mode == LinkCreate || f.Link.Mode == LinkExisting {
			return "link"
		}
	case params.FillList, params.FillForwarder:
		if f.Router.Mode == RouterNew || f.Router.Mode == RouterExisting {
			return "router"
		}
	}
	return ""
}

func (s *Service) script(ctx context.Context, scriptID int64, version int) (scripts.Script, scripts.Version, error) {
	sc, err := s.d.Scripts.Get(ctx, scriptID)
	if err != nil {
		return sc, scripts.Version{}, err
	}
	if sc.Archived {
		return sc, scripts.Version{}, fmt.Errorf("%w: %w", ErrCantGenerate, scripts.ErrArchived)
	}
	if sc.Current == 0 {
		return sc, scripts.Version{}, ErrCantGenerate
	}
	ver, err := s.d.Scripts.Version(ctx, scriptID, version)
	return sc, ver, err
}

func (s *Service) loadPrev(ctx context.Context, w access.Who, scriptID, from int64, strict bool) (*store.Generation, error) {
	if from == 0 {
		return nil, nil
	}
	g, err := s.toChange(ctx, from, w.Scope(access.RouterScripts))
	if err == nil && g.ScriptID == scriptID {
		return &g, nil
	}
	if strict {
		if err == nil {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var forbidden *access.ForbiddenError
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.As(err, &forbidden) {
		return nil, err
	}
	return nil, nil
}

func (s *Service) tailnetUp(ctx context.Context) bool {
	return s.d.Tailnet != nil && s.d.Tailnet.Status(ctx).State == tailnet.Running
}

func (s *Service) Form(ctx context.Context, w access.Who, scriptID int64, version int, from int64) (View, error) {
	prev, err := s.loadPrev(ctx, w, scriptID, from, true)
	if err != nil {
		return View{}, err
	}
	if prev != nil {
		version = prev.Version
	}
	sc, ver, err := s.script(ctx, scriptID, version)
	if err != nil {
		return View{}, err
	}
	parsed := params.Parse([]byte(ver.Body))
	f := Form{
		Version: ver.Number, Values: map[string]string{}, From: from,
		Link:   LinkChoice{Mode: LinkCreate},
		Router: RouterChoice{Mode: RouterNew, Port: 22, User: "proxier", Tailnet: s.tailnetUp(ctx)},
	}
	for _, p := range parsed.Params {
		if !p.IsSecret() {
			f.Values[p.Name] = p.Default
		}
	}
	var keep map[string]string
	if prev != nil {
		var plain map[string]string
		if plain, keep, err = s.values(*prev); err != nil {
			return View{}, err
		}
		f.RouterName = prev.RouterName
		for k, v := range plain {
			if _, ok := f.Values[k]; ok {
				f.Values[k] = v
			}
		}
		if prev.LinkID == 0 {
			f.Link.Mode = LinkType
		} else if s.d.Links != nil {
			if l, err := s.d.Links.Link(ctx, prev.LinkID, linkScope(w)); err == nil && l.State != "deleted" {
				f.Link = LinkChoice{Mode: LinkExisting, LinkID: l.ID}
			} else if err != nil && !errors.Is(err, subscriptions.ErrLinkNotFound) {
				return View{}, err
			}
		}
		if prev.RouterID == 0 {
			f.Router.Mode = RouterNone
		} else if s.d.Routers != nil {
			if _, err := s.d.Routers.Router(ctx, prev.RouterID, routerScope(w)); err == nil {
				f.Router = RouterChoice{Mode: RouterExisting, RouterID: prev.RouterID}
			} else if !errors.Is(err, routing.ErrRouterNotFound) {
				return View{}, err
			}
		}
	}
	return s.view(ctx, w, sc, ver, parsed, f, keep)
}

func (s *Service) Check(ctx context.Context, w access.Who, scriptID int64, f Form) (View, error) {
	sc, ver, err := s.script(ctx, scriptID, f.Version)
	if err != nil {
		return View{}, err
	}
	prev, err := s.loadPrev(ctx, w, scriptID, f.From, false)
	if err != nil {
		return View{}, err
	}
	var keep map[string]string
	if prev == nil {
		f.From = 0
	} else if _, keep, err = s.values(*prev); err != nil {
		return View{}, err
	}
	return s.view(ctx, w, sc, ver, params.Parse([]byte(ver.Body)), f, keep)
}

func (s *Service) view(ctx context.Context, w access.Who, sc scripts.Script, ver scripts.Version, parsed params.Script, f Form, keep map[string]string) (View, error) {
	v := View{Script: sc, Parsed: parsed, Form: f, TailnetUp: s.tailnetUp(ctx), who: w}
	if v.Form.Values == nil {
		v.Form.Values = map[string]string{}
	}
	vs, err := s.d.Scripts.Versions(ctx, sc.ID)
	if err != nil {
		return View{}, err
	}
	for _, x := range vs {
		v.Versions = append(v.Versions, x.Number)
	}
	v.HasLinkParam = slices.ContainsFunc(parsed.Params, func(p params.Param) bool { return p.Annotations.Fill == params.FillLink })
	if s.d.Links != nil && v.HasLinkParam {
		if v.Subscriptions, err = s.d.Links.Subscriptions(ctx, linkScope(w)); err != nil {
			return View{}, err
		}
		if v.Links, err = s.d.Links.Links(ctx, linkScope(w)); err != nil {
			return View{}, err
		}
		if !slices.Contains([]string{LinkCreate, LinkExisting, LinkType}, v.Form.Link.Mode) {
			v.Form.Link.Mode = LinkCreate
		}
	} else {
		v.Form.Link = LinkChoice{}
	}
	if s.d.Routers != nil {
		if v.Lists, err = s.d.Routers.Lists(ctx, routerScope(w)); err != nil {
			return View{}, err
		}
		if v.Routers, err = s.d.Routers.Routers(ctx, routerScope(w)); err != nil {
			return View{}, err
		}
		if v.JumpHosts, err = s.d.Routers.JumpHosts(ctx, routerScope(w)); err != nil {
			return View{}, err
		}
		if !slices.Contains([]string{RouterNew, RouterExisting, RouterNone}, v.Form.Router.Mode) {
			v.Form.Router.Mode = RouterNew
		}
	} else {
		v.Form.Router = RouterChoice{}
	}
	if v.keyLine, v.keyFP, err = s.d.SSH.PublicKey(ctx); err != nil {
		return View{}, err
	}
	return v, s.plan(ctx, &v, ver.Number, keep)
}

func (s *Service) plan(ctx context.Context, v *View, version int, keep map[string]string) error {
	f, fe, pl := v.Form, store.FieldErrors{}, Plan{Computed: map[string]string{}}
	v.Locked, v.LockedValues, v.Kept = map[string]string{}, map[string]string{}, map[string]bool{}
	addStep := func(k string, a map[string]any) { pl.Steps = append(pl.Steps, Step{k, a}) }

	routerName := strings.TrimSpace(f.RouterName)
	if f.Router.Mode == RouterExisting {
		if r := find(v.Routers, func(r routing.RegisteredRouter) bool { return r.ID == f.Router.RouterID }); r != nil {
			v.router, routerName = r, r.Name
		} else {
			fe["router.id"] = "generations.err.router"
		}
	}
	v.Form.RouterName = routerName
	if !nameLen(routerName) {
		fe["router_name"] = "generations.err.router_name"
	} else if f.Router.Mode == RouterNew && find(v.Routers, func(r routing.RegisteredRouter) bool { return r.Name == routerName }) != nil {
		fe["router_name"] = "generations.err.router_taken"
	}

	if f.Link.Mode == LinkExisting {
		if find(v.Links, func(l subscriptions.IssuedLink) bool { return l.ID == f.Link.LinkID }) != nil {
			if full, err := s.d.Links.Link(ctx, f.Link.LinkID, linkScope(v.who)); err == nil && full.State != "deleted" {
				v.link = &full
			} else if err != nil && !errors.Is(err, subscriptions.ErrLinkNotFound) {
				return err
			}
		}
		if v.link == nil {
			fe["link.id"] = "generations.err.link"
		}
	}

	values := map[string]string{}
	for _, p := range v.Parsed.Params {
		src, val := lock(p, f), ""
		switch src {
		case "key":
			val, v.LockedValues[p.Name] = v.keyLine, v.keyLine
		case "link":
			val = pendingLink
			if v.link != nil {
				val = v.link.URL
			}
		case "router":
			list, fwd := routing.DefaultAddressList, routing.DefaultForwarder
			if f.Router.Mode == RouterExisting && v.router != nil {
				list, fwd = v.router.AddressList, v.router.Forwarder
			}
			val = list
			if p.Annotations.Fill == params.FillForwarder {
				val = fwd
			}
			v.LockedValues[p.Name] = val
		default:
			posted, ok := f.Values[p.Name]
			val = strings.TrimSpace(posted)
			if p.IsSecret() && val == "" {
				val = p.Default
				if kept, ok := keep[p.Name]; ok {
					val, v.Kept[p.Name] = kept, true
				}
			} else if !ok {
				val = p.Default
			}
			if k := params.Check(p, val); k != "" {
				fe["param."+p.Name] = k
			}
		}
		if src != "" {
			v.Locked[p.Name] = src
		}
		values[p.Name] = val
	}
	pl.Computed, pl.Changed = params.Eval(v.Parsed, values), params.Changed(v.Parsed, values)
	for name, val := range pl.Computed {
		if strings.Contains(val, pendingLink) {
			delete(pl.Computed, name)
		}
	}

	switch f.Link.Mode {
	case LinkCreate:
		name := strings.TrimSpace(f.Link.Name)
		if name == "" {
			name = DefaultLinkName(routerName)
		}
		v.linkNm = name
		if !nameLen(name) {
			fe["link.name"] = "generations.err.link_name"
		}
		if find(v.Links, func(l subscriptions.IssuedLink) bool { return l.Name == name }) != nil {
			fe["link.name"] = "generations.err.link_taken"
		}
		subName := ""
		if sub := find(v.Subscriptions, func(s subscriptions.IssuerSubscription) bool { return s.ID == f.Link.SubscriptionID }); sub != nil {
			v.linkSub, subName = sub, sub.Name
		} else {
			fe["link.subscription"] = "generations.err.link_subscription"
		}
		addStep("generations.sum.create_link", map[string]any{"name": name, "subscription": subName})
	case LinkExisting:
		if v.link != nil {
			addStep("generations.sum.use_link", map[string]any{"name": v.link.Name})
			if v.link.State == "disabled" || v.link.State == "expired" {
				pl.Warnings = append(pl.Warnings, Step{Key: "generations.warn.link_" + v.link.State})
			}
		}
	}

	switch f.Router.Mode {
	case RouterNew:
		rc := v.Form.Router
		if _, ok := v.Parsed.Param(LanNet); ok {
			pl.HostAuto = hostFrom(values[LanNet])
		}
		if pl.Host = strings.TrimSpace(rc.Host); pl.Host == "" {
			pl.Host = pl.HostAuto
		}
		if pl.Host == "" {
			fe["router.host"] = "generations.err.host"
		}
		port := rc.Port
		if port == 0 {
			port = 22
		}
		if port < 1 || port > 65535 {
			fe["router.port"] = "generations.err.port"
		}
		reg, listName, jumpWord := routing.RouterRegistration{Name: routerName, Host: pl.Host, Port: port, User: strings.TrimSpace(rc.User), Tailnet: rc.Tailnet}, "", ""
		if l := find(v.Lists, func(l routing.RegistrarList) bool { return rc.ListID == 0 && l.Default || l.ID == rc.ListID }); l != nil {
			reg.ListID, listName = l.ID, l.Name
		} else {
			fe["router.list"] = "generations.err.list"
		}
		switch rc.Jump {
		case "":
		case JumpOther:
			reg.JumpHost, reg.JumpPort, reg.JumpUser = strings.TrimSpace(rc.JumpHost), rc.JumpPort, strings.TrimSpace(rc.JumpUser)
			if reg.JumpHost == "" {
				fe["router.jump_host"] = "generations.err.jump_host"
			}
			if reg.JumpPort == 0 {
				reg.JumpPort = 22
			}
			jumpWord = reg.JumpHost
			pl.Warnings = append(pl.Warnings, Step{Key: "generations.warn.jump_unpinned"})
		default:
			if j := find(v.JumpHosts, func(j routing.JumpHost) bool { return net.JoinHostPort(j.Host, strconv.Itoa(j.Port)) == rc.Jump }); j == nil {
				fe["router.jump_host"] = "generations.err.jump_host"
			} else {
				reg.JumpHost, reg.JumpPort, reg.JumpUser, reg.Tailnet, jumpWord = j.Host, j.Port, j.User, j.Tailnet, j.Host
				if !j.Pinned {
					pl.Warnings = append(pl.Warnings, Step{Key: "generations.warn.jump_unpinned"})
				}
			}
		}
		v.reg = reg
		key := "generations.sum.register"
		if jumpWord != "" {
			key = "generations.sum.register_jump"
		}
		addStep(key, map[string]any{"name": routerName, "list": listName, "host": pl.Host, "jump": jumpWord})
	case RouterExisting:
		if v.router != nil {
			addStep("generations.sum.use_router", map[string]any{"name": v.router.Name, "list": v.router.AddressList, "forwarder": v.router.Forwarder})
		}
	case RouterNone:
		addStep("generations.sum.not_registered", nil)
	}

	pl.FileName = FileName(v.Script.Slug, routerName, version)
	addStep("generations.sum.write", map[string]any{"file": pl.FileName, "version": version, "n": len(pl.Changed), "names": strings.Join(pl.Changed, ", ")})
	v.values = values
	if len(fe) > 0 {
		pl.Errors = fe
	}
	v.Plan = pl
	return nil
}
