// Package settings stores typed, validated module settings with vaulted secrets.
package settings

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

var (
	ChangedEvent  = events.Type{Name: "settings.changed", Module: "platform", Description: "A settings section was changed (the keys, never the values)."}
	ErrUnknownKey = errors.New("settings: unknown key")
)

type Kind string

const (
	String   Kind = "string"
	Int      Kind = "int"
	Bool     Kind = "bool"
	Duration Kind = "duration"
	Enum     Kind = "enum"
	Secret   Kind = "secret"
)

type Field struct {
	Key, Default string
	Kind         Kind
	Options      []string
	Min, Max     int64
	MaxLen       int
	Validate     func(string) error
}
type Section struct {
	Name, Module string
	Fields       []Field
}
type FieldErrors = db.FieldErrors
type Value struct {
	Field     Field
	Value     string
	IsDefault bool
}
type Store struct {
	db       *db.DB
	vault    *vault.Vault
	events   *events.Catalog
	mu       sync.RWMutex
	sections map[string]Section
	fields   map[string]Field
}

func New(d *db.DB, v *vault.Vault, c *events.Catalog) *Store {
	return &Store{db: d, vault: v, events: c, sections: map[string]Section{}, fields: map[string]Field{}}
}

func (s *Store) Register(sections ...Section) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var errs []error
	bad := func(f string, a ...any) { errs = append(errs, fmt.Errorf("settings: "+f, a...)) }
	for _, sec := range sections {
		before := len(errs)
		if sec.Name == "" || strings.Contains(sec.Name, ".") {
			bad("section name %q", sec.Name)
			continue
		}
		if _, dup := s.sections[sec.Name]; dup {
			bad("section %q registered twice", sec.Name)
			continue
		}
		keys := map[string]bool{}
		for _, f := range sec.Fields {
			if !strings.HasPrefix(f.Key, sec.Name+".") {
				bad("key %q is outside section %q", f.Key, sec.Name)
			}
			if _, dup := s.fields[f.Key]; dup || keys[f.Key] {
				bad("key %q registered twice", f.Key)
			}
			keys[f.Key] = true
			if norm, err := f.normalize(f.Default); err != nil {
				bad("default of %s: %w", f.Key, err)
			} else if norm != f.Default {
				bad("default of %s is %q, write it as %q", f.Key, f.Default, norm)
			}
		}
		if len(errs) == before {
			s.sections[sec.Name] = sec
			for _, f := range sec.Fields {
				s.fields[f.Key] = f
			}
		}
	}
	return errors.Join(errs...)
}

func (s *Store) Sections() []Section {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.SortedFunc(maps.Values(s.sections), func(a, b Section) int { return cmp.Compare(a.Name, b.Name) })
}
func (s *Store) Field(key string) (Field, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	f, ok := s.fields[key]
	return f, ok
}
func (s *Store) Lookup(ctx context.Context, key string) (Value, error) {
	f, ok := s.Field(key)
	if !ok {
		return Value{}, fmt.Errorf("%w: %q", ErrUnknownKey, key)
	}
	v, stored, err := s.read(ctx, s.db.R, f)
	return Value{Field: f, Value: v, IsDefault: !stored}, err
}
func (s *Store) read(ctx context.Context, q sqlx.QueryerContext, f Field) (string, bool, error) {
	r, ok, err := db.GetOpt[struct {
		Value  sql.NullString `db:"value"`
		Secret []byte         `db:"secret_value"`
	}](ctx, q, `SELECT value, secret_value FROM settings WHERE key = ?`, f.Key)
	if err != nil {
		return "", false, fmt.Errorf("settings: read %s: %w", f.Key, err)
	}
	if !ok {
		return f.Default, false, nil
	}
	if r.Secret != nil {
		v, err := s.vault.OpenString(r.Secret, "setting:"+f.Key)
		if err != nil {
			return "", false, fmt.Errorf("settings: open %s: %w", f.Key, err)
		}
		return v, true, nil
	}
	return r.Value.String, true, nil
}
func (s *Store) Get(ctx context.Context, key string) (string, error) {
	v, err := s.Lookup(ctx, key)
	return v.Value, err
}
func (s *Store) GetBool(ctx context.Context, key string) (bool, error) {
	v, err := s.Get(ctx, key)
	return v == "true", err
}
func (s *Store) GetInt(ctx context.Context, key string) (int64, error) {
	v, err := s.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	return strconv.ParseInt(v, 10, 64)
}
func (s *Store) GetDuration(ctx context.Context, key string) (time.Duration, error) {
	v, err := s.Get(ctx, key)
	if err != nil {
		return 0, err
	}
	return time.ParseDuration(v)
}
func (s *Store) Location(ctx context.Context, fallback *time.Location) *time.Location {
	if s != nil {
		if name, err := s.Get(ctx, "general.time_zone"); err == nil && name != "" {
			if loc, err := time.LoadLocation(name); err == nil {
				return loc
			}
		}
	}
	return cmp.Or(fallback, time.UTC)
}

