package subscriptions

import (
	"context"
	"errors"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/platform/access"
)

type FieldErrors = store.FieldErrors

var ErrLinkNotFound = errors.New("subscriptions: no such link")

type IssuerSubscription struct {
	ID      int64
	Name    string
	Servers int
}

type IssuedLink struct {
	ID                             int64
	Name, Subscription, State, URL string
}

type LinkIssuer interface {
	Subscriptions(ctx context.Context, scope access.Scope) ([]IssuerSubscription, error)
	Links(ctx context.Context, scope access.Scope) ([]IssuedLink, error)
	Link(ctx context.Context, id int64, scope access.Scope) (IssuedLink, error)
	Issue(ctx context.Context, tx *sqlx.Tx, w access.Who, name string, subscriptionID int64, actor string) (IssuedLink, error)
}

func (m *Module) LinkIssuer() LinkIssuer { return issuer{m} }

type issuer struct{ m *Module }

func (i issuer) Subscriptions(ctx context.Context, scope access.Scope) ([]IssuerSubscription, error) {
	rows, err := store.ListSubSummaries(ctx, i.m.deps.DB.R, scope)
	out := make([]IssuerSubscription, len(rows))
	for j, r := range rows {
		out[j] = IssuerSubscription{ID: r.ID, Name: r.Name, Servers: r.Servers}
	}
	return out, err
}

func (i issuer) Links(ctx context.Context, scope access.Scope) ([]IssuedLink, error) {
	rows, err := store.LiveLinkSummaries(ctx, i.m.deps.DB.R, scope)
	now := i.m.Now()
	out := make([]IssuedLink, len(rows))
	for j, r := range rows {
		out[j] = IssuedLink{ID: r.ID, Name: r.Name, Subscription: r.Subscription, State: links.Link{State: r.State, Expires: r.ExpiresAt.Time}.Status(now)}
	}
	return out, err
}

func (i issuer) Link(ctx context.Context, id int64, scope access.Scope) (IssuedLink, error) {
	l, err := i.m.Links.Get(ctx, id, scope)
	if errors.Is(err, links.ErrNotFound) {
		return IssuedLink{}, ErrLinkNotFound
	}
	if err != nil {
		return IssuedLink{}, err
	}
	out := IssuedLink{ID: l.ID, Name: l.Name, State: l.Status(i.m.Now())}
	if l.SubscriptionID != 0 {
		if sub, err := store.GetSubscription(ctx, i.m.deps.DB.R, l.SubscriptionID, access.All); err == nil {
			out.Subscription = sub.Name
		} else if !errors.Is(err, store.ErrNotFound) {
			return IssuedLink{}, err
		}
	}
	if l.State != "deleted" {
		token, err := i.m.Links.Token(ctx, id, scope)
		if err != nil {
			return IssuedLink{}, err
		}
		out.URL = i.m.Links.URL(token)
	}
	return out, nil
}

func (i issuer) Issue(ctx context.Context, tx *sqlx.Tx, w access.Who, name string, subscriptionID int64, actor string) (IssuedLink, error) {
	id, token, err := i.m.Links.CreateTx(ctx, tx, w, links.New{Name: name, SubscriptionID: subscriptionID, Lang: i.m.Links.DefaultLang(ctx)}, actor)
	if err != nil {
		return IssuedLink{}, err
	}
	sub, err := store.GetSubscription(ctx, tx, subscriptionID, access.All)
	return IssuedLink{ID: id, Name: strings.TrimSpace(name), Subscription: sub.Name, State: "active", URL: i.m.Links.URL(token)}, err
}
