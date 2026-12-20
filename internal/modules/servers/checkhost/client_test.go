package checkhost_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/checkhost"
	"github.com/tikhonp/proxier/internal/modules/servers/checkhost/checkhosttest"
)

var bg = context.Background()

func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func TestCheckTCPAndViaFallback(t *testing.T) {
	f := checkhosttest.New(t)
	c := f.Client()
	nodes, err := c.Nodes(bg)
	ok(t, err == nil && len(nodes) == 8 && nodes[0] == (checkhost.Node{Name: "de1.node.check-host.net", Country: "de", City: "Nuremberg"}), "nodes %+v %v", nodes, err)

	f.PollsBeforeAnswer(3)
	c.Wait = 2 * time.Second
	res, err := c.CheckTCP(bg, "203.0.113.5:443", []string{"ru1.node.check-host.net", "de1.node.check-host.net"})
	got := f.Checks()
	ok(t, err == nil && len(res) == 2 && res[0].OK && res[0].ConnectMS == 20 && res[1].OK &&
		len(got) == 1 && got[0].HostPort == "203.0.113.5:443" && len(got[0].Nodes) == 2, "poll %+v %v", res, err)

	f.PollsBeforeAnswer(0)
	c.Wait = 60 * time.Millisecond
	const host = "203.0.113.6:443"
	f.Set(host, "ru1.node.check-host.net", checkhosttest.Answer{MS: 45})
	f.Set(host, "ru2.node.check-host.net", checkhosttest.Answer{Error: "Connection timed out"})
	f.Set(host, "ru3.node.check-host.net", checkhosttest.Answer{Error: "Connection refused"})
	f.Set(host, "de1.node.check-host.net", checkhosttest.Answer{Pending: true})
	want := []checkhost.NodeResult{
		{Node: "ru1.node.check-host.net", OK: true, ConnectMS: 45},
		{Node: "ru2.node.check-host.net", Error: "Connection timed out"},
		{Node: "ru3.node.check-host.net", Error: "Connection refused"},
		{Node: "de1.node.check-host.net", Error: "no answer"},
	}
	res, err = c.CheckTCP(bg, host, []string{"ru1.node.check-host.net", "ru2.node.check-host.net", "ru3.node.check-host.net", "de1.node.check-host.net"})
	ok(t, err == nil && slices.Equal(res, want), "answers %+v %v", res, err)

	f.Fail(503)
	_, e1 := c.CheckTCP(bg, host, []string{"ru1.node.check-host.net"})
	_, e2 := c.Nodes(bg)
	ok(t, errors.Is(e1, checkhost.ErrUnavailable) && errors.Is(e2, checkhost.ErrUnavailable), "503: %v %v", e1, e2)

	// Via fallback: blocked opens route once; HTTP error stays direct; no route reports both errors once.
	f1 := checkhosttest.New(t)
	f1.Block(true)
	f1.PollsBeforeAnswer(2)
	opened, dials := 0, 0
	c1 := f1.Client()
	c1.Wait = 2 * time.Second
	c1.Via = func(context.Context) (checkhost.Route, error) {
		opened++
		d := &net.Dialer{}
		return checkhost.Route{Name: "nl-1", HTTP: &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			dials++
			return d.DialContext(ctx, network, f1.Addr())
		}}}}, nil
	}
	res, err = c1.CheckTCP(bg, "203.0.113.5:443", []string{"ru1.node.check-host.net"})
	_, e3 := c1.Nodes(bg)
	ok(t, err == nil && len(res) == 1 && res[0].OK && opened == 1 && c1.Through() == "nl-1" && dials > 0 && e3 == nil && opened == 1, "via ok")

	f2 := checkhosttest.New(t)
	f2.Fail(503)
	c2 := f2.Client()
	c2.Via = func(context.Context) (checkhost.Route, error) { t.Fatal("opened route"); return checkhost.Route{}, nil }
	_, err = c2.Nodes(bg)
	ok(t, errors.Is(err, checkhost.ErrUnavailable) && c2.Through() == "", "503 direct")

	f3 := checkhosttest.New(t)
	f3.Block(true)
	opened = 0
	c3 := f3.Client()
	c3.Via = func(context.Context) (checkhost.Route, error) {
		opened++
		return checkhost.Route{}, errors.New("no healthy server")
	}
	_, e1 = c3.Nodes(bg)
	_, e2 = c3.Nodes(bg)
	ok(t, errors.Is(e1, checkhost.ErrUnavailable) && strings.Contains(e1.Error(), "TLS handshake timeout") &&
		strings.Contains(e1.Error(), "no way around it: no healthy server") && e2 != nil && opened == 1, "no route")
}