func (s *Store) Set(ctx context.Context, actor, section string, values map[string]string) error {
	s.mu.RLock()
	_, ok := s.sections[section]
	s.mu.RUnlock()
	if !ok {
		return fmt.Errorf("settings: unknown section %q", section)
	}
	type change struct {
		f    Field
		norm string
	}
	var changes []change
	fe := FieldErrors{}
	for key, raw := range values {
		f, ok := s.Field(key)
		if !ok || !strings.HasPrefix(key, section+".") {
			return fmt.Errorf("%w: %q in section %q", ErrUnknownKey, key, section)
		}
		if norm, err := f.normalize(raw); err != nil {
			fe[key] = err.Error()
		} else {
			changes = append(changes, change{f, norm})
		}
	}
	if len(fe) > 0 {
		return fe
	}
	slices.SortFunc(changes, func(a, b change) int { return cmp.Compare(a.f.Key, b.f.Key) })
	return s.db.Write(ctx, func(tx *sqlx.Tx) error {
		var changed []string
		for _, c := range changes {
			cur, _, err := s.read(ctx, tx, c.f)
			if err != nil {
				return err
			}
			if cur == c.norm {
				continue
			}
			if err := s.write(ctx, tx, c.f, c.norm); err != nil {
				return err
			}
			changed = append(changed, c.f.Key)
		}
		if len(changed) == 0 {
			return nil
		}
		_, err := s.events.Record(ctx, tx, events.Event{Type: ChangedEvent.Name, Subject: events.Subject{Type: "settings", ID: section}, Actor: actor, Payload: map[string]any{"keys": changed}})
		return err
	})
}

func (s *Store) write(ctx context.Context, tx *sqlx.Tx, f Field, v string) error {
	if v == f.Default {
		return db.Exec(ctx, tx, `DELETE FROM settings WHERE key = ?`, f.Key)
	}
	var value, secret any
	if f.Kind == Secret {
		secret = s.vault.SealString(v, "setting:"+f.Key)
	} else {
		value = v
	}
	if err := db.Exec(ctx, tx, `INSERT INTO settings (key, value, secret_value, updated_at) VALUES (?, ?, ?, ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value, secret_value = excluded.secret_value, updated_at = excluded.updated_at`, f.Key, value, secret, db.Now()); err != nil {
		return fmt.Errorf("settings: write %s: %w", f.Key, err)
	}
	return nil
}

func (f Field) normalize(raw string) (string, error) {
	v := raw
	if f.Kind != Secret {
		v = strings.TrimSpace(raw)
	}
	switch f.Kind {
	case String, Secret:
		if limit := cmp.Or(f.MaxLen, 1000); utf8.RuneCountInString(v) > limit {
			return "", fmt.Errorf("at most %d characters", limit)
		}
		if !utf8.ValidString(v) {
			return "", errors.New("not valid text")
		}
	case Int:
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return "", errors.New("must be a whole number")
		}
		if f.Max > f.Min && (n < f.Min || n > f.Max) {
			return "", fmt.Errorf("must be from %d to %d", f.Min, f.Max)
		}
		v = strconv.FormatInt(n, 10)
	case Bool:
		switch strings.ToLower(v) {
		case "true", "on", "1", "yes":
			v = "true"
		case "false", "off", "0", "no", "":
			v = "false"
		default:
			return "", errors.New("must be on or off")
		}
	case Duration:
		d, err := time.ParseDuration(v)
		if err != nil {
			return "", errors.New("must be a duration such as 5m or 1h30m")
		}
		if f.Max > f.Min && (int64(d) < f.Min || int64(d) > f.Max) {
			return "", fmt.Errorf("must be from %s to %s", time.Duration(f.Min), time.Duration(f.Max))
		}
		v = d.String()
	case Enum:
		if !slices.Contains(f.Options, v) {
			return "", fmt.Errorf("must be one of %s", strings.Join(f.Options, ", "))
		}
	default:
		return "", fmt.Errorf("unknown kind %q", f.Kind)
	}
	if f.Validate != nil {
		return v, f.Validate(v)
	}
	return v, nil
}
