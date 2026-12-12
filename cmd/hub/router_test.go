package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDecider answers like the LiteLLM System One endpoint. Each decision
// model name maps to {tier, confidence}, or an HTTP status when it starts
// with "fail".
func fakeDecider(t *testing.T, answers map[string][2]any) (*httptest.Server, *[]string) {
	t.Helper()
	var mu sync.Mutex
	var asked []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer k" {
			http.Error(w, "no", 401)
			return
		}
		var in struct {
			Model     string                    `json:"model"`
			State     string                    `json:"state"`
			Questions map[string]map[string]any `json:"questions"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		mu.Lock()
		asked = append(asked, in.Model)
		mu.Unlock()
		if in.Questions["tier"]["type"] != "choice" || !strings.Contains(in.State, "the task") {
			http.Error(w, "bad request", 400)
			return
		}
		a, ok := answers[in.Model]
		if !ok {
			http.Error(w, "boom", 500)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{"tier": map[string]any{"type": "choice", "choice": a[0], "confidence": a[1]}}})
	}))
	t.Cleanup(ts.Close)
	return ts, &asked
}

func testRouter(url string, deciders ...string) *Router {
	routes, _ := parseRoutes("")
	return &Router{url: url, key: "k", deciders: deciders, routes: routes, def: "litellm/deepseek-v4.1-flash", minConf: 0.5, http: http.DefaultClient}
}

func TestRouterPicksByTier(t *testing.T) {
	ts, _ := fakeDecider(t, map[string][2]any{"a": {"heavy", 0.9}})
	d := testRouter(ts.URL, "a").Route(context.Background(), "the task")
	if d.Model != "litellm/claude-sonnet-5-5" || d.Tier != "heavy" || d.Decider != "a" {
		t.Fatalf("%+v", d)
	}
}

func TestRouterLightUsesDefault(t *testing.T) {
	ts, _ := fakeDecider(t, map[string][2]any{"a": {"light", 1.0}})
	if d := testRouter(ts.URL, "a").Route(context.Background(), "the task"); d.Model != "litellm/deepseek-v4.1-flash" || d.Tier != "light" {
		t.Fatalf("%+v", d)
	}
}

func TestRouterFallsBackToNextDecider(t *testing.T) {
	ts, asked := fakeDecider(t, map[string][2]any{"b": {"ui", 0.8}})
	d := testRouter(ts.URL, "a", "b").Route(context.Background(), "the task")
	if d.Model != "litellm/gemini-3.8-flash" || d.Decider != "b" || len(*asked) != 2 {
		t.Fatalf("%+v asked %v", d, *asked)
	}
}

func TestRouterDefaultsWhenEverythingFails(t *testing.T) {
	ts, _ := fakeDecider(t, nil)
	d := testRouter(ts.URL, "a", "b").Route(context.Background(), "the task")
	if d.Model != "litellm/deepseek-v4.1-flash" || d.Tier != "" || d.Reason == "" {
		t.Fatalf("%+v", d)
	}
	if strings.Contains(d.Reason, ts.URL) {
		t.Fatalf("reason leaks the URL: %s", d.Reason)
	}
}

func TestRouterLowConfidenceUsesDefault(t *testing.T) {
	ts, asked := fakeDecider(t, map[string][2]any{"a": {"heavy", 0.3}, "b": {"heavy", 0.99}})
	d := testRouter(ts.URL, "a", "b").Route(context.Background(), "the task")
	if d.Model != "litellm/deepseek-v4.1-flash" || d.Reason != "low confidence" || len(*asked) != 1 {
		t.Fatalf("%+v", d)
	}
}

func TestRouterUnknownTierIsAnError(t *testing.T) {
	ts, _ := fakeDecider(t, map[string][2]any{"a": {"nonsense", 1.0}})
	d := testRouter(ts.URL, "a").Route(context.Background(), "the task")
	if d.Tier != "" || !strings.Contains(d.Reason, "unknown tier") {
		t.Fatalf("%+v", d)
	}
}

func TestRouterEmptyPromptSkipsTheCall(t *testing.T) {
	ts, asked := fakeDecider(t, map[string][2]any{"a": {"heavy", 1.0}})
	d := testRouter(ts.URL, "a").Route(context.Background(), "   ")
	if d.Model != "litellm/deepseek-v4.1-flash" || len(*asked) != 0 {
		t.Fatalf("%+v", d)
	}
}

func TestParseRoutes(t *testing.T) {
	r, err := parseRoutes("heavy=litellm/x, light=litellm/y")
	if err != nil || r["heavy"] != "litellm/x" || r["light"] != "litellm/y" || r["ui"] != "litellm/gemini-3.8-flash" {
		t.Fatalf("%v %v", r, err)
	}
	if _, err := parseRoutes("bogus=litellm/x"); err == nil {
		t.Fatal("unknown tier accepted")
	}
	if _, err := parseRoutes("heavy"); err == nil {
		t.Fatal("entry without a model accepted")
	}
}

func TestRouterModelsList(t *testing.T) {
	got := strings.Join(testRouter("").models(), ",")
	if got != "litellm/deepseek-v4.1-flash,litellm/claude-sonnet-5-5,litellm/gemini-3.8-flash" {
		t.Fatal(got)
	}
}

func TestResolveModel(t *testing.T) {
	ts, _ := fakeDecider(t, map[string][2]any{"a": {"heavy", 0.9}})
	l := &Launcher{defaultModel: "litellm/def", router: testRouter(ts.URL, "a")}
	ctx := context.Background()
	if m, d := l.resolveModel(ctx, "", "the task"); m != "litellm/def" || d != nil {
		t.Fatal(m, d)
	}
	if m, d := l.resolveModel(ctx, "litellm/mine", "the task"); m != "litellm/mine" || d != nil {
		t.Fatal(m, d)
	}
	if m, d := l.resolveModel(ctx, "auto", "the task"); m != "litellm/claude-sonnet-5-5" || d == nil || d.Tier != "heavy" {
		t.Fatal(m, d)
	}
	l.router = nil
	if m, d := l.resolveModel(ctx, "auto", "the task"); m != "litellm/def" || d == nil || d.Reason == "" {
		t.Fatal(m, d)
	}
}

func TestRouteEndpoint(t *testing.T) {
	dec, _ := fakeDecider(t, map[string][2]any{"a": {"ui", 0.95}})
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, broker: &Broker{}, http: http.DefaultClient}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()

	if code, _ := call(t, ts, "POST", "/api/route", map[string]string{"prompt": "the task"}); code != http.StatusServiceUnavailable {
		t.Fatalf("no launcher: %d", code)
	}
	s.launcher = &Launcher{defaultModel: "litellm/def", router: testRouter(dec.URL, "a"), pauseAfter: time.Minute}
	code, out := call(t, ts, "POST", "/api/route", map[string]string{"prompt": "the task"})
	if code != 200 || out["model"] != "litellm/gemini-3.8-flash" || out["tier"] != "ui" {
		t.Fatalf("%d %v", code, out)
	}
	code, out = call(t, ts, "GET", "/api/config", nil)
	if code != 200 || out["routing"] != true || len(out["models"].([]any)) != 3 {
		t.Fatalf("%d %v", code, out)
	}
}
