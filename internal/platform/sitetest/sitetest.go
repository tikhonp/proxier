// Package sitetest runs the whole HTTP app in tests: the platform with its
// migrations, the first member, and requests through the real route tree. Only tests
// import it.
package sitetest

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/testwait"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// Owner is member 1 with the full Owner preset grant.
var Owner = access.Who{Member: 1, Grant: access.PresetOwner.Grant()}

// HX is the htmx request header.
var HX = http.Header{"Hx-Request": {"true"}}

const (
	Username = "admin"
	Password = "correct horse battery"
	// DefaultAddr is the socket address of requests that name none.
	DefaultAddr = "192.0.2.1:4000"
)

// Options tune the site.
type Options struct {
	HTTPS          bool
	TrustedProxies []netip.Prefix
	Modules        []module.Module
	NoMember       bool
	// BaseURL replaces http(s)://proxier.test, for a site a real browser opens.
	BaseURL *url.URL
	// Log receives the app's log as text (the request log included); nil
	// discards it.
	Log io.Writer
}

// Site is a running app.
type Site struct {
	T       *testing.T
	App     *platform.App
	Handler http.Handler
	Now     time.Time // the clock of auth; move it with Advance

	clockMu sync.Mutex
	stopJob func()
	stopDis func()
}

// New opens, migrates and (unless NoMember) creates the first member.
func New(t *testing.T, o Options) *Site {
	t.Helper()
	tz, _ := time.LoadLocation("Europe/Moscow")
	scheme := "http"
	if o.HTTPS {
		scheme = "https"
	}
	base := &url.URL{Scheme: scheme, Host: "proxier.test"}
	if o.BaseURL != nil {
		base = o.BaseURL
	}
	cfg := &config.Config{
		DataDir:        t.TempDir() + "/data",
		MasterKey:      bytes.Repeat([]byte{7}, config.MasterKeySize),
		BaseURL:        base,
		TrustedProxies: o.TrustedProxies,
		TZ:             tz,
	}
	logTo := o.Log
	if logTo == nil {
		logTo = io.Discard
	}
	sources := []db.MigrationSource{dbtest.Platform}
	for _, m := range o.Modules {
		sources = append(sources, m)
	}
	dbtest.Seed(t, cfg.DatabasePath(), sources...)
	app, err := platform.Open(cfg, slog.New(slog.NewTextHandler(logTo, nil)), o.Modules...)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = app.Close() })
	if err := app.Migrate(context.Background()); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	s := &Site{T: t, App: app, Now: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)}
	app.Auth.Params = auth.Params{Memory: 1024, Time: 1, Threads: 1}
	app.Auth.Now = s.Clock
	app.Auth.Sleep = func(context.Context, time.Duration) {}
	s.Handler = app.HTTP()
	if !o.NoMember {
		if err := app.Auth.CreateFirstMember(context.Background(), Username, Password); err != nil {
			t.Fatalf("create the first member: %v", err)
		}
	}
	return s
}

// Clock returns the site's current fake time safely for concurrent goroutines.
func (s *Site) Clock() time.Time {
	s.clockMu.Lock()
	defer s.clockMu.Unlock()
	return s.Now
}

// SetNow sets the site's fake time safely for concurrent goroutines.
func (s *Site) SetNow(t time.Time) {
	s.clockMu.Lock()
	s.Now = t
	s.clockMu.Unlock()
}

// Advance moves the clock.
func (s *Site) Advance(d time.Duration) {
	s.clockMu.Lock()
	s.Now = s.Now.Add(d)
	s.clockMu.Unlock()
}

// StartJobs starts the app's job pools with fast test poll intervals and stops
// them automatically on test cleanup.
func (s *Site) StartJobs() {
	s.T.Helper()
	if s.stopJob != nil {
		return
	}
	s.App.Jobs.Poll = 5 * time.Millisecond
	s.App.Jobs.SchedulerPoll = 20 * time.Millisecond
	s.App.Jobs.Grace = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := s.App.Jobs.Start(ctx); err != nil {
			s.T.Errorf("jobs.Start: %v", err)
		}
	}()
	var once sync.Once
	s.stopJob = func() { once.Do(func() { cancel(); <-done; s.stopJob = nil }) }
	s.T.Cleanup(s.stopJob)
}

// StopJobs stops running job pools if started.
func (s *Site) StopJobs() {
	if s.stopJob != nil {
		s.stopJob()
	}
}

// StartDispatcher starts the event dispatcher and stops it on cleanup.
func (s *Site) StartDispatcher() {
	s.T.Helper()
	if s.stopDis != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = s.App.Dispatcher.Start(ctx)
	}()
	var once sync.Once
	s.stopDis = func() { once.Do(func() { cancel(); <-done; s.stopDis = nil }) }
	s.T.Cleanup(s.stopDis)
}

// StopDispatcher stops the event dispatcher if started.
func (s *Site) StopDispatcher() {
	if s.stopDis != nil {
		s.stopDis()
	}
}

