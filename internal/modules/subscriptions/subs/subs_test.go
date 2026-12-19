package subs_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var bg = context.Background()

func en(h *substest.Harness) context.Context {
	return i18n.WithLocalizer(bg, h.App.I18n.Localizer(i18n.EN, h.App.Cfg.TZ))
}
func getSub(t *testing.T, h *substest.Harness, id int64) subs.Subscription {
	t.Helper()
	s, err := h.Mod.Subs.Get(bg, id, access.All)
	sitetest.Must(t, err)
	return s
}
func settingsOf(s subs.Subscription) subs.Settings {
	return subs.Settings{
		Name: s.Name, Title: s.Title, Description: s.Description, Formats: s.Formats, DefaultFormat: s.DefaultFormat,
		UpdateHours: s.UpdateHours, HideOn: s.Hide.On, HideStates: s.Hide.States, GraceMinutes: int(s.Hide.Grace / time.Minute), AutoAdd: s.AutoAdd,
	}
}
func deliver(t *testing.T, h *substest.Harness, typ, serverID string, at time.Time, payload map[string]any) {
	t.Helper()
	sub := h.Mod.Subs.Subscriber()
	e := events.Event{ID: 1, Time: db.At(at), Module: "servers", Type: typ, Subject: events.Subject{Type: "server", ID: serverID}, Actor: "job:7", Payload: payload}
	sitetest.Must(t, h.App.DB.Write(bg, func(tx *sqlx.Tx) error { return sub.Handle(bg, tx, e) }))
}

