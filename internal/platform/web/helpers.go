package web

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

// ParamID parses a positive int64 route parameter, returning echo.ErrNotFound on error.
func ParamID(c *echo.Context, name string) (int64, error) {
	id, err := strconv.ParseInt(c.Param(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, echo.ErrNotFound
	}
	return id, nil
}

// ParamInt parses a positive int route parameter, returning echo.ErrNotFound on error.
func ParamInt(c *echo.Context, name string) (int, error) {
	n, err := strconv.Atoi(c.Param(name))
	if err != nil || n <= 0 {
		return 0, echo.ErrNotFound
	}
	return n, nil
}

// QueryID parses an optional int64 query parameter (0 when missing or invalid).
func QueryID(c *echo.Context, name string) int64 {
	n, _ := strconv.ParseInt(c.QueryParam(name), 10, 64)
	return n
}

// QueryInt parses an optional int query parameter (0 when missing or invalid).
func QueryInt(c *echo.Context, name string) int {
	n, _ := strconv.Atoi(c.QueryParam(name))
	return n
}

// FormID parses an optional int64 form value (0 when missing or invalid).
func FormID(c *echo.Context, name string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(c.FormValue(name)), 10, 64)
	return n
}

// FormIDs parses all positive int64 values of a repeated form field.
func FormIDs(c *echo.Context, name string) []int64 {
	vals, err := c.FormValues()
	if err != nil {
		return nil
	}
	var out []int64
	for _, s := range vals[name] {
		if id, err := strconv.ParseInt(s, 10, 64); err == nil && id > 0 {
			out = append(out, id)
		}
	}
	return out
}

// FormPrefixed collects form values whose key starts with prefix, stripping it.
func FormPrefixed(c *echo.Context, prefix string) map[string]string {
	out := map[string]string{}
	vals, err := c.FormValues()
	if err != nil {
		return out
	}
	for k, vs := range vals {
		if name, ok := strings.CutPrefix(k, prefix); ok && len(vs) > 0 {
			out[name] = vs[0]
		}
	}
	return out
}

// NotFound maps any matching sentinel error to echo.ErrNotFound.
func NotFound(err error, targets ...error) error {
	for _, t := range targets {
		if errors.Is(err, t) {
			return echo.ErrNotFound
		}
	}
	return err
}

// StatusError maps any matching sentinel error to an Echo HTTP error with code.
func StatusError(err error, code int, targets ...error) error {
	for _, t := range targets {
		if errors.Is(err, t) {
			return echo.NewHTTPError(code, err.Error())
		}
	}
	return err
}

// HTMX reports whether c is an htmx request.
func HTMX(c *echo.Context) bool { return FromContext(c.Request().Context()).HTMX }

// NoStore marks the response as not cacheable.
func NoStore(c *echo.Context) { c.Response().Header().Set("Cache-Control", "no-store") }

// ActorOf returns the signed-in member's actor string for c.
func ActorOf(c *echo.Context) string { return Actor(c.Request().Context()) }

// TranslateErrors translates a field -> i18n-key map using ctx's localizer.
func TranslateErrors[M ~map[string]string](ctx context.Context, fe M) map[string]string {
	out := make(map[string]string, len(fe))
	loc := i18n.From(ctx)
	for k, v := range fe {
		if loc.Has(v) {
			out[k] = loc.T(v)
		} else {
			out[k] = v
		}
	}
	return out
}

// MustWrite returns access.Forbidden(area) if the signed-in member cannot write owner's row.
func MustWrite(ctx context.Context, area access.Area, owner int64) error {
	if !Scope(ctx, area).Writes(owner) {
		return access.Forbidden(area)
	}
	return nil
}

// Download sends body as a file attachment with Content-Disposition.
func Download(c *echo.Context, filename, contentType string, body []byte) error {
	c.Response().Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	return c.Blob(http.StatusOK, contentType, body)
}

// FormFileOrText reads an uploaded multipart file (capped at maxBytes+1) if
// present, otherwise falls back to the text form field.
func FormFileOrText(c *echo.Context, fileField, textField string, maxBytes int64) (val string, uploaded bool, err error) {
	fh, ferr := c.FormFile(fileField)
	if ferr == nil && fh != nil && fh.Size > 0 {
		f, err := fh.Open()
		if err != nil {
			return "", false, err
		}
		defer func() { _ = f.Close() }()
		b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return "", false, err
		}
		return string(b), true, nil
	}
	return c.FormValue(textField), false, nil
}

// RecentActivity loads recent events for subject and formats them into ui.EventLines.
// format is optional: when non-nil it returns (key, text); if text != "" it is
// used directly, else key (when non-empty) overrides "event."+e.Type.
func RecentActivity(ctx context.Context, q sqlx.QueryerContext, subject events.Subject, subjectName string, limit int, format func(events.Event, i18n.Args) (key, text string)) ([]ui.EventLine, error) {
	list, err := events.List(ctx, q, events.Filter{Subject: subject, Limit: limit})
	if err != nil {
		return nil, err
	}
	loc := i18n.From(ctx)
	out := make([]ui.EventLine, 0, len(list))
	for _, e := range list {
		args := i18n.PlainArgs(e.Payload)
		args["subject"] = subjectName
		args["actor"] = ActorName(ctx, e.Actor)
		key := "event." + e.Type
		var text string
		if format != nil {
			k, tx := format(e, args)
			if tx != "" {
				text = tx
			} else if k != "" {
				key = k
			}
		}
		if text == "" {
			if loc.Has(key) {
				text = loc.T(key, args)
			} else {
				text = e.Type
			}
		}
		out = append(out, ui.EventLine{Time: loc.Ago(e.Time.Time), Text: text})
	}
	return out, nil
}

// Query builds query strings cleanly for filter chips and pagers.
type Query url.Values

// NewQuery copies initial non-empty key/value pairs into a Query.
func NewQuery(kv ...string) Query {
	q := url.Values{}
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			q.Set(kv[i], kv[i+1])
		}
	}
	return Query(q)
}

// With returns a copy of q with k set to v (or deleted when v == "").
func (q Query) With(k, v string) Query {
	cp := url.Values{}
	for key, vs := range q {
		cp[key] = append([]string(nil), vs...)
	}
	if v == "" {
		cp.Del(k)
	} else {
		cp.Set(k, v)
	}
	return Query(cp)
}

// Toggle sets k to v when current != v, otherwise clears k.
func (q Query) Toggle(k, v string) Query {
	if url.Values(q).Get(k) == v {
		return q.With(k, "")
	}
	return q.With(k, v)
}

// WithID wraps an Echo handler that loads an entity by route parameter name.
func WithID[T any](param string, load func(context.Context, int64) (T, error), fn func(*echo.Context, T) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id, err := ParamID(c, param)
		if err != nil {
			return err
		}
		v, err := load(c.Request().Context(), id)
		if err != nil {
			return err
		}
		return fn(c, v)
	}
}

// PostAct wraps a POST handler that loads an entity, runs act, and redirects.
func PostAct[T any](param string, load func(context.Context, int64) (T, error), act func(context.Context, T, string) error, redirect func(T) string) echo.HandlerFunc {
	return WithID(param, load, func(c *echo.Context, v T) error {
		if err := act(c.Request().Context(), v, ActorOf(c)); err != nil {
			return err
		}
		return Redirect(c, redirect(v))
	})
}

// Href encodes q onto base.
func (q Query) Href(base string) string {
	enc := url.Values(q).Encode()
	if enc == "" {
		return base
	}
	return base + "?" + enc
}
