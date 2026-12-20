package agentapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

func setupManager(t *testing.T) (*agentapi.Manager, *dbtest.Clock, *echo.Echo, *db.DB) {
	t.Helper()
	d := dbtest.Open(t)
	dbtest.MustExec(t, d, `CREATE TABLE test_agent_sessions (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		target_id INTEGER NOT NULL,
		token_lookup BLOB NOT NULL UNIQUE,
		problem TEXT NOT NULL,
		context TEXT NOT NULL DEFAULT '',
		agent TEXT NOT NULL,
		opened_at TEXT NOT NULL,
		expires_at TEXT NOT NULL,
		closed_at TEXT,
		close_reason TEXT,
		saves INTEGER NOT NULL DEFAULT 0,
		validations INTEGER NOT NULL DEFAULT 0,
		requests INTEGER NOT NULL DEFAULT 0,
		minute_start TEXT,
		minute_count INTEGER NOT NULL DEFAULT 0
	) STRICT`)
	v, err := vault.New(bytes.Repeat([]byte{9}, vault.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	ev := events.NewCatalog()
	if err := ev.Declare(
		events.Type{Name: "test.opened", Module: "test"},
		events.Type{Name: "test.closed", Module: "test"},
	); err != nil {
		t.Fatal(err)
	}
	clk := dbtest.NewClock(time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC))
	m := agentapi.NewManager(agentapi.Spec{
		Table: "test_agent_sessions", TargetCol: "target_id", HasContext: true, HasValidations: true,
		OpenedEvent: "test.opened", ClosedEvent: "test.closed", JobType: "test.agent_sessions",
		CoalescingKey: "agent_sessions", MaxBody: 1024, StampTime: true,
		Subject: func(id int64) events.Subject { return events.IntSubject("target", id) },
		DB:      d, Events: ev, Vault: v, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: clk.Now,
	})
	e := echo.New()
	g := e.Group("/agent", m.Auth)
	g.GET("/ping", func(c *echo.Context) error {
		sess := agentapi.SessionFrom(c)
		return c.JSON(http.StatusOK, map[string]any{"id": sess.ID, "target": sess.TargetID, "req": sess.Requests})
	})
	g.PUT("/put", func(c *echo.Context) error {
		if ok, err := agentapi.RequireIfMatch(c, agentapi.ETag(2), "need if-match", "stale"); !ok {
			return err
		}
		b, ok, err := agentapi.ReadBody(c, "too big")
		if !ok {
			return err
		}
		sess := agentapi.SessionFrom(c)
		err = d.Write(c.Request().Context(), func(tx *sqlx.Tx) error {
			if err := m.StillOpen(c.Request().Context(), tx, sess); err != nil {
				return err
			}
			return m.AddSave(c.Request().Context(), tx, sess.ID)
		})
		if errors.Is(err, agentapi.ErrSessionEnded) {
			return agentapi.Ended(c)
		}
		return c.String(http.StatusOK, string(b))
	})
	return m, clk, e, d
}

func doReq(e *echo.Echo, method, path, token, ifMatch, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if ifMatch != "" {
		req.Header.Set("If-Match", ifMatch)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestManagerLifecycleAndAuth(t *testing.T) {
	ctx := context.Background()
	m, clk, e, d := setupManager(t)

	if _, _, err := agentapi.ValidateOpen("   ", "claude-code", 0); !errors.Is(err, agentapi.ErrNoProblem) {
		t.Fatalf("empty problem = %v", err)
	}
	if _, _, err := agentapi.ValidateOpen("fix", "unknown", 0); !errors.Is(err, agentapi.ErrBadAgent) {
		t.Fatalf("bad agent = %v", err)
	}
	p, dur, err := agentapi.ValidateOpen(" fix ", "codex", 24*time.Hour)
	if err != nil || p != "fix" || dur != agentapi.MaxDuration {
		t.Fatalf("ValidateOpen = %q, %v, %v", p, dur, err)
	}

	if id, tok, exp, err := m.Open(ctx, agentapi.OpenInput{TargetID: 7, Problem: "bad", Agent: "codex", For: time.Hour}, ""); err == nil || id != 0 || tok != "" || !exp.IsZero() {
		t.Fatalf("failed Open = %d, %q, %v, %v", id, tok, exp, err)
	}
	id1, tok1, exp1, err := m.Open(ctx, agentapi.OpenInput{TargetID: 7, Problem: "first", Agent: "claude-code", For: time.Hour}, "member:1")
	if err != nil || !exp1.Equal(clk.Now().Add(time.Hour)) {
		t.Fatalf("Open 1: %d, %v, %v", id1, exp1, err)
	}
	if cur, err := m.Current(ctx, 7); err != nil || cur.ID != id1 {
		t.Fatalf("Current = %+v, %v", cur, err)
	}
	// Authenticated request succeeds and counts saves/validations.
	if rec := doReq(e, http.MethodGet, "/agent/ping", tok1, "", ""); rec.Code != 200 {
		t.Fatalf("ping = %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doReq(e, http.MethodPut, "/agent/put", tok1, "", "hi"); rec.Code != 428 {
		t.Fatalf("missing If-Match = %d", rec.Code)
	}
	if rec := doReq(e, http.MethodPut, "/agent/put", tok1, `"1"`, "hi"); rec.Code != 412 {
		t.Fatalf("stale If-Match = %d", rec.Code)
	}
	if rec := doReq(e, http.MethodPut, "/agent/put", tok1, `"2"`, "ok"); rec.Code != 200 || rec.Body.String() != "ok" {
		t.Fatalf("put = %d %q", rec.Code, rec.Body.String())
	}
	if rec := doReq(e, http.MethodPut, "/agent/put", tok1, `"2"`, strings.Repeat("x", 2048)); rec.Code != 413 {
		t.Fatalf("oversize = %d", rec.Code)
	}

	// Opening a second session replaces the first; old token gets identical 401 as unknown token.
	id2, tok2, _, err := m.Open(ctx, agentapi.OpenInput{TargetID: 7, Problem: "second", Agent: "codex", For: time.Hour}, "member:1")
	if err != nil || id2 == id1 {
		t.Fatalf("Open 2: %d, %v", id2, err)
	}
	unknown := doReq(e, http.MethodGet, "/agent/ping", agentapi.NewToken(), "", "")
	replaced := doReq(e, http.MethodGet, "/agent/ping", tok1, "", "")
	if unknown.Code != 401 || replaced.Code != 401 || unknown.Body.String() != replaced.Body.String() ||
		unknown.Header().Get("WWW-Authenticate") != replaced.Header().Get("WWW-Authenticate") {
		t.Fatalf("401 mismatch: unknown=(%d,%s) replaced=(%d,%s)", unknown.Code, unknown.Body.String(), replaced.Code, replaced.Body.String())
	}

	// Per-minute rate limit triggers 429 on 61st request and resets after 1 minute.
	for i := range agentapi.MaxPerMinute {
		if rec := doReq(e, http.MethodGet, "/agent/ping", tok2, "", ""); rec.Code != 200 {
			t.Fatalf("req %d = %d", i+1, rec.Code)
		}
	}
	if rec := doReq(e, http.MethodGet, "/agent/ping", tok2, "", ""); rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("61st = %d Retry-After=%q", rec.Code, rec.Header().Get("Retry-After"))
	}
	clk.Advance(time.Minute)
	if rec := doReq(e, http.MethodGet, "/agent/ping", tok2, "", ""); rec.Code != 200 {
		t.Fatalf("after 1m = %d", rec.Code)
	}

	// Expiry hides Current and rejects token with identical 401; Expire() closes row.
	clk.Advance(2 * time.Hour)
	if _, err := m.Current(ctx, 7); !errors.Is(err, agentapi.ErrNotFound) {
		t.Fatalf("expired Current = %v", err)
	}
	expired := doReq(e, http.MethodGet, "/agent/ping", tok2, "", "")
	if expired.Code != 401 || expired.Body.String() != unknown.Body.String() {
		t.Fatalf("expired = %d %s", expired.Code, expired.Body.String())
	}
	if n, err := m.Expire(ctx, "job:1"); err != nil || n != 1 {
		t.Fatalf("Expire = %d, %v", n, err)
	}

	// Revoke checks target mismatch and already-closed error.
	id3, _, _, err := m.Open(ctx, agentapi.OpenInput{TargetID: 7, Problem: "third", Agent: "other", For: time.Hour}, "member:1")
	if err != nil {
		t.Fatal(err)
	}
	if err := m.Revoke(ctx, 99, id3, "member:1"); !errors.Is(err, agentapi.ErrNotFound) {
		t.Fatalf("wrong target revoke = %v", err)
	}
	if err := m.Revoke(ctx, 7, id3, "member:1"); err != nil {
		t.Fatalf("revoke = %v", err)
	}
	if err := m.Revoke(ctx, 7, id3, "member:1"); !errors.Is(err, agentapi.ErrNotOpen) {
		t.Fatalf("second revoke = %v", err)
	}
	var got map[string]string
	_ = json.Unmarshal(unknown.Body.Bytes(), &got)
	if got["error"] != agentapi.SessionEnded {
		t.Fatalf("error body = %v", got)
	}
	if dbtest.Count(t, d, `SELECT count(*) FROM events`) < 6 {
		t.Fatalf("expected opened+closed events")
	}
}

func TestValidateOpenProblemLength(t *testing.T) {
	exact := strings.Repeat("a", agentapi.MaxProblemRunes)
	if p, _, err := agentapi.ValidateOpen(exact, "claude-code", 0); err != nil || p != exact {
		t.Fatalf("4000 ASCII runes: p len=%d err=%v", len(p), err)
	}
	if _, _, err := agentapi.ValidateOpen(strings.Repeat("a", agentapi.MaxProblemRunes+1), "claude-code", 0); !errors.Is(err, agentapi.ErrNoProblem) {
		t.Fatalf("4001 ASCII runes = %v, want ErrNoProblem", err)
	}
	exactMulti := strings.Repeat("ж", agentapi.MaxProblemRunes)
	if p, _, err := agentapi.ValidateOpen(exactMulti, "codex", 0); err != nil || p != exactMulti {
		t.Fatalf("4000 multibyte runes: err=%v", err)
	}
	if _, _, err := agentapi.ValidateOpen(strings.Repeat("ж", agentapi.MaxProblemRunes+1), "codex", 0); !errors.Is(err, agentapi.ErrNoProblem) {
		t.Fatalf("4001 multibyte runes = %v, want ErrNoProblem", err)
	}
}

func TestReadBodyStreamingMaxBytes(t *testing.T) {
	ctx := context.Background()
	m, _, e, d := setupManager(t)

	var readOK bool
	var readCalled bool
	e.Group("/stream", m.Auth).PUT("/upload", func(c *echo.Context) error {
		readCalled = true
		_, ok, err := agentapi.ReadBody(c, "too big")
		readOK = ok
		if !ok {
			return err
		}
		return c.String(http.StatusOK, "should not happen")
	})

	id, tok, _, err := m.Open(ctx, agentapi.OpenInput{TargetID: 10, Problem: "stream", Agent: "claude-code", For: time.Hour}, "member:1")
	if err != nil {
		t.Fatal(err)
	}

	// Streaming/chunked body without Content-Length (io.Reader wrapper keeps ContentLength == -1).
	streamBody := func(s string) io.Reader { return struct{ io.Reader }{strings.NewReader(s)} }

	req := httptest.NewRequest(http.MethodPut, "/stream/upload", streamBody(strings.Repeat("x", 2048)))
	req.Header.Set("Authorization", "Bearer "+tok)
	if req.ContentLength != -1 {
		t.Fatalf("expected unknown ContentLength (-1), got %d", req.ContentLength)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if !readCalled || readOK {
		t.Fatalf("readCalled=%v readOK=%v, want true/false", readCalled, readOK)
	}
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413: %s", rec.Code, rec.Body.String())
	}
	// Verify 413 JSON response was written exactly once (single JSON object, no trailing writes).
	dec := json.NewDecoder(bytes.NewReader(rec.Body.Bytes()))
	var got map[string]string
	if err := dec.Decode(&got); err != nil || got["error"] != "too big" {
		t.Fatalf("body = %q, got = %v, err = %v", rec.Body.String(), got, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		t.Fatalf("expected single JSON response, got trailing data: %q (err=%v)", rec.Body.String(), err)
	}

	// Same streaming oversize through /agent/put must not increment saves or write a second status/body.
	req2 := httptest.NewRequest(http.MethodPut, "/agent/put", streamBody(strings.Repeat("y", 2048)))
	req2.Header.Set("Authorization", "Bearer "+tok)
	req2.Header.Set("If-Match", `"2"`)
	rec2 := httptest.NewRecorder()
	e.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("/agent/put streaming status = %d, want 413", rec2.Code)
	}
	sess, err := m.ByID(ctx, d.R, id)
	if err != nil || sess.Saves != 0 {
		t.Fatalf("saves = %d (err=%v), want 0", sess.Saves, err)
	}
}

func TestMaxRequestsCap(t *testing.T) {
	ctx := context.Background()
	m, clk, e, d := setupManager(t)

	id, tok, _, err := m.Open(ctx, agentapi.OpenInput{TargetID: 11, Problem: "cap", Agent: "codex", For: 2 * time.Hour}, "member:1")
	if err != nil {
		t.Fatal(err)
	}
	for i := range agentapi.MaxRequests {
		if i > 0 && i%agentapi.MaxPerMinute == 0 {
			clk.Advance(time.Minute)
		}
		if rec := doReq(e, http.MethodGet, "/agent/ping", tok, "", ""); rec.Code != http.StatusOK {
			t.Fatalf("req %d = %d: %s", i+1, rec.Code, rec.Body.String())
		}
	}
	// Advance past the current minute window so per-minute limit cannot trip.
	clk.Advance(time.Minute)
	for range 2 {
		rec := doReq(e, http.MethodGet, "/agent/ping", tok, "", "")
		if rec.Code != http.StatusTooManyRequests || rec.Header().Get("Retry-After") == "" {
			t.Fatalf("over-cap req = %d Retry-After=%q: %s", rec.Code, rec.Header().Get("Retry-After"), rec.Body.String())
		}
	}
	if sess, err := m.ByID(ctx, d.R, id); err != nil || sess.Requests != agentapi.MaxRequests {
		t.Fatalf("persisted requests = %d (err=%v), want %d", sess.Requests, err, agentapi.MaxRequests)
	}
}

func TestOpenClosesExpiredSessionAsExpired(t *testing.T) {
	ctx := context.Background()
	m, clk, _, d := setupManager(t)

	id1, _, _, err := m.Open(ctx, agentapi.OpenInput{TargetID: 12, Problem: "old", Agent: "claude-code", For: time.Hour}, "member:1")
	if err != nil {
		t.Fatal(err)
	}
	// Advance past expiry without calling Expire(), leaving session 1 open in DB.
	clk.Advance(2 * time.Hour)

	id2, _, _, err := m.Open(ctx, agentapi.OpenInput{TargetID: 12, Problem: "new", Agent: "codex", For: time.Hour}, "member:1")
	if err != nil || id2 == id1 {
		t.Fatalf("Open 2: id=%d err=%v", id2, err)
	}
	s1, err := m.ByID(ctx, d.R, id1)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Open() || s1.CloseReason != "expired" {
		t.Fatalf("expired prior session = open:%v close_reason:%q, want closed with close_reason=\"expired\"", s1.Open(), s1.CloseReason)
	}
}

func TestMalformedAuthorizationHeaders(t *testing.T) {
	ctx := context.Background()
	m, _, e, _ := setupManager(t)

	var tok string
	for range 10 {
		var err error
		_, tok, _, err = m.Open(ctx, agentapi.OpenInput{TargetID: 13, Problem: "auth", Agent: "other", For: time.Hour}, "member:1")
		if err != nil {
			t.Fatal(err)
		}
		if strings.ToLower(tok) != tok {
			break
		}
	}
	if strings.ToLower(tok) == tok {
		t.Fatal("generated token had no uppercase characters")
	}

	unknown := doReq(e, http.MethodGet, "/agent/ping", agentapi.NewToken(), "", "")
	if unknown.Code != http.StatusUnauthorized {
		t.Fatalf("unknown token = %d", unknown.Code)
	}

	headers := []struct {
		name string
		val  string
	}{
		{"empty", ""},
		{"bearer_only", "Bearer"},
		{"bearer_nope", "Bearer nope"},
		{"basic_scheme", "Basic " + tok},
		{"raw_tok_suffix", tok + "x"},
		{"bearer_tok_suffix", "Bearer " + tok + "x"},
		{"raw_lower_tok", strings.ToLower(tok)},
		{"bearer_lower_tok", "Bearer " + strings.ToLower(tok)},
	}
	for _, tc := range headers {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/agent/ping", nil)
			if tc.val != "" {
				req.Header.Set("Authorization", tc.val)
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("Authorization=%q: status %d, want 401", tc.val, rec.Code)
			}
			if rec.Body.String() != unknown.Body.String() || rec.Header().Get("WWW-Authenticate") != unknown.Header().Get("WWW-Authenticate") {
				t.Fatalf("Authorization=%q: response differs from unknown token: body=%q hdr=%q", tc.val, rec.Body.String(), rec.Header().Get("WWW-Authenticate"))
			}
		})
	}
}
