package pages

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// Namer is module.SubjectNamer: it names the subjects of its types.
type Namer interface {
	SubjectTypes() []string
	NameSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error)
}

// subjectNames resolves event and job subjects to a label and link; an unnamed
// subject falls back to "type:id".
type subjectNames struct {
	by  map[string]Namer
	log *slog.Logger
}

func newSubjectNames(log *slog.Logger, namers []Namer) *subjectNames {
	s := &subjectNames{by: map[string]Namer{}, log: log}
	for _, n := range namers {
		for _, t := range n.SubjectTypes() {
			s.by[t] = n
		}
	}
	return s
}

func (s *subjectNames) resolve(ctx context.Context, subs []events.Subject) map[events.Subject]ui.SubjectRef {
	ids := map[string][]string{}
	seen := map[events.Subject]bool{}
	for _, sub := range subs {
		if sub.Type == "" || seen[sub] {
			continue
		}
		seen[sub] = true
		ids[sub.Type] = append(ids[sub.Type], sub.ID)
	}
	out := map[events.Subject]ui.SubjectRef{}
	for _, t := range slices.Sorted(maps.Keys(ids)) {
		var named map[string]ui.SubjectRef
		var err error
		if n, ok := s.by[t]; ok {
			named, err = n.NameSubjects(ctx, t, ids[t])
		} else {
			named, err = s.platform(ctx, t, ids[t])
		}
		if err != nil {
			s.log.Error("pages: naming subjects", "type", t, "error", err)
		}
		for _, id := range ids[t] {
			sub := events.Subject{Type: t, ID: id}
			if ref, ok := named[id]; ok {
				out[sub] = ref
			} else {
				out[sub] = ui.SubjectRef{Label: sub.String()}
			}
		}
	}
	return out
}

func (s *subjectNames) platform(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error) {
	out := make(map[string]ui.SubjectRef, len(ids))
	for _, id := range ids {
		switch typ {
		case "member", "admin": // admin:1 is the subject of events recorded before members
			mid := auth.SubjectMember(events.Subject{Type: typ, ID: id})
			ref := ui.SubjectRef{Label: typ + ":" + id}
			if web.Can(ctx, access.Settings, access.LevelManage) {
				ref.Href = memberHref(mid)
			}
			if name, ok := web.MemberName(ctx, mid); ok {
				ref.Label = name
			}
			out[id] = ref
		case "job":
			out[id] = ui.SubjectRef{Label: "#" + id, Href: "/jobs/" + id}
		case "settings":
			out[id] = ui.SubjectRef{Label: tr(ctx, "settings."+id, id), Href: "/settings/" + id}
		case "schedule":
			out[id] = ui.SubjectRef{Label: id, Href: "/jobs?type=" + id}
		default:
			return nil, fmt.Errorf("no namer for subject type %q", typ)
		}
	}
	return out, nil
}
