package main

// Merge policy for hub tasks. Workers merge their own pull requests: a task
// is "auto" (merge once checks pass) unless you asked to approve it first,
// or the decision model thinks it's high-stakes. GitHub enforces it: the
// repo's required "merge-gate" check (.github/workflows/merge-gate.yml, run
// from main via pull_request_target) asks POST /api/merge-check whether a PR
// may merge, and the hub answers from what it recorded when it started the
// task. Workers can't change that record: they act on GitHub as you (so a
// label would be theirs to remove), but only you can change a task's policy
// in the hub (the web UI; VM callers get 403).
//
// Policies, on the workers row:
//
//	auto      merge when checks pass, unless the PR touches a protected path
//	ask       needs your approval; the gate records the PR's head commit as
//	          pending, and "Approve merge" in the thread approves that commit
//	approved  you approved approved_sha; only that exact commit may merge
//	          (a later push needs approving again), protected paths included

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"regexp"
	"strings"
)

const (
	mergeAuto     = "auto"
	mergeAsk      = "ask"
	mergeApproved = "approved"
)

// defaultMergeProtected are paths no PR may auto-merge: the gate itself
// (the workflow and the hub's policy code) and the hub's self-deploy, which
// can't recover from a broken version of itself. HUB_MERGE_PROTECTED
// replaces the list (comma-separated; a trailing "/" means a directory).
var defaultMergeProtected = []string{".github/", "deploy/autodeploy.sh", "cmd/hub/merge.go"}