// Drain waits until no jobs are running, interrupted, or due at the current clock.
func (s *Site) Drain() {
	s.T.Helper()
	deadline := testwait.Deadline(60 * time.Second)
	calm := 0
	for time.Now().Before(deadline) {
		var n int
		if err := s.App.DB.R.Get(&n, `
			SELECT count(*) FROM jobs
			WHERE state IN ('running', 'interrupted') OR (state = 'queued' AND run_after <= ?)`, db.At(s.App.Jobs.Now())); err != nil {
			s.T.Fatal(err)
		}
		if n == 0 {
			if calm++; calm >= 3 {
				return
			}
		} else {
			calm = 0
		}
		time.Sleep(10 * time.Millisecond)
	}
	s.T.Fatal("jobs did not become idle")
}

// RunSchedule enqueues the named schedule's job immediately and returns its ID.
func (s *Site) RunSchedule(name string) int64 {
	s.T.Helper()
	ctx := context.Background()
	for _, mod := range s.App.Modules {
		jd, ok := mod.(module.JobDeclarer)
		if !ok {
			continue
		}
		for _, sc := range jd.Schedules() {
			if sc.Name != name {
				continue
			}
			req, err := sc.Request(ctx)
			if err != nil {
				s.T.Fatal(err)
			}
			req.CreatedBy = "schedule:" + name
			e, err := s.App.Jobs.EnqueueNow(ctx, req)
			if err != nil {
				s.T.Fatal(err)
			}
			return e.ID
		}
	}
	s.T.Fatalf("no schedule %s", name)
	return 0
}

// Events returns recorded events of typ (or all when typ == ""), oldest first.
func (s *Site) Events(typ string) []events.Event {
	s.T.Helper()
	list, err := events.List(context.Background(), s.App.DB.R, events.Filter{Type: typ, Limit: 200})
	if err != nil {
		s.T.Fatal(err)
	}
	slices.Reverse(list)
	return list
}

// LastJob returns the newest job of typ.
func (s *Site) LastJob(typ string) jobs.Job {
	s.T.Helper()
	list, err := s.App.Jobs.List(context.Background(), jobs.Filter{Type: typ, Limit: 1})
	if err != nil {
		s.T.Fatal(err)
	}
	if len(list) == 0 {
		s.T.Fatalf("no job of type %s", typ)
	}
	return list[0]
}

// JobLog returns all log lines of job id joined with newlines.
func (s *Site) JobLog(id int64) string {
	s.T.Helper()
	lines, err := s.App.Jobs.LogAfter(context.Background(), id, 0, 2000)
	if err != nil {
		s.T.Fatal(err)
	}
	var b strings.Builder
	for _, l := range lines {
		b.WriteString(l.Text)
		b.WriteByte('\n')
	}
	return b.String()
}

// Exec runs a SQL write statement on the site's database.
func (s *Site) Exec(query string, args ...any) {
	s.T.Helper()
	dbtest.MustExec(s.T, s.App.DB, query, args...)
}

// Count runs a single-int SQL query on the site's database.
func (s *Site) Count(query string, args ...any) int {
	s.T.Helper()
	return dbtest.Count(s.T, s.App.DB, query, args...)
}

// WaitFor polls cond up to 30 seconds (scaled by testwait).
func (s *Site) WaitFor(what string, cond func() bool) {
	s.T.Helper()
	dbtest.WaitFor(s.T, 30*time.Second, what, cond)
}

// Req is one request.
type Req struct {
	Method, Path string
	Form         url.Values
	Header       http.Header
	Cookies      []*http.Cookie
	Addr         string // socket address; DefaultAddr when empty
	Body         []byte // a raw body (multipart); used instead of Form
	ContentType  string
}

