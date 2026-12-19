// Package finding defines validation findings shared by manifest, render, and validate.
package finding

import (
	"fmt"
	"slices"
)

type Severity string

const (
	Error   Severity = "error"
	Warning Severity = "warning"
)

type Finding struct {
	Severity Severity `json:"severity"`
	Check    string   `json:"check"`
	Path     string   `json:"path"`
	Line     int      `json:"line"`
	Message  string   `json:"message"`
}

func (f Finding) String() string {
	loc := f.Path
	if f.Line > 0 {
		loc = fmt.Sprintf("%s:%d", f.Path, f.Line)
	}
	if loc == "" {
		return fmt.Sprintf("%s: %s: %s", f.Severity, f.Check, f.Message)
	}
	return fmt.Sprintf("%s: %s: %s: %s", f.Severity, f.Check, loc, f.Message)
}

func Errorf(check, path string, line int, format string, args ...any) Finding {
	return Finding{Error, check, path, line, fmt.Sprintf(format, args...)}
}
func Warnf(check, path string, line int, format string, args ...any) Finding {
	return Finding{Warning, check, path, line, fmt.Sprintf(format, args...)}
}

type Report struct{ Findings []Finding }

func (r Report) OK() bool {
	return !slices.ContainsFunc(r.Findings, func(f Finding) bool { return f.Severity == Error })
}
func (r Report) Errors() []Finding   { return r.of(Error) }
func (r Report) Warnings() []Finding { return r.of(Warning) }
func (r Report) of(s Severity) (out []Finding) {
	for _, f := range r.Findings {
		if f.Severity == s {
			out = append(out, f)
		}
	}
	return out
}
func (r Report) ByPath() map[string][]Finding {
	out := map[string][]Finding{}
	for _, f := range r.Findings {
		out[f.Path] = append(out[f.Path], f)
	}
	return out
}
