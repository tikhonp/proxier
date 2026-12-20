package subs_test

import (
	"context"
	"errors"
	"slices"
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

var (
	bg                         = context.Background()
	chk, mchk, must, has, fErr = substest.Check, substest.MustCheck, sitetest.Must, sitetest.MustContain, substest.WantFieldErr
)

func en(h *substest.Harness) context.Context {
	return i18n.WithLocalizer(bg, h.App.I18n.Localizer(i18n.EN, h.App.Cfg.TZ))
}
func deliver(t *testing.T, h *substest.Harness, typ, serverID string, at time.Time, payload map[string]any) {
	e := events.Event{ID: 1, Time: db.At(at), Module: "servers", Type: typ, Subject: events.Subject{Type: "server", ID: serverID}, Actor: "job:7", Payload: payload}
	must(t, h.App.DB.Write(bg, func(tx *sqlx.Tx) error { return h.Mod.Subs.Subscriber().Handle(bg, tx, e) }))
}

func TestCreateValidateUpdateAndDelete(t *testing.T) {
	h := substest.New(t)
	svc, id := h.Mod.Subs, h.Subscription("Family", 1, 2)
	s := h.GetSub(id)
	resp, members, err := svc.Preview(en(h), id, access.All, "", false)
	must(t, err)
	ev := h.Events("subscription.created")
	mchk(t, s.Title == "Family" && s.DefaultFormat == "uri-plain" && slices.Equal(s.Formats, []string{"uri-plain", "uri-base64", "mihomo"}) && s.UpdateHours == 12 && !s.Hide.On && strings.Join(s.Hide.States, ",") == "blocked,down" && s.Hide.Grace == 30*time.Minute && !s.AutoAdd &&
		len(members) == 2 && len(resp.Lines) == 2 && strings.HasSuffix(resp.Lines[0], "Netherlands%201") && strings.HasSuffix(resp.Lines[1], "Germany%201") && strings.Contains(resp.Lines[0], substest.Credential(1)) && resp.Headers[0].Value == "base64:RmFtaWx5" &&
		len(ev) == 1 && ev[0].Payload["name"] == "Family" && ev[0].Actor == "member:1" && ev[0].Subject.String() == "subscription:1", "defaults/preview")
	mResp, _, err := svc.Preview(en(h), id, access.All, "mihomo", false)
	must(t, err)
	mMasked, _, err := svc.Preview(en(h), id, access.All, "mihomo", true)
	must(t, err)
	_, _, badFmtErr := svc.Preview(en(h), id, access.All, "sing-box", false)
	chk(t, mResp.ContentType == "text/yaml; charset=utf-8" && strings.HasSuffix(mResp.Headers[3].Value, "Family.yaml") && strings.Contains(string(mResp.Body), "proxies:") && strings.Contains(string(mResp.Body), substest.Credential(1)) &&
		mMasked.ContentType == "text/yaml; charset=utf-8" && strings.Contains(string(mMasked.Body), "uuid: "+output.Masked) && !strings.Contains(string(mMasked.Body), substest.Credential(1)) && !strings.Contains(string(mMasked.Body), substest.Path(1)) &&
		errors.Is(badFmtErr, output.ErrBadFormat), "mihomo preview")
	for name, key := range map[string]string{"   ": "subs.err.name_required", strings.Repeat("я", 61): "subs.err.name_long", "Family": "subs.err.name_taken", " Family ": "subs.err.name_taken"} {
		_, err := svc.Create(bg, 1, name, "", "", "admin")
		fErr(t, err, "name", key)
	}
	for _, n := range []string{strings.Repeat("я", 60), "family"} {
		_, err := svc.Create(bg, 1, n, "", "", "admin")
		must(t, err)
	}
	_, err = svc.Create(bg, 1, "family2", strings.Repeat("t", 61), "", "admin")
	fErr(t, err, "title", "subs.err.title_long")
	friends := h.Subscription("Friends")
	base := subs.Settings{Name: s.Name, Title: s.Title, Description: s.Description, Formats: s.Formats, DefaultFormat: s.DefaultFormat, UpdateHours: s.UpdateHours, HideOn: s.Hide.On, HideStates: s.Hide.States, GraceMinutes: int(s.Hide.Grace / time.Minute), AutoAdd: s.AutoAdd}
	for _, c := range []struct {
		target     int64
		mut        func(*subs.Settings)
		field, key string
	}{
		{friends, func(s *subs.Settings) { s.Name = "Family" }, "name", "subs.err.name_taken"},
		{id, func(s *subs.Settings) { s.Formats = []string{"uri-base64"} }, "default_format", "subs.err.default_not_allowed"},
		{id, func(s *subs.Settings) { s.Formats, s.DefaultFormat = []string{"uri-plain"}, "mihomo" }, "default_format", "subs.err.default_not_allowed"},
		{id, func(s *subs.Settings) { s.Formats = []string{"sing-box"} }, "formats", "subs.err.no_format"},
		{id, func(s *subs.Settings) { s.Formats = nil }, "formats", "subs.err.no_format"},
		{id, func(s *subs.Settings) { s.UpdateHours = 0 }, "update_hours", ""}, {id, func(s *subs.Settings) { s.UpdateHours = 169 }, "update_hours", ""},
		{id, func(s *subs.Settings) { s.GraceMinutes = 10081 }, "grace", ""}, {id, func(s *subs.Settings) { s.GraceMinutes = -1 }, "grace", ""},
		{id, func(s *subs.Settings) { s.HideOn, s.HideStates = true, []string{"paused"} }, "hide_states", ""},
		{id, func(s *subs.Settings) { s.Description = strings.Repeat("d", 1001) }, "description", ""},
	} {
		st := base
		c.mut(&st)
		_, err := svc.Update(bg, c.target, access.All, st, "admin")
		fErr(t, err, c.field, c.key)
	}
	chk(t, h.GetSub(friends).Name == "Friends", "rename persisted")
	mchk(t, h.UpdateSub(id, func(st *subs.Settings) {
		st.Title, st.UpdateHours, st.HideOn, st.GraceMinutes, st.HideStates, st.Formats, st.DefaultFormat = "Семья", 24, true, 45, []string{"down", "blocked", "unknown"}, []string{"uri-base64"}, "uri-base64"
	}), "changed")
	s, ev = h.GetSub(id), h.Events("subscription.updated")
	chk(t, strings.Join(s.Hide.States, ",") == "blocked,down,unknown" && strings.Join(s.Formats, ",") == "uri-base64" && len(ev) == 1 && ev[0].Payload["changes"] == "title, formats, default format, update interval, hide unhealthy, hidden states, grace" && !h.UpdateSub(id, func(*subs.Settings) {}) && len(h.Events("subscription.updated")) == 1, "updated")
	mchk(t, h.UpdateSub(id, func(st *subs.Settings) {
		st.Formats, st.DefaultFormat = []string{"mihomo", "uri-plain"}, "mihomo"
	}), "mihomo default")
	chk(t, strings.Join(h.GetSub(id).Formats, ",") == "uri-plain,mihomo" && h.GetSub(id).DefaultFormat == "mihomo", "mihomo settings")
	h.Advance(time.Hour)
	h.UpdateSub(id, func(st *subs.Settings) { st.AutoAdd = true })
	turnedOn := h.Now
	h.Advance(time.Hour)
	h.UpdateSub(id, func(st *subs.Settings) { st.AutoAdd = true })
	chk(t, h.GetSub(id).AutoAdd && h.GetSub(id).AutoAddSince.Equal(turnedOn), "auto_add_since")
	h.UpdateSub(id, func(st *subs.Settings) { st.AutoAdd = false })
	chk(t, !h.GetSub(id).AutoAdd && h.GetSub(id).AutoAddSince.IsZero(), "auto_add off")
	at := func(d time.Duration) string { return h.Now.Add(-d).UTC().Format("2006-01-02T15:04:05.000Z") }
	h.Exec(`INSERT INTO subs_links (subscription_id, name, state, language, created_at, deleted_at) VALUES (?, 'Mom', 'active', 'ru', ?, NULL)`, id, at(40*24*time.Hour))
	mchk(t, errors.Is(svc.Delete(bg, id, access.All, "admin"), subs.ErrHasLinks), "live link blocks delete")
	h.Exec(`UPDATE subs_links SET state = 'deleted', deleted_at = ? WHERE name = 'Mom'`, at(10*24*time.Hour))
	holders, err := svc.Holders(bg, id, access.All)
	mchk(t, err == nil && len(holders) == 0 && svc.Delete(bg, id, access.All, "admin") == nil, "delete")
	_, err = svc.Get(bg, id, access.All)
	del := h.Events("subscription.deleted")
	chk(t, len(del) == 1 && del[0].Payload["name"] == "Family" && h.Count(`SELECT count(*) FROM subs_links WHERE name = 'Mom' AND subscription_id IS NULL`) == 1 && h.Count(`SELECT count(*) FROM subs_subscription_servers WHERE subscription_id = ?`, id) == 0 && errors.Is(err, subs.ErrNotFound), "post-delete")
}

func TestServersPreviewAndReactions(t *testing.T) {
	h := substest.New(t)
	svc := h.Mod.Subs
	h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
	id := h.Subscription("Family", 1)
	h.Catalog.Drop(3)
	add, err := svc.Addable(bg, id, access.All)
	mchk(t, err == nil && len(add) == 1 && add[0].Name == "de-1" && errors.Is(svc.AddServers(bg, id, access.All, []int64{2, 3}, "admin"), subs.ErrNotServed) && h.SubMembers(id) == "nl-1", "addable")
	h.Catalog.Put(substest.Server(4, "at-1", "🇦🇹", "Austria", 1))
	must(t, svc.AddServers(bg, id, access.All, []int64{2, 4, 1}, "admin"))
	mchk(t, h.SubMembers(id) == "nl-1,at-1,de-1" && h.Events("subscription.servers_changed")[1].Payload["added"] == "at-1, de-1", "add")
	must(t, svc.Move(bg, id, access.All, 2, false, "admin"))
	must(t, svc.SetOrder(bg, id, access.All, []int64{2, 1, 4}, "admin"))
	mchk(t, h.SubMembers(id) == "de-1,nl-1,at-1", "reorder")
	for _, stale := range [][]int64{{2}, {2, 1, 4, 9}, {2, 2, 1}, {1, 2, 3}} {
		chk(t, errors.Is(svc.SetOrder(bg, id, access.All, stale, "admin"), subs.ErrStaleOrder), "stale")
	}
	before := len(h.Events("subscription.servers_changed"))
	must(t, svc.Move(bg, id, access.All, 2, false, "admin"))
	must(t, svc.Move(bg, id, access.All, 4, true, "admin"))
	must(t, svc.SetOrder(bg, id, access.All, []int64{2, 1, 4}, "admin"))
	chk(t, len(h.Events("subscription.servers_changed")) == before && errors.Is(svc.Move(bg, id, access.All, 9, true, "admin"), subs.ErrStaleOrder), "no-op")
	must(t, svc.RemoveServer(bg, id, access.All, 1, "admin"))
	chk(t, h.SubMembers(id) == "de-1,at-1" && h.Events("subscription.servers_changed")[before].Payload["removed"] == "nl-1" && errors.Is(svc.RemoveServer(bg, id, access.All, 1, "admin"), subs.ErrNotFound), "remove")

	h2 := substest.New(t)
	family, me, early := h2.Subscription("Family", 1), h2.Subscription("Me", 1, 2), h2.Now
	h2.Advance(time.Minute)
	h2.UpdateSub(me, func(st *subs.Settings) { st.AutoAdd = true })
	h2.Catalog.Put(substest.Server(3, "nl-2", "🇳🇱", "Netherlands", 2))
	deliver(t, h2, "server.activated", "3", early, nil)
	mchk(t, h2.SubMembers(me) == "nl-1,de-1", "early")
	deliver(t, h2, "server.activated", "3", h2.Now, nil)
	deliver(t, h2, "server.activated", "3", h2.Now, nil)
	h2.Catalog.Put(substest.Server(4, "fi-1", "🇫🇮", "Finland", 1))
	deliver(t, h2, "server.activated", "4", h2.Now, map[string]any{"forced": true})
	deliver(t, h2, "server.activated", "99", h2.Now, nil)
	auto := len(slices.DeleteFunc(h2.Events("subscription.servers_changed"), func(e events.Event) bool { return e.Payload["auto"] != true }))
	mchk(t, h2.SubMembers(me) == "nl-1,de-1,nl-2,fi-1" && h2.SubMembers(family) == "nl-1" && auto == 2, "auto-add")
	h2.Catalog.Drop(1)
	deliver(t, h2, "server.retired", "1", h2.Now, nil)
	before2 := len(h2.Events("subscription.servers_changed"))
	deliver(t, h2, "server.retired", "1", h2.Now, nil)
	retired := len(slices.DeleteFunc(h2.Events("subscription.servers_changed"), func(e events.Event) bool {
		return e.Payload["reason"] != "retired" || e.Payload["removed"] != "nl-1" || e.Actor != "system"
	}))
	chk(t, h2.SubMembers(family) == "" && h2.SubMembers(me) == "de-1,nl-2,fi-1" && retired == 2 && len(h2.Events("subscription.servers_changed")) == before2, "retire")

	h2.Catalog.Put(substest.Server(1, "nl-1", "🇳🇱", "Netherlands", 1))
	id2 := h2.Subscription("HideSub", 1, 2)
	h2.UpdateSub(id2, func(st *subs.Settings) { st.HideOn = true })
	h2.Catalog.SetHealth(2, "blocked", h2.Now.Add(-10*time.Minute))
	prev := func() (output.Response, []subs.Member) {
		r, ms, err := h2.Mod.Subs.Preview(en(h2), id2, access.All, "", true)
		must(t, err)
		return r, ms
	}
	resp, _ := prev()
	h2.Advance(21 * time.Minute)
	resp2, _ := prev()
	mchk(t, len(resp.Lines) == 2 && len(resp.Hidden) == 0 && len(resp2.Lines) == 1 && len(resp2.Hidden) == 1 && resp2.Hidden[0].For == 31*time.Minute, "10m/31m")
	has(t, h2.Login.MustGet("/subscriptions/3"), "de-1 hidden: blocked for 31 min (more than 30 min)")
	h2.Catalog.SetHealth(1, "down", h2.Now.Add(-time.Hour))
	evBefore := len(h2.Events(""))
	resp, _ = prev()
	mchk(t, len(resp.Lines) == 2 && resp.AllHidden && len(h2.Events("")) == evBefore, "all unhealthy")
	has(t, h2.Login.MustGet("/subscriptions/3"), "Every server would be hidden, so all are served")
	h2.Catalog.SetHealth(1, "healthy", h2.Now)
	h2.Catalog.Drop(2)
	resp, members := prev()
	has(t, h2.Login.MustGet("/subscriptions/3"), "not in service", "de-1 is not in service, so it isn&#39;t served")
	h2.Catalog.Drop(1)
	resp2, _ = prev()
	chk(t, len(resp.Lines) == 1 && !strings.Contains(resp.Lines[0], "de-1") && len(members) == 2 && !members[1].InService && members[1].Flag == "" && resp2.Outcome == output.StubEmpty && resp2.Lines[0] == output.StubURI("⚠️ No servers yet"), "dropped")
}
