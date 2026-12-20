// Package events records Proxier's append-only activity history and dispatches it to subscribers.
package events

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

const (
	ActorSystem   = "system"
	ActorCLI      = "cli"
	legacyAdmin   = "admin"
	eventCols     = `id, time, module, type, subject_type, subject_id, actor, payload`
	batchSize     = 100
	stallAfter    = 30 * time.Second
	minRetryDelay = time.Second
	maxRetryDelay = time.Minute
)

func MemberActor(id int64) string       { return fmt.Sprintf("member:%d", id) }
func JobActor(id int64) string          { return fmt.Sprintf("job:%d", id) }
func JobID(actor string) (int64, bool)  { return parsePrefixedID(actor, "job:") }
func AgentActor(sessionID int64) string { return fmt.Sprintf("agent:%d", sessionID) }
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
func parsePrefixedID(s, prefix string) (int64, bool) {
	rest, ok := strings.CutPrefix(s, prefix)
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(rest, 10, 64)
	return id, err == nil && id > 0
}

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
func ForModule(mod string, types ...Type) []Type {
	for i := range types {
		types[i].Module = mod
	}
	return types
}
func NotCancelled(p map[string]any) bool     { return !Bool(p, "cancelled") }
func Bool(p map[string]any, key string) bool { b, _ := p[key].(bool); return b }
func Int(p map[string]any, key string) int {
	switch v := p[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

type Event struct {
	ID      int64          `db:"id"`
	Time    db.Time        `db:"time"`
	Module  string         `db:"module"`
	Type    string         `db:"type"`
	Subject Subject        `db:"-"`
	Actor   string         `db:"actor"`
	Payload map[string]any `db:"-"`
}
type Type struct {
	Name, Module, Description, Emoji, GroupHref string
	Notify                                      bool
	NotifyIf                                    func(payload map[string]any) bool
	Variant                                     func(payload map[string]any) string
	Group                                       func(payload map[string]any) string
	Audience                                    Audience
}
type Audience int

const (
	AudienceArea Audience = iota
	AudienceSubject
	AudienceSettings
)

var ErrUnknownType = errors.New("events: unknown event type")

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
	id, err := db.Insert(ctx, tx, `INSERT INTO events (time, module, type, subject_type, subject_id, actor, payload) VALUES (?, ?, ?, ?, ?, ?, ?)`,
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
func After(ctx context.Context, q sqlx.QueryerContext, after int64, limit int) ([]Event, error) {
	return selectEvents(ctx, q, "read", `SELECT `+eventCols+` FROM events WHERE id > ? ORDER BY id LIMIT ?`, after, limit)
}

type Own struct {
	Actors   []string
	Subjects []Subject
}

func (o *Own) Keeps(actor string, subject Subject) bool {
	return o == nil || slices.Contains(o.Actors, actor) || slices.Contains(o.Subjects, subject)
}
func (o *Own) Where(actorCol string) (string, []any) {
	if o == nil {
		return "1", nil
	}
	var parts []string
	var args []any
	addIn := func(expr string, n int) { parts = append(parts, expr+" IN (?"+strings.Repeat(", ?", n-1)+")") }
	if len(o.Actors) > 0 {
		addIn(actorCol, len(o.Actors))
		for _, a := range o.Actors {
			args = append(args, a)
		}
	}
	if len(o.Subjects) > 0 {
		addIn("subject_type || ':' || subject_id", len(o.Subjects))
		for _, s := range o.Subjects {
			args = append(args, s.Type+":"+s.ID)
		}
	}
	if len(parts) == 0 {
		return "(0)", nil
	}
	return "(" + strings.Join(parts, " OR ") + ")", args
}

type Filter struct {
	Module, Type, Actor string
	Subject             Subject
	Own                 *Own
	Since               time.Time
	Before              int64
	Limit               int
}

func List(ctx context.Context, q sqlx.QueryerContext, f Filter) ([]Event, error) {
	var where []string
	var args []any
	add := func(on bool, cond string, v ...any) {
		if on {
			where, args = append(where, cond), append(args, v...)
		}
	}
	add(f.Module != "", "module = ?", f.Module)
	add(f.Type != "", "type = ?", f.Type)
	if id, ok := ActorMember(f.Actor); ok {
		cond, a := (&Own{Actors: MemberActors(id)}).Where("actor")
		add(true, cond, a...)
	} else {
		add(f.Actor != "", "actor = ?", f.Actor)
	}
	add(f.Subject.Type != "", "subject_type = ?", f.Subject.Type)
	add(f.Subject.Type != "" && f.Subject.ID != "", "subject_id = ?", f.Subject.ID)
	add(!f.Since.IsZero(), "time >= ?", db.At(f.Since))
	add(f.Before > 0, "id < ?", f.Before)
	if f.Own != nil {
		cond, a := f.Own.Where("actor")
		add(true, cond, a...)
	}
	query := `SELECT ` + eventCols + ` FROM events`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	limit := f.Limit
	if limit <= 0 {
		limit = 50
	}
	return selectEvents(ctx, q, "list", query+" ORDER BY id DESC LIMIT ?", append(args, limit)...)
}

type Subscriber struct {
	Name   string
	Types  []string
	Handle func(ctx context.Context, tx *sqlx.Tx, e Event) error
}
type Dispatcher struct {
	Poll       func() time.Duration
	Now        func() time.Time
	RetryDelay time.Duration
	d          *db.DB
	log        *slog.Logger
	mu         sync.Mutex
	subs       []Subscriber
	ticks      map[string]time.Time
	begun      bool
}

func NewDispatcher(d *db.DB, log *slog.Logger) *Dispatcher {
	return &Dispatcher{
		Poll: func() time.Duration { return 500 * time.Millisecond }, Now: time.Now, RetryDelay: minRetryDelay,
		d: d, log: log, ticks: map[string]time.Time{},
	}
}
func (d *Dispatcher) Subscribe(s Subscriber) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.begun {
		return errors.New("events: Subscribe after Start")
	}
	if s.Name == "" || s.Handle == nil {
		return errors.New("events: a subscriber needs a name and a handler")
	}
	if slices.ContainsFunc(d.subs, func(o Subscriber) bool { return o.Name == s.Name }) {
		return fmt.Errorf("events: subscriber %q registered twice", s.Name)
	}
	d.subs = append(d.subs, s)
	return nil
}

func (d *Dispatcher) Start(ctx context.Context) error {
	d.mu.Lock()
	d.begun = true
	subs := slices.Clone(d.subs)
	d.mu.Unlock()
	var wg sync.WaitGroup
	for _, s := range subs {
		if err := d.d.Write(ctx, func(tx *sqlx.Tx) error {
			return db.Exec(ctx, tx, `INSERT INTO event_cursors (subscriber, last_event_id, updated_at) VALUES (?, COALESCE((SELECT MAX(id) FROM events), 0), ?) ON CONFLICT (subscriber) DO NOTHING`, s.Name, db.Now())
		}); err != nil {
			if ctx.Err() != nil {
				break
			}
			return err
		}
		wg.Go(func() { d.loop(ctx, s) })
	}
	<-ctx.Done()
	wg.Wait()
	return nil
}

func (d *Dispatcher) loop(ctx context.Context, s Subscriber) {
	var delay time.Duration
	for ctx.Err() == nil {
		d.mu.Lock()
		d.ticks[s.Name] = d.Now()
		d.mu.Unlock()
		n, err := d.step(ctx, s)
		wait := d.Poll()
		if err != nil && ctx.Err() == nil {
			delay = min(cmp.Or(delay*2, d.RetryDelay), maxRetryDelay)
			wait = delay
			d.log.Error("events: subscriber failed", "subscriber", s.Name, "error", err, "retry_in", delay)
			msg := err.Error()
			msg = msg[:min(len(msg), 1000)]
			_ = d.d.Write(context.WithoutCancel(ctx), func(tx *sqlx.Tx) error {
				return db.Exec(ctx, tx, `UPDATE event_cursors SET failing_since = COALESCE(failing_since, ?), last_error = ? WHERE subscriber = ?`, db.Now(), msg, s.Name)
			})
		} else if err == nil {
			delay = 0
			if n == batchSize {
				wait = 0
			}
		}
		if wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
		}
	}
}

func (d *Dispatcher) step(ctx context.Context, s Subscriber) (int, error) {
	cursor, err := db.Get[int64](ctx, d.d.R, `SELECT last_event_id FROM event_cursors WHERE subscriber = ?`, s.Name)
	if err != nil {
		return 0, err
	}
	evs, err := After(ctx, d.d.R, cursor, batchSize)
	if err != nil || len(evs) == 0 {
		return 0, err
	}
	var skipped int64
	advance := func(tx *sqlx.Tx, id int64) error {
		return db.Exec(ctx, tx, `UPDATE event_cursors SET last_event_id = ?, updated_at = ?, failing_since = NULL, last_error = '' WHERE subscriber = ?`, id, db.Now(), s.Name)
	}
	flush := func() error {
		if skipped == 0 {
			return nil
		}
		id := skipped
		skipped = 0
		return d.d.Write(ctx, func(tx *sqlx.Tx) error { return advance(tx, id) })
	}
	for _, e := range evs {
		if s.Types != nil && !slices.Contains(s.Types, e.Type) {
			skipped = e.ID
			continue
		}
		if err := flush(); err != nil {
			return len(evs), err
		}
		if err := d.d.Write(ctx, func(tx *sqlx.Tx) (err error) {
			defer func() {
				if p := recover(); p != nil {
					err = fmt.Errorf("handler panicked: %v", p)
				}
			}()
			if err := s.Handle(ctx, tx, e); err != nil {
				return err
			}
			return advance(tx, e.ID)
		}); err != nil {
			return len(evs), fmt.Errorf("event %d (%s): %w", e.ID, e.Type, err)
		}
	}
	return len(evs), flush()
}

func (d *Dispatcher) Health() error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.begun {
		return nil
	}
	for name, at := range d.ticks {
		if d.Now().Sub(at) > stallAfter {
			return fmt.Errorf("events: subscriber %s stalled", name)
		}
	}
	return nil
}
