package settings_test

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

func TestSettingsStore(t *testing.T) {
	ctx := context.Background()
	d := dbtest.Open(t)
	v, err := vault.New(bytes.Repeat([]byte{7}, vault.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	c := events.NewCatalog()
	st := settings.New(d, v, c)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(c.Declare(settings.ChangedEvent))
	must(st.Register(settings.Section{Name: "demo", Module: "platform", Fields: []settings.Field{
		{Key: "demo.name", Kind: settings.String, Default: "Proxier", MaxLen: 10},
		{Key: "demo.count", Kind: settings.Int, Default: "5", Min: 1, Max: 10},
		{Key: "demo.on", Kind: settings.Bool, Default: "false"},
		{Key: "demo.every", Kind: settings.Duration, Default: "5m0s", Min: int64(time.Minute), Max: int64(time.Hour)},
		{Key: "demo.lang", Kind: settings.Enum, Default: "en", Options: []string{"en", "ru"}},
		{Key: "demo.token", Kind: settings.Secret},
	}}, settings.Section{Name: "general", Module: "platform", Fields: []settings.Field{
		{Key: "general.time_zone", Kind: settings.String, Default: "UTC"},
	}}))
	changes := func() []events.Event { got, err := events.After(ctx, d.R, 0, 100); must(err); return got }
	actor := events.MemberActor(1)

	lv, err := st.Lookup(ctx, "demo.name")
	n, _ := st.GetInt(ctx, "demo.count")
	on, _ := st.GetBool(ctx, "demo.on")
	every, _ := st.GetDuration(ctx, "demo.every")
	if err != nil || lv.Value != "Proxier" || !lv.IsDefault || n != 5 || on || every != 5*time.Minute {
		t.Fatalf("defaults: %+v %d %v %v", lv, n, on, every)
	}
	if _, err := st.Get(ctx, "demo.nope"); !errors.Is(err, settings.ErrUnknownKey) {
		t.Fatalf("unknown key: %v", err)
	}
	if err := st.Set(ctx, actor, "demo", map[string]string{"other.x": "1"}); !errors.Is(err, settings.ErrUnknownKey) {
		t.Fatalf("outside section: %v", err)
	}
	if st.Set(ctx, actor, "nope", nil) == nil {
		t.Fatal("unknown section accepted")
	}

	var fe settings.FieldErrors
	err = st.Set(ctx, actor, "demo", map[string]string{"demo.name": "ok", "demo.count": "11", "demo.lang": "de", "demo.on": "maybe", "demo.every": "90m"})
	if cur, _ := st.Get(ctx, "demo.name"); !errors.As(err, &fe) || len(fe) != 4 || len(changes()) != 0 || cur != "Proxier" {
		t.Fatalf("refusal: err=%v cur=%q changes=%d", err, cur, len(changes()))
	}

	if err := st.Set(ctx, actor, "demo", map[string]string{"demo.name": "Proxier", "demo.count": "5"}); err != nil || len(changes()) != 0 {
		t.Fatalf("default save: %v", err)
	}
	must(st.Set(ctx, actor, "demo", map[string]string{"demo.name": "  Home  ", "demo.count": "07", "demo.on": "on", "demo.every": "90s", "demo.lang": "ru"}))
	must(st.Set(ctx, actor, "demo", map[string]string{"demo.name": "Home", "demo.lang": "ru"}))
	for k, want := range map[string]string{"demo.name": "Home", "demo.count": "7", "demo.on": "true", "demo.every": "1m30s", "demo.lang": "ru"} {
		if got, err := st.Lookup(ctx, k); err != nil || got.Value != want || got.IsDefault {
			t.Errorf("%s = %+v %v, want %q", k, got, err, want)
		}
	}
	if evs := changes(); len(evs) != 1 || evs[0].Subject.String() != "settings:demo" || len(evs[0].Payload["keys"].([]any)) != 5 {
		t.Fatalf("events: %+v", evs)
	}

	must(st.Set(ctx, actor, "demo", map[string]string{"demo.lang": "en"}))
	if got, _ := st.Lookup(ctx, "demo.lang"); !got.IsDefault || dbtest.Count(t, d, `SELECT count(*) FROM settings WHERE key = 'demo.lang'`) != 0 || len(changes()) != 2 {
		t.Fatalf("back to default: %+v", got)
	}

	const tok = "123456:AAH-super-secret-bot-token"
	must(st.Set(ctx, actor, "demo", map[string]string{"demo.token": tok}))
	if got, err := st.Get(ctx, "demo.token"); err != nil || got != tok {
		t.Fatalf("secret Get = %q %v", got, err)
	}
	var raw []byte
	var val *string
	var evPayload string
	_ = d.R.QueryRow(`SELECT secret_value, value FROM settings WHERE key = 'demo.token'`).Scan(&raw, &val)
	_ = d.R.Get(&evPayload, `SELECT payload FROM events ORDER BY id DESC LIMIT 1`)
	if val != nil || len(raw) == 0 || bytes.Contains(raw, []byte(tok)) || bytes.Contains([]byte(evPayload), []byte(tok)) {
		t.Fatal("secret leaked")
	}

	if st.Location(ctx, nil) != time.UTC {
		t.Fatal("default location not UTC")
	}
	must(st.Set(ctx, actor, "general", map[string]string{"general.time_zone": "Europe/Moscow"}))
	if st.Location(ctx, time.UTC).String() != "Europe/Moscow" {
		t.Fatal("location did not follow setting")
	}

	for name, sec := range map[string]settings.Section{
		"duplicate section": {Name: "demo"},
		"key outside":       {Name: "x", Fields: []settings.Field{{Key: "y.a", Kind: settings.String}}},
		"bad default":       {Name: "x", Fields: []settings.Field{{Key: "x.a", Kind: settings.Int, Default: "many"}}},
		"non-canonical":     {Name: "x", Fields: []settings.Field{{Key: "x.a", Kind: settings.Duration, Default: "5m"}}},
		"duplicate key":     {Name: "x", Fields: []settings.Field{{Key: "x.a", Kind: settings.Bool, Default: "false"}, {Key: "x.a", Kind: settings.Bool, Default: "false"}}},
	} {
		if st.Register(sec) == nil {
			t.Errorf("%s registered", name)
		}
	}
	if len(st.Sections()) != 2 {
		t.Fatalf("refused section kept: %v", st.Sections())
	}
}
