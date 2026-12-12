package main

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"log"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

// Launcher starts a worker VM per task and manages its lifecycle:
// pause it when the thread goes quiet, wake it when you reply, delete it
// after a long silence. Configured from the environment (see loadLauncher).
type Launcher struct {
	exe          *exeClient
	repos        map[string]string // "owner/repo" -> GitHub integration name
	hubURL       string            // the hub as seen from workers
	defaultModel string
	router       *Router // nil when model routing is off
	gitName      string
	gitEmail     string
	vmPrefix     string
	pauseAfter   time.Duration
	deleteAfter  time.Duration
	// A worker whose thread still says "running" but has gone this long
	// without any update is treated as stuck and paused anyway.
	staleAfter time.Duration
	// A hub-named VM no live thread owns is deleted once it's this old.
	orphanAfter time.Duration
	vmCache     vmCache
	// Paths a PR can't auto-merge (merge.go).
	mergeProtected []string
}

func loadLauncher() (*Launcher, error) {
	tokenFile := os.Getenv("HUB_EXE_TOKEN_FILE")
	if tokenFile == "" {
		return nil, nil // launcher disabled
	}
	b, err := os.ReadFile(tokenFile)
	if err != nil {
		return nil, fmt.Errorf("HUB_EXE_TOKEN_FILE: %w", err)
	}
	l := &Launcher{
		exe:          newExeClient(strings.TrimSpace(string(b))),
		repos:        map[string]string{},
		hubURL:       env("HUB_WORKER_HUB_URL", "https://hub.int.exe.xyz"),
		defaultModel: os.Getenv("HUB_DEFAULT_MODEL"),
		gitName:      os.Getenv("HUB_GIT_NAME"),
		gitEmail:     os.Getenv("HUB_GIT_EMAIL"),
		vmPrefix:     env("HUB_VM_PREFIX", "hubw"),

		mergeProtected: loadMergeProtected(),
	}
	if l.router, err = loadRouter(l.defaultModel); err != nil {
		return nil, err
	}
	// HUB_REPOS="owner/repo=integration,owner/other=integration2"
	for _, pair := range strings.Split(os.Getenv("HUB_REPOS"), ",") {
		if repo, integ, ok := strings.Cut(strings.TrimSpace(pair), "="); ok {
			l.repos[repo] = integ
		}
	}
	if l.pauseAfter, err = time.ParseDuration(env("HUB_PAUSE_AFTER", "10m")); err != nil {
		return nil, fmt.Errorf("HUB_PAUSE_AFTER: %w", err)
	}
	if l.deleteAfter, err = time.ParseDuration(env("HUB_DELETE_AFTER", "72h")); err != nil {
		return nil, fmt.Errorf("HUB_DELETE_AFTER: %w", err)
	}
	if l.staleAfter, err = time.ParseDuration(env("HUB_STALE_AFTER", "2h")); err != nil {
		return nil, fmt.Errorf("HUB_STALE_AFTER: %w", err)
	}
	if l.orphanAfter, err = time.ParseDuration(env("HUB_ORPHAN_AFTER", "30m")); err != nil {
		return nil, fmt.Errorf("HUB_ORPHAN_AFTER: %w", err)
	}
	return l, nil
}

func (l *Launcher) repoList() []string {
	out := make([]string, 0, len(l.repos))
	for r := range l.repos {
		out = append(out, r)
	}
	sort.Strings(out)
	return out
}

// ---------- HTTP ----------

func (s *Server) config(w http.ResponseWriter, r *http.Request) {
	if !humanOnly(w, r, "the hub config") {
		return
	}
	cfg := map[string]any{"launcher": s.launcher != nil, "attachments": s.blobs != nil,
		"litellm_url": env("HUB_LITELLM_URL", "https://llm.tail0288b2.ts.net/ui/"), "build": build}
	if s.blobs != nil {
		cfg["max_upload"] = s.blobs.maxUpload
	}
	if l := s.launcher; l != nil {
		cfg["repos"] = l.repoList()
		cfg["default_model"] = l.defaultModel
		if l.router != nil {
			cfg["routing"] = true
			cfg["models"] = l.router.models()
		}
		cfg["pause_after"] = l.pauseAfter.String()
		cfg["delete_after"] = l.deleteAfter.String()
		cfg["stale_after"] = l.staleAfter.String()
	}
	writeJSON(w, http.StatusOK, cfg)
}

