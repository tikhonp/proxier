// Package checkhost is the client of check-host.net, the external checker
// (docs/integrations/check-host.md): which nodes exist, and whether a TCP
// port answers from a set of them.
package checkhost

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
)

// DefaultBaseURL is the public service.
const DefaultBaseURL = "https://check-host.net"

// Node is a check-host node: its name is what a request names.
type Node struct {
	Name    string
	Country string // ISO alpha-2, lower case as the service writes it
	City    string
}

// NodeResult is one node's answer to a TCP check.
type NodeResult struct {
	Node      string
	OK        bool
	ConnectMS int
	Error     string // node's reason or "no answer" when wait ended
}

// Client talks to check-host.net. Zero values use defaults (public base URL,
// 2s poll, 30s wait). A client serves one check and remembers any Via route.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	Poll    time.Duration
	Wait    time.Duration
	// Via opens a fallback route at most once on the first transport failure.
	Via func(ctx context.Context) (Route, error)

	route    *Route
	viaTried bool
}

// Route is a way to the service other than the direct one.
type Route struct {
	Name  string
	HTTP  *http.Client
	Close func() error
}

// Through names the route the client switched to; "" while it goes direct.
func (c *Client) Through() string {
	if c.route == nil {
		return ""
	}
	return c.route.Name
}

// Close ends the route the client switched to, if any.
func (c *Client) Close() error {
	if c.route == nil || c.route.Close == nil {
		return nil
	}
	return c.route.Close()
}

// ErrUnavailable wraps every failure to get an answer from the service.
var ErrUnavailable = errors.New("check-host is unavailable")

func (c *Client) get(ctx context.Context, path string, q url.Values, into any) error {
	u := strings.TrimRight(cmp.Or(c.BaseURL, DefaultBaseURL), "/") + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	resp, err := c.send(ctx, u)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w: HTTP %d", ErrUnavailable, resp.StatusCode)
	}
	if err := json.Unmarshal(body, into); err != nil {
		return fmt.Errorf("%w: unreadable answer: %v", ErrUnavailable, err)
	}
	return nil
}

func (c *Client) send(ctx context.Context, u string) (*http.Response, error) {
	do := func(hc *http.Client) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		return hc.Do(req)
	}
	if c.route != nil {
		resp, err := do(c.route.HTTP)
		if err != nil {
			return nil, fmt.Errorf("%w: through %s: %v", ErrUnavailable, c.route.Name, err)
		}
		return resp, nil
	}
	hc := c.HTTP
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	resp, err := do(hc)
	if err == nil {
		return resp, nil
	}
	if c.Via == nil || c.viaTried || ctx.Err() != nil {
		return nil, fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	c.viaTried = true
	r, verr := c.Via(ctx)
	if verr != nil {
		return nil, fmt.Errorf("%w: %v; no way around it: %v", ErrUnavailable, err, verr)
	}
	c.route = &r
	resp, rerr := do(r.HTTP)
	if rerr != nil {
		return nil, fmt.Errorf("%w: %v; through %s: %v", ErrUnavailable, err, r.Name, rerr)
	}
	return resp, nil
}

// Nodes lists the nodes, sorted by name.
func (c *Client) Nodes(ctx context.Context) ([]Node, error) {
	var resp struct {
		Nodes map[string]struct {
			Location []string `json:"location"`
		} `json:"nodes"`
	}
	if err := c.get(ctx, "/nodes/hosts", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]Node, 0, len(resp.Nodes))
	for name, n := range resp.Nodes {
		node := Node{Name: name}
		if len(n.Location) > 0 {
			node.Country = strings.ToLower(n.Location[0])
		}
		if len(n.Location) > 2 {
			node.City = n.Location[2]
		}
		out = append(out, node)
	}
	slices.SortFunc(out, func(a, b Node) int { return cmp.Compare(a.Name, b.Name) })
	return out, nil
}

// CheckTCP asks nodes to connect to hostPort and polls until each answers or wait ends.
func (c *Client) CheckTCP(ctx context.Context, hostPort string, nodes []string) ([]NodeResult, error) {
	var start struct {
		OK        int    `json:"ok"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
	}
	if err := c.get(ctx, "/check-tcp", url.Values{"host": {hostPort}, "node": nodes}, &start); err != nil {
		return nil, err
	}
	if start.RequestID == "" || (start.OK != 1 && start.Error != "") {
		return nil, fmt.Errorf("%w: the check was refused: %s", ErrUnavailable, start.Error)
	}
	poll, wait := cmp.Or(c.Poll, 2*time.Second), cmp.Or(c.Wait, 30*time.Second)
	deadline := time.Now().Add(wait)
	var res map[string]json.RawMessage
	for {
		res = nil
		if err := c.get(ctx, "/check-result/"+url.PathEscape(start.RequestID), nil, &res); err != nil {
			return nil, err
		}
		pending := 0
		for _, n := range nodes {
			if raw, ok := res[n]; !ok || string(raw) == "null" {
				pending++
			}
		}
		if pending == 0 || !time.Now().Add(poll).Before(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(poll):
		}
	}
	out := make([]NodeResult, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, nodeAnswer(n, res[n]))
	}
	return out, nil
}

func nodeAnswer(node string, raw json.RawMessage) NodeResult {
	r := NodeResult{Node: node, Error: "no answer"}
	if len(raw) == 0 || string(raw) == "null" {
		return r
	}
	var entries []struct {
		Time  *float64 `json:"time"`
		Error string   `json:"error"`
	}
	if err := json.Unmarshal(raw, &entries); err != nil || len(entries) == 0 {
		r.Error = "unreadable answer"
		return r
	}
	for _, e := range entries {
		if e.Time != nil {
			return NodeResult{Node: node, OK: true, ConnectMS: int(math.Round(*e.Time * 1000))}
		}
	}
	r.Error = cmp.Or(entries[0].Error, "no answer")
	return r
}
