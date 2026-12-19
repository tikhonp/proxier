// Package events records Proxier's activity history (docs/events.md). Every
// state change records an event in the same transaction as the change, so
// history and state never disagree. Events are append-only.
package events

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

const (
	ActorSystem = "system"
	ActorCLI    = "cli"
	legacyAdmin = "admin" // actor of everything the one admin did before members: member 1
)

func MemberActor(id int64) string { return fmt.Sprintf("member:%d", id) }

func ActorMember(actor string) (int64, bool) {
	if actor == legacyAdmin {
		return 1, true
	}
	return parsePrefixedID(actor, "member:")
}

func MemberActors(id int64) []string {
	if id == 1 {
		return []string{MemberActor(id), legacyAdmin}
	}
	return []string{MemberActor(id)}
}

func JobActor(id int64) string          { return fmt.Sprintf("job:%d", id) }
func JobID(actor string) (int64, bool)  { return parsePrefixedID(actor, "job:") }
func AgentActor(sessionID int64) string { return fmt.Sprintf("agent:%d", sessionID) }

func parsePrefixedID(s, prefix string) (int64, bool) {
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	return id, err == nil && id > 0
}

// Subject is what an event is about, e.g. {"server", "12"}.
type Subject struct{ Type, ID string }

func IntSubject(typ string, id int64) Subject {
	return Subject{Type: typ, ID: strconv.FormatInt(id, 10)}
}

func (s Subject) Int64() (int64, bool) {
	id, err := strconv.ParseInt(s.ID, 10, 64)
	return id, err == nil
}

func (s Subject) String() string {
	if s.Type == "" {
		return ""
	}
	return s.Type + ":" + s.ID
}

// ForModule stamps Module onto every event type and returns the slice.
func ForModule(mod string, types ...Type) []Type {
	for i := range types {
		types[i].Module = mod
	}
	return types
}

// NotCancelled suppresses notifications for events carrying cancelled=true.
func NotCancelled(p map[string]any) bool { return !Bool(p, "cancelled") }

func Bool(p map[string]any, key string) bool { b, _ := p[key].(bool); return b }

func Int(p map[string]any, key string) int {
	switch v := p[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	default:
		return 0
	}
}

// Event is one recorded fact.
type Event struct {
	ID      int64          `db:"id"`
	Time    db.Time        `db:"time"`
	Module  string         `db:"module"`
	Type    string         `db:"type"`
	Subject Subject        `db:"-"`
	Actor   string         `db:"actor"`
	Payload map[string]any `db:"-"`
}

// Type declares an event type a module records.
type Type struct {
	Name        string
	Module      string
	Notify      bool
	Description string
	NotifyIf    func(payload map[string]any) bool
	Emoji       string
	Variant     func(payload map[string]any) string
	Group       func(payload map[string]any) string
	GroupHref   string
	Audience    Audience
}

// Audience is who may get the notification of an event.
type Audience int

const (
	AudienceArea Audience = iota
	AudienceSubject
	AudienceSettings
)

var ErrUnknownType = errors.New("events: unknown event type")

// Catalog is the set of declared event types.
type Catalog struct {
	mu    sync.RWMutex
	types map[string]Type
}

func NewCatalog() *Catalog { return &Catalog{types: map[string]Type{}} }

func (c *Catalog) Declare(types ...Type) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for _, t := range types {
		switch {
		case t.Module == "":
			errs = append(errs, fmt.Errorf("event type %q has no module", t.Name))
		case !strings.Contains(t.Name, "."):
			errs = append(errs, fmt.Errorf("event type %q must be <prefix>.<what>", t.Name))
		case c.types[t.Name].Name != "":
			errs = append(errs, fmt.Errorf("event type %q declared twice", t.Name))
		default:
			c.types[t.Name] = t
		}
	}
	return errors.Join(errs...)
}

func (c *Catalog) Lookup(name string) (Type, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	t, ok := c.types[name]
	return t, ok
}

func (c *Catalog) Types() []Type {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.SortedFunc(maps.Values(c.types), func(a, b Type) int { return strings.Compare(a.Name, b.Name) })
}

// Record writes e inside tx, the transaction of the change it describes.
func (c *Catalog) Record(ctx context.Context, tx sqlx.ExtContext, e Event) (int64, error) {
	t, ok := c.Lookup(e.Type)
	if !ok {
		return 0, fmt.Errorf("%w: %q", ErrUnknownType, e.Type)
	}
	if e.Actor == "" {
		return 0, fmt.Errorf("events: %s recorded without an actor", e.Type)
	}
	if e.Time.IsZero() {
		e.Time = db.Now()
	}
	payload := []byte("{}")
	if len(e.Payload) > 0 {
		var err error
		if payload, err = json.Marshal(e.Payload); err != nil {
			return 0, fmt.Errorf("events: payload of %s: %w", e.Type, err)
		}
	}
	id, err := db.Insert(ctx, tx, `
		INSERT INTO events (time, module, type, subject_type, subject_id, actor, payload)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		e.Time, t.Module, e.Type, e.Subject.Type, e.Subject.ID, e.Actor, string(payload))
	if err != nil {
		return 0, fmt.Errorf("events: record %s: %w", e.Type, err)
	}
	return id, nil
}

type eventRow struct {
	Event
	SubjectType string `db:"subject_type"`
	SubjectID   string `db:"subject_id"`
	PayloadText string `db:"payload"`
}

const eventCols = `id, time, module, type, subject_type, subject_id, actor, payload`

func selectEvents(ctx context.Context, q sqlx.QueryerContext, op, query string, args ...any) ([]Event, error) {
	rows, err := db.Select[eventRow](ctx, q, query, args...)
	if err != nil {
		return nil, fmt.Errorf("events: %s: %w", op, err)
	}
	out := make([]Event, len(rows))
	for i, r := range rows {
		e := r.Event
		e.Subject = Subject{r.SubjectType, r.SubjectID}
		if err := json.Unmarshal([]byte(r.PayloadText), &e.Payload); err != nil {
			return nil, fmt.Errorf("events: payload of event %d: %w", r.ID, err)
		}
		out[i] = e
	}
	return out, nil
}

// After returns up to limit events with an ID greater than after, oldest first.
func After(ctx context.Context, q sqlx.QueryerContext, after int64, limit int) ([]Event, error) {
	return selectEvents(ctx, q, "read", `SELECT `+eventCols+` FROM events WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
}
