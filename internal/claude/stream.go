package claude

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/agentnative-labs/agent-poke/internal/checkin"
)

const (
	lineRateLimit = "rate_limit_event"
	lineResult    = "result"

	windowFiveHour = "five_hour"
	// rateLimitRejected is the only status of a reached limit; allowed_warning still lets requests through.
	rateLimitRejected = "rejected"
	// notLoggedInMarker is matched case-insensitively.
	notLoggedInMarker = "not logged in"

	percentScale = 100
	// maxFraction is the largest utilization read as a fraction.
	maxFraction = 1
)

type streamLine struct {
	Type    string   `json:"type"`
	Subtype string   `json:"subtype"`
	IsError bool     `json:"is_error"`
	Result  string   `json:"result"`
	Errors  []string `json:"errors"`
	// RateLimit is raw so its undocumented fields cannot fail the whole line.
	RateLimit json.RawMessage `json:"rate_limit_info"`
}

// text is what claude answered or reported.
func (l *streamLine) text() string {
	if l.Result != "" {
		return l.Result
	}
	return strings.Join(l.Errors, "; ")
}

func (l *streamLine) reason() string {
	if t := l.text(); t != "" {
		return t
	}
	return l.Subtype
}

func notLoggedIn(s string) bool { return strings.Contains(strings.ToLower(s), notLoggedInMarker) }

// rateLimit is a usage limit that was reached. It can belong to a longer window than the 5-hour one.
type rateLimit struct {
	resetAt *time.Time
}

func (r *rateLimit) message() string {
	message := "Claude usage limit reached"
	if r.resetAt != nil {
		message += ", resets at " + r.resetAt.Format(time.RFC3339)
	}
	return message
}

// parser collects the final result and the rate limit information of one run.
type parser struct {
	now    func() time.Time
	final  *streamLine
	limit  *rateLimit
	window checkin.Window
}

// handle reads one stdout line; lines that are not JSON are ignored.
func (p *parser) handle(line []byte) {
	var l streamLine
	if json.Unmarshal(line, &l) != nil {
		return
	}
	switch l.Type {
	case lineRateLimit:
		p.rateLimit(l.RateLimit)
	case lineResult:
		p.final = &l
	}
}

// rateLimit decodes the status and the window separately, so a change in the undocumented
// usage fields cannot hide the status.
func (p *parser) rateLimit(info json.RawMessage) {
	var s struct {
		Status   string          `json:"status"`
		ResetsAt json.RawMessage `json:"resetsAt"`
	}
	if json.Unmarshal(info, &s) == nil && s.Status != "" {
		p.limit = nil
		if s.Status == rateLimitRejected {
			p.limit = &rateLimit{resetAt: p.resetTime(s.ResetsAt)}
		}
	}
	if w, ok := p.fiveHour(info); ok {
		p.window = w
	}
}

// usageWindow keeps its values raw, so an unexpected one costs only itself.
type usageWindow struct {
	Utilization json.RawMessage `json:"utilization"`
	ResetsAt    json.RawMessage `json:"resetsAt"`
}

// fiveHour reads the window from unifiedWindows, which is undocumented; the single window
// named by rateLimitType is the fallback.
func (p *parser) fiveHour(info json.RawMessage) (checkin.Window, bool) {
	var u struct {
		usageWindow
		RateLimitType  json.RawMessage `json:"rateLimitType"`
		UnifiedWindows json.RawMessage `json:"unifiedWindows"`
	}
	if json.Unmarshal(info, &u) != nil {
		return checkin.Window{}, false
	}
	var unified map[string]json.RawMessage
	if json.Unmarshal(u.UnifiedWindows, &unified) == nil {
		var w usageWindow
		if json.Unmarshal(unified[windowFiveHour], &w) == nil {
			if out, ok := p.read(w); ok {
				return out, true
			}
		}
	}
	var name string
	if json.Unmarshal(u.RateLimitType, &name) != nil || name != windowFiveHour {
		return checkin.Window{}, false
	}
	return p.read(u.usageWindow)
}

// read reports false when neither value is readable. A window with only a reset time is
// kept, because the reset is what schedules the next check-in.
func (p *parser) read(w usageWindow) (checkin.Window, bool) {
	out := checkin.Window{ResetAt: p.resetTime(w.ResetsAt)}
	if used, ok := number(w.Utilization); ok {
		// Measured on 2.1.353 as a fraction; a value above 1 can only be a percentage already.
		if used <= maxFraction {
			used *= percentScale
		}
		out.UsedPercent = checkin.Percent(used)
	}
	return out, out.UsedPercent != nil || out.ResetAt != nil
}

func (p *parser) resetTime(raw json.RawMessage) *time.Time {
	at, ok := number(raw)
	if !ok {
		return nil
	}
	return checkin.ResetTime(at, p.now())
}

// number reads a JSON number; an absent value, null or another type is not one.
func number(raw json.RawMessage) (float64, bool) {
	var f *float64
	if json.Unmarshal(raw, &f) != nil || f == nil {
		return 0, false
	}
	return *f, true
}
