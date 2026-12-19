package deploy_test

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

func fleet(t *testing.T, n int, v2 func(map[string][]byte)) (*serverstest.Harness, []int64, int) {
	t.Helper()
	h, first := serverstest.NewActive(t)
	ids := []int64{first}
	for i := 1; i < n; i++ {
		ids = append(ids, h.AddServer(fmt.Sprintf("10.77.0.%d", i+1)))
	}
	if v2 == nil {
		v2 = serverstest.ReplaceFile("site/index.html", "</body>", "<!-- v2 --></body>")
	}
	return h, ids, h.PublishVersion(v2, true)
}

func waitRollout(t *testing.T, h *serverstest.Harness, id int64) store.Rollout {
	t.Helper()
	var ro store.Rollout
	h.WaitFor("rollout to finish", func() bool {
		var err error
		ro, err = store.GetRollout(bg, h.App.DB.R, id)
		return err == nil && !ro.FinishedAt.IsZero()
	})
	return ro
}

func rolloutItems(t *testing.T, h *serverstest.Harness, id int64) []store.RolloutItem {
	t.Helper()
	its, err := store.RolloutItems(bg, h.App.DB.R, id)
	if err != nil {
		t.Fatal(err)
	}
	return its
}

func itemStates(its []store.RolloutItem) string {
	s := make([]string, len(its))
	for i, it := range its {
		s[i] = it.State
	}
	return strings.Join(s, " ")
}

func TestRolloutStopsAtFirstFailure(t *testing.T) {
	h, ids, _ := fleet(t, 5, nil)
	h.ProxyAccepts(func(e endpoint.Endpoint) bool { return !strings.HasPrefix(e.Host, "nl-3.") })
	id, err := h.Mod.Deploy.StartRollout(bg, ids, nil, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if ro := waitRollout(t, h, id); ro.State != "stopped" {
		t.Fatalf("rollout %s", ro.State)
	}
	its := rolloutItems(t, h, id)
	if got := itemStates(its); got != "done done failed waiting waiting" || !strings.Contains(its[2].Error, "proxy test") {
		t.Fatalf("items: %s (%q)", got, its[2].Error)
	}
	for i, want := range []int{2, 2, 1, 1, 1} {
		if v := h.Server(ids[i]).TemplateVersion; v != want {
			t.Errorf("nl-%d at v%d, want v%d", i+1, v, want)
		}
	}
	if fin := h.Events("server.rollout_finished"); len(fin) != 1 || fin[0].Payload["state"] != "stopped" ||
		fin[0].Payload["done"] != float64(2) || fin[0].Payload["failed"] != float64(1) || fin[0].Payload["not_started"] != float64(2) {
		t.Fatalf("finished: %+v", fin)
	}
	if n := h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy); n != 3 {
		t.Errorf("%d deploy jobs, want 3", n)
	}
}

