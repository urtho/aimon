package providers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/algonode/aimon/internal/config"
)

// relayDoc is the nodely-dev relay of `agy usage --json` (agy 1.5.25, 2026-12-07)
// with the Gemini windows partly used.
const relayDoc = `{"ok": true, "at_utc": "2026-12-07T19:40:00Z", "error": null, "groups": [
 {"name": "Gemini Models", "buckets": [
  {"id": "gemini-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 0.7, "reset_time": "2026-12-14T19:31:44Z"},
  {"id": "gemini-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 0.25, "reset_time": "2026-12-08T00:31:44Z"}]},
 {"name": "Claude and GPT models", "buckets": [
  {"id": "3p-weekly", "name": "Weekly Limit Remaining", "window": "weekly", "remaining_fraction": 1, "reset_time": "1970-01-01T00:00:00Z"},
  {"id": "3p-5h", "name": "Five Hour Limit Remaining", "window": "5h", "remaining_fraction": 1, "reset_time": "1970-01-01T00:00:00Z"}]}]}`

func TestAntigravityRelay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agy-usage" {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write([]byte(relayDoc))
	}))
	defer srv.Close()
	p := newAntigravity(config.Monitor{Label: "Antigravity", UsageURL: srv.URL + "/api/v1/agy-usage"})
	p.now = func() time.Time { return time.Date(2026, 12, 7, 19, 45, 0, 0, time.UTC) }
	st, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !st.OK || st.Provider != "antigravity" || len(st.Spans) != 4 {
		t.Fatalf("status %+v", st)
	}
	want := map[string]float64{"1w Gemini": 30, "5h Gemini": 75, "1w Claude/GPT": 0, "5h Claude/GPT": 0}
	for _, sp := range st.Spans {
		if w, ok := want[sp.Name]; !ok || int(sp.Used+0.5) != int(w) {
			t.Errorf("span %s used %.1f, want %.0f", sp.Name, sp.Used, w)
		}
		if strings.Contains(sp.Name, "Claude") && sp.ResetAt != 0 {
			t.Errorf("unused window %s got reset %d", sp.Name, sp.ResetAt)
		}
	}
	if st.Balance == nil || int(*st.Balance+0.5) != 25 {
		t.Errorf("balance = tightest window left, got %v", st.Balance)
	}
}

func TestAntigravityRelayErrors(t *testing.T) {
	now := time.Date(2026, 12, 7, 19, 45, 0, 0, time.UTC)
	var r agyRelay
	_ = json.Unmarshal([]byte(`{"ok": false, "error": "Error: Please sign in", "groups": []}`), &r)
	if _, err := statusFromAgyRelay(newAntigravity(config.Monitor{}).base(), r, now); err == nil || !strings.Contains(err.Error(), "sign in") {
		t.Errorf("relay error not surfaced: %v", err)
	}
	_ = json.Unmarshal([]byte(relayDoc), &r)
	if _, err := statusFromAgyRelay(newAntigravity(config.Monitor{}).base(), r, now.Add(time.Hour)); err == nil {
		t.Error("a relay read an hour old must be an error")
	}
}