func TestCreateValidateUpdateAndDelete(t *testing.T) {
	t.Run("defaults, names, and preview", func(t *testing.T) {
		h := substest.New(t)
		id := h.Subscription("Family", 1, 2)
		s := getSub(t, h, id)
		substest.MustCheck(t, s.Title == "Family" && s.DefaultFormat == "uri-plain" && len(s.Formats) == 2 && s.UpdateHours == 12 && !s.Hide.On &&
			strings.Join(s.Hide.States, ",") == "blocked,down" && s.Hide.Grace == 30*time.Minute && !s.AutoAdd, "defaults: %+v", s)
		resp, members, err := h.Mod.Subs.Preview(en(h), id, access.All, "", false)
		sitetest.Must(t, err)
		substest.MustCheck(t, len(members) == 2 && len(resp.Lines) == 2 && strings.HasSuffix(resp.Lines[0], "Netherlands%201") &&
			strings.HasSuffix(resp.Lines[1], "Germany%201") && strings.Contains(resp.Lines[0], substest.Credential(1)) && resp.Headers[0].Value == "base64:RmFtaWx5", "preview: %+v", resp)
		ev := h.Events("subscription.created")
		substest.Check(t, len(ev) == 1 && ev[0].Payload["name"] == "Family" && ev[0].Actor == "member:1" && ev[0].Subject.String() == "subscription:1", "created: %+v", ev)
		for name, key := range map[string]string{"   ": "subs.err.name_required", strings.Repeat("я", 61): "subs.err.name_long", "Family": "subs.err.name_taken", " Family ": "subs.err.name_taken"} {
			_, err := h.Mod.Subs.Create(bg, 1, name, "", "", "admin")
			substest.WantFieldErr(t, err, "name", key)
		}
		_, err = h.Mod.Subs.Create(bg, 1, strings.Repeat("я", 60), "", "", "admin")
		sitetest.Must(t, err)
		_, err = h.Mod.Subs.Create(bg, 1, "family", strings.Repeat("t", 61), "", "admin")
		substest.WantFieldErr(t, err, "title", "subs.err.title_long")
		_, err = h.Mod.Subs.Create(bg, 1, "family", "", "", "admin")
		sitetest.Must(t, err)
		friends := h.Subscription("Friends")
		st := settingsOf(getSub(t, h, friends))
		st.Name = "Family"
		_, err = h.Mod.Subs.Update(bg, friends, access.All, st, "admin")
		substest.WantFieldErr(t, err, "name", "subs.err.name_taken")
		substest.Check(t, getSub(t, h, friends).Name == "Friends", "refused rename persisted")
	})

	t.Run("update validation, auto_add_since, and delete", func(t *testing.T) {
		h := substest.New(t)
		id := h.Subscription("Family", 1, 2)
		base := settingsOf(getSub(t, h, id))
		for _, c := range []struct {
			mut        func(*subs.Settings)
			field, key string
		}{
			{func(s *subs.Settings) { s.Formats = []string{"uri-base64"} }, "default_format", "subs.err.default_not_allowed"},
			{func(s *subs.Settings) { s.Formats = nil }, "formats", "subs.err.no_format"},
			{func(s *subs.Settings) { s.UpdateHours = 0 }, "update_hours", ""}, {func(s *subs.Settings) { s.UpdateHours = 169 }, "update_hours", ""},
			{func(s *subs.Settings) { s.GraceMinutes = 10081 }, "grace", ""}, {func(s *subs.Settings) { s.GraceMinutes = -1 }, "grace", ""},
			{func(s *subs.Settings) { s.HideOn, s.HideStates = true, []string{"paused"} }, "hide_states", ""},
			{func(s *subs.Settings) { s.Description = strings.Repeat("d", 1001) }, "description", ""},
		} {
			st := base
			c.mut(&st)
			_, err := h.Mod.Subs.Update(bg, id, access.All, st, "admin")
			substest.WantFieldErr(t, err, c.field, c.key)
		}
		substest.MustCheck(t, h.UpdateSub(id, func(st *subs.Settings) {
			st.Title, st.UpdateHours, st.HideOn, st.GraceMinutes = "Семья", 24, true, 45
			st.HideStates, st.Formats, st.DefaultFormat = []string{"down", "blocked", "unknown"}, []string{"uri-base64"}, "uri-base64"
		}), "expected changed")
		s := getSub(t, h, id)
		substest.Check(t, strings.Join(s.Hide.States, ",") == "blocked,down,unknown" && strings.Join(s.Formats, ",") == "uri-base64", "updated: %+v", s)
		ev := h.Events("subscription.updated")
		substest.Check(t, len(ev) == 1 && ev[0].Payload["changes"] == "title, formats, default format, update interval, hide unhealthy, hidden states, grace", "event: %+v", ev)
		substest.Check(t, !h.UpdateSub(id, func(*subs.Settings) {}) && len(h.Events("subscription.updated")) == 1, "unchanged save recorded")
		h.Advance(time.Hour)
		h.UpdateSub(id, func(st *subs.Settings) { st.AutoAdd = true })
		turnedOn := h.Now
		h.Advance(time.Hour)
		h.UpdateSub(id, func(st *subs.Settings) { st.AutoAdd = true })
		s = getSub(t, h, id)
		substest.Check(t, s.AutoAdd && s.AutoAddSince.Equal(turnedOn), "auto_add_since=%v", s.AutoAddSince)
		h.UpdateSub(id, func(st *subs.Settings) { st.AutoAdd = false })
		s = getSub(t, h, id)
		substest.Check(t, !s.AutoAdd && s.AutoAddSince.IsZero(), "auto_add off")

		at := func(d time.Duration) string { return h.Now.Add(-d).UTC().Format("2006-01-02T15:04:05.000Z") }
		h.Exec(`INSERT INTO subs_links (subscription_id, name, state, language, created_at, deleted_at) VALUES (?, 'Mom', 'active', 'ru', ?, NULL)`, id, at(40*24*time.Hour))
		substest.MustCheck(t, errors.Is(h.Mod.Subs.Delete(bg, id, access.All, "admin"), subs.ErrHasLinks), "live link should block delete")
		h.Exec(`UPDATE subs_links SET state = 'deleted', deleted_at = ? WHERE name = 'Mom'`, at(10*24*time.Hour))
		holders, err := h.Mod.Subs.Holders(bg, id, access.All)
		substest.MustCheck(t, err == nil && len(holders) == 0, "holders: %+v %v", holders, err)
		sitetest.Must(t, h.Mod.Subs.Delete(bg, id, access.All, "admin"))
		del := h.Events("subscription.deleted")
		substest.Check(t, len(del) == 1 && del[0].Payload["name"] == "Family", "deleted: %+v", del)
		substest.Check(t, h.Count(`SELECT count(*) FROM subs_links WHERE name = 'Mom' AND subscription_id IS NULL`) == 1 && h.Count(`SELECT count(*) FROM subs_subscription_servers`) == 0, "post-delete DB")
		_, err = h.Mod.Subs.Get(bg, id, access.All)
		substest.Check(t, errors.Is(err, subs.ErrNotFound), "get after delete: %v", err)
	})
}