// Do serves r and returns the recorded response.
func (s *Site) Do(r Req) *httptest.ResponseRecorder {
	s.T.Helper()
	method := r.Method
	if method == "" {
		method = http.MethodGet
	}
	var body io.Reader
	if r.Form != nil {
		body = strings.NewReader(r.Form.Encode())
	}
	if r.Body != nil {
		body = bytes.NewReader(r.Body)
	}
	req := httptest.NewRequest(method, r.Path, body)
	if r.Form != nil {
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if r.Body != nil {
		req.Header.Set("Content-Type", r.ContentType)
	}
	for k, vs := range r.Header {
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	for _, c := range r.Cookies {
		req.AddCookie(c)
	}
	req.RemoteAddr = DefaultAddr
	if r.Addr != "" {
		req.RemoteAddr = r.Addr
	}
	rec := httptest.NewRecorder()
	s.Handler.ServeHTTP(rec, req)
	return rec
}

// Login is a signed-in browser.
type Login struct {
	Site   *Site
	Cookie *http.Cookie
	Token  string
	CSRF   string
	ID     int64 // the session
	Member int64
}

// SignIn signs the admin in from addr ("" for the default) and returns the browser.
func (s *Site) SignIn(addr string) *Login {
	s.T.Helper()
	res, err := s.App.Auth.SignIn(context.Background(), Username, Password, hostOf(addr), "Mozilla/5.0 (Macintosh) Chrome/120 Safari/537")
	if err != nil {
		s.T.Fatalf("sign in: %v", err)
	}
	return &Login{
		Site:   s,
		Cookie: &http.Cookie{Name: web.CookieName(s.App.Cfg.BaseURL.Scheme == "https"), Value: res.Session.Token},
		Token:  res.Session.Token, CSRF: res.Session.CSRF, ID: res.Session.ID, Member: res.Session.MemberID,
	}
}

func hostOf(addr string) string {
	if addr == "" {
		addr = DefaultAddr
	}
	if ap, err := netip.ParseAddrPort(addr); err == nil {
		return ap.Addr().String()
	}
	return addr
}

// Join adds a member with grant g the way Settings → Members does, by member
// 1 through a setup link, and returns them signed in from addr ("" for the
// default). Their password is Password.
func (s *Site) Join(username string, g access.Grant, addr string) *Login {
	s.T.Helper()
	ctx := context.Background()
	_, token, err := s.App.Auth.AddMember(ctx, auth.Session{MemberID: 1}, Password, username, g)
	if err != nil {
		s.T.Fatalf("add %s: %v", username, err)
	}
	res, err := s.App.Auth.CompleteSetup(ctx, token, Password, "en", hostOf(addr), "Mozilla/5.0 (Macintosh) Chrome/120 Safari/537")
	if err != nil {
		s.T.Fatalf("set up %s: %v", username, err)
	}
	return &Login{
		Site:   s,
		Cookie: &http.Cookie{Name: web.CookieName(s.App.Cfg.BaseURL.Scheme == "https"), Value: res.Session.Token},
		Token:  res.Session.Token, CSRF: res.Session.CSRF, ID: res.Session.ID, Member: res.Session.MemberID,
	}
}

// Get is a signed-in GET.
func (l *Login) Get(path string, h ...http.Header) *httptest.ResponseRecorder {
	r := Req{Path: path, Cookies: []*http.Cookie{l.Cookie}}
	if len(h) > 0 {
		r.Header = h[0]
	}
	return l.Site.Do(r)
}

// Post is a signed-in POST with the CSRF field filled in.
func (l *Login) Post(path string, form url.Values, h ...http.Header) *httptest.ResponseRecorder {
	if form == nil {
		form = url.Values{}
	}
	if form.Get("_csrf") == "" {
		form.Set("_csrf", l.CSRF)
	}
	r := Req{Method: http.MethodPost, Path: path, Form: form, Cookies: []*http.Cookie{l.Cookie}}
	if len(h) > 0 {
		r.Header = h[0]
	}
	return l.Site.Do(r)
}

// MustGet performs a signed-in GET, asserting status 200 and returning the body.
func (l *Login) MustGet(path string, h ...http.Header) string {
	l.Site.T.Helper()
	rec := l.Get(path, h...)
	if rec.Code != http.StatusOK {
		l.Site.T.Fatalf("GET %s = %d: %s", path, rec.Code, Excerpt(rec.Body.String()))
	}
	return rec.Body.String()
}

// MustPost performs a signed-in POST asserting wantCode and returning the body.
func (l *Login) MustPost(path string, form url.Values, wantCode int, h ...http.Header) string {
	l.Site.T.Helper()
	rec := l.Post(path, form, h...)
	if rec.Code != wantCode {
		l.Site.T.Fatalf("POST %s = %d, want %d: %s", path, rec.Code, wantCode, Excerpt(rec.Body.String()))
	}
	return rec.Body.String()
}

// MustRedirect performs a signed-in POST asserting 303 and a Location matching wantLoc
// (or prefix when wantLoc ends with "*").
func (l *Login) MustRedirect(path string, form url.Values, wantLoc string) string {
	l.Site.T.Helper()
	rec := l.Post(path, form)
	if rec.Code != http.StatusSeeOther {
		l.Site.T.Fatalf("POST %s = %d, want 303: %s", path, rec.Code, Excerpt(rec.Body.String()))
	}
	loc := rec.Header().Get("Location")
	if wantLoc != "" {
		if p, ok := strings.CutSuffix(wantLoc, "*"); ok {
			if !strings.HasPrefix(loc, p) {
				l.Site.T.Fatalf("POST %s Location = %q, want prefix %q", path, loc, p)
			}
		} else if loc != wantLoc {
			l.Site.T.Fatalf("POST %s Location = %q, want %q", path, loc, wantLoc)
		}
	}
	return loc
}

// File is an uploaded file of PostMultipart.
type File struct {
	Name string
	Data []byte
}

// PostMultipart is a signed-in multipart POST (an upload) with the CSRF field
// filled in.
func (l *Login) PostMultipart(path string, fields url.Values, files map[string]File) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	if fields.Get("_csrf") == "" {
		if fields == nil {
			fields = url.Values{}
		}
		fields.Set("_csrf", l.CSRF)
	}
	for k, vs := range fields {
		for _, v := range vs {
			_ = w.WriteField(k, v)
		}
	}
	for k, f := range files {
		fw, _ := w.CreateFormFile(k, f.Name)
		_, _ = fw.Write(f.Data)
	}
	_ = w.Close()
	return l.Site.Do(Req{Method: http.MethodPost, Path: path, Body: buf.Bytes(), ContentType: w.FormDataContentType(), Cookies: []*http.Cookie{l.Cookie}})
}
