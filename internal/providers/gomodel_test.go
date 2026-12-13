package providers

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/algonode/aimon/internal/config"
	"github.com/algonode/aimon/internal/model"
)

// fakeGomodel serves a reader face: the key list and a live stream whose replay
// is events, then a heartbeat, then one more running request that must not be
// counted, and then it holds the stream open like gomodel does.
func fakeGomodel(t *testing.T, token string, events []string, keyCalls *atomic.Int32) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer "+token || r.Method != http.MethodGet {
			http.NotFound(w, r)
			return
		}
		switch r.URL.Path {
		case "/admin/auth-keys":
			if keyCalls != nil {
				keyCalls.Add(1)
			}
			fmt.Fprint(w, `[{"id":"k-alpha","name":"alpha-app","labels":["alpha"]},
			 {"id":"k-beta","name":"beta-app","labels":["beta","ops"]},
			 {"id":"k-shared","name":"shared-key","labels":[]},
			 {"id":"k-gamma","name":"gamma-app"}]`)
		case "/admin/live/logs":
			if r.URL.Query().Get("types") != "request_log" {
				t.Errorf("types = %q", r.URL.Query().Get("types"))
			}
			w.Header().Set("Content-Type", "text/event-stream")
			for i, e := range events {
				fmt.Fprintf(w, "id: %d\nevent: %s\ndata: {\"type\":%q,\"data\":%s}\n\n", i+1, strings.Fields(e)[0], strings.Fields(e)[0], strings.SplitN(e, " ", 2)[1])
			}
			fmt.Fprint(w, "id: 99\nevent: heartbeat\ndata: {\"seq\":99,\"type\":\"heartbeat\"}\n\n")
			fmt.Fprint(w, "event: request_log.started\ndata: {\"type\":\"request_log.started\",\"data\":{\"id\":\"late\",\"auth_key_id\":\"k-alpha\"}}\n\n")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			http.NotFound(w, r)
		}
	}))
}

var liveReplay = []string{
	`request_log.started {"id":"a1","auth_key_id":"k-alpha","auth_method":"api_key"}`,
	`request_log.stream {"id":"a2","auth_key_id":"k-alpha","auth_method":"api_key"}`,
	`request_log.updated {"id":"t1","auth_key_id":"k-beta","auth_method":"api_key"}`,
	`request_log.updated {"id":"b1","auth_key_id":"k-shared","auth_method":"api_key"}`,
	`request_log.started {"id":"d1","auth_key_id":"k-gamma","auth_method":"api_key"}`,
	`request_log.started {"id":"m1","auth_method":"master_key","user_path":"/customers/x"}`,
	`request_log.started {"id":"u1"}`,
	`request_log.completed {"id":"c1","auth_key_id":"k-alpha","auth_method":"api_key"}`,
}

func labelCounts(t *testing.T, st model.Status) map[string]int {
	t.Helper()
	rows, ok := st.Extra["labels"].([]map[string]any)
	if !ok {
		t.Fatalf("labels extra = %T", st.Extra["labels"])
	}
	out := map[string]int{}
	for _, r := range rows {
		out[r["label"].(string)] = r["running"].(int)
	}
	return out
}

