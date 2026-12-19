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

func TestCheckTCPPollsAndAnswers(t *testing.T) {
	f := checkhosttest.New(t)
	c := f.Client()
	nodes, err := c.Nodes(bg)
	if err != nil || len(nodes) != 8 || nodes[0] != (checkhost.Node{Name: "de1.node.check-host.net", Country: "de", City: "Nuremberg"}) {
		t.Fatalf("nodes %+v %v", nodes, err)
	}

	f.PollsBeforeAnswer(3)
	c.Wait = 2 * time.Second
	res, err := c.CheckTCP(bg, "203.0.113.5:443", []string{"ru1.node.check-host.net", "de1.node.check-host.net"})
	if err != nil || len(res) != 2 || !res[0].OK || res[0].ConnectMS != 20 || !res[1].OK {
		t.Fatalf("poll res %+v %v", res, err)
	}
	if got := f.Checks(); len(got) != 1 || got[0].HostPort != "203.0.113.5:443" || len(got[0].Nodes) != 2 {
		t.Fatalf("checks %+v", got)
	}

	f.PollsBeforeAnswer(0)
	c.Wait = 60 * time.Millisecond
	host := "203.0.113.6:443"
	f.Set(host, "ru1.node.check-host.net", checkhosttest.Answer{MS: 45})
	f.Set(host, "ru2.node.check-host.net", checkhosttest.Answer{Error: "Connection timed out"})
	f.Set(host, "ru3.node.check-host.net", checkhosttest.Answer{Error: "Connection refused"})
	f.Set(host, "de1.node.check-host.net", checkhosttest.Answer{Pending: true})
	res, err = c.CheckTCP(bg, host, []string{"ru1.node.check-host.net", "ru2.node.check-host.net", "ru3.node.check-host.net", "de1.node.check-host.net"})
	want := []checkhost.NodeResult{
		{Node: "ru1.node.check-host.net", OK: true, ConnectMS: 45},
		{Node: "ru2.node.check-host.net", Error: "Connection timed out"},
		{Node: "ru3.node.check-host.net", Error: "Connection refused"},
		{Node: "de1.node.check-host.net", Error: "no answer"},
	}
	if err != nil || !slices.Equal(res, want) {
		t.Fatalf("answers:\n got %+v (%v)\nwant %+v", res, err, want)
	}

	f.Fail(503)
	if _, err := c.CheckTCP(bg, host, []string{"ru1.node.check-host.net"}); !errors.Is(err, checkhost.ErrUnavailable) {
		t.Fatalf("503 tcp: %v", err)
	}
	if _, err := c.Nodes(bg); !errors.Is(err, checkhost.ErrUnavailable) {
		t.Fatalf("503 nodes: %v", err)
	}
}

func TestViaFallback(t *testing.T) {
	t.Run("blocked opens route once", func(t *testing.T) {
		f := checkhosttest.New(t)
		f.Block(true)
		f.PollsBeforeAnswer(2)
		opened, dials := 0, 0
		c := f.Client()
		c.Wait = 2 * time.Second
		c.Via = func(context.Context) (checkhost.Route, error) {
			opened++
			d := &net.Dialer{}
			tr := &http.Transport{DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				dials++
				return d.DialContext(ctx, network, f.Addr())
			}}
			return checkhost.Route{Name: "nl-1", HTTP: &http.Client{Transport: tr}}, nil
		}
		res, err := c.CheckTCP(bg, "203.0.113.5:443", []string{"ru1.node.check-host.net"})
		if err != nil || len(res) != 1 || !res[0].OK || opened != 1 || c.Through() != "nl-1" || dials == 0 {
			t.Fatalf("res %+v err %v opened %d through %q dials %d", res, err, opened, c.Through(), dials)
		}
		if _, err := c.Nodes(bg); err != nil || opened != 1 {
			t.Fatalf("nodes: %v, opened %d", err, opened)
		}
	})

	t.Run("HTTP error stays direct", func(t *testing.T) {
		f := checkhosttest.New(t)
		f.Fail(503)
		c := f.Client()
		c.Via = func(context.Context) (checkhost.Route, error) {
			t.Fatal("opened a route")
			return checkhost.Route{}, nil
		}
		if _, err := c.Nodes(bg); !errors.Is(err, checkhost.ErrUnavailable) || c.Through() != "" {
			t.Fatalf("err %v through %q", err, c.Through())
		}
	})

	t.Run("no route reports both errors and does not retry Via", func(t *testing.T) {
		f := checkhosttest.New(t)
		f.Block(true)
		opened := 0
		c := f.Client()
		c.Via = func(context.Context) (checkhost.Route, error) {
			opened++
			return checkhost.Route{}, errors.New("no healthy server")
		}
		_, err := c.Nodes(bg)
		if !errors.Is(err, checkhost.ErrUnavailable) || !strings.Contains(err.Error(), "TLS handshake timeout") || !strings.Contains(err.Error(), "no way around it: no healthy server") {
			t.Fatalf("err %v", err)
		}
		if _, err := c.Nodes(bg); err == nil || opened != 1 {
			t.Fatalf("err %v opened %d", err, opened)
		}
	})
}
