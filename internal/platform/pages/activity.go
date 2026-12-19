package pages

import (
	"context"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const activityPageSize = 50

type actRow struct {
	Time, Actor, Pre, Post, Plain string
	Subject                       ui.SubjectRef
}

type actDay struct {
	Day  string
	Rows []actRow
}

type activityView struct {
	Days  []actDay
	Chips []ui.Chip
	Form  *ui.FilterForm
	Clear string
	Info  string
	Older string
}

func rangeSince(r string) time.Time {
	switch r {
	case "24h":
		return time.Now().Add(-24 * time.Hour)
	case "7d":
		return time.Now().Add(-7 * 24 * time.Hour)
	case "30d":
		return time.Now().Add(-30 * 24 * time.Hour)
	}
	return time.Time{}
}

// sentinel marks where the subject link goes inside a translated sentence.
const sentinel = "\x00"

func (h *handler) activityPage(c *echo.Context) error {
	ctx := c.Request().Context()
	loc := i18n.From(ctx)
	mod, typ, subj, actor, rng := c.QueryParam("module"), c.QueryParam("type"), c.QueryParam("subject"), c.QueryParam("actor"), c.QueryParam("range")
	if rng != "24h" && rng != "7d" && rng != "30d" {
		rng = ""
	}
	fq := web.NewQuery("module", mod, "type", typ, "subject", subj, "actor", actor, "range", rng)
	filter := events.Filter{Module: mod, Type: typ, Actor: actor, Since: rangeSince(rng), Before: web.QueryID(c, "before"), Limit: activityPageSize + 1}
	if t, id, ok := strings.Cut(subj, ":"); ok {
		filter.Subject = events.Subject{Type: t, ID: id}
	}
	own, err := h.own(ctx)
	if err != nil {
		return err
	}
	filter.Own = own
	list, err := events.List(ctx, h.Query, filter)
	if err != nil {
		return err
	}
	var v activityView
	if len(list) > activityPageSize {
		list = list[:activityPageSize]
		v.Older = fq.With("before", strconv.FormatInt(list[len(list)-1].ID, 10)).Href("/activity")
	}
	subs := make([]events.Subject, len(list))
	for i, e := range list {
		subs[i] = e.Subject
	}
	named := h.names.resolve(ctx, subs)

	var cur *actDay
	for _, e := range list {
		day := loc.Day(e.Time.Time)
		if cur == nil || cur.Day != day {
			v.Days = append(v.Days, actDay{Day: day})
			cur = &v.Days[len(v.Days)-1]
		}
		row := actRow{Time: loc.Clock(e.Time.Time)[:5], Actor: actorLabel(ctx, e.Actor)}
		ref := named[e.Subject]
		args := i18n.PlainArgs(e.Payload)
		args["subject"], args["actor"] = sentinel, row.Actor
		key := "event." + e.Type
		if t, ok := h.Events.Lookup(e.Type); ok && t.Variant != nil && loc.Has(key+"."+t.Variant(e.Payload)) {
			key += "." + t.Variant(e.Payload)
		}
		text := e.Type
		if loc.Has(key) {
			text = loc.T(key, args)
		}
		switch pre, post, ok := strings.Cut(text, sentinel); {
		case ok && e.Subject.Type != "":
			row.Pre, row.Post, row.Subject = pre, post, ref
		case e.Subject.Type != "" && ref.Label != "" && strings.Contains(text, ref.Label):
			pre, post, _ := strings.Cut(text, ref.Label)
			row.Pre, row.Post, row.Subject = pre, post, ref
		case e.Subject.Type != "" && ref.Label != "":
			row.Pre, row.Subject = text+" ", ref
		default:
			row.Plain = strings.ReplaceAll(text, sentinel, ref.Label)
		}
		cur.Rows = append(cur.Rows, row)
	}

	chip := func(key, r string) ui.Chip {
		return ui.Chip{Label: i18n.T(ctx, key), Href: fq.With("range", r).Href("/activity"), On: rng == r}
	}
	v.Chips = []ui.Chip{chip("activity.range.all", ""), chip("activity.range.24h", "24h"), chip("activity.range.7d", "7d"), chip("activity.range.30d", "30d")}

	modOpts := []ui.FilterOption{{Value: "", Label: i18n.T(ctx, "activity.module_all")}}
	typeOpts := []ui.FilterOption{{Value: "", Label: i18n.T(ctx, "activity.type_all")}}
	seen := map[string]bool{}
	for _, t := range h.Events.Types() {
		if !seen[t.Module] {
			seen[t.Module] = true
			modOpts = append(modOpts, ui.FilterOption{Value: t.Module, Label: t.Module})
		}
		typeOpts = append(typeOpts, ui.FilterOption{Value: t.Name, Label: t.Name})
	}
	hidden := map[string]string{}
	for _, k := range []string{"subject", "actor", "range"} {
		if vals := fq[k]; len(vals) > 0 {
			hidden[k] = vals[0]
		}
	}
	v.Form = &ui.FilterForm{Action: "/activity", Hidden: hidden, Apply: i18n.T(ctx, "jobs.filter.apply"), Selects: []ui.FilterSelect{
		{Name: "module", Label: i18n.T(ctx, "activity.module"), Value: mod, Options: modOpts},
		{Name: "type", Label: i18n.T(ctx, "activity.type"), Value: typ, Options: typeOpts},
	}}
	if len(fq) > 0 {
		v.Clear = "/activity"
	}
	v.Info = i18n.N(ctx, "activity.shown", int64(len(list)))
	return web.Render(c, http.StatusOK, activityPage(h.shell(c, i18n.T(ctx, "nav.activity"), "/activity"), v))
}

func actorLabel(ctx context.Context, actor string) string {
	if id, ok := strings.CutPrefix(actor, "job:"); ok {
		return i18n.T(ctx, "activity.actor.job", i18n.Args{"id": id})
	}
	if id, ok := strings.CutPrefix(actor, "agent:"); ok {
		return i18n.T(ctx, "activity.actor.agent", i18n.Args{"id": id})
	}
	return web.ActorName(ctx, actor)
}
