package notify_test

import (
	"errors"
	"maps"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
)

const (
	annaChat  = "201"
	borisChat = "202"
	carolChat = "203"
	daveChat  = "204"
)

var (
	subsOwn       = access.Grant{}.With(access.Subscriptions, access.LevelOwn)
	subsManageAll = access.Grant{}.With(access.Subscriptions, access.LevelManageAll)
	subsViewAll   = access.Grant{}.With(access.Subscriptions, access.LevelViewAll)
	serversManage = access.Grant{}.With(access.Servers, access.LevelManage)
)

func link(id string) events.Subject { return events.Subject{Type: "link", ID: id} }

func (e *env) jobAttempt() (jobs.State, int, time.Time) {
	var r struct {
		State    string  `db:"state"`
		Attempt  int     `db:"attempt"`
		RunAfter db.Time `db:"run_after"`
	}
	if err := e.h.DB.R.Get(&r, `SELECT state, attempt, run_after FROM jobs WHERE type = 'platform.notify' ORDER BY id LIMIT 1`); err != nil {
		return "", 0, time.Time{}
	}
	return jobs.State(r.State), r.Attempt, r.RunAfter.Time
}

func TestDeliveryPacingRateLimitAndGrouping(t *testing.T) {
	t.Run("burst pacing, 429 defer, outage + recovery + retry", func(t *testing.T) {
		e := newEnv(t, Options{})
		for i := range 30 {
			id := string(rune('a' + i))
			e.names.rename(id, "srv-"+id)
			e.down(id)
		}
		got := e.sent(30)
		for i, m := range got {
			if (i > 0 && m.At.Sub(got[i-1].At) < time.Second) || !strings.Contains(m.Text, "srv-"+string(rune('a'+i))+" is down") {
				t.Fatalf("msg %d: %+v", i, m)
			}
		}

		e2 := newEnv(t, Options{})
		e2.tg.FailNext(telegram.Failure{Code: 429, Description: "Too Many Requests: retry after 20", RetryAfter: 20})
		e2.down("12")
		e2.h.WaitFor("deferred", func() bool { st, _, _ := e2.jobAttempt(); return st == jobs.Queued && len(e2.tg.Calls()) > 0 })
		if _, _, ra := e2.jobAttempt(); ra.Sub(e2.h.Clock.Now()) != 20*time.Second || len(e2.tg.Sent()) != 0 {
			t.Fatalf("wait=%s sent=%d", ra.Sub(e2.h.Clock.Now()), len(e2.tg.Sent()))
		}
		e2.h.Clock.Advance(20 * time.Second)
		e2.sent(1)
		e2.h.Drain()
		if _, att, _ := e2.jobAttempt(); att != 1 || e2.count(`SELECT count(*) FROM notifications WHERE state = 'sent' AND attempts = 1`) != 1 {
			t.Fatal("deferred attempt counted")
		}

		e3 := newEnv(t, Options{})
		e3.tg.SetDown(true)
		first := e3.down("12")
		e3.settle()
		e3.exhaust()
		e3.sync()
		failed, err := e3.svc.Failed(bg, 1, e3.h.Clock.Now().Add(-time.Hour), 10)
		bad, _ := e3.svc.LatestFailed(bg, 1)
		evs, _ := events.List(bg, e3.h.DB.R, events.Filter{Type: "notification.failed", Limit: 10})
		if err != nil || len(failed) != 1 || failed[0].EventID != first || failed[0].Attempts != 4 || failed[0].LastError == "" || !bad ||
			len(evs) != 1 || evs[0].Subject != (events.Subject{Type: "event", ID: strconv.FormatInt(first, 10)}) ||
			evs[0].Payload["channel"] != "telegram" || e3.count(`SELECT count(*) FROM events WHERE type = 'job.failed'`) != 0 ||
			e3.count(`SELECT count(*) FROM notifications`) != 1 {
			t.Fatalf("outage: failed=%+v evs=%+v", failed, evs)
		}
		e3.tg.SetDown(false)
		e3.names.rename("13", "nl-3")
		e3.down("13")
		if got := e3.sent(1); !strings.Contains(got[0].Text, "nl-3") {
			t.Fatalf("%+v", got)
		}
		e3.h.Drain()
		if bad, _ := e3.svc.LatestFailed(bg, 1); bad {
			t.Fatal("warning not cleared")
		}
		must(t, e3.svc.Retry(bg, 1, failed[0].ID))
		if got := e3.sent(2); !strings.Contains(got[1].Text, "nl-2 is down") {
			t.Fatalf("%+v", got)
		}
		e3.h.Drain()
		if e3.count(`SELECT count(*) FROM notifications WHERE state = 'sent'`) != 2 {
			t.Fatal("retry not marked sent")
		}
	})

	t.Run("grouping merges bursts, sends lone, retries whole group", func(t *testing.T) {
		e := newEnv(t, Options{})
		e.names.rename("13", "de-1")
		e.names.rename("14", "fi-1")
		e.health("12", "blocked")
		e.health("13", "blocked")
		e.health("14", "down")
		e.sync()
		if len(e.tg.Sent()) != 0 {
			t.Fatal("sent inside window")
		}
		e.health("14", "blocked")
		e.settle()
		e.h.Clock.Advance(notify.GroupWindow)
		e.h.Drain()
		var group, lone telegram.Sent
		for _, m := range e.sent(2) {
			if strings.Contains(m.Text, "servers are blocked") {
				group = m
			} else {
				lone = m
			}
		}
		wantGroup := "🟣 <b>3 servers are blocked</b>\nnl-2 is blocked: Because tcp.\nde-1 is blocked: Because tcp.\nfi-1 is blocked: Because tcp."
		if group.Text != wantGroup || group.ButtonURL != "https://proxier.test/servers" ||
			lone.Text != "🟣 <b>fi-1 is down</b>\nBecause tcp." || e.count(`SELECT count(*) FROM notifications WHERE state = 'sent' AND attempts = 1`) != 4 {
			t.Fatalf("group=%+v lone=%+v", group, lone)
		}
		e.health("12", "blocked")
		e.settle()
		e.h.Clock.Advance(notify.GroupWindow)
		e.h.Drain()
		if m := e.sent(3)[2]; !strings.HasPrefix(m.Text, "🟣 <b>nl-2 is blocked</b>") {
			t.Fatalf("%q", m.Text)
		}

		e2 := newEnv(t, Options{})
		e2.names.rename("13", "de-1")
		e2.tg.SetDown(true)
		e2.health("12", "blocked")
		e2.health("13", "blocked")
		e2.settle()
		e2.h.Clock.Advance(notify.GroupWindow)
		for range 4 {
			e2.h.Drain()
			e2.h.Clock.Advance(notify.GroupWindow * 5)
		}
		e2.h.Drain()
		failed, err := e2.svc.Failed(bg, 1, e2.h.Clock.Now().Add(-notify.GroupWindow*100), 10)
		if err != nil || len(failed) != 2 || e2.count(`SELECT count(*) FROM notifications WHERE state = 'failed' AND attempts = 4`) != 2 {
			t.Fatalf("failed=%+v err=%v", failed, err)
		}
		e2.tg.SetDown(false)
		must(t, e2.svc.Retry(bg, 1, failed[1].ID))
		if got := e2.sent(1); !strings.HasPrefix(got[0].Text, "🟣 <b>2 servers are blocked</b>") {
			t.Fatalf("%+v", got)
		}
		e2.h.Drain()
		if e2.count(`SELECT count(*) FROM notifications WHERE state = 'sent'`) != 2 {
			t.Fatal("whole group not marked sent")
		}
	})
}

