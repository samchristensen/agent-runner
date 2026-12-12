package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func TestAsksForApproval(t *testing.T) {
	for prompt, want := range map[string]bool{
		"Fix the typo in the README heading":                        false,
		"Add tags under each post":                                  false,
		"Refactor the merge logic in the store":                     false, // "merge" alone isn't a request
		"Add dark mode. Ask me before merging.":                     true,
		"add dark mode, check with me first":                        true,
		"Rewrite the auth layer but don't merge it":                 true,
		"Do not auto-merge this one":                                true,
		"Open a PR for my review":                                   true,
		"Bump deps; needs my approval":                              true,
		"Let me look at it before you merge":                        true,
		"wait for my OK":                                            true,
		"Ship the redesign, I want to review it before it goes out": true,
	} {
		if got := asksForApproval(prompt); got != want {
			t.Errorf("asksForApproval(%q) = %v, want %v", prompt, got, want)
		}
	}
}

func TestDecideMerge(t *testing.T) {
	yes, no := true, false
	ask := &Decision{Decider: "jev", Merge: mergeAsk, MergeConfidence: 0.9}
	auto := &Decision{Decider: "jev", Merge: mergeAuto, MergeConfidence: 0.9}
	cases := []struct {
		name     string
		explicit *bool
		prompt   string
		d        *Decision
		want     string
	}{
		{"default is auto", nil, "fix the typo", nil, mergeAuto},
		{"router says auto", nil, "fix the typo", auto, mergeAuto},
		{"router says ask", nil, "rotate the keys", ask, mergeAsk},
		{"no confident answer", nil, "rotate the keys", &Decision{Decider: "jev"}, mergeAuto},
		{"wording beats the router", nil, "fix the typo, ask me before merging", auto, mergeAsk},
		{"your yes beats everything", &yes, "ask me before merging", ask, mergeAuto},
		{"your no beats everything", &no, "fix the typo", auto, mergeAsk},
	}
	for _, c := range cases {
		if got, reason := decideMerge(c.explicit, c.prompt, c.d); got != c.want || reason == "" {
			t.Errorf("%s: got %q (%q), want %q", c.name, got, reason, c.want)
		}
	}
}

func TestMergeVerdict(t *testing.T) {
	protected := defaultMergeProtected
	w := func(policy, approved string) *Worker {
		return &Worker{ThreadID: 7, Repo: "o/r", Branch: "hub/t7", Merge: policy, ApprovedSHA: approved}
	}
	pr := func(files ...string) mergeCheck {
		return mergeCheck{Repo: "o/r", HeadRepo: "o/r", Branch: "hub/t7", SHA: "abc1234567", PR: 3, Files: files}
	}
	fork := pr("README.md")
	fork.HeadRepo = "evil/r"
	newer := pr("README.md")
	newer.SHA = "def7654321"
	cases := []struct {
		name          string
		w             *Worker
		in            mergeCheck
		allowed, appr bool
	}{
		{"auto merges", w(mergeAuto, ""), pr("README.md", "cmd/hub/web/app.js"), true, false},
		{"auto stops at .github/", w(mergeAuto, ""), pr("README.md", ".github/workflows/merge-gate.yml"), false, true},
		{"auto stops at autodeploy", w(mergeAuto, ""), pr("deploy/autodeploy.sh"), false, true},
		{"auto stops at the policy code", w(mergeAuto, ""), pr("cmd/hub/merge.go"), false, true},
		{"a file merely named like a protected dir is fine", w(mergeAuto, ""), pr("docs/.github-notes.md"), true, false},
		{"ask waits", w(mergeAsk, ""), pr("README.md"), false, true},
		{"old task without a policy waits", w("", ""), pr("README.md"), false, true},
		{"approved commit merges, protected paths too", w(mergeApproved, "abc1234567"), pr(".github/x.yml"), true, false},
		{"a newer commit needs approving again", w(mergeApproved, "abc1234567"), newer, false, true},
		{"forks never merge", w(mergeAuto, ""), fork, false, false},
		{"unknown branch never merges", nil, pr("README.md"), false, false},
	}
	for _, c := range cases {
		v := mergeVerdict(c.w, c.in, protected)
		if v.Allowed != c.allowed || v.needsApproval != c.appr || v.Reason == "" {
			t.Errorf("%s: got %+v (needsApproval %v)", c.name, v, v.needsApproval)
		}
	}
}

func TestLoadMergeProtected(t *testing.T) {
	t.Setenv("HUB_MERGE_PROTECTED", " .github/ , infra/,Makefile ")
	got := loadMergeProtected()
	if strings.Join(got, "|") != ".github/|infra/|Makefile" {
		t.Fatalf("%q", got)
	}
	if !isProtected("infra/main.tf", got) || !isProtected("Makefile", got) || isProtected("Makefile.old", got) {
		t.Fatal("isProtected")
	}
}

func TestMergeInstructions(t *testing.T) {
	if mergeInstructions("", "hub/t1", mergeAuto) != "" {
		t.Fatal("no repo, no instructions")
	}
	auto := mergeInstructions("o/r", "hub/t1", mergeAuto)
	ask := mergeInstructions("o/r", "hub/t1", mergeAsk)
	for _, s := range []string{auto, ask} {
		for _, want := range []string{"hub/t1", "Never push to main", "gh pr merge --auto", "merge-gate"} {
			if !strings.Contains(s, want) {
				t.Errorf("missing %q in:\n%s", want, s)
			}
		}
	}
	if !strings.Contains(auto, "may auto-merge") || !strings.Contains(ask, "needs the human's approval") {
		t.Error("policy not explained")
	}
}