func loadMergeProtected() []string {
	v, ok := os.LookupEnv("HUB_MERGE_PROTECTED")
	if !ok {
		return defaultMergeProtected
	}
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func taskBranch(tid int64) string { return fmt.Sprintf("hub/t%d", tid) }

// asksForApproval spots a request to review or approve before merging. It
// backs up the decision model: wording like "ask me before merging" always
// means ask, whatever the model says.
var askFirstRE = regexp.MustCompile(`(?i)` +
	`\b(ask|check with|ping) me (first|before)` +
	`|\bbefore (you |it )?(merg|ship|deploy)` +
	`|\b(don'?t|do not|never) (auto[- ]?)?merge` +
	`|\bmy (review|approval|ok\b|sign[- ]?off)` +
	`|\bfor (my )?(review|approval)\b` +
	`|\bwait for (me|my)\b` +
	`|\blet me (review|approve|look|check|see)\b` +
	`|\b(needs?|get|require) (my )?(review|approval|sign[- ]?off)` +
	`|\bapproval before\b` +
	`|\breview (it |this |the pr )?before\b`)

func asksForApproval(prompt string) bool { return askFirstRE.MatchString(prompt) }

// decideMerge picks a new task's policy. Your explicit choice (the
// checkbox) wins; then wording that asks for approval; then the decision
// model's answer, if it was confident; else auto.
func decideMerge(explicit *bool, prompt string, d *Decision) (policy, reason string) {
	switch {
	case explicit != nil && *explicit:
		return mergeAuto, "you allowed auto-merge"
	case explicit != nil:
		return mergeAsk, "you asked to approve the merge"
	case asksForApproval(prompt):
		return mergeAsk, "the task asks for your approval before merging"
	case d != nil && d.Merge == mergeAsk:
		return mergeAsk, fmt.Sprintf("%s thinks this needs your approval (%.0f%% sure)", d.Decider, d.MergeConfidence*100)
	case d != nil && d.Merge == mergeAuto:
		return mergeAuto, fmt.Sprintf("%s thinks this is fine to auto-merge (%.0f%% sure)", d.Decider, d.MergeConfidence*100)
	}
	return mergeAuto, "auto-merge is the default"
}

func isProtected(file string, protected []string) bool {
	for _, p := range protected {
		if strings.HasSuffix(p, "/") && strings.HasPrefix(file, p) || file == p {
			return true
		}
	}
	return false
}

// mergeCheck is what the merge-gate workflow sends: the PR as GitHub sees it.
type mergeCheck struct {
	Repo     string   `json:"repo"`      // owner/repo the PR targets
	HeadRepo string   `json:"head_repo"` // where its branch lives (a fork differs)
	Branch   string   `json:"branch"`
	SHA      string   `json:"sha"` // head commit
	PR       int      `json:"pr"`
	Files    []string `json:"files"`
}

// verdict is the gate's answer. needsApproval means you could approve it in
// the hub (as opposed to a PR the hub won't merge at all).
type verdict struct {
	Allowed       bool   `json:"allowed"`
	Reason        string `json:"reason"`
	Thread        int64  `json:"thread,omitempty"`
	needsApproval bool
}

// mergeVerdict decides whether the PR may merge. w is the hub task that
// owns the branch, or nil.
func mergeVerdict(w *Worker, in mergeCheck, protected []string) verdict {
	if in.HeadRepo != in.Repo {
		return verdict{Reason: "PRs from forks never merge automatically"}
	}
	if w == nil {
		return verdict{Reason: fmt.Sprintf("branch %q isn't a hub task branch (hub/t<id>); merge it by hand", in.Branch)}
	}
	v := verdict{Thread: w.ThreadID}
	approve := fmt.Sprintf("tap Approve merge in hub thread #%d", w.ThreadID)
	switch w.Merge {
	case mergeApproved:
		if in.SHA != "" && in.SHA == w.ApprovedSHA {
			v.Allowed, v.Reason = true, fmt.Sprintf("you approved %s", short(in.SHA))
			return v
		}
		v.needsApproval = true
		v.Reason = fmt.Sprintf("you approved %s, but the PR is now at %s; %s again", short(w.ApprovedSHA), short(in.SHA), approve)
		return v
	case mergeAuto:
		for _, f := range in.Files {
			if isProtected(f, protected) {
				v.needsApproval = true
				v.Reason = fmt.Sprintf("it changes %s, which never auto-merges; %s", f, approve)
				return v
			}
		}
		v.Allowed, v.Reason = true, "auto-merge is allowed for this task"
		return v
	}
	v.needsApproval = true
	v.Reason = "this task needs your approval to merge; " + approve
	return v
}

func short(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	if sha == "" {
		return "(no commit)"
	}
	return sha
}

// mergeCheckHandler is POST /api/merge-check, called by the merge-gate
// workflow. Answering never changes a policy. When the workflow (not a VM)
// asks about a PR that needs approval, the hub remembers its head commit,
// so "Approve merge" approves exactly what GitHub saw, and tells you once.
func (s *Server) mergeCheckHandler(w http.ResponseWriter, r *http.Request) {
	var in mergeCheck
	if !readJSON(w, r, &in) {
		return
	}
	if in.Repo == "" || in.Branch == "" {
		httpError(w, http.StatusBadRequest, "repo and branch are required")
		return
	}
	wk, err := s.store.WorkerByBranch(r.Context(), in.Repo, in.Branch)
	if err != nil {
		storeError(w, err)
		return
	}
	protected := defaultMergeProtected
	if s.launcher != nil {
		protected = s.launcher.mergeProtected
	}
	v := mergeVerdict(wk, in, protected)
	if v.needsApproval && callerVM(r) == "" && in.SHA != "" && wk.PendingSHA != in.SHA {
		if err := s.store.SetMergePending(r.Context(), wk.ThreadID, in.SHA, in.PR); err != nil {
			storeError(w, err)
			return
		}
		why, _, _ := strings.Cut(v.Reason, "; tap Approve merge")
		s.note(wk.ThreadID, "🔒 PR #%d (%s) is waiting for you: %s. Tap **Approve merge** above when you're happy with it.", in.PR, short(in.SHA), why)
		s.notifyThread(wk.ThreadID, "🔒 %s wants to merge", fmt.Sprintf("PR #%d is waiting for your approval", in.PR))
		s.broker.Publish(Event{Type: "thread", ThreadID: wk.ThreadID})
	}
	writeJSON(w, http.StatusOK, v)
}

// mergePolicy is GET /api/threads/{id}/merge: a task's policy. A worker may
// read its own.
func (s *Server) mergePolicy(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	wk, err := s.store.WorkerFor(r.Context(), id)
	if err != nil {
		storeError(w, err)
		return
	}
	if wk == nil {
		httpError(w, http.StatusNotFound, "this thread isn't a hub task")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"merge": wk.Merge, "reason": wk.MergeReason, "branch": wk.Branch,
		"pending_sha": wk.PendingSHA, "pending_pr": wk.PendingPR, "approved_sha": wk.ApprovedSHA})
}

