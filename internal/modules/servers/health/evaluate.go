// Package health decides whether each active server works from Russia
// (docs/processes/servers/server-health.md): checks, verdict, flap protection,
// freezing while home has no internet, pauses and reminders.
package health

import (
	"encoding/json"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

const (
	Healthy  = "healthy"
	Degraded = "degraded"
	Blocked  = "blocked"
	Down     = "down"
	Unknown  = "unknown"
	Paused   = "paused"

	SelfOK          = "ok"
	SelfStackFailed = "stack-failed"
	SelfUnreachable = "unreachable"
	SelfHostKey     = "host-key-changed"

	HomeOnline             = "online"
	HomeForeignUnreachable = "foreign-unreachable"
	HomeOffline            = "offline"

	WaitForExternal = 2 * time.Minute
)

type Thresholds struct {
	SlowFirstByte time.Duration
	SlowKbps      int
	Confirmations int
}

var DefaultThresholds = Thresholds{SlowFirstByte: 2 * time.Second, SlowKbps: 1000, Confirmations: 2}

type Failure struct {
	Kind    string `json:"kind"`
	Message string `json:"message"`
}

type SelfResult struct {
	At           time.Time
	Class, Error string
	Failures     []Failure
}

type ProxyResult struct {
	At                time.Time
	OK                bool
	Class, Error      string
	FirstByteMS, Kbps int
}

type NodeAnswer struct {
	Node, Country, Error string
	Abroad, OK           bool
	MS                   int
}

type ExternalResult struct {
	At    time.Time
	Nodes []NodeAnswer
}

type CheckState struct {
	Self             *SelfResult
	Proxy            map[string]ProxyResult
	Endpoints        []string
	External         *ExternalResult
	Home             string
	Paused           bool
	PausedUntil      time.Time
	AwaitingExternal time.Time
}

type Reason struct {
	Key  string         `json:"key"`
	Args map[string]any `json:"args,omitempty"`
}

func (r Reason) String() string { b, _ := json.Marshal(r); return string(b) }

func ParseReason(raw string) (r Reason, ok bool) {
	if raw == "" || json.Unmarshal([]byte(raw), &r) != nil || r.Key == "" {
		return Reason{}, false
	}
	return r, true
}

type Detail struct {
	At        time.Time      `json:"at"`
	Candidate string         `json:"candidate"`
	Rule      string         `json:"rule"`
	Reason    Reason         `json:"reason"`
	Summary   map[string]any `json:"summary,omitempty"`
	Awaiting  string         `json:"awaiting_external,omitempty"`
}

func ParseDetail(raw string) (d Detail) { _ = json.Unmarshal([]byte(raw), &d); return d }
func (d Detail) String() string         { b, _ := json.Marshal(d); return string(b) }

type Outcome struct {
	Frozen, Wait, Immediate bool
	Candidate, Rule         string
	Reason                  Reason
	ProxyRound              time.Time
	Summary                 map[string]any
}

// RenderReason writes r in loc's language.
func RenderReason(loc *i18n.Localizer, r Reason) string {
	if r.Key == "" {
		return ""
	}
	args := i18n.Args(maps.Clone(r.Args))
	if args == nil {
		args = i18n.Args{}
	}
	if u, ok := r.Args["until"].(string); ok {
		if t, err := time.Parse(time.RFC3339, u); err == nil {
			args["until"] = loc.Time(t)
		}
	}
	switch cs := r.Args["countries"].(type) {
	case []string:
		args["countries"] = joinCountries(loc, cs)
	case []any:
		var codes []string
		for _, c := range cs {
			if s, ok := c.(string); ok {
				codes = append(codes, s)
			}
		}
		args["countries"] = joinCountries(loc, codes)
	}
	if sec, ok := r.Args["seconds"].(float64); ok {
		args["seconds"] = strconv.FormatFloat(sec, 'f', 1, 64)
	}
	if !loc.Has(r.Key) {
		return r.Key
	}
	return loc.T(r.Key, args)
}

func joinCountries(loc *i18n.Localizer, codes []string) string {
	names := make([]string, len(codes))
	for i, c := range codes {
		names[i] = country.Name(strings.ToUpper(c), string(loc.Lang))
	}
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + loc.T("health.and") + names[len(names)-1]
}

// nextCandidate implements flap protection shared by server health and previous IPs.
func nextCandidate(curState, cand, prevCand string, prevCount, confirmations int, isUnknown bool) (changed bool, nextCount int) {
	if isUnknown && cand != curState {
		return true, 0
	}
	if cand == curState {
		return false, 0
	}
	count := 1
	if prevCand == cand {
		count = prevCount + 1
	}
	if count >= confirmations {
		return true, 0
	}
	return false, count
}

type ext struct {
	abroadOK, abroad, ruOK, ru int
	abroadCountries            []string
}

func countNodes(e *ExternalResult) ext {
	var x ext
	if e == nil {
		return x
	}
	seen := map[string]bool{}
	for _, n := range e.Nodes {
		if n.Abroad {
			x.abroad++
			if n.OK {
				x.abroadOK++
				if n.Country != "" && !seen[n.Country] {
					seen[n.Country] = true
					x.abroadCountries = append(x.abroadCountries, n.Country)
				}
			}
		} else {
			x.ru++
			if n.OK {
				x.ruOK++
			}
		}
	}
	return x
}

// Evaluate applies docs/processes/servers/server-health.md#verdict top to bottom.
func Evaluate(in CheckState, th Thresholds, now time.Time) Outcome {
	o := evaluate(in, th, now)
	o.Summary["rule"] = o.Rule
	return o
}

func evaluate(in CheckState, th Thresholds, now time.Time) Outcome {
	if th.Confirmations == 0 {
		th = DefaultThresholds
	}
	o := Outcome{Summary: map[string]any{}}
	if in.Paused {
		o.Rule, o.Candidate, o.Immediate = "1", Paused, true
		if in.PausedUntil.IsZero() {
			o.Reason = Reason{Key: "health.reason.paused_forever", Args: map[string]any{}}
		} else {
			o.Reason = Reason{Key: "health.reason.paused", Args: map[string]any{"until": in.PausedUntil.UTC().Format(time.RFC3339)}}
		}
		return o
	}
	if in.Home != "" && in.Home != HomeOnline {
		o.Rule, o.Frozen = "2", true
		o.Reason = Reason{Key: "health.reason.frozen_" + map[string]string{HomeOffline: "offline", HomeForeignUnreachable: "foreign"}[in.Home]}
		return o
	}
	if in.Self != nil && in.Self.Class == SelfHostKey {
		o.Rule, o.Candidate, o.Immediate, o.Reason = "2a", Unknown, true, Reason{Key: "health.reason.host_key"}
		o.Summary["self"] = SelfHostKey
		return o
	}

	var passed, slow int
	var failing []string
	var firstSlow *ProxyResult
	missing := len(in.Endpoints) == 0
	proxySummary := map[string]any{}
	for _, k := range in.Endpoints {
		r, ok := in.Proxy[k]
		if !ok {
			missing = true
			continue
		}
		if r.At.After(o.ProxyRound) {
			o.ProxyRound = r.At
		}
		entry := map[string]any{"ok": r.OK}
		if r.OK {
			passed++
			entry["first_byte_ms"], entry["kbps"] = r.FirstByteMS, r.Kbps
			if time.Duration(r.FirstByteMS)*time.Millisecond > th.SlowFirstByte || r.Kbps < th.SlowKbps {
				slow++
				if firstSlow == nil {
					rr := r
					firstSlow = &rr
				}
			}
		} else {
			failing = append(failing, k)
			entry["class"], entry["error"] = r.Class, r.Error
		}
		proxySummary[k] = entry
	}
	o.Summary["proxy"] = proxySummary
	self := ""
	if in.Self != nil {
		self = in.Self.Class
		o.Summary["self"] = self
	} else {
		o.Summary["self"] = "missing"
	}
	x := countNodes(in.External)
	external := in.External
	if x.abroad == 0 {
		external = nil
	} else {
		o.Summary["external"] = map[string]any{"abroad_ok": x.abroadOK, "abroad": x.abroad, "ru_ok": x.ruOK, "ru": x.ru}
	}

	if missing {
		o.Rule, o.Candidate, o.ProxyRound, o.Reason = "3", Unknown, time.Time{}, Reason{Key: "health.reason.waiting"}
		return o
	}
	if passed > 0 {
		switch {
		case passed == len(in.Endpoints) && slow == 0 && (self == SelfOK || self == ""):
			o.Rule, o.Candidate = "4", Healthy
		case slow > 0 || passed < len(in.Endpoints) || self == SelfStackFailed:
			o.Rule, o.Candidate, o.Reason = "5", Degraded, degradedReason(slow, firstSlow, failing, in.Proxy, in.Self, th)
		default:
			errMsg := ""
			if in.Self != nil {
				errMsg = in.Self.Error
			}
			o.Rule, o.Candidate, o.Reason = "5a", Degraded, Reason{Key: "health.reason.ssh_unreachable", Args: map[string]any{"error": errMsg}}
		}
		return o
	}

	failure := proxyFailure(in.Proxy[in.Endpoints[0]])
	reason := func(key string, extra map[string]any) Reason {
		args := map[string]any{"failure": failure, "ru_ok": x.ruOK, "ru": x.ru, "abroad_ok": x.abroadOK, "abroad": x.abroad}
		maps.Copy(args, extra)
		return Reason{Key: key, Args: args}
	}
	switch {
	case self == SelfStackFailed:
		o.Rule, o.Candidate, o.Reason = "6", Down, Reason{Key: "health.reason.stack_broken", Args: map[string]any{"what": stackProblem(in.Self)}}
	case external != nil && x.abroadOK >= 1:
		o.Rule, o.Candidate, o.Reason = "7", Blocked, reason("health.reason.blocked_abroad", map[string]any{"countries": x.abroadCountries})
	case self == SelfOK && external == nil:
		o.Rule, o.Candidate, o.Reason = "8", Blocked, reason("health.reason.blocked_unconfirmed", nil)
	case self == SelfOK:
		o.Rule, o.Candidate, o.Reason = "8a", Down, reason("health.reason.down_stack_runs", nil)
	case self == SelfUnreachable && external != nil:
		o.Rule, o.Candidate, o.Reason = "9", Down, reason("health.reason.down_unreachable", nil)
	case self == SelfUnreachable:
		o.Rule, o.Candidate, o.Reason = "10", Down, reason("health.reason.down_unreachable_unconfirmed", nil)
	default:
		key := "health.reason.not_enough_none"
		if external != nil {
			key = "health.reason.not_enough_zero"
		}
		o.Rule, o.Candidate, o.Reason = "11", Unknown, reason(key, nil)
	}
	if o.Rule != "6" && !in.AwaitingExternal.IsZero() && now.Sub(in.AwaitingExternal) < WaitForExternal &&
		(in.External == nil || in.External.At.Before(in.AwaitingExternal)) {
		o.Wait = true
	}
	return o
}

func proxyFailure(r ProxyResult) string {
	switch {
	case r.Class == "" && r.Error == "":
		return "failed"
	case r.Error == "":
		return r.Class
	case r.Class == "":
		return r.Error
	}
	return r.Class + ": " + r.Error
}

func degradedReason(slow int, firstSlow *ProxyResult, failing []string, proxy map[string]ProxyResult, self *SelfResult, th Thresholds) Reason {
	switch {
	case slow > 0 && firstSlow != nil:
		if time.Duration(firstSlow.FirstByteMS)*time.Millisecond > th.SlowFirstByte {
			return Reason{Key: "health.reason.slow_first_byte", Args: map[string]any{"seconds": float64(firstSlow.FirstByteMS) / 1000}}
		}
		return Reason{Key: "health.reason.slow_throughput", Args: map[string]any{"kbps": firstSlow.Kbps}}
	case len(failing) > 0:
		return Reason{Key: "health.reason.endpoint_fails", Args: map[string]any{"endpoint": failing[0], "failure": proxyFailure(proxy[failing[0]])}}
	}
	return Reason{Key: "health.reason.stack_part", Args: map[string]any{"what": stackProblem(self)}}
}

func stackProblem(s *SelfResult) string {
	if s == nil || len(s.Failures) == 0 {
		return "a check failed"
	}
	var parts []string
	for _, f := range s.Failures {
		if f.Kind == "compose-running" {
			for _, item := range strings.Split(f.Message, ", ") {
				if name, state, ok := strings.Cut(item, ": "); ok && name != "" {
					if state == "running" || state == "starting" || strings.HasPrefix(state, "unhealthy") {
						parts = append(parts, fmt.Sprintf("%s container is %s", name, state))
					} else {
						parts = append(parts, name+" container not running")
					}
					continue
				}
				parts = append(parts, f.Message)
				break
			}
			continue
		}
		parts = append(parts, f.Message)
	}
	return strings.Join(parts, "; ")
}