func TestServersPreviewAndReactions(t *testing.T) {
	t.Run("add, reorder, remove", func(t *testing.T) {
		h := substest.New(t)
		h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
		id := h.Subscription("Family", 1)
		h.Catalog.Drop(3)
		add, err := h.Mod.Subs.Addable(bg, id, access.All)
		substest.MustCheck(t, err == nil && len(add) == 1 && add[0].Name == "de-1", "addable: %+v %v", add, err)
		substest.MustCheck(t, errors.Is(h.Mod.Subs.AddServers(bg, id, access.All, []int64{2, 3}, "admin"), subs.ErrNotServed) && h.SubMembers(id) == "nl-1", "inactive")
		h.Catalog.Put(substest.Server(4, "at-1", "🇦🇹", "Austria", 1))
		sitetest.Must(t, h.Mod.Subs.AddServers(bg, id, access.All, []int64{2, 4, 1}, "admin"))
		substest.MustCheck(t, h.SubMembers(id) == "nl-1,at-1,de-1" && h.Events("subscription.servers_changed")[1].Payload["added"] == "at-1, de-1", "after add: %s", h.SubMembers(id))
		sitetest.Must(t, h.Mod.Subs.Move(bg, id, access.All, 2, false, "admin"))
		sitetest.Must(t, h.Mod.Subs.SetOrder(bg, id, access.All, []int64{2, 1, 4}, "admin"))
		substest.MustCheck(t, h.SubMembers(id) == "de-1,nl-1,at-1", "after reorder: %s", h.SubMembers(id))
		for _, stale := range [][]int64{{2}, {2, 1, 4, 9}, {2, 2, 1}, {1, 2, 3}} {
			substest.Check(t, errors.Is(h.Mod.Subs.SetOrder(bg, id, access.All, stale, "admin"), subs.ErrStaleOrder), "stale %v accepted", stale)
		}
		before := len(h.Events("subscription.servers_changed"))
		sitetest.Must(t, h.Mod.Subs.Move(bg, id, access.All, 2, false, "admin"))
		sitetest.Must(t, h.Mod.Subs.Move(bg, id, access.All, 4, true, "admin"))
		sitetest.Must(t, h.Mod.Subs.SetOrder(bg, id, access.All, []int64{2, 1, 4}, "admin"))
		substest.Check(t, len(h.Events("subscription.servers_changed")) == before && errors.Is(h.Mod.Subs.Move(bg, id, access.All, 9, true, "admin"), subs.ErrStaleOrder), "no-op move")
		sitetest.Must(t, h.Mod.Subs.RemoveServer(bg, id, access.All, 1, "admin"))
		substest.Check(t, h.SubMembers(id) == "de-1,at-1" && h.Events("subscription.servers_changed")[before].Payload["removed"] == "nl-1" && errors.Is(h.Mod.Subs.RemoveServer(bg, id, access.All, 1, "admin"), subs.ErrNotFound), "remove: %s", h.SubMembers(id))
	})

	t.Run("preview hiding and out of service", func(t *testing.T) {
		h := substest.New(t)
		id := h.Subscription("Family", 1, 2)
		h.UpdateSub(id, func(st *subs.Settings) { st.HideOn = true })
		h.Catalog.SetHealth(2, "blocked", h.Now.Add(-10*time.Minute))
		resp, _, err := h.Mod.Subs.Preview(en(h), id, access.All, "", true)
		substest.MustCheck(t, err == nil && len(resp.Lines) == 2 && len(resp.Hidden) == 0, "10m")
		h.Advance(21 * time.Minute)
		resp, _, err = h.Mod.Subs.Preview(en(h), id, access.All, "", true)
		substest.MustCheck(t, err == nil && len(resp.Lines) == 1 && len(resp.Hidden) == 1 && resp.Hidden[0].For == 31*time.Minute, "31m")
		sitetest.MustContain(t, h.Login.MustGet("/subscriptions/1"), "de-1 hidden: blocked for 31 min (more than 30 min)")
		h.Catalog.SetHealth(1, "down", h.Now.Add(-time.Hour))
		before := len(h.Events(""))
		resp, _, err = h.Mod.Subs.Preview(en(h), id, access.All, "", true)
		substest.MustCheck(t, err == nil && len(resp.Lines) == 2 && resp.AllHidden && len(h.Events("")) == before, "all unhealthy")
		sitetest.MustContain(t, h.Login.MustGet("/subscriptions/1"), "Every server would be hidden, so all are served")
		h.Catalog.SetHealth(1, "healthy", h.Now)
		h.Catalog.Drop(2)
		resp, members, err := h.Mod.Subs.Preview(en(h), id, access.All, "", true)
		substest.MustCheck(t, err == nil && len(resp.Lines) == 1 && !strings.Contains(resp.Lines[0], "de-1") && len(members) == 2 && !members[1].InService && members[1].Flag == "", "out of service")
		sitetest.MustContain(t, h.Login.MustGet("/subscriptions/1"), "not in service", "de-1 is not in service, so it isn&#39;t served")
		h.Catalog.Drop(1)
		resp, _, _ = h.Mod.Subs.Preview(en(h), id, access.All, "", true)
		substest.Check(t, resp.Outcome == output.StubEmpty && resp.Lines[0] == output.StubURI("⚠️ No servers yet"), "all dropped: %s", resp.Outcome)
	})

	t.Run("activation auto-add and retirement removal", func(t *testing.T) {
		h := substest.New(t)
		family, me := h.Subscription("Family", 1), h.Subscription("Me", 1, 2)
		early := h.Now
		h.Advance(time.Minute)
		h.UpdateSub(me, func(st *subs.Settings) { st.AutoAdd = true })
		h.Catalog.Put(substest.Server(3, "nl-2", "🇳🇱", "Netherlands", 2))
		deliver(t, h, "server.activated", "3", early, nil)
		substest.MustCheck(t, h.SubMembers(me) == "nl-1,de-1", "early joined: %s", h.SubMembers(me))
		deliver(t, h, "server.activated", "3", h.Now, nil)
		deliver(t, h, "server.activated", "3", h.Now, nil)
		h.Catalog.Put(substest.Server(4, "fi-1", "🇫🇮", "Finland", 1))
		deliver(t, h, "server.activated", "4", h.Now, map[string]any{"forced": true})
		deliver(t, h, "server.activated", "99", h.Now, nil)
		auto := 0
		for _, e := range h.Events("subscription.servers_changed") {
			if e.Payload["auto"] == true {
				auto++
			}
		}
		substest.MustCheck(t, h.SubMembers(me) == "nl-1,de-1,nl-2,fi-1" && h.SubMembers(family) == "nl-1" && auto == 2, "auto-add")

		h.Catalog.Drop(1)
		deliver(t, h, "server.retired", "1", h.Now, nil)
		before := len(h.Events("subscription.servers_changed"))
		deliver(t, h, "server.retired", "1", h.Now, nil)
		retired := 0
		for _, e := range h.Events("subscription.servers_changed") {
			if e.Payload["reason"] == "retired" && e.Payload["removed"] == "nl-1" && e.Actor == "system" {
				retired++
			}
		}
		substest.Check(t, h.SubMembers(family) == "" && h.SubMembers(me) == "de-1,nl-2,fi-1" && retired == 2 && len(h.Events("subscription.servers_changed")) == before, "retire")
	})
}