// setMergePolicy is POST /api/threads/{id}/merge {action: auto|ask|approve}.
// Only you can call it. Approving approves the commit the gate last saw.
// The worker is told, so it can re-run the gate.
func (s *Server) setMergePolicy(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if !humanOnly(w, r, "merge approval") {
		return
	}
	var in struct {
		Action string `json:"action"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	wk, err := s.store.WorkerFor(r.Context(), id)
	if err != nil {
		storeError(w, err)
		return
	}
	if wk == nil {
		httpError(w, http.StatusNotFound, "this thread isn't a hub task")
		return
	}
	var msg string
	recheck := fmt.Sprintf("Re-run the merge gate so GitHub sees it: `gh pr edit %s --remove-label hub-recheck; gh pr edit %s --add-label hub-recheck` (create the label first if needed: `gh label create hub-recheck --force`). Don't push new commits unless you need to: a new commit needs approving again.", prRef(wk), prRef(wk))
	switch in.Action {
	case "approve":
		if wk.PendingSHA == "" {
			httpError(w, http.StatusConflict, "no PR is waiting for approval yet: the merge gate hasn't asked about one")
			return
		}
		err = s.store.SetMergePolicy(r.Context(), id, mergeApproved, "you approved "+short(wk.PendingSHA), wk.PendingSHA)
		msg = fmt.Sprintf("(hub) I approved merging PR #%d at %s. %s", wk.PendingPR, short(wk.PendingSHA), recheck)
	case "auto":
		err = s.store.SetMergePolicy(r.Context(), id, mergeAuto, "you allowed auto-merge", "")
		msg = "(hub) You may auto-merge this task's PR once its checks pass (protected paths still need my approval). If a PR is already open, " + strings.ToLower(recheck[:1]) + recheck[1:]
	case "ask":
		err = s.store.SetMergePolicy(r.Context(), id, mergeAsk, "you asked to approve the merge", "")
		msg = "(hub) Don't merge this task's PR yourself: I'll approve it in the hub. Open the PR, enable auto-merge, tell me it's ready, and wait."
	default:
		httpError(w, http.StatusBadRequest, "action must be approve, auto, or ask")
		return
	}
	if err != nil {
		storeError(w, err)
		return
	}
	m, err := s.store.AddMessage(r.Context(), id, "human", "say", msg, nil, "")
	if err != nil {
		storeError(w, err)
		return
	}
	s.broker.Publish(Event{Type: "message", ThreadID: id, MessageID: m.ID})
	s.broker.Publish(Event{Type: "thread", ThreadID: id})
	go s.wake(id)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func prRef(w *Worker) string {
	if w.PendingPR > 0 {
		return fmt.Sprint(w.PendingPR)
	}
	return w.Branch
}

// mergeInstructions is appended to a task's prompt: how this worker ships.
func mergeInstructions(repo, branch, policy string) string {
	if repo == "" {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n\n---\nShipping (from the hub): you're on branch `%s` of %s in ~/work. Never push to main.\n", branch, repo)
	b.WriteString("When the work is done and the tests pass locally:\n")
	fmt.Fprintf(&b, "1. `git push -u origin %s`, then `GH_HOST=github.int.exe.xyz gh pr create --fill` (or with a clear title and body), and `hub pr <url> \"<title>\"`.\n", branch)
	b.WriteString("2. `GH_HOST=github.int.exe.xyz gh pr merge --auto --squash --delete-branch`: GitHub merges it once the required checks (tests and `merge-gate`) pass. If auto-merge is off in the repo, wait with `gh pr checks --watch` and run `gh pr merge --squash --delete-branch` only if `merge-gate` passed.\n")
	b.WriteString("3. If `merge-gate` fails, its log says why (the hub decides). Never work around it.\n")
	if policy == mergeAuto {
		b.WriteString("This task may auto-merge: once it's merged, check it landed (for agent-runner, the deploy: `curl -s https://hub.int.exe.xyz/healthz`), then `hub done`. Changes to protected paths (like .github/) still wait for the human's approval.\n")
	} else {
		b.WriteString("This task needs the human's approval to merge: open the PR and enable auto-merge as above, then say it's ready with `hub say` and wait. The human approves in the hub, and you'll get a message telling you how to re-run the gate.\n")
	}
	return b.String()
}

// Store side.

func (s *Store) SetMergePolicy(ctx context.Context, tid int64, policy, reason, approvedSHA string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE workers SET merge = ?, merge_reason = ?, approved_sha = ?, updated_at = ? WHERE thread_id = ?`,
		policy, reason, approvedSHA, now(), tid)
	return err
}

func (s *Store) SetMergePending(ctx context.Context, tid int64, sha string, pr int) error {
	_, err := s.db.ExecContext(ctx, `UPDATE workers SET pending_sha = ?, pending_pr = ?, updated_at = ? WHERE thread_id = ?`, sha, pr, now(), tid)
	return err
}

// WorkerByBranch finds the hub task that owns a branch of a repo, or nil.
func (s *Store) WorkerByBranch(ctx context.Context, repo, branch string) (*Worker, error) {
	if repo == "" || branch == "" {
		return nil, nil
	}
	ws, err := s.Workers(ctx)
	if err != nil {
		return nil, err
	}
	for _, w := range ws {
		if w.Repo == repo && w.Branch == branch {
			return &w, nil
		}
	}
	return nil, nil
}
