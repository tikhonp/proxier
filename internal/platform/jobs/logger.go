package jobs

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"
	"sync"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

const (
	HeadLines       = 5000
	TailLines       = 5000
	MaxLineLength   = 4000
	truncatedSuffix = "… (truncated)"
	flushEvery      = 250 // ms
	flushLines      = 100
	Redacted        = "•••"
)

type pending struct {
	time    db.Time
	level   string
	step    string
	attempt int
	text    string
}

// Logger buffers, redacts, truncates and flushes a job's log lines.
type Logger struct {
	s     *System
	jobID int64
	now   func() db.Time

	flushMu sync.Mutex
	mu      sync.Mutex
	buf     []pending
	secrets []string // longest first, including query-escaped forms
	step    string
	attempt int
	kick    chan struct{}
}

func newLogger(s *System, jobID int64) *Logger {
	return &Logger{s: s, jobID: jobID, now: s.now, kick: make(chan struct{}, 1)}
}

func (l *Logger) Debug(format string, args ...any) { l.add("debug", fmt.Sprintf(format, args...)) }
func (l *Logger) Info(format string, args ...any)  { l.add("info", fmt.Sprintf(format, args...)) }
func (l *Logger) Warn(format string, args ...any)  { l.add("warn", fmt.Sprintf(format, args...)) }
func (l *Logger) Error(format string, args ...any) { l.add("error", fmt.Sprintf(format, args...)) }

// Redact registers more secrets for this job. Empty values are ignored.
func (l *Logger) Redact(secrets ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, v := range secrets {
		if v == "" {
			continue
		}
		for _, form := range []string{v, url.QueryEscape(v)} {
			if !slices.Contains(l.secrets, form) {
				l.secrets = append(l.secrets, form)
			}
		}
	}
	slices.SortStableFunc(l.secrets, func(a, b string) int { return len(b) - len(a) })
}

func (l *Logger) redactLocked(text string) string {
	for _, sec := range l.secrets {
		text = strings.ReplaceAll(text, sec, Redacted)
	}
	return text
}

func (l *Logger) redactErr(err error) error {
	l.mu.Lock()
	text := l.redactLocked(err.Error())
	l.mu.Unlock()
	if text == err.Error() {
		return err
	}
	return redactedError{err, text}
}

type redactedError struct {
	err  error
	text string
}

func (e redactedError) Error() string { return e.text }
func (e redactedError) Unwrap() error { return e.err }

func (l *Logger) setStep(name string, attempt int) {
	l.mu.Lock()
	l.step, l.attempt = name, attempt
	l.mu.Unlock()
}

func (l *Logger) add(level, text string) {
	l.mu.Lock()
	text = l.redactLocked(text)
	if r := []rune(text); len(r) > MaxLineLength {
		text = string(r[:MaxLineLength]) + truncatedSuffix
	}
	l.buf = append(l.buf, pending{l.now(), level, l.step, l.attempt, text})
	full := len(l.buf) >= flushLines
	l.mu.Unlock()
	if full {
		select {
		case l.kick <- struct{}{}:
		default:
		}
	}
}

// Writer splits streamed output into lines at level; Close flushes a trailing partial line.
func (l *Logger) Writer(level string) io.WriteCloser { return &lineWriter{l: l, level: level} }

type lineWriter struct {
	l     *Logger
	level string
	part  string
}

func (w *lineWriter) Write(p []byte) (int, error) {
	w.part += string(p)
	for {
		line, rest, ok := strings.Cut(w.part, "\n")
		if !ok {
			return len(p), nil
		}
		w.l.add(w.level, strings.TrimRight(line, "\r"))
		w.part = rest
	}
}

func (w *lineWriter) Close() error {
	if w.part != "" {
		w.l.add(w.level, strings.TrimRight(w.part, "\r"))
		w.part = ""
	}
	return nil
}

// Flush writes buffered lines to the database.
func (l *Logger) Flush(ctx context.Context) error {
	l.flushMu.Lock()
	defer l.flushMu.Unlock()
	l.mu.Lock()
	lines := l.buf
	l.buf = nil
	l.mu.Unlock()
	if len(lines) == 0 {
		return nil
	}
	if err := l.s.d.Write(ctx, func(tx *sqlx.Tx) error { return appendLines(ctx, tx, l.jobID, lines) }); err != nil {
		l.mu.Lock()
		l.buf = append(lines, l.buf...)
		l.mu.Unlock()
		return err
	}
	l.s.hub.notify(l.jobID)
	return nil
}

func appendLines(ctx context.Context, tx *sqlx.Tx, jobID int64, lines []pending) error {
	st, err := db.Get[struct {
		Count   int `db:"log_lines"`
		Dropped int `db:"log_dropped"`
	}](ctx, tx, `SELECT log_lines, log_dropped FROM jobs WHERE id = ?`, jobID)
	if err != nil {
		return err
	}
	count := st.Count
	rows, seqs := make([]pending, 0, len(lines)+1), make([]int, 0, len(lines)+1)
	for _, p := range lines {
		count++
		if count == HeadLines+1 {
			rows, seqs = append(rows, pending{time: p.time, level: "marker"}), append(seqs, 0)
		}
		rows, seqs = append(rows, p), append(seqs, count)
	}
	for len(rows) > 0 {
		n := min(100, len(rows))
		args := make([]any, 0, n*7)
		for i := range n {
			p := rows[i]
			args = append(args, jobID, seqs[i], p.time, p.level, p.step, p.attempt, p.text)
		}
		q := `INSERT INTO job_log_lines (job_id, seq, time, level, step, attempt, text) VALUES ` +
			strings.TrimSuffix(strings.Repeat("(?,?,?,?,?,?,?),", n), ",")
		if err := db.Exec(ctx, tx, q, args...); err != nil {
			return err
		}
		rows, seqs = rows[n:], seqs[n:]
	}
	dropped := st.Dropped
	if keep := HeadLines + TailLines; count > keep {
		dropped = count - keep
		if err := db.Exec(ctx, tx, `DELETE FROM job_log_lines WHERE job_id = ? AND seq > ? AND seq <= ?`, jobID, HeadLines, count-TailLines); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE job_log_lines SET text = ? WHERE job_id = ? AND seq = 0`, fmt.Sprintf("… %d lines dropped …", dropped), jobID); err != nil {
			return err
		}
	}
	return db.Exec(ctx, tx, `UPDATE jobs SET log_lines = ?, log_dropped = ? WHERE id = ?`, count, dropped, jobID)
}

func (s *System) logSystem(ctx context.Context, tx *sqlx.Tx, jobID int64, level, step string, attempt int, text string) error {
	return appendLines(ctx, tx, jobID, []pending{{s.now(), level, step, attempt, text}})
}

// LogLine appends a line to a job's log inside the caller's transaction.
func (s *System) LogLine(ctx context.Context, tx *sqlx.Tx, jobID int64, level, text string) error {
	return s.logSystem(ctx, tx, jobID, level, "", 0, text)
}
