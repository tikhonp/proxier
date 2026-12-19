// Package cloudflare is the DNS driver for Cloudflare (docs/integrations/cloudflare.md).
package cloudflare

import (
	"bytes"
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
)

// DefaultBaseURL is Cloudflare's API.
const DefaultBaseURL = "https://api.cloudflare.com/client/v4"

var (
	ErrTokenRejected = errors.New("cloudflare: token rejected or lacks DNS edit")
	ErrNotFound      = errors.New("cloudflare: not found")
)

// Zone is a zone the token can see.
type Zone struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// A is an A record.
type A struct {
	ID      string `json:"id,omitempty"`
	Name    string `json:"name"`
	Content string `json:"content"`
	Comment string `json:"comment"`
	TTL     int    `json:"ttl"`
	Proxied bool   `json:"proxied"`
}

// Client talks to the API with one token.
type Client struct {
	BaseURL string
	HTTP    *http.Client
	Sleep   func(ctx context.Context, d time.Duration) error
	token   string
}

// New returns a client for token: 15 s per request.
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

const maxRateLimited = 5

var serverBackoff = []time.Duration{time.Second, 3 * time.Second, 9 * time.Second}

type apiError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type envelope struct {
	Success    bool            `json:"success"`
	Errors     []apiError      `json:"errors"`
	Result     json.RawMessage `json:"result"`
	ResultInfo struct {
		Page       int `json:"page"`
		TotalPages int `json:"total_pages"`
	} `json:"result_info"`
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
	retryServer := func() (bool, error) {
		if serverErrors >= len(serverBackoff) {
			return false, nil
		}
		if err := c.Sleep(ctx, serverBackoff[serverErrors]); err != nil {
			return false, err
		}
		serverErrors++
		return true, nil
	}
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
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if again, serr := retryServer(); serr != nil {
				return nil, serr
			} else if again {
				continue
			}
			return nil, c.scrub(fmt.Errorf("cloudflare: %s %s: %w", method, path, err))
		}

		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			if rateLimited >= maxRateLimited {
				return nil, fmt.Errorf("cloudflare: rate limited %d times in a row", rateLimited+1)
			}
			rateLimited++
			if serr := c.Sleep(ctx, retryAfter(resp.Header.Get("Retry-After"))); serr != nil {
				return nil, serr
			}
			continue
		case resp.StatusCode >= 500:
			if again, serr := retryServer(); serr != nil {
				return nil, serr
			} else if again {
				continue
			}
			return nil, c.scrub(fmt.Errorf("cloudflare: %s %s: HTTP %d%s", method, path, resp.StatusCode, messageOf(raw)))
		case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
			return nil, ErrTokenRejected
		case resp.StatusCode == http.StatusNotFound:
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
		parts[i] = e.Message
		if e.Code != 0 {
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

// VerifyToken asks Cloudflare whether the token is active.
func (c *Client) VerifyToken(ctx context.Context) error {
	env, err := c.do(ctx, http.MethodGet, "/user/tokens/verify", nil, nil)
	if err != nil {
		return err
	}
	var r struct{ Status string }
	if err := json.Unmarshal(env.Result, &r); err != nil || r.Status != "active" {
		return ErrTokenRejected
	}
	return nil
}

// Zones lists every zone the token can see.
func (c *Client) Zones(ctx context.Context) ([]Zone, error) {
	var out []Zone
	for page := 1; ; page++ {
		env, err := c.do(ctx, http.MethodGet, "/zones", url.Values{"per_page": {"50"}, "page": {strconv.Itoa(page)}}, nil)
		if err != nil {
			return nil, err
		}
		var zs []Zone
		if err := json.Unmarshal(env.Result, &zs); err != nil {
			return nil, fmt.Errorf("cloudflare: unreadable zone list: %w", err)
		}
		out = append(out, zs...)
		if page >= env.ResultInfo.TotalPages {
			return out, nil
		}
	}
}

type wireA struct {
	Type string `json:"type"`
	A
}

func wire(a A) wireA {
	return wireA{Type: "A", A: A{Name: a.Name, Content: a.Content, TTL: 60, Proxied: false, Comment: a.Comment}}
}

func (c *Client) doRecord(ctx context.Context, method, path string, body any) (A, error) {
	env, err := c.do(ctx, method, path, nil, body)
	if err != nil {
		return A{}, err
	}
	var r A
	if err := json.Unmarshal(env.Result, &r); err != nil {
		return A{}, fmt.Errorf("cloudflare: unreadable record: %w", err)
	}
	return r, nil
}

// FindA lists the A records at name.
func (c *Client) FindA(ctx context.Context, zoneID, name string) ([]A, error) {
	env, err := c.do(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records", url.Values{"type": {"A"}, "name": {name}}, nil)
	if err != nil {
		return nil, err
	}
	var out []A
	if err := json.Unmarshal(env.Result, &out); err != nil {
		return nil, fmt.Errorf("cloudflare: unreadable record list: %w", err)
	}
	return out, nil
}

// GetA fetches a record by id; ErrNotFound when gone.
func (c *Client) GetA(ctx context.Context, zoneID, id string) (A, error) {
	return c.doRecord(ctx, http.MethodGet, "/zones/"+zoneID+"/dns_records/"+id, nil)
}

// CreateA writes a new record (DNS-only, TTL 60).
func (c *Client) CreateA(ctx context.Context, zoneID string, a A) (A, error) {
	return c.doRecord(ctx, http.MethodPost, "/zones/"+zoneID+"/dns_records", wire(a))
}

// UpdateA replaces record id with a (DNS-only, TTL 60).
func (c *Client) UpdateA(ctx context.Context, zoneID, id string, a A) (A, error) {
	return c.doRecord(ctx, http.MethodPut, "/zones/"+zoneID+"/dns_records/"+id, wire(a))
}

// DeleteRecord removes record id; ErrNotFound when already gone.
func (c *Client) DeleteRecord(ctx context.Context, zoneID, id string) error {
	_, err := c.do(ctx, http.MethodDelete, "/zones/"+zoneID+"/dns_records/"+id, nil, nil)
	return err
}
