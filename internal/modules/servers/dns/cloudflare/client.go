// Package cloudflare is the DNS driver for Cloudflare.
package cloudflare

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

const (
	DefaultBaseURL = "https://api.cloudflare.com/client/v4"
	TokenKey       = "cloudflare.api_token"
	ZonesKey       = "cloudflare.zones"
	provider       = "cloudflare"
	maxRateLimited = 5
)

var (
	ErrTokenRejected = errors.New("cloudflare: token rejected or lacks DNS edit")
	ErrNotFound      = errors.New("cloudflare: not found")
	serverBackoff    = []time.Duration{time.Second, 3 * time.Second, 9 * time.Second}
	Section          = settings.Section{
		Name: "cloudflare", Module: "servers",
		Fields: []settings.Field{{Key: TokenKey, Kind: settings.Secret, MaxLen: 200}, {Key: ZonesKey, Kind: settings.String, MaxLen: 2000}},
	}
)

type (
	Zone struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	A struct {
		ID      string `json:"id,omitempty"`
		Name    string `json:"name"`
		Content string `json:"content"`
		Comment string `json:"comment"`
		TTL     int    `json:"ttl"`
		Proxied bool   `json:"proxied"`
	}
	Client struct {
		BaseURL string
		HTTP    *http.Client
		Sleep   func(ctx context.Context, d time.Duration) error
		token   string
	}
	apiError struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	envelope struct {
		Success    bool            `json:"success"`
		Errors     []apiError      `json:"errors"`
		Result     json.RawMessage `json:"result"`
		ResultInfo struct {
			Page       int `json:"page"`
			TotalPages int `json:"total_pages"`
		} `json:"result_info"`
	}
	wireA struct {
		Type string `json:"type"`
		A
	}
	driver struct {
		st        *settings.Store
		newClient func(token string) *Client
	}
)

func New(token string) *Client {
	return &Client{BaseURL: DefaultBaseURL, HTTP: &http.Client{Timeout: 15 * time.Second}, Sleep: sleep, token: token}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) (*envelope, error) {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return nil, err
		}
	}
	u := strings.TrimRight(c.BaseURL, "/") + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	rateLimited, serverErrors := 0, 0
	for {
		req, err := http.NewRequestWithContext(ctx, method, u, bytes.NewReader(payload))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.HTTP.Do(req)
		var raw []byte
		if err == nil {
			raw, err = io.ReadAll(io.LimitReader(resp.Body, 4<<20))
			_ = resp.Body.Close()
		}
		if err != nil || resp.StatusCode >= 500 {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if serverErrors < len(serverBackoff) {
				if serr := c.Sleep(ctx, serverBackoff[serverErrors]); serr != nil {
					return nil, serr
				}
				serverErrors++
				continue
			}
			if err != nil {
				return nil, c.scrub(fmt.Errorf("cloudflare: %s %s: %w", method, path, err))
			}
			return nil, c.scrub(fmt.Errorf("cloudflare: %s %s: HTTP %d%s", method, path, resp.StatusCode, messageOf(raw)))
		}
		switch resp.StatusCode {
		case http.StatusTooManyRequests:
			if rateLimited >= maxRateLimited {
				return nil, fmt.Errorf("cloudflare: rate limited %d times in a row", rateLimited+1)
			}
			rateLimited++
			if serr := c.Sleep(ctx, retryAfter(resp.Header.Get("Retry-After"))); serr != nil {
				return nil, serr
			}
			continue
		case http.StatusUnauthorized, http.StatusForbidden:
			return nil, ErrTokenRejected
		case http.StatusNotFound:
			return nil, ErrNotFound
		}
		var env envelope
		if err := json.Unmarshal(raw, &env); err != nil {
			return nil, fmt.Errorf("cloudflare: %s %s: HTTP %d, unreadable answer", method, path, resp.StatusCode)
		}
		if resp.StatusCode/100 != 2 || !env.Success {
			return nil, c.scrub(fmt.Errorf("cloudflare: %s %s: %s", method, path, firstMessage(env.Errors, resp.StatusCode)))
		}
		return &env, nil
	}
}