// The operator's ask: a card with the number of requests running per label now.
func TestGomodelRunningPerLabel(t *testing.T) {
	srv := fakeGomodel(t, "tok", liveReplay, nil)
	defer srv.Close()
	g, err := newGomodel(config.Monitor{Provider: "gomodel", Label: "gomodel",
		Gateways: []config.Gateway{{Name: "etl", URL: srv.URL + "/", Token: "tok"}}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := g.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if st.Kind != model.KindLoad || !st.OK {
		t.Fatalf("kind %q error %q", st.Kind, st.Error)
	}
	// 7 running: the completed one and the one after the heartbeat do not count.
	if st.Used == nil || *st.Used != 7 {
		t.Fatalf("used = %v, want 7", st.Used)
	}
	want := map[string]int{
		"alpha": 2, "beta": 1, "ops": 1,
		"unlabeled: shared-key": 1, "unlabeled: gamma-app": 1,
		"master-key": 1, "unauthenticated": 1,
	}
	got := labelCounts(t, st)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("labels = %v, want %v", got, want)
	}
	rows := st.Extra["labels"].([]map[string]any)
	if rows[0]["label"] != "alpha" {
		t.Fatalf("first row = %v, want alpha (most running)", rows[0])
	}
	for _, r := range rows {
		l := r["label"].(string)
		wantUnl := strings.HasPrefix(l, "unlabeled: ") || l == "master-key" || l == "unauthenticated"
		if r["unlabeled"] != wantUnl {
			t.Errorf("%s unlabeled = %v", l, r["unlabeled"])
		}
	}
}

func TestGomodelKeyCacheRefreshesOnUnknownKey(t *testing.T) {
	var calls atomic.Int32
	srv := fakeGomodel(t, "tok", liveReplay[:1], &calls)
	defer srv.Close()
	g, _ := newGomodel(config.Monitor{Gateways: []config.Gateway{{URL: srv.URL, Token: "tok"}}})
	for range 3 {
		if _, err := g.Fetch(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("auth-keys calls = %d, want 1 (cached)", calls.Load())
	}
	// A running request on a key the cache does not hold forces one refresh.
	g.keys[srv.URL] = gmKeyCache{at: g.now(), byID: map[string]gmKey{}}
	if _, err := g.Fetch(context.Background()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("auth-keys calls = %d, want 2", calls.Load())
	}
}

func TestGomodelOneGatewayDown(t *testing.T) {
	srv := fakeGomodel(t, "tok", liveReplay[:2], nil)
	defer srv.Close()
	g, _ := newGomodel(config.Monitor{Gateways: []config.Gateway{
		{Name: "etl", URL: srv.URL, Token: "tok"},
		{Name: "home", URL: srv.URL, Token: "wrong"},
	}})
	st, err := g.Fetch(context.Background())
	if err != nil {
		t.Fatalf("one gateway up should not fail the card: %v", err)
	}
	if *st.Used != 2 || st.Extra["errors"] == nil {
		t.Fatalf("used %v errors %v", *st.Used, st.Extra["errors"])
	}

	g2, _ := newGomodel(config.Monitor{Gateways: []config.Gateway{{Name: "home", URL: srv.URL, Token: "wrong"}}})
	if _, err := g2.Fetch(context.Background()); err == nil || !strings.Contains(err.Error(), "HTTP 404") {
		t.Fatalf("err = %v, want HTTP 404", err)
	}
}

func TestGomodelConfig(t *testing.T) {
	if _, err := newGomodel(config.Monitor{}); err == nil {
		t.Fatal("no gateways accepted")
	}
	if _, err := newGomodel(config.Monitor{Gateways: []config.Gateway{{URL: "http://x"}}}); err == nil {
		t.Fatal("gateway without token accepted")
	}
}

func seatCounts(t *testing.T, st model.Status) map[string]map[string]int {
	t.Helper()
	rows, ok := st.Extra["seats"].([]map[string]any)
	if !ok {
		t.Fatalf("seats extra = %T", st.Extra["seats"])
	}
	out := map[string]map[string]int{}
	for _, r := range rows {
		m := map[string]int{"=running": r["running"].(int)}
		for _, l := range r["labels"].([]map[string]any) {
			m[l["label"].(string)] = l["running"].(int)
		}
		out[r["seat"].(string)] = m
	}
	return out
}

// The operator's ask: the labels running on each seat (physical model), across
// both gateways.
func TestGomodelLabelsPerSeat(t *testing.T) {
	etl := fakeGomodel(t, "tok", []string{
		`request_log.stream {"id":"e1","auth_key_id":"k-alpha","auth_method":"api_key","resolved_model":"gpu-a/big-model","provider_name":"gpu-a"}`,
		`request_log.updated {"id":"e2","auth_key_id":"k-beta","auth_method":"api_key","resolved_model":"gpu-b/small-model","provider_name":"gpu-b"}`,
		`request_log.started {"id":"e3","auth_key_id":"k-alpha","auth_method":"api_key"}`,
	}, nil)
	defer etl.Close()
	home := fakeGomodel(t, "tok", []string{
		`request_log.stream {"id":"h1","auth_key_id":"k-shared","auth_method":"api_key","resolved_model":"gpu-a/big-model","provider_name":"gpu-a"}`,
		`request_log.updated {"id":"h2","auth_key_id":"k-alpha","auth_method":"api_key","resolved_model":"gpu-a/big-model","provider_name":"gpu-a"}`,
		// failed over: the seat is the attempt that has not failed, not the first resolved model
		`request_log.stream {"id":"h3","auth_key_id":"k-gamma","auth_method":"api_key","resolved_model":"gpu-a/big-model","provider_name":"gpu-a","data":{"attempts":[{"provider_name":"gpu-a","model":"gpu-a/big-model","success":false},{"provider_name":"hosted","model":"hosted/fallback-model"}]}}`,
	}, nil)
	defer home.Close()
	p, err := newGomodel(config.Monitor{Label: "gm", Gateways: []config.Gateway{
		{Name: "etl", URL: etl.URL, Token: "tok"}, {Name: "home", URL: home.URL, Token: "tok"}}})
	if err != nil {
		t.Fatal(err)
	}
	st, err := p.Fetch(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	got := seatCounts(t, st)
	want := map[string]map[string]int{
		"gpu-a/big-model":       {"=running": 3, "alpha": 2, "unlabeled: shared-key": 1},
		"gpu-b/small-model":     {"=running": 1, "beta": 1, "ops": 1},
		"hosted/fallback-model": {"=running": 1, "unlabeled: gamma-app": 1},
		gmNoSeat:                {"=running": 1, "alpha": 1},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("seats = %v\nwant    %v", got, want)
	}
	rows := st.Extra["seats"].([]map[string]any)
	if rows[0]["seat"] != "gpu-a/big-model" || rows[0]["provider"] != "gpu-a" || rows[len(rows)-1]["seat"] != gmNoSeat {
		t.Fatalf("seat order/provider = %v", rows)
	}
}
