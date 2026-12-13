package providers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	sse "github.com/tmaxmax/go-sse"

	"github.com/algonode/aimon/internal/config"
	"github.com/algonode/aimon/internal/model"
)

// gomodel reports the requests running right now on gomodel gateways, per
// request label.
//
// gomodel has no per-label in-flight counter: its Prometheus gauge is per
// provider and the request log is written when a request ends. Its admin live
// log stream, opened with no cursor, first replays the requests still in
// flight (bodies stripped), then sends a heartbeat. Each poll opens it, counts
// that replay and hangs up at the heartbeat, so no state carries between polls.
// The replay names the auth key, not its labels: /admin/auth-keys maps key id
// to labels (cached for gmKeysTTL, refreshed when an unknown key shows up).
//
// Both calls go through a reader face that swaps its own token for the master
// key on these two GET paths only; aimon never holds the master key. Labels that clients set with tagging headers are not in the
// replay, so only key labels count.
//
// Buckets: a key's labels (a request on a key with two labels counts under
// both); "unlabeled: <key name>" for a key without labels; "master-key";
// "unauthenticated" (no key yet, or refused). Used is the number of distinct
// requests running.
//
// Seats: the same requests grouped by the physical model serving them
// (provider/model, e.g. a vLLM server), merged across gateways, with the
// label buckets under each. The seat is the model of the latest attempt that
// has not failed (a failover moves it), else the resolved model; a request not
// routed yet has none and counts under gmNoSeat. Within a seat a key's labels
// are joined ("a+b") so the rows add up to the seat's running count.
type gomodel struct {
	label    string
	gateways []config.Gateway
	now      func() time.Time

	mu   sync.Mutex
	keys map[string]gmKeyCache // by gateway URL
}

const (
	gmKeysTTL       = 5 * time.Minute
	gmStreamTimeout = 15 * time.Second
	// gmMaxEventSize: gomodel caps a retained event well below this; a fan-out
	// event (with bodies) that slips in before the heartbeat can be larger.
	gmMaxEventSize = 8 << 20
	// gmNoSeat: a running request with no model yet (just started, or refused
	// before routing).
	gmNoSeat = "routing"
)

type gmKey struct {
	ID     string   `json:"id"`
	Name   string   `json:"name"`
	Labels []string `json:"labels"`
}

type gmKeyCache struct {
	at   time.Time
	byID map[string]gmKey
}

// gmRequest is the part of a live request-log preview aimon reads.
type gmRequest struct {
	ID            string `json:"id"`
	AuthKeyID     string `json:"auth_key_id"`
	AuthMethod    string `json:"auth_method"`
	UserPath      string `json:"user_path"`
	ResolvedModel string `json:"resolved_model"`
	ProviderName  string `json:"provider_name"`
	Data          struct {
		Attempts []gmAttempt `json:"attempts"`
	} `json:"data"`
}

type gmAttempt struct {
	ProviderName string `json:"provider_name"`
	Model        string `json:"model"`
	Success      *bool  `json:"success"`
}

// seat returns the physical model (provider/model) serving the request and
// its provider.
func (r gmRequest) seat() (string, string) {
	for i := len(r.Data.Attempts) - 1; i >= 0; i-- {
		a := r.Data.Attempts[i]
		if a.Model != "" && (a.Success == nil || *a.Success) {
			return a.Model, a.ProviderName
		}
	}
	if r.ResolvedModel != "" {
		return r.ResolvedModel, r.ProviderName
	}
	return gmNoSeat, ""
}

type gmEvent struct {
	Type string    `json:"type"`
	Data gmRequest `json:"data"`
}

// gmRunning: the live states of a request that has not finished. completed
// stays in gomodel's active set until the entry is flushed; it is done.
var gmRunning = map[string]bool{
	"request_log.started": true,
	"request_log.updated": true,
	"request_log.stream":  true,
}