func TestRolloutRunsInNameOrder(t *testing.T) {
	h, ids, _ := fleet(t, 3, nil)
	id, err := h.Mod.Deploy.StartRollout(bg, []int64{ids[2], ids[0], ids[1]}, nil, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if ro := waitRollout(t, h, id); ro.State != "done" {
		t.Fatalf("rollout %s", ro.State)
	}
	recorded := map[string]time.Time{}
	for _, e := range h.Events("server.redeployed") {
		recorded[e.Actor] = e.Time.Time
	}
	var prev int64
	for i, it := range rolloutItems(t, h, id) {
		if it.ServerID != ids[i] || it.State != "done" || it.JobID.Int64 <= prev {
			t.Fatalf("item %d: %+v prev=%d", i, it, prev)
		}
		if i > 0 {
			j, err := h.App.Jobs.Job(bg, it.JobID.Int64)
			if err != nil {
				t.Fatal(err)
			}
			if at := recorded[fmt.Sprintf("job:%d", prev)]; at.IsZero() || j.CreatedAt.Before(at) {
				t.Errorf("item %d created before previous finished", i)
			}
		}
		prev = it.JobID.Int64
	}
	if st := h.Events("server.rollout_started"); len(st) != 1 || st[0].Payload["to_version"] != float64(2) {
		t.Errorf("started: %+v", st)
	}
	if fin := h.Events("server.rollout_finished"); len(fin) != 1 || fin[0].Payload["state"] != "done" || fin[0].Payload["done"] != float64(3) {
		t.Errorf("finished: %+v", fin)
	}
}

func TestRolloutNeedsParameters(t *testing.T) {
	const secret = "tok-0123456789-secret"
	h, ids, v2 := fleet(t, 2, all(
		addParam("api_token", true, "    secret: true\n"),
		serverstest.ReplaceFile(".env", "SERVER_DOMAIN=", "API_TOKEN={{ .Params.api_token }}\nSERVER_DOMAIN="),
	))
	if plan, err := h.Mod.Deploy.PlanRollout(bg, ids); err != nil || len(plan) != 2 || plan[0].Name != "nl-1" || plan[0].From != 1 || plan[0].To != v2 || len(plan[0].MissingParams) != 1 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	_, err := h.Mod.Deploy.StartRollout(bg, ids, map[int64]map[string]string{ids[0]: {"api_token": secret}}, "admin")
	var fe deploy.FieldErrors
	if !errors.As(err, &fe) || fe[fmt.Sprintf("server.%d.param.api_token", ids[1])].Key != "servers.err.param_required" {
		t.Fatalf("expected missing param error: %v", err)
	}
	if n, _ := store.ListRollouts(bg, h.App.DB.R, 10); len(n) != 0 {
		t.Fatalf("refused start left %d rollouts", len(n))
	}
	id, err := h.Mod.Deploy.StartRollout(bg, ids, map[int64]map[string]string{
		ids[0]: {"api_token": secret}, ids[1]: {"api_token": secret + "-2"},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if ro := waitRollout(t, h, id); ro.State != "done" {
		t.Fatalf("rollout %s", ro.State)
	}
	for i, it := range rolloutItems(t, h, id) {
		if bytes.Contains(it.ParamsSecret, []byte(secret)) || strings.Contains(it.Params, secret) || len(it.ParamsSecret) == 0 {
			t.Errorf("item %d leaked or unsealed secret", i)
		}
		if got, err := sealed.OpenRolloutParams(h.App.Vault, id, it.Position, it.ParamsSecret); err != nil || got["api_token"] == "" {
			t.Errorf("item %d: %v %v", i, got, err)
		}
		if strings.Contains(h.Log(it.JobID.Int64), secret) {
			t.Errorf("item %d leaked secret into log", i)
		}
	}
	srv := h.Server(ids[0])
	if got, _ := sealed.OpenParams(h.App.Vault, srv.ID, srv.ParamsSecret); got["api_token"] != secret || strings.Contains(srv.Params, secret) {
		t.Fatalf("server params: %v %s", got, srv.Params)
	}
}

func TestStopAndCancelRollout(t *testing.T) {
	t.Run("stop running and idle rollouts", func(t *testing.T) {
		h, ids, _ := fleet(t, 3, nil)
		reached, release := h.VPS.Hold(remote.OpComposeUp)
		id, err := h.Mod.Deploy.StartRollout(bg, ids, nil, "admin")
		if err != nil {
			t.Fatal(err)
		}
		<-reached
		if err := h.Mod.Deploy.StopRollout(bg, id, "admin"); err != nil {
			t.Fatal(err)
		}
		if ro, _ := store.GetRollout(bg, h.App.DB.R, id); ro.State != "cancelled" || !ro.FinishedAt.IsZero() || len(h.Events("server.rollout_finished")) != 0 {
			t.Fatalf("right after Stop: %+v", ro)
		}
		if err := h.Mod.Deploy.StopRollout(bg, id, "admin"); !errors.Is(err, deploy.ErrNotAllowed) {
			t.Errorf("stop twice: %v", err)
		}
		release()
		if ro := waitRollout(t, h, id); ro.State != "cancelled" || itemStates(rolloutItems(t, h, id)) != "done waiting waiting" {
			t.Fatalf("after release: %+v %s", ro, itemStates(rolloutItems(t, h, id)))
		}
		if fin := h.Events("server.rollout_finished"); len(fin) != 1 || fin[0].Payload["state"] != "cancelled" || fin[0].Payload["done"] != float64(1) || fin[0].Payload["not_started"] != float64(2) {
			t.Fatalf("finished: %+v", fin)
		}
		if h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy) != 1 {
			t.Error("started more than 1 deploy job")
		}

		// Idle rollout finishes immediately on StopRollout.
		var other int64
		_ = h.App.DB.Write(bg, func(tx *sqlx.Tx) error {
			other, _ = store.InsertRollout(bg, tx, h.TemplateID, 2, "admin", db.Now())
			return store.InsertRolloutItem(bg, tx, store.RolloutItem{RolloutID: other, Position: 0, ServerID: ids[0], FromVersion: 1, Params: "{}", State: "waiting"})
		})
		if err := h.Mod.Deploy.StopRollout(bg, other, "admin"); err != nil {
			t.Fatal(err)
		}
		if ro, _ := store.GetRollout(bg, h.App.DB.R, other); ro.State != "cancelled" || ro.FinishedAt.IsZero() || len(h.Events("server.rollout_finished")) != 2 {
			t.Fatalf("idle stop: %+v", ro)
		}
	})

	t.Run("cancelled item stops rollout", func(t *testing.T) {
		h, ids, _ := fleet(t, 3, nil)
		reached, release := h.VPS.Hold(remote.OpComposeUp)
		id, _ := h.Mod.Deploy.StartRollout(bg, ids, nil, "admin")
		<-reached
		_ = h.App.Jobs.Cancel(bg, rolloutItems(t, h, id)[0].JobID.Int64, "admin")
		release()
		if ro := waitRollout(t, h, id); ro.State != "stopped" {
			t.Fatalf("rollout %s", ro.State)
		}
		its := rolloutItems(t, h, id)
		if itemStates(its) != "failed waiting waiting" || its[0].Error != "cancelled" || h.Events("server.rollout_finished")[0].Payload["state"] != "stopped" {
			t.Fatalf("items=%s err=%q", itemStates(its), its[0].Error)
		}
	})
}

func TestRolloutSubscriberIsIdempotent(t *testing.T) {
	h, ids, _ := fleet(t, 3, nil)
	h.StopDispatcher()
	id, err := h.Mod.Deploy.StartRollout(bg, ids, nil, "admin")
	if err != nil {
		t.Fatal(err)
	}
	first := rolloutItems(t, h, id)[0].JobID.Int64
	h.WaitFor("first item job", func() bool {
		j, err := h.App.Jobs.Job(bg, first)
		return err == nil && j.State == jobs.Succeeded
	})
	var done events.Event
	for _, e := range h.Events("server.redeployed") {
		if e.Actor == fmt.Sprintf("job:%d", first) {
			done = e
		}
	}
	if done.ID == 0 {
		t.Fatal("missing server.redeployed")
	}
	deliver := func() {
		t.Helper()
		if err := h.App.DB.Write(bg, func(tx *sqlx.Tx) error { return h.Mod.Deploy.Subscriber().Handle(bg, tx, done) }); err != nil {
			t.Fatal(err)
		}
	}
	deliver()
	h.Drain()
	second := rolloutItems(t, h, id)[1].JobID.Int64
	if second == 0 || second == first {
		t.Fatalf("next item not queued: %d", second)
	}
	jobsBefore := h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy)
	deliver()
	deliver()
	if rolloutItems(t, h, id)[1].JobID.Int64 != second || h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy) != jobsBefore || rolloutItems(t, h, id)[2].State != "waiting" {
		t.Fatal("duplicate event delivery mutated rollout")
	}
}

func TestRolloutSkipsCurrentServers(t *testing.T) {
	h, ids, v2 := fleet(t, 3, nil)
	h.MustJobState(apply(t, h, ids[1], deploy.Target{Version: v2}), jobs.Succeeded)
	before := h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy)
	if plan, err := h.Mod.Deploy.PlanRollout(bg, ids); err != nil || plan[0].Skip != "" || plan[1].Skip != "servers.rollout.skip.current" || plan[2].Skip != "" || plan[0].FilesChanged != 1 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	id, err := h.Mod.Deploy.StartRollout(bg, ids, nil, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if ro := waitRollout(t, h, id); ro.State != "done" {
		t.Fatalf("rollout %s", ro.State)
	}
	its := rolloutItems(t, h, id)
	if itemStates(its) != "done skipped done" || its[1].Error != "servers.rollout.skip.current" || h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, deploy.JobDeploy) != before+2 {
		t.Fatalf("items=%s err=%q", itemStates(its), its[1].Error)
	}
	if fin := h.Events("server.rollout_finished"); len(fin) != 1 || fin[0].Payload["skipped"] != float64(1) || fin[0].Payload["done"] != float64(2) {
		t.Errorf("finished: %+v", fin)
	}
}
