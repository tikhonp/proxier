package auth

import (
	"context"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

// OwnedTable describes one module table whose rows carry an owner_id column.
// Kind is its count key in the module's handed_over event payload; Subject is
// its event subject type ("" when the table has no events of its own).
type OwnedTable struct {
	Table   string
	Kind    string
	Subject string
}

// Ownership implements module.SubjectOwner and the member.removed handover
// subscriber for any module whose owned rows live in tables with id and owner_id.
type Ownership struct {
	DB         *db.DB
	Events     *events.Catalog
	Now        func() time.Time
	Subscriber string
	EventType  string
	Tables     []OwnedTable
}

func (o Ownership) now() db.Time {
	if o.Now != nil {
		return db.At(o.Now())
	}
	return db.Now()
}

// HandOver moves every owned row of from to to and returns per-kind counts.
func (o Ownership) HandOver(ctx context.Context, x sqlx.ExtContext, from, to int64) (map[string]int64, error) {
	out := make(map[string]int64, len(o.Tables))
	for _, t := range o.Tables {
		n, err := db.ExecAffected(ctx, x, `UPDATE `+t.Table+` SET owner_id = ? WHERE owner_id = ?`, to, from)
		if err != nil {
			return nil, err
		}
		out[t.Kind] = n
	}
	return out, nil
}

// HandOverSubscriber reacts to member.removed by moving owned rows to the heir
// and recording EventType when at least one row moved.
func (o Ownership) HandOverSubscriber() events.Subscriber {
	return events.Subscriber{
		Name:  o.Subscriber,
		Types: []string{"member.removed"},
		Handle: func(ctx context.Context, tx *sqlx.Tx, e events.Event) error {
			h, ok := HandoverOf(e)
			if !ok {
				return nil
			}
			moved, err := o.HandOver(ctx, tx, h.Member, h.Heir)
			if err != nil {
				return err
			}
			payload := map[string]any{"from": h.Username, "to": h.HeirUsername}
			var total int64
			for _, t := range o.Tables {
				payload[t.Kind] = moved[t.Kind]
				total += moved[t.Kind]
			}
			if total == 0 {
				return nil
			}
			_, err = o.Events.Record(ctx, tx, events.Event{
				Time: o.now(), Type: o.EventType, Subject: e.Subject, Actor: events.ActorSystem, Payload: payload,
			})
			return err
		},
	}
}

// OwnedSubjects returns the event subjects of every row owned by member.
func (o Ownership) OwnedSubjects(ctx context.Context, member int64) ([]events.Subject, error) {
	var out []events.Subject
	for _, t := range o.Tables {
		if t.Subject == "" {
			continue
		}
		ids, err := db.Select[int64](ctx, o.DB.R, `SELECT id FROM `+t.Table+` WHERE owner_id = ? ORDER BY id`, member)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			out = append(out, events.IntSubject(t.Subject, id))
		}
	}
	return out, nil
}

// Owner returns the member owning s. ok is false for unknown types, unowned
// (owner_id = 0) rows, or deleted rows.
func (o Ownership) Owner(ctx context.Context, s events.Subject) (int64, bool, error) {
	id, err := strconv.ParseInt(s.ID, 10, 64)
	if err != nil {
		return 0, false, nil
	}
	for _, t := range o.Tables {
		if t.Subject == "" || t.Subject != s.Type {
			continue
		}
		owner, ok, err := db.GetOpt[int64](ctx, o.DB.R, `SELECT owner_id FROM `+t.Table+` WHERE id = ?`, id)
		return owner, err == nil && ok && owner != 0, err
	}
	return 0, false, nil
}