func newGomodel(m config.Monitor) (*gomodel, error) {
	if len(m.Gateways) == 0 {
		return nil, errors.New("gomodel: gateways is required")
	}
	gws := make([]config.Gateway, len(m.Gateways))
	for i, g := range m.Gateways {
		g.URL = strings.TrimRight(strings.TrimSpace(g.URL), "/")
		if g.URL == "" || g.Token == "" {
			return nil, fmt.Errorf("gomodel: gateways[%d] needs url and token", i)
		}
		if g.Name == "" {
			g.Name = g.URL
		}
		gws[i] = g
	}
	return &gomodel{label: m.Label, gateways: gws, now: time.Now, keys: map[string]gmKeyCache{}}, nil
}

func (g *gomodel) ID() string    { return "gomodel" }
func (g *gomodel) Label() string { return g.label }
func (g *gomodel) Kind() string  { return model.KindLoad }

type gmGatewayResult struct {
	name     string
	running  int
	byBucket map[string]int
	seats    map[string]*gmSeat
	err      error
}

type gmSeat struct {
	provider string
	running  int
	byBucket map[string]int
}

func (g *gomodel) Fetch(ctx context.Context) (model.Status, error) {
	st := model.Status{Provider: g.ID(), Label: g.label, Kind: g.Kind(), Unit: "requests", Plan: "gomodel",
		Extra: map[string]any{}}

	results := make([]gmGatewayResult, len(g.gateways))
	var wg sync.WaitGroup
	for i, gw := range g.gateways {
		wg.Go(func() { results[i] = g.fetchGateway(ctx, gw) })
	}
	wg.Wait()

	total := 0
	buckets := map[string]int{}
	seats := map[string]*gmSeat{}
	gateways := make([]map[string]any, 0, len(results))
	var errs []string
	for _, r := range results {
		row := map[string]any{"name": r.name, "running": r.running, "ok": r.err == nil}
		if r.err != nil {
			row["error"] = r.err.Error()
			errs = append(errs, r.name+": "+r.err.Error())
		}
		gateways = append(gateways, row)
		total += r.running
		for b, n := range r.byBucket {
			buckets[b] += n
		}
		for name, s := range r.seats {
			all := seats[name]
			if all == nil {
				all = &gmSeat{provider: s.provider, byBucket: map[string]int{}}
				seats[name] = all
			}
			all.running += s.running
			for b, n := range s.byBucket {
				all.byBucket[b] += n
			}
		}
	}
	if len(errs) == len(results) {
		return st, errors.New(strings.Join(errs, "; "))
	}

	st.OK = true
	st.Used = fptr(float64(total))
	st.Extra["labels"] = sortedBuckets(buckets)
	st.Extra["seats"] = sortedSeats(seats)
	st.Extra["gateways"] = gateways
	if len(errs) > 0 {
		st.Extra["errors"] = errs
	}
	return st, nil
}

func (g *gomodel) fetchGateway(ctx context.Context, gw config.Gateway) gmGatewayResult {
	res := gmGatewayResult{name: gw.Name, byBucket: map[string]int{}, seats: map[string]*gmSeat{}}
	reqs, err := g.readInFlight(ctx, gw)
	if err != nil {
		res.err = err
		return res
	}
	keys, err := g.keyMap(ctx, gw, reqs)
	if err != nil {
		res.err = err
		return res
	}
	res.running = len(reqs)
	for _, r := range reqs {
		name, provider := r.seat()
		s := res.seats[name]
		if s == nil {
			s = &gmSeat{provider: provider, byBucket: map[string]int{}}
			res.seats[name] = s
		}
		s.running++
		bs := gmBuckets(r, keys)
		for _, b := range bs {
			res.byBucket[b]++
		}
		s.byBucket[strings.Join(bs, "+")]++
	}
	return res
}

