package web_test

import (
	"bytes"
	"context"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func TestLoadSectionValuesDoesNotOverlaySecrets(t *testing.T) {
	ctx, d := context.Background(), dbtest.Open(t)
	v, err := vault.New(bytes.Repeat([]byte{3}, vault.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	ev := events.NewCatalog()
	if err := ev.Declare(settings.ChangedEvent); err != nil {
		t.Fatal(err)
	}
	st := settings.New(d, v, ev)
	sec := settings.Section{
		Name:   "demo",
		Module: "platform",
		Fields: []settings.Field{
			{Key: "demo.name", Kind: settings.String, Default: "Proxier"},
			{Key: "demo.secret_set", Kind: settings.Secret},
			{Key: "demo.secret_unset", Kind: settings.Secret},
		},
	}
	if err := st.Register(sec); err != nil {
		t.Fatal(err)
	}
	if err := st.Set(ctx, events.MemberActor(1), "demo", map[string]string{"demo.secret_set": "stored-secret"}); err != nil {
		t.Fatal(err)
	}

	got, err := web.LoadSectionValues(ctx, st, sec, map[string]string{
		"demo.name":         "Draft Name",
		"demo.secret_set":   "submitted-override",
		"demo.secret_unset": "submitted-new-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	byKey := map[string]settings.Value{}
	for _, val := range got {
		byKey[val.Field.Key] = val
	}
	if byKey["demo.name"].Value != "Draft Name" {
		t.Fatalf("demo.name = %q, want %q", byKey["demo.name"].Value, "Draft Name")
	}
	if byKey["demo.secret_set"].Value != "stored-secret" {
		t.Fatalf("demo.secret_set = %q, want %q (must not overlay submitted secret)", byKey["demo.secret_set"].Value, "stored-secret")
	}
	if byKey["demo.secret_unset"].Value != "" {
		t.Fatalf("demo.secret_unset = %q, want empty (must not overlay submitted secret)", byKey["demo.secret_unset"].Value)
	}
}

func TestReadSectionForm(t *testing.T) {
	sec := settings.Section{
		Name:   "demo",
		Module: "platform",
		Fields: []settings.Field{
			{Key: "demo.name", Kind: settings.String},
			{Key: "demo.note", Kind: settings.String},
			{Key: "demo.token", Kind: settings.Secret},
			{Key: "demo.key", Kind: settings.Secret},
		},
	}

	readForm := func(form url.Values) map[string]string {
		t.Helper()
		e := echo.New()
		var got map[string]string
		e.POST("/s", func(c *echo.Context) error {
			got = web.ReadSectionForm(c, sec)
			return c.NoContent(http.StatusOK)
		})
		req := httptest.NewRequest(http.MethodPost, "/s", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d", rec.Code)
		}
		return got
	}

	// Partial form: demo.note omitted (stays absent), demo.token empty without clear (stays absent),
	// demo.key empty with clear.demo.key=1 (present as "").
	got := readForm(url.Values{
		"demo.name":      {"hello"},
		"demo.token":     {""},
		"demo.key":       {""},
		"clear.demo.key": {"1"},
	})
	if got["demo.name"] != "hello" {
		t.Fatalf("demo.name = %q, want hello", got["demo.name"])
	}
	if _, ok := got["demo.note"]; ok {
		t.Fatalf("omitted non-secret demo.note should not be present: %+v", got)
	}
	if _, ok := got["demo.token"]; ok {
		t.Fatalf("empty secret without clear.<key> should not be present: %+v", got)
	}
	if v, ok := got["demo.key"]; !ok || v != "" {
		t.Fatalf("cleared secret demo.key = (%q, %v), want (\"\", true)", v, ok)
	}

	// Explicitly submitted empty non-secret is included; non-empty secret overrides clear.<key>.
	got2 := readForm(url.Values{
		"demo.note":        {""},
		"demo.token":       {"new-secret"},
		"clear.demo.token": {"1"},
	})
	if v, ok := got2["demo.note"]; !ok || v != "" {
		t.Fatalf("submitted empty demo.note = (%q, %v), want (\"\", true)", v, ok)
	}
	if got2["demo.token"] != "new-secret" {
		t.Fatalf("demo.token = %q, want new-secret", got2["demo.token"])
	}
	if _, ok := got2["demo.name"]; ok {
		t.Fatalf("omitted demo.name should not be present: %+v", got2)
	}
}

func TestFormFileOrText(t *testing.T) {
	run := func(req *http.Request, maxBytes int64) (string, bool, error) {
		t.Helper()
		e := echo.New()
		var val string
		var uploaded bool
		var err error
		e.POST("/u", func(c *echo.Context) error {
			val, uploaded, err = web.FormFileOrText(c, "file", "text", maxBytes)
			return c.NoContent(http.StatusOK)
		})
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return val, uploaded, err
	}

	multipartReq := func(fileContent, text string) *http.Request {
		t.Helper()
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		if fileContent != "" || text == "with-empty-file" {
			fw, err := w.CreateFormFile("file", "upload.txt")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := fw.Write([]byte(fileContent)); err != nil {
				t.Fatal(err)
			}
		}
		if text != "" {
			if err := w.WriteField("text", text); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/u", &body)
		req.Header.Set("Content-Type", w.FormDataContentType())
		return req
	}

	// File exceeding maxBytes is capped at maxBytes+1 bytes.
	val, uploaded, err := run(multipartReq("0123456789abcdef", "fallback"), 10)
	if err != nil || !uploaded || val != "0123456789a" || len(val) != 11 {
		t.Fatalf("over-cap upload = (%q, %v, %v), want (\"0123456789a\", true, nil)", val, uploaded, err)
	}

	// File within maxBytes is read completely.
	val, uploaded, err = run(multipartReq("hello", "fallback"), 10)
	if err != nil || !uploaded || val != "hello" {
		t.Fatalf("small upload = (%q, %v, %v), want (\"hello\", true, nil)", val, uploaded, err)
	}

	// Empty uploaded file falls back to text field.
	val, uploaded, err = run(multipartReq("", "with-empty-file"), 10)
	if err != nil || uploaded || val != "with-empty-file" {
		t.Fatalf("empty file fallback = (%q, %v, %v), want (\"with-empty-file\", false, nil)", val, uploaded, err)
	}

	// Plain urlencoded form falls back to text field.
	form := url.Values{"text": {"plain-text"}}
	req := httptest.NewRequest(http.MethodPost, "/u", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	val, uploaded, err = run(req, 10)
	if err != nil || uploaded || val != "plain-text" {
		t.Fatalf("plain form = (%q, %v, %v), want (\"plain-text\", false, nil)", val, uploaded, err)
	}
}

func TestParamID(t *testing.T) {
	e := echo.New()
	var gotID int64
	var gotErr error
	e.GET("/items/:id", func(c *echo.Context) error {
		gotID, gotErr = web.ParamID(c, "id")
		return c.NoContent(http.StatusOK)
	})

	call := func(raw string) (int64, error) {
		gotID, gotErr = 0, nil
		e.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/items/"+raw, nil))
		return gotID, gotErr
	}

	for _, tc := range []struct {
		raw  string
		want int64
		ok   bool
	}{
		{"1", 1, true},
		{"42", 42, true},
		{"0", 0, false},
		{"-1", 0, false},
		{"-999", 0, false},
		{"abc", 0, false},
		{"99999999999999999999999", 0, false},
	} {
		id, err := call(tc.raw)
		if tc.ok {
			if err != nil || id != tc.want {
				t.Errorf("ParamID(%q) = (%d, %v), want (%d, nil)", tc.raw, id, err, tc.want)
			}
		} else if !errors.Is(err, echo.ErrNotFound) || id != 0 {
			t.Errorf("ParamID(%q) = (%d, %v), want (0, echo.ErrNotFound)", tc.raw, id, err)
		}
	}
}

func TestFormID(t *testing.T) {
	e := echo.New()
	var got int64
	e.POST("/f", func(c *echo.Context) error {
		got = web.FormID(c, "id")
		return c.NoContent(http.StatusOK)
	})

	for _, tc := range []struct {
		raw  string
		want int64
	}{
		{"42", 42},
		{"  42  ", 42},
		{"\t7\n", 7},
		{"", 0},
		{"   ", 0},
		{"abc", 0},
	} {
		form := url.Values{"id": {tc.raw}}
		req := httptest.NewRequest(http.MethodPost, "/f", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		e.ServeHTTP(httptest.NewRecorder(), req)
		if got != tc.want {
			t.Errorf("FormID(%q) = %d, want %d", tc.raw, got, tc.want)
		}
	}
}

func TestQueryWithAndToggle(t *testing.T) {
	q := web.NewQuery("a", "1", "empty", "")
	if got := q.Href("/items"); got != "/items?a=1" {
		t.Fatalf("NewQuery = %q, want /items?a=1", got)
	}

	q2 := q.With("b", "2")
	if got := q2.Href("/items"); got != "/items?a=1&b=2" {
		t.Fatalf("With(b,2) = %q, want /items?a=1&b=2", got)
	}
	if got := q.Href("/items"); got != "/items?a=1" {
		t.Fatalf("With mutated original query: %q", got)
	}

	q3 := q2.With("a", "")
	if got := q3.Href("/items"); got != "/items?b=2" {
		t.Fatalf("With(a,\"\") = %q, want /items?b=2", got)
	}
	if got := q2.Href("/items"); got != "/items?a=1&b=2" {
		t.Fatalf("With delete mutated source query: %q", got)
	}

	if got := q.With("a", "").Href("/items"); got != "/items" {
		t.Fatalf("empty Href = %q, want /items", got)
	}

	t1 := q.Toggle("state", "failed")
	if got := t1.Href("/items"); got != "/items?a=1&state=failed" {
		t.Fatalf("Toggle set = %q, want /items?a=1&state=failed", got)
	}
	t2 := t1.Toggle("state", "failed")
	if got := t2.Href("/items"); got != "/items?a=1" {
		t.Fatalf("Toggle clear = %q, want /items?a=1", got)
	}
	t3 := t1.Toggle("state", "running")
	if got := t3.Href("/items"); got != "/items?a=1&state=running" {
		t.Fatalf("Toggle switch = %q, want /items?a=1&state=running", got)
	}
}