func doJSON[T any](c *Client, ctx context.Context, method, path string, q url.Values, body any, what string) (out T, env *envelope, err error) {
	if env, err = c.do(ctx, method, path, q, body); err != nil {
		return out, nil, err
	}
	if err = json.Unmarshal(env.Result, &out); err != nil {
		return out, env, fmt.Errorf("cloudflare: unreadable %s: %w", what, err)
	}
	return out, env, nil
}

func retryAfter(h string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(h)); err == nil && n >= 0 && n <= 60 {
		return time.Duration(n) * time.Second
	}
	return 10 * time.Second
}

func firstMessage(errs []apiError, status int) string {
	if len(errs) == 0 {
		return "HTTP " + strconv.Itoa(status)
	}
	parts := make([]string, len(errs))
	for i, e := range errs {
		if parts[i] = e.Message; e.Code != 0 {
			parts[i] += " (" + strconv.Itoa(e.Code) + ")"
		}
	}
	return strings.Join(parts, "; ")
}

func messageOf(raw []byte) string {
	var env envelope
	if json.Unmarshal(raw, &env) == nil && len(env.Errors) > 0 {
		return ": " + firstMessage(env.Errors, 0)
	}
	return ""
}

func (c *Client) scrub(err error) error {
	if c.token == "" || !strings.Contains(err.Error(), c.token) {
		return err
	}
	return errors.New(strings.ReplaceAll(err.Error(), c.token, "•••"))
}

func wire(a A) wireA {
	return wireA{Type: "A", A: A{Name: a.Name, Content: a.Content, TTL: 60, Comment: a.Comment}}
}

func (c *Client) VerifyToken(ctx context.Context) error {
	r, _, err := doJSON[struct{ Status string }](c, ctx, http.MethodGet, "/user/tokens/verify", nil, nil, "token")
	if err == nil && r.Status != "active" {
		return ErrTokenRejected
	}
	return err
}

func (c *Client) Zones(ctx context.Context) (out []Zone, err error) {
	for page := 1; ; page++ {
		zs, env, err := doJSON[[]Zone](c, ctx, http.MethodGet, "/zones", url.Values{"per_page": {"50"}, "page": {strconv.Itoa(page)}}, nil, "zone list")
		if err != nil {
			return nil, err
		}
		if out = append(out, zs...); page >= env.ResultInfo.TotalPages {
			return out, nil
		}
	}
}

