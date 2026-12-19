package events

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

// Own narrows a list to one member's events or jobs (activity: own): those
// whose actor is one of Actors or whose subject is one of Subjects.
type Own struct {
	Actors   []string
	Subjects []Subject
}

func inPlaceholders(n int) string { return "(?" + strings.Repeat(", ?", n-1) + ")" }

// Where is the condition keeping o's rows, for a table whose actor column is
// actorCol and whose subject is subject_type and subject_id. A nil Own keeps every row.
func (o *Own) Where(actorCol string) (string, []any) {
	if o == nil {
		return "1", nil
	}
	var parts []string
	var args []any
	if len(o.Actors) > 0 {
		parts = append(parts, actorCol+" IN "+inPlaceholders(len(o.Actors)))
		for _, a := range o.Actors {
			args = append(args, a)
		}
	}
	if len(o.Subjects) > 0 {
		parts = append(parts, "subject_type || ':' || subject_id IN "+inPlaceholders(len(o.Subjects)))
		for _, s := range o.Subjects {
			args = append(args, s.Type+":"+s.ID)
		}
	}
	if len(parts) == 0 {
		return "(0)", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

// Keeps reports whether o keeps a row of actor and subject.
func (o *Own) Keeps(actor string, subject Subject) bool {
	return o == nil || slices.Contains(o.Actors, actor) || slices.Contains(o.Subjects, subject)
}

// Filter narrows List, for the Activity page.
type Filter struct {
	Module, Type, Actor string
	Subject             Subject
	Own                 *Own      // nil: everyone's
	Since               time.Time // zero: no lower bound
	Before              int64     // id cursor: events older than this id
	Limit               int
}

// List returns events, newest first.
func List(ctx context.Context, q sqlx.QueryerContext, f Filter) ([]Event, error) {
	var where []string
	var args []any
	add := func(cond string, v ...any) { where = append(where, cond); args = append(args, v...) }
	if f.Module != "" {
		add("module = ?", f.Module)
	}
	if f.Type != "" {
		add("type = ?", f.Type)
	}
	if id, ok := ActorMember(f.Actor); ok {
		cond, a := (&Own{Actors: MemberActors(id)}).Where("actor")
		add(cond, a...)
	} else if f.Actor != "" {
		add("actor = ?", f.Actor)
	}
	if f.Subject.Type != "" {
		add("subject_type = ?", f.Subject.Type)
		if f.Subject.ID != "" {
			add("subject_id = ?", f.Subject.ID)
		}
	}
	if !f.Since.IsZero() {
		add("time >= ?", db.At(f.Since))
	}
	if f.Before > 0 {
		add("id < ?", f.Before)
	}
	if f.Own != nil {
		cond, a := f.Own.Where("actor")
		add(cond, a...)
	}
	query := `SELECT ` + eventCols + ` FROM events`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	return selectEvents(ctx, q, "list", query+" ORDER BY id DESC LIMIT ?", append(args, cmp.Or(f.Limit, 50))...)
}
