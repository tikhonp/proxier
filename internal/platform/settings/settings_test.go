package settings_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

func TestSettingsStore(t *testing.T) {
	ctx, d := context.Background(), dbtest.Open(t)
	check := func(ok bool, msg string, args ...any) {
		t.Helper()
		if !ok {
			t.Fatalf(msg, args...)
		}
	}
	v, err := vault.New(bytes.Repeat([]byte{7}, vault.KeySize))
	check(err == nil, "vault: %v", err)
	c := events.NewCatalog()
	st := settings.New(d, v, c)
	check(c.Declare(settings.ChangedEvent) == nil, "declare")
	check(st.Register(settings.Section{Name: "demo", Module: "platform", Fields: []settings.Field{
		{Key: "demo.name", Kind: settings.String, Default: "Proxier", MaxLen: 10},
		{Key: "demo.count", Kind: settings.Int, Default: "5", Min: 1, Max: 10},
		{Key: "demo.on", Kind: settings.Bool, Default: "false"},
		{Key: "demo.every", Kind: settings.Duration, Default: "5m0s", Min: int64(time.Minute), Max: int64(time.Hour)},
		{Key: "demo.lang", Kind: settings.Enum, Default: "en", Options: []string{"en", "ru"}},
		{Key: "demo.token", Kind: settings.Secret},
	}}, settings.Section{Name: "general", Module: "platform", Fields: []settings.Field{
		{Key: "general.time_zone", Kind: settings.String, Default: "UTC"},
	}}) == nil, "register")
	changes := func() []events.Event {
		got, err := events.After(ctx, d.R, 0, 100)
		check(err == nil, "%v", err)
		return got
	}
	actor := events.MemberActor(1)

	lv, err := st.Lookup(ctx, "demo.name")
	n, _ := st.GetInt(ctx, "demo.count")
	on, _ := st.GetBool(ctx, "demo.on")
	every, _ := st.GetDuration(ctx, "demo.every")
	_, unkErr := st.Get(ctx, "demo.nope")
	check(err == nil && lv.Value == "Proxier" && lv.IsDefault && n == 5 && !on && every == 5*time.Minute &&
		errors.Is(unkErr, settings.ErrUnknownKey) && errors.Is(st.Set(ctx, actor, "demo", map[string]string{"other.x": "1"}), settings.ErrUnknownKey) &&
		st.Set(ctx, actor, "nope", nil) != nil, "defaults/unknown")

	var fe settings.FieldErrors
	err = st.Set(ctx, actor, "demo", map[string]string{"demo.name": "ok", "demo.count": "11", "demo.lang": "de", "demo.on": "maybe", "demo.every": "90m"})
	cur, _ := st.Get(ctx, "demo.name")
	check(errors.As(err, &fe) && len(fe) == 4 && len(changes()) == 0 && cur == "Proxier", "refusal")
	check(st.Set(ctx, actor, "demo", map[string]string{"demo.name": "Proxier", "demo.count": "5"}) == nil && len(changes()) == 0, "default save")
	check(st.Set(ctx, actor, "demo", map[string]string{"demo.name": "  Home  ", "demo.count": "5", "demo.on": "on", "demo.every": "90s", "demo.lang": "ru"}) == nil, "set")
	check(st.Set(ctx, actor, "demo", map[string]string{"demo.name": "Home", "demo.lang": "ru"}) == nil, "idempotent set")
	evs := changes()
	check(len(evs) == 1 && evs[0].Type == "settings.changed" && evs[0].Module == "platform" && evs[0].Subject.String() == "settings:demo" &&
		evs[0].Actor == actor && slices.Equal(evs[0].Payload["keys"].([]any), []any{"demo.every", "demo.lang", "demo.name", "demo.on"}), "events")
	lang, _ := st.Lookup(ctx, "demo.lang")
	check(lang.Value == "ru" && !lang.IsDefault && st.Set(ctx, actor, "demo", map[string]string{"demo.count": "07", "demo.lang": "en", "demo.on": "true"}) == nil, "update/reset")
	for k, want := range map[string]string{"demo.name": "Home", "demo.count": "7", "demo.on": "true", "demo.every": "1m30s"} {
		got, err := st.Lookup(ctx, k)
		check(err == nil && got.Value == want && !got.IsDefault, "%s=%+v", k, got)
	}
	got, _ := st.Lookup(ctx, "demo.lang")
	evs = changes()
	check(got.IsDefault && dbtest.Count(t, d, `SELECT count(*) FROM settings WHERE key = 'demo.lang'`) == 0 &&
		len(evs) == 2 && slices.Equal(evs[1].Payload["keys"].([]any), []any{"demo.count", "demo.lang"}), "back to default")

	const tok = "123456:AAH-super-secret-bot-token"
	check(st.Set(ctx, actor, "demo", map[string]string{"demo.token": tok}) == nil, "secret set")
	gotTok, err := st.Get(ctx, "demo.token")
	var raw []byte
	var val *string
	var evPayload string
	_ = d.R.QueryRow(`SELECT secret_value, value FROM settings WHERE key = 'demo.token'`).Scan(&raw, &val)
	_ = d.R.Get(&evPayload, `SELECT payload FROM events ORDER BY id DESC LIMIT 1`)
	check(err == nil && gotTok == tok && val == nil && len(raw) > 0 && !bytes.Contains(raw, []byte(tok)) && !bytes.Contains([]byte(evPayload), []byte(tok)), "secret")

	check(st.Location(ctx, nil) == time.UTC && st.Set(ctx, actor, "general", map[string]string{"general.time_zone": "Europe/Moscow"}) == nil && st.Location(ctx, time.UTC).String() == "Europe/Moscow", "location")
	for name, sec := range map[string]settings.Section{
		"duplicate section": {Name: "demo"}, "key outside": {Name: "x", Fields: []settings.Field{{Key: "y.a", Kind: settings.String}}},
		"bad default":   {Name: "x", Fields: []settings.Field{{Key: "x.a", Kind: settings.Int, Default: "many"}}},
		"non-canonical": {Name: "x", Fields: []settings.Field{{Key: "x.a", Kind: settings.Duration, Default: "5m"}}},
		"duplicate key": {Name: "x", Fields: []settings.Field{{Key: "x.a", Kind: settings.Bool, Default: "false"}, {Key: "x.a", Kind: settings.Bool, Default: "false"}}},
	} {
		check(st.Register(sec) != nil, "%s registered", name)
	}
	check(len(st.Sections()) == 2, "refused section kept")
}