// createTask starts a task on a new worker VM. You (or an agent on one of
// your own machines) can call it; hub workers can't spawn more workers.
func (s *Server) createTask(w http.ResponseWriter, r *http.Request) {
	l := s.launcher
	if l == nil {
		httpError(w, http.StatusServiceUnavailable, "the launcher isn't configured on this hub (HUB_EXE_TOKEN_FILE)")
		return
	}
	if vm := callerVM(r); vm != "" && s.store.IsWorkerVM(r.Context(), vm) {
		httpError(w, http.StatusForbidden, "workers can't start other workers")
		return
	}
	var in struct {
		Repo    string `json:"repo"`
		Prompt  string `json:"prompt"`
		Title   string `json:"title"`
		Model   string `json:"model"`
		Harness string `json:"harness"` // only "opencode", the default
		// AutoMerge: may the worker merge its own PR? nil lets the hub
		// decide (your wording, then the decision model; default yes).
		AutoMerge *bool `json:"auto_merge"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Harness != "" && in.Harness != "opencode" {
		httpError(w, http.StatusBadRequest, fmt.Sprintf("unknown harness %q: workers run OpenCode", in.Harness))
		return
	}
	in.Prompt = strings.TrimSpace(in.Prompt)
	if in.Prompt == "" {
		httpError(w, http.StatusBadRequest, "prompt is required")
		return
	}
	if in.Repo != "" {
		if _, ok := l.repos[in.Repo]; !ok {
			httpError(w, http.StatusBadRequest, fmt.Sprintf("unknown repo %q; known: %s", in.Repo, strings.Join(l.repoList(), ", ")))
			return
		}
	}
	if in.Title == "" {
		in.Title = firstLine(in.Prompt, 80)
	}
	var routed *Decision
	wasAuto := in.Model == "auto"
	if wasAuto || (in.AutoMerge == nil && in.Repo != "") {
		routed = l.decide(r.Context(), in.Prompt) // one call answers both
	}
	if wasAuto {
		in.Model = routed.Model
	} else {
		in.Model, _ = l.resolveModel(r.Context(), in.Model, in.Prompt)
	}
	merge, mergeReason := decideMerge(in.AutoMerge, in.Prompt, routed)
	suffix := make([]byte, 3)
	rand.Read(suffix)
	vm := fmt.Sprintf("%s-%s", l.vmPrefix, hex.EncodeToString(suffix))
	t, err := s.store.CreateTask(r.Context(), TaskInput{VM: vm, Harness: "opencode", Repo: in.Repo, Title: in.Title, Prompt: in.Prompt, Model: in.Model,
		Merge: merge, MergeReason: mergeReason})
	if err != nil {
		storeError(w, err)
		return
	}
	s.broker.Publish(Event{Type: "thread", ThreadID: t.ID})
	if wasAuto && routed.Tier != "" {
		s.note(t.ID, "Auto-routed to %s (%s, %.0f%% sure, decided by %s).", in.Model, routed.Tier, routed.Confidence*100, routed.Decider)
	}
	if in.Repo != "" {
		if merge == mergeAuto {
			s.note(t.ID, "🔓 Auto-merge on: %s. The worker merges its own PR once checks pass.", mergeReason)
		} else {
			s.note(t.ID, "🔒 Merge needs your approval: %s.", mergeReason)
		}
	}
	go s.launch(t.ID, vm, in.Repo, in.Model, in.Title, in.Prompt+mergeInstructions(in.Repo, t.Branch, merge))
	writeJSON(w, http.StatusCreated, map[string]any{"thread": t, "routed": routed, "merge": merge, "merge_reason": mergeReason})
}

// workerAction lets you pause, resume, or delete a thread's worker by hand.
func (s *Server) workerAction(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if callerVM(r) != "" {
		httpError(w, http.StatusForbidden, "only the human can manage workers")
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
	if wk == nil || s.launcher == nil {
		httpError(w, http.StatusNotFound, "this thread has no worker VM")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	switch in.Action {
	case "pause":
		err = s.pauseWorker(ctx, *wk, "Paused by you.")
	case "resume":
		err = s.resumeWorker(ctx, *wk)
	case "delete":
		err = s.deleteWorker(ctx, *wk, "Deleted by you.")
	default:
		httpError(w, http.StatusBadRequest, "action must be pause, resume, or delete")
		return
	}
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- lifecycle ----------

func (s *Server) note(threadID int64, format string, args ...any) {
	m, err := s.store.Note(context.Background(), threadID, fmt.Sprintf(format, args...))
	if err != nil {
		log.Printf("note %d: %v", threadID, err)
		return
	}
	s.broker.Publish(Event{Type: "message", ThreadID: threadID, MessageID: m.ID})
}

func (s *Server) setWorker(threadID int64, state, errMsg string) {
	if err := s.store.SetWorkerState(context.Background(), threadID, state, errMsg); err != nil {
		log.Printf("worker %d: %v", threadID, err)
	}
	if s.launcher != nil {
		s.launcher.forgetVMs()
	}
	s.broker.Publish(Event{Type: "thread", ThreadID: threadID})
}

const workerSetup = `#!/bin/bash
curl -fsSL --retry 10 --retry-all-errors %s/bootstrap.sh -o /tmp/hub-bootstrap.sh && bash /tmp/hub-bootstrap.sh`

// launch creates the VM, waits for the bootstrap, clones the repo, and
// starts `hub agent` on it. Failures land in the thread.
func (s *Server) launch(tid int64, vm, repo, model, title, prompt string) {
	l := s.launcher
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	fail := func(step string, err error) {
		log.Printf("launch %d (%s): %s: %v", tid, vm, step, err)
		state := "failed" // the VM exists; kept for a look, deleted by the reaper later
		if step == "create VM" {
			state = "deleted" // there's no VM to clean up
		}
		s.setWorker(tid, state, step+": "+err.Error())
		if t, e := s.store.SetStatus(context.Background(), tid, "failed", fmt.Sprintf("Couldn't start the worker (%s): %v", step, err)); e == nil {
			s.broker.Publish(Event{Type: "thread", ThreadID: t.ID})
		}
	}

	cmd := fmt.Sprintf(`new --name=%s --no-email --comment="hub task #%d" --setup-script="%s" --json`,
		vm, tid, strings.ReplaceAll(fmt.Sprintf(workerSetup, l.hubURL), "\n", `\n`))
	// Repo access comes from the GitHub integrations attached to the
	// hub-worker tag: a tag-scoped token can't attach integrations itself.
	if _, err := l.exe.run(ctx, cmd); err != nil {
		fail("create VM", err)
		return
	}
	s.note(tid, "Worker VM **%s** created. Setting it up… ([terminal](https://%s.xterm.exe.xyz/))", vm, vm)

	// Wait for the bootstrap (hub CLI, dotfiles, skills, model gateway).
	deadline := time.Now().Add(6 * time.Minute)
	for {
		out, code, err := l.exe.ssh(ctx, vm, `test -f ~/.hub-bootstrap-ok && echo ready || (test -f ~/hub-bootstrap.log && grep -q "finished with problems" ~/hub-bootstrap.log && tail -5 ~/hub-bootstrap.log && exit 3) || echo waiting`)
		if err == nil && code == 0 && strings.Contains(out, "ready") {
			break
		}
		if code == 3 {
			fail("bootstrap", fmt.Errorf("%s", strings.TrimSpace(out)))
			return
		}
		if time.Now().After(deadline) {
			fail("bootstrap", fmt.Errorf("not ready after 6 minutes (last: %v %s)", err, strings.TrimSpace(out)))
			return
		}
		time.Sleep(5 * time.Second)
	}

	workdir := "~/work"
	script := "set -euo pipefail\n"
	if l.gitName != "" {
		script += fmt.Sprintf("git config --global user.name %s\n", shq(l.gitName))
	}
	if l.gitEmail != "" {
		script += fmt.Sprintf("git config --global user.email %s\n", shq(l.gitEmail))
	}
	if repo != "" {
		script += fmt.Sprintf("git clone -q https://github.int.exe.xyz/%s.git %s\n", repo, workdir)
		script += fmt.Sprintf("git -C %s checkout -q -b %s\n", workdir, shq(taskBranch(tid)))
	} else {
		script += "mkdir -p " + workdir + "\n"
	}
	script += fmt.Sprintf("echo %s | base64 -d > ~/task.md\n", base64.StdEncoding.EncodeToString([]byte(prompt)))
	script += l.agentUnit(tid, model, title, false, false)
	out, code, err := l.exe.ssh(ctx, vm, script)
	if err != nil || code != 0 {
		if err == nil {
			err = fmt.Errorf("exit %d: %s", code, strings.TrimSpace(out))
		}
		fail("start agent", err)
		return
	}
	s.setWorker(tid, "running", "")
	m := model
	if m == "" {
		m = "its default model"
	}
	s.note(tid, "OpenCode started on %s with %s.", vm, m)
}

// agentUnit returns a script that (re)starts the agent on a worker as two
// transient systemd units, both surviving the SSH session and easy to
// inspect (systemctl status hub-agent hub-opencode):
//
//   - hub-opencode: OpenCode's background service, which owns the session
//     and runs the agent (log: ~/opencode.log). systemd restarts it if it
//     dies; `hub agent` then resumes the turn it was in.
//   - hub-agent: `hub agent`, the listener between the thread and OpenCode
//     (log: ~/agent.log). Restarted if it crashes; it picks the session up
//     where it is, so restarting it never loses or repeats anything.
//
// With resume, `hub agent` doesn't start the task, only listens (and
// resumes a cut-off turn). freshService restarts the OpenCode service too,
// for a VM restored from its RAM snapshot, where running processes' timers
// can be stuck.
func (l *Launcher) agentUnit(tid int64, model, title string, resume, freshService bool) string {
	args := []string{"/home/exedev/.local/bin/hub", "agent", "-t", fmt.Sprint(tid)}
	if model != "" {
		args = append(args, "--model", shq(model))
	}
	stdin := ""
	if resume {
		args = append(args, "--resume")
	} else {
		args = append(args, "--title", shq(title), "-")
		stdin = "-p StandardInput=file:$HOME/task.md "
	}
	stopService := ""
	if freshService {
		stopService = "sudo systemctl stop hub-opencode 2>/dev/null || true\n"
	}
	return fmt.Sprintf(`curl -fsSL %[1]s/dl/hub -o $HOME/.local/bin/hub.new && chmod +x $HOME/.local/bin/hub.new && mv $HOME/.local/bin/hub.new $HOME/.local/bin/hub
OC=$(PATH=$HOME/.local/bin:$HOME/.opencode/bin:$PATH command -v opencode) || { echo "opencode is not installed"; exit 1; }
ENV="--uid=exedev --working-directory=$HOME/work --setenv=HOME=$HOME --setenv=PATH=$HOME/.local/bin:$(dirname $OC):/usr/local/bin:/usr/bin:/bin --setenv=HUB_URL=%[1]s --setenv=HUB_THREAD=%[2]d --setenv=LITELLM_API_KEY=injected-by-exe"
sudo systemctl kill -s SIGKILL hub-agent 2>/dev/null || true
sudo systemctl stop hub-agent 2>/dev/null || true
sudo systemctl reset-failed hub-agent 2>/dev/null || true
%[3]sif ! systemctl is-active --quiet hub-opencode; then
  $OC service stop >/dev/null 2>&1 || true
  sudo systemctl reset-failed hub-opencode 2>/dev/null || true
  sudo systemd-run --unit=hub-opencode $ENV -p Restart=always -p RestartSec=2 \
    -p StandardOutput=append:$HOME/opencode.log -p StandardError=append:$HOME/opencode.log \
    $OC serve --service
fi
sudo systemd-run --unit=hub-agent $ENV --setenv=HUB_OPENCODE_MANAGED=1 \
  -p Restart=on-failure -p RestartSec=5 -p StartLimitIntervalSec=600 -p StartLimitBurst=10 \
  %[4]s-p StandardOutput=append:$HOME/agent.log -p StandardError=append:$HOME/agent.log \
  %[5]s
echo started
`, l.hubURL, tid, stopService, stdin, strings.Join(args, " "))
}

func shq(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func (s *Server) pauseWorker(ctx context.Context, w Worker, why string) error {
	if _, err := s.launcher.exe.run(ctx, "pause "+w.VM); err != nil {
		return err
	}
	s.setWorker(w.ThreadID, "paused", "")
	s.note(w.ThreadID, "Worker %s paused. %s It wakes up when you reply.", w.VM, why)
	return nil
}

// resumeWorker resumes a paused VM and restarts its listener. Restoring a
// VM from its RAM snapshot can leave running processes' timers stuck, so
// the listener and OpenCode's service start fresh; the session itself is on
// disk. On a running VM ("Restart listener") only the listener restarts, so
// work in progress carries on.
func (s *Server) resumeWorker(ctx context.Context, w Worker) error {
	if w.Harness != "" && w.Harness != "opencode" {
		return fmt.Errorf("this task ran %s, which hub workers no longer support; start a new task", w.Harness)
	}
	paused := w.State == "paused"
	if paused {
		if _, err := s.launcher.exe.run(ctx, "resume "+w.VM); err != nil {
			return err
		}
	}
	out, code, err := s.launcher.exe.ssh(ctx, w.VM, s.launcher.agentUnit(w.ThreadID, w.Model, "", true, paused))
	if err == nil && code != 0 {
		err = fmt.Errorf("restarting the listener: exit %d: %s", code, strings.TrimSpace(out))
	}
	if err != nil {
		s.setWorker(w.ThreadID, "running", err.Error())
		return err
	}
	s.setWorker(w.ThreadID, "running", "")
	s.note(w.ThreadID, "Worker %s resumed.", w.VM)
	return nil
}

func (s *Server) deleteWorker(ctx context.Context, w Worker, why string) error {
	if _, err := s.launcher.exe.run(ctx, "rm "+w.VM); err != nil && !strings.Contains(err.Error(), "not found") {
		return err
	}
	s.setWorker(w.ThreadID, "deleted", "")
	s.note(w.ThreadID, "Worker %s deleted. %s", w.VM, why)
	return nil
}

// wake resumes a paused worker when you write in its thread, so its
// listener can pick up your message.
func (s *Server) wake(threadID int64) {
	if s.launcher == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	w, err := s.store.WorkerFor(ctx, threadID)
	if err != nil || w == nil {
		return
	}
	switch w.State {
	case "paused":
		s.note(threadID, "Waking worker %s…", w.VM)
		if err := s.resumeWorker(ctx, *w); err != nil {
			s.note(threadID, "Couldn't wake worker %s: %v", w.VM, err)
		}
	case "deleted":
		s.note(threadID, "This thread's worker was deleted, so nobody will see this. Start a new task to continue.")
	}
}

// reap pauses quiet workers and deletes long-silent ones. A worker counts as
// quiet when its agent isn't working (waiting on you, listening, done, or
// failed) and its thread has had no activity for pauseAfter, or when its
// agent claims to be working but hasn't said anything for staleAfter (it
// most likely died). Then it cleans up VMs the hub lost track of.
func (s *Server) reap(ctx context.Context) {
	defer s.reconcile(ctx)
	l := s.launcher
	ws, err := s.store.Workers(ctx, "running", "paused", "failed")
	if err != nil {
		log.Printf("reap: %v", err)
		return
	}
	for _, w := range ws {
		quietFor := time.Since(time.UnixMilli(w.ActiveAt))
		switch {
		case quietFor > l.deleteAfter:
			if err := s.deleteWorker(ctx, w, fmt.Sprintf("No activity for %s.", l.deleteAfter)); err != nil {
				log.Printf("reap delete %s: %v", w.VM, err)
			}
		case w.State == "running" && w.ThreadStatus != "running" && quietFor > l.pauseAfter:
			if err := s.pauseWorker(ctx, w, fmt.Sprintf("Quiet for %s.", l.pauseAfter)); err != nil {
				log.Printf("reap pause %s: %v", w.VM, err)
			}
		case w.State == "running" && w.ThreadStatus == "running" && quietFor > l.staleAfter:
			if err := s.pauseWorker(ctx, w, fmt.Sprintf("Its agent has been marked running with no updates for %s, so it's probably stuck.", l.staleAfter)); err != nil {
				log.Printf("reap pause stale %s: %v", w.VM, err)
			}
		}
	}
}

func (s *Server) reaper(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			rctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
			s.reap(rctx)
			cancel()
		}
	}
}