func TestRouterAnswersMergeInTheSameCall(t *testing.T) {
	calls := 0
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		var in struct {
			Questions map[string]map[string]any `json:"questions"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		if in.Questions["merge"]["type"] != "choice" {
			http.Error(w, "no merge question", 400)
			return
		}
		conf := 0.9
		if strings.Contains(r.URL.Path, "shaky") {
			conf = 0.3
		}
		json.NewEncoder(w).Encode(map[string]any{"answers": map[string]any{
			"tier":  map[string]any{"type": "choice", "choice": "heavy", "confidence": 0.9},
			"merge": map[string]any{"type": "choice", "choice": "ask", "confidence": conf},
		}})
	}))
	defer ts.Close()
	d := testRouter(ts.URL, "a").Route(context.Background(), "the task")
	if d.Merge != mergeAsk || d.MergeConfidence != 0.9 || d.Tier != "heavy" || calls != 1 {
		t.Fatalf("%+v after %d calls", d, calls)
	}
	if d := testRouter(ts.URL+"/shaky", "a").Route(context.Background(), "the task"); d.Merge != "" {
		t.Fatalf("a shaky merge answer should be no opinion: %+v", d)
	}
}

// The whole flow over HTTP: the gate asks, you approve, only that commit
// merges, and workers can't approve or plant a commit for you to approve.
func TestMergeGateFlow(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{store: store, broker: &Broker{}, http: http.DefaultClient}
	ts := httptest.NewServer(s.routes())
	defer ts.Close()
	th, err := store.CreateTask(context.Background(), TaskInput{VM: "hubw-1", Harness: "opencode", Repo: "o/r", Title: "x", Prompt: "do x",
		Merge: mergeAsk, MergeReason: "you asked to approve the merge"})
	if err != nil {
		t.Fatal(err)
	}
	if th.Branch != "hub/t1" || th.Merge != mergeAsk {
		t.Fatalf("task: branch %q merge %q", th.Branch, th.Merge)
	}
	human := []string{"X-ExeDev-Email", "me@example.com"}
	worker := []string{"X-Exedev-Source-Vm", "hubw-1"}
	gate := func(sha string, hdr []string) map[string]any {
		t.Helper()
		code, out := call(t, ts, "POST", "/api/merge-check", map[string]any{"repo": "o/r", "head_repo": "o/r", "branch": "hub/t1", "sha": sha, "pr": 5, "files": []string{"README.md"}}, hdr...)
		if code != 200 {
			t.Fatalf("merge-check: %d %v", code, out)
		}
		return out
	}
	path := fmt.Sprintf("/api/threads/%d/merge", th.ID)

	// A worker asking the gate doesn't record a commit for approval.
	gate("planted0", worker)
	if code, _ := call(t, ts, "POST", path, map[string]string{"action": "approve"}, human...); code != 409 {
		t.Fatalf("approve with nothing pending from the gate: got %d, want 409", code)
	}
	// The workflow (a VM token: the human's email) asks: not allowed yet, commit recorded.
	if out := gate("aaaa111", human); out["allowed"] != false {
		t.Fatalf("ask task allowed before approval: %v", out)
	}
	got, _ := store.GetThread(context.Background(), th.ID)
	if got.MergePendingSHA != "aaaa111" || got.MergePendingPR != 5 {
		t.Fatalf("pending: %+v", got)
	}
	// Workers can read their own policy but never change it.
	if code, out := call(t, ts, "GET", path, nil, worker...); code != 200 || out["merge"] != mergeAsk {
		t.Fatalf("worker reads policy: %d %v", code, out)
	}
	if code, _ := call(t, ts, "GET", path, nil, "X-Exedev-Source-Vm", "hubw-other"); code != 403 {
		t.Fatalf("another VM read the policy: %d", code)
	}
	for _, action := range []string{"approve", "auto"} {
		if code, _ := call(t, ts, "POST", path, map[string]string{"action": action}, worker...); code != 403 {
			t.Fatalf("worker %s: got %d, want 403", action, code)
		}
	}
	// You approve: exactly that commit may merge, and the worker is told.
	if code, out := call(t, ts, "POST", path, map[string]string{"action": "approve"}, human...); code != 200 {
		t.Fatalf("approve: %d %v", code, out)
	}
	if out := gate("aaaa111", human); out["allowed"] != true {
		t.Fatalf("approved commit refused: %v", out)
	}
	if out := gate("bbbb222", human); out["allowed"] != false {
		t.Fatalf("a newer commit merged without approval: %v", out)
	}
	_, msgs := call(t, ts, "GET", fmt.Sprintf("/api/threads/%d", th.ID), nil, human...)
	raw, _ := json.Marshal(msgs)
	if !strings.Contains(string(raw), "I approved merging PR #5") {
		t.Fatalf("worker wasn't told about the approval: %s", raw)
	}
	// Switching to auto lets any commit merge (protected paths aside).
	if code, _ := call(t, ts, "POST", path, map[string]string{"action": "auto"}, human...); code != 200 {
		t.Fatal("auto")
	}
	if out := gate("cccc333", human); out["allowed"] != true {
		t.Fatalf("auto refused: %v", out)
	}
	// Other branches and forks are never the task's.
	if code, out := call(t, ts, "POST", "/api/merge-check", map[string]any{"repo": "o/r", "head_repo": "o/r", "branch": "hub/t99", "sha": "x"}, human...); code != 200 || out["allowed"] != false {
		t.Fatalf("unknown branch: %d %v", code, out)
	}
	if code, out := call(t, ts, "POST", "/api/merge-check", map[string]any{"repo": "o/r", "head_repo": "fork/r", "branch": "hub/t1", "sha": "x"}, human...); code != 200 || out["allowed"] != false {
		t.Fatalf("fork: %d %v", code, out)
	}
}