// readInFlight opens the live stream with no cursor and returns the requests
// its replay shows as running, stopping at the first heartbeat.
func (g *gomodel) readInFlight(ctx context.Context, gw config.Gateway) ([]gmRequest, error) {
	ctx, cancel := context.WithTimeout(ctx, gmStreamTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gw.URL+"/admin/live/logs?types=request_log", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+gw.Token)
	req.Header.Set("Accept", "text/event-stream")
	resp, err := sharedClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("live logs: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("live logs answered HTTP %d", resp.StatusCode)
	}

	seen := map[string]bool{}
	var out []gmRequest
	for ev, err := range sse.Read(resp.Body, &sse.ReadConfig{MaxEventSize: gmMaxEventSize}) {
		if err != nil {
			return nil, fmt.Errorf("live logs: %w", err)
		}
		if ev.Type == "heartbeat" {
			return out, nil
		}
		if !gmRunning[ev.Type] {
			continue
		}
		var e gmEvent
		if err := json.Unmarshal([]byte(ev.Data), &e); err != nil {
			return nil, fmt.Errorf("live logs: decode %s: %w", ev.Type, err)
		}
		if e.Data.ID != "" {
			if seen[e.Data.ID] {
				continue
			}
			seen[e.Data.ID] = true
		}
		out = append(out, e.Data)
	}
	return nil, errors.New("live logs: stream ended before the first heartbeat")
}

// keyMap returns the gateway's key id -> key map, refreshing it when it is
// older than gmKeysTTL or a running request names a key it does not hold.
func (g *gomodel) keyMap(ctx context.Context, gw config.Gateway, reqs []gmRequest) (map[string]gmKey, error) {
	g.mu.Lock()
	c, ok := g.keys[gw.URL]
	g.mu.Unlock()
	fresh := ok && g.now().Sub(c.at) < gmKeysTTL
	if fresh {
		for _, r := range reqs {
			if r.AuthKeyID != "" {
				if _, known := c.byID[r.AuthKeyID]; !known {
					fresh = false
					break
				}
			}
		}
	}
	if fresh {
		return c.byID, nil
	}
	var list []gmKey
	code, body, err := getJSON(ctx, gw.URL+"/admin/auth-keys", map[string]string{"Authorization": "Bearer " + gw.Token}, &list)
	if err == nil && code != http.StatusOK {
		err = fmt.Errorf("HTTP %d %s", code, snippet(body, 120))
	}
	if err != nil {
		if ok { // keep counting with the old map
			return c.byID, nil
		}
		return nil, fmt.Errorf("auth keys: %w", err)
	}
	byID := make(map[string]gmKey, len(list))
	for _, k := range list {
		byID[k.ID] = k
	}
	g.mu.Lock()
	g.keys[gw.URL] = gmKeyCache{at: g.now(), byID: byID}
	g.mu.Unlock()
	return byID, nil
}

// gmBuckets names the card rows one running request counts under.
func gmBuckets(r gmRequest, keys map[string]gmKey) []string {
	switch {
	case r.AuthMethod == "master_key":
		return []string{"master-key"}
	case r.AuthKeyID == "":
		// refused, or so new that auth has not filled the key in yet
		return []string{"unauthenticated"}
	}
	k, ok := keys[r.AuthKeyID]
	if !ok {
		id := r.AuthKeyID
		if len(id) > 8 {
			id = id[:8]
		}
		return []string{"unlabeled: unknown key " + id}
	}
	var out []string
	for _, l := range k.Labels {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	if len(out) == 0 {
		return []string{"unlabeled: " + k.Name}
	}
	return out
}

// sortedBuckets: most running first, then by name.
func sortedBuckets(m map[string]int) []map[string]any {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		if m[names[i]] != m[names[j]] {
			return m[names[i]] > m[names[j]]
		}
		return names[i] < names[j]
	})
	out := make([]map[string]any, len(names))
	for i, n := range names {
		out[i] = map[string]any{
			"label":     n,
			"running":   m[n],
			"unlabeled": strings.HasPrefix(n, "unlabeled: ") || n == "master-key" || n == "unauthenticated",
		}
	}
	return out
}

// sortedSeats: busiest seat first, then by name; gmNoSeat last.
func sortedSeats(m map[string]*gmSeat) []map[string]any {
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := names[i], names[j]
		if (a == gmNoSeat) != (b == gmNoSeat) {
			return b == gmNoSeat
		}
		if m[a].running != m[b].running {
			return m[a].running > m[b].running
		}
		return a < b
	})
	out := make([]map[string]any, len(names))
	for i, n := range names {
		out[i] = map[string]any{
			"seat":     n,
			"provider": m[n].provider,
			"running":  m[n].running,
			"labels":   sortedBuckets(m[n].byBucket),
		}
	}
	return out
}
