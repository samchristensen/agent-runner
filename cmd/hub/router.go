package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Router picks a worker model for a task by asking a LiteLLM decision model
// one multiple-choice question about the prompt (tier: light, standard,
// heavy, ui), then mapping the tier to a model. It's cheap (about $0.00002
// and 0.2-0.5s a call) and never blocks a task: any failure or a shaky
// answer falls back to the default model.
type Router struct {
	url      string   // the System One endpoint on the LiteLLM gateway
	key      string   // LiteLLM API key
	deciders []string // decision models, tried in order
	routes   map[string]string
	def      string // used when routing fails
	minConf  float64
	http     *http.Client
}

// Decision is what /api/route returns.
type Decision struct {
	Model      string  `json:"model"`
	Tier       string  `json:"tier,omitempty"`
	Confidence float64 `json:"confidence,omitempty"`
	Decider    string  `json:"decider,omitempty"`
	Reason     string  `json:"reason,omitempty"` // why the default was used
	// Merge is the decision model's view on letting the worker merge its
	// own PR: auto, ask, or "" (no confident answer). See merge.go.
	Merge           string  `json:"merge,omitempty"`
	MergeConfidence float64 `json:"merge_confidence,omitempty"`
}

const maxRoutePrompt = 4000

var routeTiers = []struct{ name, desc string }{
	{"light", "tiny mechanical edit, typo, rename, simple question or lookup"},
	{"standard", "typical feature work or bug fix in a known area"},
	{"heavy", "large refactor, ambiguous or deep debugging, architecture, migrations, security-sensitive work"},
	{"ui", "front-end, layout, styling or design work, especially from screenshots"},
}

// mergeChoices is the second question in the same call: may the worker
// merge its own PR? "ask" is for explicit requests and high-stakes work.
var mergeChoices = map[string]string{
	mergeAuto: "yes: routine work; tests and automated checks are enough",
	mergeAsk:  "no: the task asks the human to review or approve before merging, or the change is high-stakes (security controls, credentials or secrets, deleting data, irreversible migrations, billing)",
}

var defaultRoutes = map[string]string{
	"light":    "", // empty means the default model
	"standard": "",
	"heavy":    "litellm/claude-sonnet-5-5",
	"ui":       "litellm/gemini-3.8-flash",
}

// loadRouter reads the router settings from the environment. It returns nil
// (routing off) when there's no LiteLLM key to call the decision model with.
//
//	HUB_ROUTER_KEY / HUB_ROUTER_KEY_FILE / LITELLM_API_KEY   LiteLLM key
//	HUB_ROUTER_URL        default https://litellm.int.exe.xyz/opencode/systemone/v1/systemone
//	HUB_ROUTER_MODELS     decision models, comma-separated; default jev-1.14,gemini-decision-1
//	HUB_ROUTES            "heavy=litellm/claude-sonnet-5-5,ui=litellm/gemini-3.8-flash"
//	HUB_ROUTER_MIN_CONF   default 0.5
func loadRouter(defaultModel string) (*Router, error) {
	key := strings.TrimSpace(os.Getenv("HUB_ROUTER_KEY"))
	if f := os.Getenv("HUB_ROUTER_KEY_FILE"); f != "" && key == "" {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, fmt.Errorf("HUB_ROUTER_KEY_FILE: %w", err)
		}
		key = strings.TrimSpace(string(b))
	}
	if key == "" {
		key = os.Getenv("LITELLM_API_KEY")
	}
	if key == "" || os.Getenv("HUB_ROUTER") == "off" {
		return nil, nil
	}
	r := &Router{
		url:     env("HUB_ROUTER_URL", "https://litellm.int.exe.xyz/opencode/systemone/v1/systemone"),
		key:     key,
		def:     defaultModel,
		minConf: 0.5,
		http:    &http.Client{Timeout: 6 * time.Second},
	}
	for _, m := range strings.Split(env("HUB_ROUTER_MODELS", "jev-1.14,gemini-decision-1"), ",") {
		if m = strings.TrimSpace(m); m != "" {
			r.deciders = append(r.deciders, m)
		}
	}
	if v := os.Getenv("HUB_ROUTER_MIN_CONF"); v != "" {
		c, err := strconv.ParseFloat(v, 64)
		if err != nil {
			return nil, fmt.Errorf("HUB_ROUTER_MIN_CONF: %w", err)
		}
		r.minConf = c
	}
	var err error
	if r.routes, err = parseRoutes(os.Getenv("HUB_ROUTES")); err != nil {
		return nil, err
	}
	return r, nil
}

func parseRoutes(spec string) (map[string]string, error) {
	routes := map[string]string{}
	for k, v := range defaultRoutes {
		routes[k] = v
	}
	for _, pair := range strings.Split(spec, ",") {
		pair = strings.TrimSpace(pair)
		if pair == "" {
			continue
		}
		tier, model, ok := strings.Cut(pair, "=")
		tier = strings.TrimSpace(tier)
		if _, known := routes[tier]; !ok || !known {
			return nil, fmt.Errorf("HUB_ROUTES: bad entry %q (tiers: light, standard, heavy, ui)", pair)
		}
		routes[tier] = strings.TrimSpace(model)
	}
	return routes, nil
}

func (r *Router) modelFor(tier string) string {
	if m := r.routes[tier]; m != "" {
		return m
	}
	return r.def
}

