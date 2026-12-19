package generations

import (
	"context"
	"encoding/json"
	"errors"
	"maps"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

var (
	linkFields   = map[string]string{"name": "link.name", "subscription": "link.subscription"}
	routerFields = map[string]string{
		"name": "router_name", "list": "router.list", "host": "router.host", "port": "router.port", "user": "router.user",
		"jump_host": "router.jump_host", "jump_port": "router.jump_port", "jump_user": "router.jump_user",
	}
)

func merge(fe store.FieldErrors, err error, names map[string]string, fallback string) error {
	var pe map[string]string
	var le subscriptions.FieldErrors
	var re routing.FieldErrors
	if errors.As(err, &le) {
		pe = le
	} else if errors.As(err, &re) {
		pe = re
	} else {
		return err
	}
	for k, v := range pe {
		name := names[k]
		if name == "" {
			name = fallback
		}
		if fe[name] == "" {
			fe[name] = v
		}
	}
	return nil
}

func (s *Service) Generate(ctx context.Context, w access.Who, scriptID int64, f Form, actor string) (int64, error) {
	v, err := s.Check(ctx, w, scriptID, f)
	if err != nil {
		return 0, err
	}
	fe, values := store.FieldErrors{}, maps.Clone(v.values)
	maps.Copy(fe, v.Plan.Errors)
	var gid int64
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now := db.At(s.d.Now())
		if gid, err = store.InsertGeneration(ctx, tx, store.Generation{
			OwnerID: w.Member, ScriptID: scriptID, Version: v.Form.Version, RouterName: v.Form.RouterName,
			FileName: v.Plan.FileName, CreatedAt: now, CreatedBy: actor,
		}); err != nil {
			return err
		}
		row, link, router := store.Generation{ID: gid}, v.link, v.router
		if v.Form.Link.Mode == LinkCreate && v.linkSub != nil {
			l, err := s.d.Links.Issue(ctx, tx, w, v.linkNm, v.linkSub.ID, actor)
			if err := merge(fe, err, linkFields, "link.name"); err != nil {
				return err
			}
			if err == nil {
				link, row.LinkCreated = &l, true
			}
		}
		if v.Form.Router.Mode == RouterNew && v.reg.Host != "" {
			r, err := s.d.Routers.Register(ctx, tx, w, v.reg, actor)
			if err := merge(fe, err, routerFields, "router.host"); err != nil {
				return err
			}
			if err == nil {
				router, row.RouterRegistered = &r, true
			}
		}
		if len(fe) > 0 {
			return fe
		}
		plain, secrets := map[string]string{}, map[string]string{}
		for _, p := range v.Parsed.Params {
			switch lock(p, v.Form) {
			case "link":
				values[p.Name] = link.URL
			case "router":
				if p.Annotations.Fill == params.FillForwarder {
					values[p.Name] = router.Forwarder
				} else {
					values[p.Name] = router.AddressList
				}
			case "key":
				row.KeyFingerprint = v.keyFP
			}
			val := values[p.Name]
			if val != p.Default {
				if _, err := params.Literal(p, val); err != nil {
					fe["param."+p.Name] = err.Error()
				}
			}
			if p.IsSecret() {
				secrets[p.Name] = val
			} else {
				plain[p.Name] = val
			}
		}
		if len(fe) > 0 {
			return fe
		}
		row.Vals, row.Changed = db.JSON[map[string]string]{V: plain}, params.Changed(v.Parsed, values)
		if len(secrets) > 0 {
			sb, _ := json.Marshal(secrets)
			row.Secrets = s.d.Vault.Seal(sb, secretsAAD(gid))
		}
		if link != nil {
			row.LinkID, row.LinkName = link.ID, link.Name
		}
		if router != nil {
			row.RouterID = router.ID
		}
		if err := store.UpdateGeneration(ctx, tx, row); err != nil {
			return err
		}
		_, err := s.d.Events.Record(ctx, tx, events.Event{Time: now, Type: "routerscript.generated", Subject: Subject(gid), Actor: actor, Payload: map[string]any{
			"script": v.Script.Name, "version": v.Form.Version, "router": v.Form.RouterName, "link": row.LinkName,
			"registered": row.RouterRegistered, "link_created": row.LinkCreated,
		}})
		return err
	})
	if err != nil {
		return 0, err
	}
	return gid, nil
}
