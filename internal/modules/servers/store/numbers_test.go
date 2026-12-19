package store_test

import (
	"context"
	"errors"
	"strconv"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/storetest"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

func TestNextNumberNeverReuses(t *testing.T) {
	e := storetest.New(t)
	ctx := context.Background()
	ips := 0
	add := func(country, prefix string) string {
		t.Helper()
		ips++
		var name string
		if err := e.DB.Write(ctx, func(tx *sqlx.Tx) error {
			n, err := store.NextNumber(ctx, tx, prefix)
			if err != nil {
				return err
			}
			name = prefix + "-" + strconv.Itoa(n)
			_, err = store.InsertServer(ctx, tx, store.NewServer{Country: country, Number: n, Name: name, IP: "203.0.113." + strconv.Itoa(100+ips),
				ManagementHostname: name, ProxyHostname: name, TemplateID: 1, TemplateVersion: 1, Params: "{}"}, db.Now(), nil)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return name
	}
	e.AddServer("tpl-0", "retired")
	for _, want := range []string{"nl-1", "nl-2"} {
		if got := add("NL", "nl"); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}
	dbtest.MustExec(t, e.DB, `UPDATE servers_servers SET state = 'retired', retired_at = ? WHERE name = 'nl-2'`, db.Now())
	for _, tc := range []struct{ country, prefix, want string }{
		{"NL", "nl", "nl-3"}, {"NL", "ams", "ams-1"}, {"DE", "de", "de-1"},
	} {
		if got := add(tc.country, tc.prefix); got != tc.want {
			t.Errorf("%s/%s: got %s, want %s", tc.country, tc.prefix, got, tc.want)
		}
	}
	if err := e.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := store.NextNumber(ctx, tx, "nl")
		if err != nil {
			return err
		}
		return errors.New("abort")
	}); err == nil {
		t.Fatal("expected rollback error")
	}
	if n, err := store.NextNumber(ctx, e.DB.R, "nl"); err != nil || n != 4 {
		t.Errorf("next nl: %d %v, want 4", n, err)
	}
}

func TestServerHelpers(t *testing.T) {
	for _, s := range []store.Server{{Name: "nl-2", Number: 2}, {Name: "ams-14", Number: 14}} {
		if got := s.Prefix(); got != s.Name[:len(s.Name)-len(strconv.Itoa(s.Number))-1] {
			t.Errorf("%s: %q", s.Name, got)
		}
	}
	s := store.Server{IP: "203.0.113.10"}
	if s.ConnectIP() != "203.0.113.10" {
		t.Fatal("legacy server must use service IP")
	}
	s.IP = "203.0.113.11"
	if s.ConnectIP() != "203.0.113.11" {
		t.Fatal("default connection must follow public IP changes")
	}
	s.SSHIP, s.IP = "100.64.0.10", "203.0.113.12"
	if s.ConnectIP() != "100.64.0.10" {
		t.Fatal("explicit management IP must survive public IP changes")
	}
}
