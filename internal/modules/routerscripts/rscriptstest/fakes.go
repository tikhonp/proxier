package rscriptstest

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
)

const FakeKeyCommands = `/user ssh-keys add user=proxier key="ssh-ed25519 AAAAfake proxier"`

var (
	fakeSubs  = []subscriptions.IssuerSubscription{{ID: 1, Name: "Family", Servers: 3}, {ID: 2, Name: "Me", Servers: 4}}
	fakeLists = []routing.RegistrarList{{ID: 1, Name: "Main", Default: true}, {ID: 2, Name: "Kids"}}
)

func fakeURL(name string) string {
	sum := sha256.Sum256([]byte(name))
	return "https://proxier.test/s/" + hex.EncodeToString(sum[:8])
}

type FakeLinks struct {
	mu    sync.Mutex
	links []subscriptions.IssuedLink
}

func (f *FakeLinks) Subscriptions(context.Context, access.Scope) ([]subscriptions.IssuerSubscription, error) {
	return slices.Clone(fakeSubs), nil
}

func (f *FakeLinks) Links(context.Context, access.Scope) ([]subscriptions.IssuedLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []subscriptions.IssuedLink
	for _, l := range f.links {
		if l.State != "deleted" {
			l.URL = ""
			out = append(out, l)
		}
	}
	slices.SortFunc(out, func(a, b subscriptions.IssuedLink) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func (f *FakeLinks) Link(_ context.Context, id int64, _ access.Scope) (subscriptions.IssuedLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l subscriptions.IssuedLink) bool { return l.ID == id }); i >= 0 {
		l := f.links[i]
		if l.State == "deleted" {
			l.URL = ""
		}
		return l, nil
	}
	return subscriptions.IssuedLink{}, subscriptions.ErrLinkNotFound
}

func (f *FakeLinks) Issue(_ context.Context, _ *sqlx.Tx, _ access.Who, name string, subID int64, _ string) (subscriptions.IssuedLink, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name, fe, sub := strings.TrimSpace(name), subscriptions.FieldErrors{}, ""
	if slices.ContainsFunc(f.links, func(l subscriptions.IssuedLink) bool { return l.Name == name && l.State != "deleted" }) {
		fe["name"] = "links.err.name_taken"
	}
	if i := slices.IndexFunc(fakeSubs, func(s subscriptions.IssuerSubscription) bool { return s.ID == subID }); i >= 0 {
		sub = fakeSubs[i].Name
	} else {
		fe["subscription"] = "links.err.subscription"
	}
	if len(fe) > 0 {
		return subscriptions.IssuedLink{}, fe
	}
	l := subscriptions.IssuedLink{ID: int64(len(f.links) + 1), Name: name, Subscription: sub, State: "active", URL: fakeURL(name)}
	f.links = append(f.links, l)
	return l, nil
}

func (f *FakeLinks) Add(name, sub, state string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	l := subscriptions.IssuedLink{ID: int64(len(f.links) + 1), Name: name, Subscription: sub, State: state, URL: fakeURL(name)}
	f.links = append(f.links, l)
	return l.ID
}

func (f *FakeLinks) Delete(id int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.links, func(l subscriptions.IssuedLink) bool { return l.ID == id }); i >= 0 {
		f.links[i].State = "deleted"
	}
}

type FakeRouters struct {
	mu      sync.Mutex
	routers []routing.RegisteredRouter
	Jumps   []routing.JumpHost
	Now     func() time.Time
}

func (f *FakeRouters) Lists(context.Context, access.Scope) ([]routing.RegistrarList, error) {
	return slices.Clone(fakeLists), nil
}

func (f *FakeRouters) JumpHosts(context.Context, access.Scope) ([]routing.JumpHost, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.Jumps), nil
}

func (f *FakeRouters) Routers(context.Context, access.Scope) ([]routing.RegisteredRouter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []routing.RegisteredRouter
	for _, r := range f.routers {
		if r.State != "removing" && r.State != "removed" {
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b routing.RegisteredRouter) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

func (f *FakeRouters) Router(_ context.Context, id int64, _ access.Scope) (routing.RegisteredRouter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.routers, func(r routing.RegisteredRouter) bool { return r.ID == id && r.State != "removed" }); i >= 0 {
		return f.routers[i], nil
	}
	return routing.RegisteredRouter{}, routing.ErrRouterNotFound
}

func (f *FakeRouters) Register(_ context.Context, _ *sqlx.Tx, _ access.Who, r routing.RouterRegistration, _ string) (routing.RegisteredRouter, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fe, name, list := routing.FieldErrors{}, strings.TrimSpace(r.Name), ""
	if slices.ContainsFunc(f.routers, func(x routing.RegisteredRouter) bool { return x.Name == name && x.State != "removed" }) {
		fe["name"] = "routers.err.name_taken"
	}
	if r.Host == "" || strings.ContainsAny(r.Host, "/: ") {
		fe["host"] = "routers.err.host"
	}
	if i := slices.IndexFunc(fakeLists, func(l routing.RegistrarList) bool { return l.ID == r.ListID || r.ListID == 0 && l.Default }); i >= 0 {
		list = fakeLists[i].Name
	} else {
		fe["list"] = "routers.err.list"
	}
	if len(fe) > 0 {
		return routing.RegisteredRouter{}, fe
	}
	port := 22
	if r.Port > 0 {
		port = r.Port
	}
	rt := routing.RegisteredRouter{
		ID: int64(len(f.routers) + 1), Name: name, List: list, State: "awaiting", AwaitingUntil: f.Now().Add(7 * 24 * time.Hour),
		Host: r.Host + ":" + strconv.Itoa(port), AddressList: routing.DefaultAddressList, Forwarder: routing.DefaultForwarder, KeyCommands: FakeKeyCommands,
	}
	if r.JumpHost != "" {
		rt.Jump = r.JumpHost + ":" + strconv.Itoa(r.JumpPort)
	}
	f.routers = append(f.routers, rt)
	return rt, nil
}

func (f *FakeRouters) Update(id int64, fn func(*routing.RegisteredRouter)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if i := slices.IndexFunc(f.routers, func(r routing.RegisteredRouter) bool { return r.ID == id }); i >= 0 {
		fn(&f.routers[i])
	}
}

func (f *FakeRouters) SetState(id int64, state string, connected time.Time) {
	f.Update(id, func(r *routing.RegisteredRouter) { r.State, r.ConnectedAt = state, connected })
}
