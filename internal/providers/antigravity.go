package providers

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/algonode/aimon/internal/config"
	"github.com/algonode/aimon/internal/model"
)

// antigravity reports the Google Antigravity (agy CLI) subscription windows.
//
// agy keeps its Google OAuth token in the OS keyring, so aimon does not call
// Google itself: a relay on the host runs `agy usage --json` and serves the
// groups it prints. usage_url names that relay (default: the nodely-dev
// dashboard's GET /api/v1/agy-usage). The relay answers
//
//	{"ok": true, "at_utc": "...", "error": null,
//	 "groups": [{"name": "Gemini Models", "buckets": [{"id": "gemini-5h",
//	   "window": "5h", "remaining_fraction": 0.8, "reset_time": "..."}]}]}
//
// Each group (Gemini, Claude and GPT) has its own 5-hour and weekly window.
// Only the Gemini group is monitored (operator 2026-12-10: "monitor only
// Gemini, ignore Claude/GPT"); each of its buckets becomes one span
// ("5h Gemini", "1w Gemini").
type antigravity struct {
	label string
	url   string
	now   func() time.Time
}

// agyRelayMaxAge: an older relay read is an error (the relay itself is down).
const agyRelayMaxAge = 20 * time.Minute

func newAntigravity(m config.Monitor) *antigravity {
	u := m.UsageURL
	if u == "" {
		u = "http://127.0.0.1:8791/api/v1/agy-usage"
	}
	return &antigravity{label: m.Label, url: u, now: time.Now}
}

func (a *antigravity) ID() string    { return "antigravity" }
func (a *antigravity) Label() string { return a.label }
func (a *antigravity) Kind() string  { return model.KindSubscription }

type agyRelay struct {
	OK     bool   `json:"ok"`
	AtUTC  string `json:"at_utc"`
	Error  string `json:"error"`
	Groups []struct {
		Name    string `json:"name"`
		Buckets []struct {
			ID        string   `json:"id"`
			Window    string   `json:"window"`
			Remaining *float64 `json:"remaining_fraction"`
			ResetTime string   `json:"reset_time"`
		} `json:"buckets"`
	} `json:"groups"`
}

func (a *antigravity) Fetch(ctx context.Context) (model.Status, error) {
	st := a.base()
	var r agyRelay
	code, _, err := getJSON(ctx, a.url, map[string]string{"X-NDev": "1"}, &r)
	if err != nil {
		return st, fmt.Errorf("antigravity relay: %w", err)
	}
	if code != 200 {
		return st, fmt.Errorf("antigravity relay answered HTTP %d", code)
	}
	return statusFromAgyRelay(st, r, a.now())
}

func (a *antigravity) base() model.Status {
	return model.Status{Provider: a.ID(), Label: a.label, Kind: a.Kind(), Unit: "%", Plan: "Antigravity",
		Extra: map[string]any{}}
}

func statusFromAgyRelay(st model.Status, r agyRelay, now time.Time) (model.Status, error) {
	if !r.OK {
		msg := r.Error
		if msg == "" {
			msg = "no read yet"
		}
		return st, fmt.Errorf("agy usage: %s", msg)
	}
	at, err := time.Parse(time.RFC3339, r.AtUTC)
	if err != nil {
		return st, fmt.Errorf("antigravity relay: bad at_utc %q", r.AtUTC)
	}
	if age := now.Sub(at); age > agyRelayMaxAge {
		return st, fmt.Errorf("antigravity relay: last read %s ago", age.Round(time.Minute))
	}
	var spans []model.Span
	for _, g := range r.Groups {
		suffix := agyGroupName(g.Name)
		if suffix != "Gemini" {
			continue
		}
		for _, b := range g.Buckets {
			if b.Remaining == nil {
				continue
			}
			win, dur := agyWindow(b.Window, b.ID)
			if win == "" {
				continue
			}
			sp := model.Span{Name: win + " " + suffix, Used: clampPct((1 - *b.Remaining) * 100), Duration: dur}
			// An unused window reports reset 1970-01-01: no reset known.
			if t, err := time.Parse(time.RFC3339, b.ResetTime); err == nil && t.Year() > 2000 {
				sp.ResetAt = t.Unix()
			}
			spans = append(spans, sp)
		}
	}
	if len(spans) == 0 {
		return st, fmt.Errorf("agy usage: no quota windows")
	}
	applySpans(&st, spans)
	st.Extra["relay_at"] = r.AtUTC
	st.OK = true
	return st, nil
}

// agyGroupName shortens agy's group names for span labels.
func agyGroupName(name string) string {
	switch n := strings.ToLower(name); {
	case strings.Contains(n, "gemini"):
		return "Gemini"
	case strings.Contains(n, "claude") || strings.Contains(n, "gpt"):
		return "Claude/GPT"
	case name == "":
		return "models"
	default:
		return name
	}
}

// agyWindow maps a bucket's window ("5h", "weekly") to a span name and length.
func agyWindow(window, id string) (string, int64) {
	w := strings.ToLower(window)
	if w == "" {
		w = strings.ToLower(id)
	}
	switch {
	case strings.Contains(w, "week"):
		return "1w", 7 * 24 * 3600
	case strings.Contains(w, "month"):
		return "1mo", 30 * 24 * 3600
	case strings.Contains(w, "day") || strings.Contains(w, "daily"):
		return "1d", 24 * 3600
	}
	if d := model.ParseWindowDuration(w); d > 0 {
		return w, d
	}
	return "", 0
}