func (c *Client) FindA(ctx context.Context, zoneID, name string) ([]A, error) {
	out, _, err := doJSON[[]A](c, ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records", url.Values{"type": {"A"}, "name": {name}}, nil, "record list")
	return out, err
}
func (c *Client) GetA(ctx context.Context, zoneID, id string) (A, error) {
	r, _, err := doJSON[A](c, ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records/"+id, nil, nil, "record")
	return r, err
}
func (c *Client) CreateA(ctx context.Context, zoneID string, a A) (A, error) {
	r, _, err := doJSON[A](c, ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", nil, wire(a), "record")
	return r, err
}
func (c *Client) UpdateA(ctx context.Context, zoneID, id string, a A) (A, error) {
	r, _, err := doJSON[A](c, ctx, http.MethodPut, "/zones/"+zoneID+"/dns_records/"+id, nil, wire(a), "record")
	return r, err
}
func (c *Client) DeleteRecord(ctx context.Context, zoneID, id string) error {
	_, err := c.do(ctx, http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+id, nil, nil)
	return err
}

// --- dns.Driver

func NewDriver(st *settings.Store, newClient func(token string) *Client) dns.Driver {
	if newClient == nil {
		newClient = New
	}
	return &driver{st: st, newClient: newClient}
}

func wrapZoneErr(err error, zone string) error {
	if errors.Is(err, ErrTokenRejected) {
		return jobs.Permanent(fmt.Errorf("%w on %s", ErrTokenRejected, zone))
	}
	return err
}

func (d *driver) client(ctx context.Context) (*Client, error) {
	tok, err := d.st.Get(ctx, TokenKey)
	if err != nil || tok == "" {
		return nil, cmp.Or(err, dns.ErrNotConfigured)
	}
	return d.newClient(tok), nil
}

func (d *driver) Covers(ctx context.Context, name string) (string, bool, error) {
	v, err := d.st.Get(ctx, ZonesKey)
	if err != nil {
		return "", false, err
	}
	z, ok := dns.ZoneFor(name, dns.SplitZones(v))
	return z, ok, nil
}

func (d *driver) Ensure(ctx context.Context, name, ip, serverName string, overwrite bool) (rec dns.Record, err error) {
	c, err := d.client(ctx)
	if err != nil {
		return rec, err
	}
	zone, ok, err := d.Covers(ctx, name)
	if err != nil || !ok {
		return rec, cmp.Or(err, fmt.Errorf("%w: %s", dns.ErrNotCovered, name))
	}
	defer func() { err = wrapZoneErr(err, zone) }()
	zs, err := c.Zones(ctx)
	if err != nil {
		return rec, err
	}
	var zoneID string
	for _, z := range zs {
		if strings.EqualFold(z.Name, zone) {
			zoneID, zone = z.ID, z.Name
			break
		}
	}
	if zoneID == "" {
		return rec, jobs.Permanent(fmt.Errorf("cloudflare: the token does not see the zone %s", zone))
	}
	mine, want := dns.Comment(serverName), A{Name: name, Content: ip, Comment: dns.Comment(serverName)}
	rec = dns.Record{Provider: provider, ZoneID: zoneID, Zone: zone, Name: name, Type: "A", Content: ip}
	existing, err := c.FindA(ctx, zoneID, name)
	if err != nil {
		return dns.Record{}, err
	}
	if len(existing) == 0 {
		made, err := c.CreateA(ctx, zoneID, want)
		rec.RecordID = made.ID
		return rec, err
	}
	if len(existing) == 1 && existing[0].Comment == mine {
		cur := existing[0]
		rec.RecordID = cur.ID
		if cur.Content != ip || cur.Proxied || cur.TTL != 60 {
			_, err = c.UpdateA(ctx, zoneID, cur.ID, want)
		}
		return rec, err
	}
	if !overwrite {
		contents := make([]string, len(existing))
		for i, e := range existing {
			contents[i] = e.Content
		}
		return dns.Record{}, &dns.ConflictError{Name: name, Content: strings.Join(contents, ", "), Comment: existing[0].Comment}
	}
	if _, err := c.UpdateA(ctx, zoneID, existing[0].ID, want); err != nil {
		return dns.Record{}, err
	}
	for _, extra := range existing[1:] {
		if err := c.DeleteRecord(ctx, zoneID, extra.ID); err != nil && !errors.Is(err, ErrNotFound) {
			return dns.Record{}, err
		}
	}
	rec.RecordID = existing[0].ID
	return rec, nil
}

func (d *driver) Remove(ctx context.Context, r dns.Record, serverName, ip string) (removed bool, kept dns.Kept, err error) {
	c, err := d.client(ctx)
	if err != nil {
		return false, kept, err
	}
	defer func() { err = wrapZoneErr(err, r.Zone) }()
	cur, err := c.GetA(ctx, r.ZoneID, r.RecordID)
	if errors.Is(err, ErrNotFound) {
		return true, kept, nil
	}
	if err != nil {
		return false, kept, err
	}
	if cur.Content != ip {
		return false, dns.Kept{Reason: "points to " + cur.Content}, nil
	}
	if cur.Comment != dns.Comment(serverName) {
		return false, dns.Kept{Reason: "comment changed"}, nil
	}
	if err := c.DeleteRecord(ctx, r.ZoneID, r.RecordID); err != nil && !errors.Is(err, ErrNotFound) {
		return false, kept, err
	}
	return true, kept, nil
}
