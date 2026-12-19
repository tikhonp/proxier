package pages_test

import (
	"context"
	"io/fs"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

// thingModule owns things: member 2 owns thing:5, member 1 thing:6.
type thingModule struct{}

func (thingModule) Name() string      { return "things" }
func (thingModule) Migrations() fs.FS { return nil }
func (thingModule) EventTypes() []events.Type {
	return []events.Type{{Name: "thing.made", Module: "things", Description: "A thing was made."}}
}
func (thingModule) OwnedSubjects(_ context.Context, member int64) ([]events.Subject, error) {
	if id, ok := map[int64]string{2: "5", 1: "6"}[member]; ok {
		return []events.Subject{{Type: "thing", ID: id}}, nil
	}
	return nil, nil
}
func (thingModule) Owner(_ context.Context, s events.Subject) (int64, bool, error) {
	if m, ok := map[string]int64{"thing:5": 2, "thing:6": 1}[s.String()]; ok {
		return m, true, nil
	}
	return 0, false, nil
}

func TestActivityAndJobsAtOwnShowOnlyTheMembers(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{thingModule{}}})
	anna := s.Join("anna", access.Grant{}.With(access.Activity, access.LevelOwn), "")
	sub := func(raw string) events.Subject {
		typ, id, _ := strings.Cut(raw, ":")
		return events.Subject{Type: typ, ID: id}
	}
	rec := func(actor, subject string, id int) {
		record(t, s, "thing.made", sub(subject), actor, map[string]any{"n": id})
	}
	rec("member:2", "server:1", 101)
	rec("system", "thing:5", 102)
	rec("member:1", "thing:6", 103)
	rec("admin", "thing:7", 104)

	enqueue := func(by, subject string) int64 {
		e, err := s.App.Jobs.EnqueueNow(t.Context(), jobs.Request{Type: "platform.demo", CreatedBy: by, Delay: time.Hour, Subject: sub(subject)})
		sitetest.Must(t, err)
		return e.ID
	}
	mine, ofMyThing, notMine := enqueue("member:2", "server:1"), enqueue("system", "thing:5"), enqueue("member:1", "thing:6")

	page := anna.MustGet("/activity")
	sitetest.MustContain(t, page, "server:1", "thing:5")
	sitetest.MustNotContain(t, page, "thing:6", "thing:7")

	jp := anna.MustGet("/jobs")
	sitetest.MustContain(t, jp, `href="/jobs/`+strconv.FormatInt(mine, 10)+`"`, `href="/jobs/`+strconv.FormatInt(ofMyThing, 10)+`"`)
	sitetest.MustNotContain(t, jp, `href="/jobs/`+strconv.FormatInt(notMine, 10)+`"`)
	for _, suf := range []string{"", "/log.txt"} {
		sitetest.ExpectCode(t, anna.Get("/jobs/"+strconv.FormatInt(notMine, 10)+suf), 404)
	}
	anna.MustGet("/jobs/" + strconv.FormatInt(ofMyThing, 10))

	owner := s.SignIn("")
	sitetest.MustContain(t, owner.MustGet("/activity"), "server:1", "thing:5", "thing:6", "thing:7")
	sitetest.MustContain(t, owner.MustGet("/jobs"), `href="/jobs/`+strconv.FormatInt(notMine, 10)+`"`)
}