func TestRecipientsAndRules(t *testing.T) {
	t.Run("audience routing, language, per-recipient groups, isolated failure", func(t *testing.T) {
		e := newEnv(t, Options{})
		anna := e.join("anna", subsOwn, i18n.EN, annaChat)
		e.join("boris", subsManageAll, i18n.EN, borisChat)
		e.join("carol", subsViewAll, i18n.EN, carolChat)
		e.join("dave", serversManage, i18n.RU, daveChat)
		erin := e.join("erin", subsManageAll, i18n.EN, "205")
		must(t, e.svc.SetRule(bg, erin, subsManageAll, "test.link_shared", false))
		e.join("nochat", serversManage, i18n.EN, "")
		e.owners.give(link("5"), anna)
		e.owners.give(link("6"), 1)

		e.fresh()
		e.record("test.link_shared", link("5"), nil)
		e.sync()
		got := map[string]int{}
		for _, m := range e.sent(0) {
			got[m.ChatID]++
		}
		if !maps.Equal(got, map[string]int{chat: 1, annaChat: 1, borisChat: 1}) {
			t.Fatalf("link 5 sent to %v", got)
		}

		e.fresh()
		e.record("test.link_shared", link("6"), nil)
		e.sync()
		if len(e.to(annaChat)) != 0 || len(e.to(chat)) != 1 {
			t.Fatalf("link 6: anna=%+v owner=%+v", e.to(annaChat), e.to(chat))
		}

		e.fresh()
		e.record(auth.SignedInEvent, auth.MemberSubject(anna), map[string]any{"ip": "203.0.113.7", "user_agent": "x", "new_ip": true})
		e.sync()
		if msgs := e.sent(1); len(msgs) != 1 || msgs[0].ChatID != annaChat || !strings.Contains(msgs[0].Text, "203.0.113.7") {
			t.Fatalf("new IP: %+v", msgs)
		}

		e.fresh()
		e.record("member.added", auth.MemberSubject(9), map[string]any{"username": "zoe", "access": "viewer"})
		e.down("12")
		e.sync()
		if len(e.to(chat)) != 2 || !strings.Contains(e.to(chat)[0].Text, "zoe was added") ||
			e.to(chat)[1].Text != "🔴 <b>nl-2 is down</b>\nUnreachable over SSH (timeout)." ||
			len(e.to(daveChat)) != 1 || e.to(daveChat)[0].Text != "🔴 <b>nl-2 недоступен</b>\nНедоступен по SSH (timeout)." ||
			e.to(daveChat)[0].ButtonText != "Открыть в Proxier" || e.count(`SELECT count(*) FROM notifications WHERE state != 'sent'`) != 0 {
			t.Fatalf("owner=%+v dave=%+v", e.to(chat), e.to(daveChat))
		}

		e.fresh()
		e.health("12", "blocked")
		e.health("13", "blocked")
		e.sync()
		e.h.Clock.Advance(notify.GroupWindow)
		e.h.Drain()
		if !strings.Contains(e.to(chat)[0].Text, "2 servers are blocked") || !strings.Contains(e.to(daveChat)[0].Text, "2 сервера заблокированы") {
			t.Fatalf("groups: en=%+v ru=%+v", e.to(chat), e.to(daveChat))
		}

		e.fresh()
		e.tg.Block(daveChat)
		e.down("12")
		e.settle()
		e.exhaust()
		daveID := int64(5) // admin=1, anna=2, boris=3, carol=4, dave=5
		failed, err := e.svc.Failed(bg, daveID, e.h.Clock.Now().Add(-time.Hour), 10)
		mine, _ := e.svc.Failed(bg, 1, e.h.Clock.Now().Add(-time.Hour), 10)
		bad1, _ := e.svc.LatestFailed(bg, 1)
		badD, _ := e.svc.LatestFailed(bg, daveID)
		if err != nil || len(failed) != 1 || failed[0].Attempts != 4 || len(mine) != 0 || bad1 || !badD || len(e.to(chat)) != 1 {
			t.Fatalf("isolated fail: failed=%+v mine=%+v bad1=%v badD=%v", failed, mine, bad1, badD)
		}
		if err := e.svc.Retry(bg, 1, failed[0].ID); err != notify.ErrNotFailed {
			t.Fatalf("foreign retry: %v", err)
		}
		e.tg.Unblock(daveChat)
		must(t, e.svc.Retry(bg, daveID, failed[0].ID))
		e.h.Drain()
		if len(e.to(daveChat)) != 1 || len(e.to(chat)) != 1 {
			t.Fatalf("after retry: dave=%d owner=%d", len(e.to(daveChat)), len(e.to(chat)))
		}
	})

	t.Run("removed member and rule storage/grants", func(t *testing.T) {
		e := newEnv(t, Options{NoJobs: true})
		anna := e.join("anna", serversManage, i18n.EN, annaChat)
		e.down("12")
		e.settle()
		queued := e.count(`SELECT count(*) FROM notifications WHERE member_id = ?`, anna)
		if queued == 0 {
			t.Fatal("nothing queued before removal")
		}
		_, err := e.auth.RemoveMember(bg, 1, anna)
		must(t, err)
		later := e.down("13")
		e.record("test.link_shared", auth.MemberSubject(anna), nil)
		e.settle()
		e.h.Start(e.h.Sys)
		e.exhaust()
		e.settle()
		if len(e.to(annaChat)) != 0 || len(e.to(chat)) < 3 ||
			e.count(`SELECT count(*) FROM notifications WHERE member_id = ? AND state = 'failed'`, anna) != queued ||
			e.count(`SELECT count(*) FROM notifications WHERE member_id = ? AND event_id >= ?`, anna, later) != 0 {
			t.Fatal("removed member received or queued notifications")
		}

		rows := func() int { return e.count(`SELECT count(*) FROM notification_rules WHERE member_id = 1`) }
		changed := func() int {
			return e.count(`SELECT count(*) FROM events WHERE type = 'member.notifications_changed' AND subject_type = 'member' AND subject_id = '1' AND actor = 'member:1' AND json_extract(payload, '$.keys') LIKE 'notifications.%'`)
		}
		must(t, e.svc.SetRule(bg, 1, owner, "test.server_down", true))
		if rows() != 0 || changed() != 0 {
			t.Fatalf("no-op rows=%d events=%d", rows(), changed())
		}
		must(t, e.svc.SetRule(bg, 1, owner, "test.server_down", false))
		must(t, e.svc.SetRule(bg, 1, owner, "test.server_degraded", true))
		if rows() != 2 || changed() != 2 {
			t.Fatalf("non-default rows=%d events=%d", rows(), changed())
		}
		must(t, e.svc.SetRule(bg, 1, owner, "test.server_down", true))
		must(t, e.svc.SetRule(bg, 1, owner, "test.server_degraded", false))
		if rows() != 0 || changed() != 4 {
			t.Fatalf("restored rows=%d events=%d", rows(), changed())
		}
		for _, bad := range []string{"no.such_type", "notification.failed"} {
			if err := e.svc.SetRule(bg, 1, owner, bad, true); !errors.Is(err, notify.ErrUnknownRule) {
				t.Errorf("%s: %v", bad, err)
			}
		}

		sub := e.join("sub", subsOwn, i18n.EN, "")
		must(t, e.svc.SetRule(bg, sub, subsOwn, "test.link_shared", false))
		ownerRules, err := e.svc.Rules(bg, 1, owner)
		must(t, err)
		for _, r := range ownerRules {
			if strings.HasPrefix(r.Type.Name, "notification.") || (r.Type.Name == "test.link_shared" && !r.Enabled) {
				t.Fatalf("unexpected owner rule: %+v", r)
			}
		}
		subRules, err := e.svc.Rules(bg, sub, subsOwn)
		must(t, err)
		got := map[string]bool{}
		for _, r := range subRules {
			got[r.Type.Name] = r.Enabled
		}
		for name, want := range map[string]bool{"test.link_shared": false, "auth.signed_in": true, "auth.password_changed": true} {
			if on, ok := got[name]; !ok || on != want {
				t.Errorf("sub %s: ok=%v on=%v, want %v", name, ok, on, want)
			}
		}
		for _, hidden := range []string{"test.server_down", "member.added", "auth.locked"} {
			if _, ok := got[hidden]; ok {
				t.Errorf("sub has rule for %s", hidden)
			}
		}
		if err := e.svc.SetRule(bg, sub, subsOwn, "test.server_down", false); !errors.Is(err, notify.ErrUnknownRule) {
			t.Fatalf("out-of-reach SetRule: %v", err)
		}
	})
}
