// Package params reads a router script's PARAMETERS block (ADR 0011) and writes
// values back as RouterOS literals without touching any other bytes.
package params

import (
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	Error         = "error"
	Warning       = "warning"
	FillLink      = "subscription-link"
	FillList      = "routing-address-list"
	FillForwarder = "routing-doh-forwarder"
	FillKey       = "proxier-ssh-key"
)

var (
	FillKinds  = []string{FillLink, FillList, FillForwarder, FillKey}
	ErrUnknown = errors.New("params: not a parameter of the script")
	ErrControl = errors.New("params.err.control")
	ErrBare    = errors.New("params.err.bare")
)

type Annotations struct {
	Secret, Required bool
	Choices          []string
	Pattern, Fill    string
}

func (a Annotations) Strings() []string {
	var out []string
	if a.Fill != "" {
		out = append(out, "@fill "+a.Fill)
	}
	if a.Secret {
		out = append(out, "@secret")
	}
	if a.Required {
		out = append(out, "@required")
	}
	if len(a.Choices) > 0 {
		out = append(out, "@choices "+strings.Join(a.Choices, "|"))
	}
	if a.Pattern != "" {
		out = append(out, "@pattern "+a.Pattern)
	}
	return out
}

type Param struct {
	Name, Default, Literal, Description string
	Line                                int
	Bare                                bool
	Annotations                         Annotations
	at                                  int
}

func (p Param) IsSecret() bool { return p.Annotations.Secret || p.Annotations.Fill == FillLink }

type Computed struct {
	Name, Expr, Description string
	Line                    int
}

type Item struct {
	Param    *Param
	Computed *Computed
}

func (it Item) Name() string {
	if it.Param != nil {
		return it.Param.Name
	}
	return it.Computed.Name
}

func (it Item) Description() string {
	if it.Param != nil {
		return it.Param.Description
	}
	return it.Computed.Description
}

type Group struct {
	Heading string
	Items   []Item
}

type Finding struct {
	Line     int            `json:"line"`
	Severity string         `json:"severity"`
	Key      string         `json:"key"`
	Args     map[string]any `json:"args,omitempty"`
}

type Script struct {
	Block, Ended bool
	Start, End   int
	Params       []Param
	Computed     []Computed
	Groups       []Group
	Findings     []Finding
}

func (s Script) Param(name string) (Param, bool) {
	if i := slices.IndexFunc(s.Params, func(p Param) bool { return p.Name == name }); i >= 0 {
		return s.Params[i], true
	}
	return Param{}, false
}

func SplitFindings(fs []Finding) (errs, warns []Finding) {
	for _, f := range fs {
		if f.Severity == Error {
			errs = append(errs, f)
		} else {
			warns = append(warns, f)
		}
	}
	return errs, warns
}

func (s Script) Errors() []Finding   { e, _ := SplitFindings(s.Findings); return e }
func (s Script) Warnings() []Finding { _, w := SplitFindings(s.Findings); return w }

func (s Script) Values() map[string]string {
	out := make(map[string]string, len(s.Params))
	for _, p := range s.Params {
		out[p.Name] = p.Default
	}
	return out
}

func Changed(s Script, values map[string]string) []string {
	var out []string
	for _, p := range s.Params {
		if v, ok := values[p.Name]; ok && v != p.Default {
			out = append(out, p.Name)
		}
	}
	return out
}

func Gone(base Script, n int, s Script) []Finding {
	var out []Finding
	for _, p := range base.Params {
		if _, ok := s.Param(p.Name); !ok {
			out = append(out, Finding{Severity: Warning, Key: "params.warn.gone", Args: map[string]any{"name": p.Name, "version": n}})
		}
	}
	return out
}

func Fill(body []byte, values map[string]string) ([]byte, error) {
	return FillParsed(body, Parse(body), values)
}

func FillParsed(body []byte, s Script, values map[string]string) ([]byte, error) {
	for name := range values {
		if _, ok := s.Param(name); !ok {
			return nil, fmt.Errorf("%w: %s", ErrUnknown, name)
		}
	}
	out, prev := make([]byte, 0, len(body)+64), 0
	for _, p := range s.Params {
		v, ok := values[p.Name]
		if !ok || v == p.Default {
			continue
		}
		lit, err := Literal(p, v)
		if err != nil {
			return nil, fmt.Errorf("params: %s: %w", p.Name, err)
		}
		out = append(append(out, body[prev:p.at]...), lit...)
		prev = p.at + len(p.Literal)
	}
	return append(out, body[prev:]...), nil
}