// models lists the distinct models the router can pick, for the UI.
func (r *Router) models() []string {
	seen := map[string]bool{}
	var out []string
	add := func(m string) {
		if m != "" && !seen[m] {
			seen[m] = true
			out = append(out, m)
		}
	}
	add(r.def)
	tiers := make([]string, 0, len(r.routes))
	for t := range r.routes {
		tiers = append(tiers, t)
	}
	sort.Strings(tiers)
	for _, t := range tiers {
		add(r.modelFor(t))
	}
	return out
}

// Route never fails: on an error it returns the default model and says why.
func (r *Router) Route(ctx context.Context, prompt string) Decision {
	prompt = strings.TrimSpace(prompt)
	if len(prompt) > maxRoutePrompt {
		prompt = prompt[:maxRoutePrompt]
	}
	if prompt == "" {
		return Decision{Model: r.def, Reason: "empty prompt"}
	}
	var lastErr error
	for _, m := range r.deciders {
		a, err := r.ask(ctx, m, prompt)
		if err != nil {
			lastErr = err
			continue
		}
		d := Decision{Model: r.modelFor(a.tier), Tier: a.tier, Confidence: a.conf, Decider: m}
		if a.conf < r.minConf {
			d.Model, d.Reason = r.def, "low confidence"
		}
		if a.mergeConf >= r.minConf {
			d.Merge, d.MergeConfidence = a.merge, a.mergeConf
		}
		return d
	}
	reason := "no decision models configured"
	if lastErr != nil {
		reason = lastErr.Error()
	}
	return Decision{Model: r.def, Reason: reason}
}

type answers struct {
	tier, merge     string
	conf, mergeConf float64
}

func (r *Router) ask(ctx context.Context, model, prompt string) (answers, error) {
	var none answers
	criteria := map[string]string{}
	for _, t := range routeTiers {
		criteria[t.name] = t.desc
	}
	body, _ := json.Marshal(map[string]any{
		"model": model,
		"state": "Task given to a coding agent:\n\n" + prompt,
		"questions": map[string]any{
			"tier": map[string]any{
				"type":         "choice",
				"instructions": "Which kind of model does this coding task need?",
				"criteria":     criteria,
			},
			"merge": map[string]any{
				"type":         "choice",
				"instructions": "When the agent has finished and tests pass, may it merge its own pull request without a human looking first?",
				"criteria":     mergeChoices,
			},
		},
	})
	req, err := http.NewRequestWithContext(ctx, "POST", r.url, bytes.NewReader(body))
	if err != nil {
		return none, err
	}
	req.Header.Set("Authorization", "Bearer "+r.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.http.Do(req)
	if err != nil {
		return none, fmt.Errorf("%s: %w", model, redactURL(err))
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return none, fmt.Errorf("%s: HTTP %d", model, resp.StatusCode)
	}
	var out struct {
		Answers map[string]struct {
			Type       string  `json:"type"`
			Choice     string  `json:"choice"`
			Confidence float64 `json:"confidence"`
		} `json:"answers"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return none, fmt.Errorf("%s: bad response", model)
	}
	a, ok := out.Answers["tier"]
	if !ok || a.Type != "choice" {
		return none, fmt.Errorf("%s: no tier answer", model)
	}
	if _, known := r.routes[a.Choice]; !known {
		return none, fmt.Errorf("%s: unknown tier %q", model, a.Choice)
	}
	got := answers{tier: a.Choice, conf: a.Confidence}
	// A missing or odd merge answer just means no opinion.
	if m, ok := out.Answers["merge"]; ok && m.Type == "choice" && (m.Choice == mergeAuto || m.Choice == mergeAsk) {
		got.merge, got.mergeConf = m.Choice, m.Confidence
	}
	return got, nil
}

// redactURL drops the URL from a *url.Error so logs and responses never
// carry it.
func redactURL(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// resolveModel turns the model a task asked for into a concrete one:
// "auto" is routed, anything else passes through, and empty means the default.
func (l *Launcher) resolveModel(ctx context.Context, model, prompt string) (string, *Decision) {
	if model != "auto" {
		if model == "" {
			return l.defaultModel, nil
		}
		return model, nil
	}
	d := l.decide(ctx, prompt)
	return d.Model, d
}

// decide asks the router about a prompt (model tier and merge policy). It
// never fails; with routing off it returns the default model.
func (l *Launcher) decide(ctx context.Context, prompt string) *Decision {
	if l.router == nil {
		return &Decision{Model: l.defaultModel, Reason: "routing is off"}
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	d := l.router.Route(ctx, prompt)
	return &d
}

// routeTask is POST /api/route {prompt}: what Auto would pick for this prompt.
func (s *Server) routeTask(w http.ResponseWriter, r *http.Request) {
	// Routing calls a LiteLLM decision model, which spends budget.
	if !humanOnly(w, r, "model routing") {
		return
	}
	l := s.launcher
	if l == nil || l.router == nil {
		httpError(w, http.StatusServiceUnavailable, "routing isn't configured on this hub")
		return
	}
	var in struct {
		Prompt string `json:"prompt"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	d := l.router.Route(r.Context(), in.Prompt)
	merge, reason := decideMerge(nil, in.Prompt, &d)
	writeJSON(w, http.StatusOK, struct {
		Decision
		AutoMerge   bool   `json:"auto_merge"`
		MergeReason string `json:"merge_reason"`
	}{d, merge == mergeAuto, reason})
}
