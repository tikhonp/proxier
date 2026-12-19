package store_test

import (
	"cmp"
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

func TestNextNumberAndHelpers(t *testing.T) {
	e, ctx, ips := storetest.New(t), context.Background(), 0
	add := func(country, prefix string) (name string) {
		t.Helper()
		ips++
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
	if add("NL", "nl") != "nl-1" || add("NL", "nl") != "nl-2" {
		t.Fatal("initial numbering")
	}
	dbtest.MustExec(t, e.DB, `UPDATE servers_servers SET state = 'retired', retired_at = ? WHERE name = 'nl-2'`, db.Now())
	for _, tc := range [][3]string{{"NL", "nl", "nl-3"}, {"NL", "ams", "ams-1"}, {"DE", "de", "de-1"}} {
		if got := add(tc[0], tc[1]); got != tc[2] {
			t.Errorf("%s/%s: got %s, want %s", tc[0], tc[1], got, tc[2])
		}
	}
	if err := e.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := store.NextNumber(ctx, tx, "nl")
		return cmp.Or(err, errors.New("abort"))
	}); err == nil {
		t.Fatal("expected rollback error")
	}
	if n, err := store.NextNumber(ctx, e.DB.R, "nl"); err != nil || n != 4 {
		t.Errorf("next nl: %d %v, want 4", n, err)
	}
	if (store.Server{Name: "nl-2", Number: 2}).Prefix() != "nl" || (store.Server{Name: "ams-14", Number: 14}).Prefix() != "ams" ||
		(store.Server{IP: "203.0.113.10"}).ConnectIP() != "203.0.113.10" ||
		(store.Server{SSHIP: "100.64.0.10", IP: "203.0.113.12"}).ConnectIP() != "100.64.0.10" {
		t.Fatal("server helper mismatch")
	}
}
