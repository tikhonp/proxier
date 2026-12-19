package pages_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func finishedJob(t *testing.T, s *sitetest.Site, state string, lines int) int64 {
	t.Helper()
	e, err := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{Type: "platform.demo", CreatedBy: "admin", Payload: map[string]any{"seconds": 3}})
	sitetest.Must(t, err)
	now := time.Now().UTC().Format("2006-01-02T15:04:05.000Z")
	s.Exec(`UPDATE jobs SET state = ?, started_at = ?, finished_at = ?, attempt = 1, log_lines = ? WHERE id = ?`, state, now, now, lines, e.ID)
	for i := 1; i <= lines; i++ {
		s.Exec(`INSERT INTO job_log_lines (job_id, seq, time, level, attempt, text) VALUES (?, ?, ?, 'info', 1, ?)`, e.ID, i, now, fmt.Sprintf("line %d", i))
	}
	return e.ID
}

func TestJobStreamResumesFromLastEventID(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	path := fmt.Sprintf("/jobs/%d/stream", finishedJob(t, s, "succeeded", 6))

	full := l.Get(path)
	sitetest.ExpectCode(t, full, 200)
	if !strings.HasPrefix(full.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("Content-Type %s", full.Header().Get("Content-Type"))
	}
	body := full.Body.String()
	sitetest.MustContain(t, body, "line 1<", "line 2<", "line 3<", "line 4<", "line 5<", "line 6<",
		"event: done", "event: info\ndata: redacted · 6 lines\n")

	var ids []string
	for _, ln := range strings.Split(body, "\n") {
		if id, ok := strings.CutPrefix(ln, "id: "); ok {
			ids = append(ids, id)
		}
	}
	got := l.MustGet(path, http.Header{"Last-Event-ID": {ids[2]}})
	sitetest.MustContain(t, got, "line 4<", "line 6<")
	sitetest.MustNotContain(t, got, "line 1<", "line 3<")
	if n := strings.Count(got, "event: line"); n != 3 {
		t.Fatalf("want 3 lines after the third, got %d:\n%s", n, got)
	}
}

func TestJobStreamLineCannotStartAField(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	id := finishedJob(t, s, "succeeded", 1)
	s.Exec(`UPDATE job_log_lines SET text = ? WHERE job_id = ?`, "ok\revent: done\rretry: 1\r\nid: 99", id)
	body := l.MustGet(fmt.Sprintf("/jobs/%d/stream", id))
	sitetest.MustNotContain(t, body, "\r")
	sitetest.MustContain(t, body, "data: event: done", "data: retry: 1", "data: id: 99")
	if strings.Count(body, "\nevent: done\n") != 1 {
		t.Fatalf("a second done event:\n%s", body)
	}
}

func TestJobsCellCounts(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	finishedJob(t, s, "running", 0)
	finishedJob(t, s, "failed", 0)
	sitetest.MustContain(t, l.MustGet("/jobs/cell"), "1 job running", "1 failed")
	sitetest.MustContain(t, l.MustGet("/jobs"), "Demo job")
	cell := l.MustGet("/jobs/cell")
	sitetest.MustContain(t, cell, "1 job running")
	sitetest.MustNotContain(t, cell, "failed")

	time.Sleep(5 * time.Millisecond)
	finishedJob(t, s, "failed", 0)
	sitetest.MustContain(t, l.MustGet("/jobs/cell"), "1 failed")
}

func TestCancelAndRetryActions(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	e, _ := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{Type: "platform.demo", CreatedBy: "admin", Delay: time.Hour})
	jobPath := fmt.Sprintf("/jobs/%d", e.ID)

	sitetest.ExpectCode(t, s.Do(sitetest.Req{Method: "POST", Path: jobPath + "/cancel", Cookies: []*http.Cookie{l.Cookie}, Form: url.Values{}}), 403)
	if j, _ := s.App.Jobs.Job(t.Context(), e.ID); j.State != jobs.Queued {
		t.Fatalf("state %s after a refused cancel", j.State)
	}
	l.MustRedirect(jobPath+"/cancel", nil, jobPath)
	if j, _ := s.App.Jobs.Job(t.Context(), e.ID); j.State != jobs.Cancelled {
		t.Fatalf("state %s", j.State)
	}
	loc := l.MustRedirect(jobPath+"/retry", nil, "/jobs/*")
	if loc == jobPath {
		t.Fatalf("retry returned same job %s", loc)
	}
	sitetest.MustContain(t, l.MustGet(loc), "retry of #")
	sitetest.ExpectCode(t, l.Get("/jobs/9999"), 404)
}

func TestJobPageShowsLogAndLiveStream(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	done := l.MustGet(fmt.Sprintf("/jobs/%d", finishedJob(t, s, "succeeded", 3)))
	sitetest.MustContain(t, done, "line 3", `id="log" class="log" tabindex="0"`, `data-log-expand`)
	sitetest.MustNotContain(t, done, "data-stream", `data-log-follow`)

	liveID := finishedJob(t, s, "running", 2)
	sitetest.MustContain(t, l.MustGet(fmt.Sprintf("/jobs/%d", liveID)), `data-stream="/jobs/`, `data-log-follow checked`, `data-log-expand`)
	sitetest.MustContain(t, l.MustGet(fmt.Sprintf("/jobs/%d/log.txt", liveID)), "line 2")
}

func TestRunDemoJob(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	s.SignIn("").MustRedirect("/jobs/demo", url.Values{"fail": {"1"}}, "/jobs/*")
}

func TestJobsNameTheMemberWhoStartedThem(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l := s.SignIn("")
	s.Exec(`UPDATE members SET username = 'alex' WHERE id = 1`)
	old := finishedJob(t, s, "succeeded", 0)
	e, err := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{Type: "platform.demo", CreatedBy: events.MemberActor(1), Delay: time.Hour})
	sitetest.Must(t, err)
	for _, id := range []int64{old, e.ID} {
		sitetest.MustContain(t, l.MustGet(fmt.Sprintf("/jobs/%d", id)), "started by alex")
	}
	list := l.MustGet("/jobs")
	if strings.Count(list, "alex") < 3 {
		t.Errorf("list missing alex:\n%s", list)
	}
	sitetest.MustNotContain(t, list, "member:1", "admin ·")
}

func TestJobsFilterDisambiguatesDuplicateTypeLabels(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	noop := []jobs.Step{{Name: "run", Run: func(context.Context, *jobs.Run) error { return nil }}}
	for _, mod := range []string{"servers", "routing"} {
		sitetest.Must(t, s.App.Jobs.Register(mod, jobs.Type{Name: mod + ".agent_expire", Queue: jobs.Maintenance, MaxAttempts: 1, Steps: noop}))
	}
	sitetest.Must(t, s.App.I18n.Add("test", i18n.Messages{
		"job.servers.agent_expire": {EN: "Close expired agent sessions", RU: "Закрыть истёкшие сеансы агентов"},
		"job.routing.agent_expire": {EN: "Close expired agent sessions", RU: "Закрыть истёкшие сеансы агентов"},
	}))
	sitetest.MustContain(t, s.SignIn("").MustGet("/jobs"),
		"Servers · Close expired agent sessions", "Routing · Close expired agent sessions")
}
