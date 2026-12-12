package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

// The dashboard's view of the hub's worker VMs: what exe.dev says exists,
// joined with what the hub thinks each VM is for. The hub's token only sees
// VMs tagged hub-worker, so this lists those and nothing else.

type exeVM struct {
	Name      string   `json:"vm_name"`
	Status    string   `json:"status"`
	CreatedAt string   `json:"created_at"`
	Region    string   `json:"region"`
	CPUs      int      `json:"allocated_cpus"`
	Memory    int64    `json:"memory_capacity_bytes"`
	Tags      []string `json:"tags"`
}

// VMView is one row of the dashboard's VM panel.
type VMView struct {
	Name         string `json:"name"`
	Status       string `json:"status"` // from exe.dev: running, paused, stopped, ...
	CreatedAt    int64  `json:"created_at"`
	Region       string `json:"region,omitempty"`
	CPUs         int    `json:"cpus,omitempty"`
	Memory       int64  `json:"memory,omitempty"`
	ThreadID     int64  `json:"thread_id,omitempty"`
	ThreadTitle  string `json:"thread_title,omitempty"`
	ThreadStatus string `json:"thread_status,omitempty"`
	WorkerState  string `json:"worker_state,omitempty"` // what the hub recorded
	ActiveAt     int64  `json:"active_at,omitempty"`    // the thread's last activity
	// Orphan: exists on exe.dev but no live thread owns it (its launch was
	// lost, or the hub thinks it's already deleted).
	Orphan bool `json:"orphan,omitempty"`
	// Lingering: running and using resources although nothing is happening.
	Lingering bool `json:"lingering,omitempty"`
	// When the reaper will act on it, if it will.
	NextAction   string `json:"next_action,omitempty"` // pause | delete
	NextActionAt int64  `json:"next_action_at,omitempty"`
}

type vmCache struct {
	mu  sync.Mutex
	at  time.Time
	vms []exeVM
	err error
}

// list returns exe.dev's VM list, at most maxAge old.
func (l *Launcher) listVMs(ctx context.Context, maxAge time.Duration) ([]exeVM, time.Time, error) {
	c := &l.vmCache
	c.mu.Lock()
	if !c.at.IsZero() && time.Since(c.at) < maxAge {
		defer c.mu.Unlock()
		return c.vms, c.at, c.err
	}
	c.mu.Unlock()
	out, err := l.exe.run(ctx, "ls --json")
	var vms []exeVM
	if err == nil {
		var resp struct {
			VMs []exeVM `json:"vms"`
		}
		if err = json.Unmarshal(out, &resp); err != nil {
			err = fmt.Errorf("exe.dev ls: %w", err)
		}
		vms = resp.VMs
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.vms, c.err, c.at = vms, err, time.Now()
	return vms, c.at, err
}

func (l *Launcher) forgetVMs() {
	l.vmCache.mu.Lock()
	l.vmCache.at = time.Time{}
	l.vmCache.mu.Unlock()
}

func parseTime(s string) int64 {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// vmViews joins exe.dev's list with the hub's workers.
func (s *Server) vmViews(ctx context.Context, maxAge time.Duration) ([]VMView, time.Time, error) {
	l := s.launcher
	vms, at, err := l.listVMs(ctx, maxAge)
	if err != nil {
		return nil, at, err
	}
	ws, err := s.store.Workers(ctx)
	if err != nil {
		return nil, at, err
	}
	byVM := map[string]Worker{}
	for _, w := range ws {
		byVM[w.VM] = w // a later thread wins if a name was ever reused
	}
	out := make([]VMView, 0, len(vms))
	for _, vm := range vms {
		v := VMView{Name: vm.Name, Status: vm.Status, CreatedAt: parseTime(vm.CreatedAt), Region: vm.Region, CPUs: vm.CPUs, Memory: vm.Memory}
		w, ok := byVM[vm.Name]
		if ok {
			v.ThreadID, v.ThreadTitle, v.ThreadStatus, v.WorkerState, v.ActiveAt = w.ThreadID, w.ThreadTitle, w.ThreadStatus, w.State, w.ActiveAt
		}
		v.Orphan = !ok || w.State == "deleted"
		quiet := time.Duration(0)
		if v.ActiveAt > 0 {
			quiet = time.Since(time.UnixMilli(v.ActiveAt))
		}
		switch {
		case v.Orphan:
			v.Lingering = vm.Status == "running"
			if strings.HasPrefix(vm.Name, l.vmPrefix+"-") {
				v.NextAction, v.NextActionAt = "delete", v.CreatedAt+l.orphanAfter.Milliseconds()
			}
		default:
			v.NextAction, v.NextActionAt = "delete", v.ActiveAt+l.deleteAfter.Milliseconds()
			if vm.Status == "running" && w.State == "running" {
				after := l.pauseAfter
				if w.ThreadStatus == "running" {
					after = l.staleAfter
				}
				v.Lingering = quiet > after
				v.NextAction, v.NextActionAt = "pause", v.ActiveAt+after.Milliseconds()
			}
		}
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Lingering != out[j].Lingering {
			return out[i].Lingering
		}
		return out[i].CreatedAt > out[j].CreatedAt
	})
	return out, at, nil
}

// ---------- HTTP ----------

func (s *Server) listVMs(w http.ResponseWriter, r *http.Request) {
	if !humanOnly(w, r, "the VM list") {
		return
	}
	if s.launcher == nil {
		writeJSON(w, http.StatusOK, map[string]any{"enabled": false, "vms": []VMView{}})
		return
	}
	maxAge := 20 * time.Second
	if r.URL.Query().Get("fresh") == "1" {
		maxAge = 0
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	vms, at, err := s.vmViews(ctx, maxAge)
	resp := map[string]any{"enabled": true, "vms": vms, "checked_at": at.UnixMilli()}
	if err != nil {
		resp["error"] = err.Error()
		resp["vms"] = []VMView{}
	}
	writeJSON(w, http.StatusOK, resp)
}

// vmAction pauses, resumes, or deletes a worker VM by name, including ones
// no thread owns any more.
func (s *Server) vmAction(w http.ResponseWriter, r *http.Request) {
	if s.launcher == nil {
		httpError(w, http.StatusNotFound, "the launcher isn't configured on this hub")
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
	name := r.PathValue("name")
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	vms, _, err := s.vmViews(ctx, 0)
	if err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	var v *VMView
	for i := range vms {
		if vms[i].Name == name {
			v = &vms[i]
		}
	}
	if v == nil {
		httpError(w, http.StatusNotFound, "no such worker VM")
		return
	}
	defer s.launcher.forgetVMs()
	defer s.broker.Publish(Event{Type: "vms"})
	if !v.Orphan {
		wk, err := s.store.WorkerFor(ctx, v.ThreadID)
		if err != nil || wk == nil {
			httpError(w, http.StatusInternalServerError, "worker record vanished")
			return
		}
		switch in.Action {
		case "pause":
			err = s.pauseWorker(ctx, *wk, "Paused by you.")
		case "resume":
			err = s.resumeWorker(ctx, *wk)
		case "delete":
			err = s.deleteWorker(ctx, *wk, "Deleted by you.")
		default:
			err = fmt.Errorf("action must be pause, resume, or delete")
		}
		if err != nil {
			httpError(w, http.StatusBadGateway, err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	var cmd string
	switch in.Action {
	case "pause":
		cmd = "pause " + name
	case "resume":
		cmd = "resume " + name
	case "delete":
		cmd = "rm " + name
	default:
		httpError(w, http.StatusBadRequest, "action must be pause, resume, or delete")
		return
	}
	if _, err := s.launcher.exe.run(ctx, cmd); err != nil {
		httpError(w, http.StatusBadGateway, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---------- reaper: VMs the hub lost track of ----------

// reconcile compares exe.dev with the hub's records: it deletes orphan
// worker VMs (named like the hub's, older than orphanAfter, with no live
// thread) and marks workers whose VM is gone as deleted.
func (s *Server) reconcile(ctx context.Context) {
	l := s.launcher
	vms, _, err := l.listVMs(ctx, 0)
	if err != nil {
		log.Printf("reconcile: %v", err)
		return
	}
	ws, err := s.store.Workers(ctx)
	if err != nil {
		log.Printf("reconcile: %v", err)
		return
	}
	live := map[string]bool{}
	for _, w := range ws {
		if w.State != "deleted" {
			live[w.VM] = true
		}
	}
	exists := map[string]bool{}
	changed := false
	for _, vm := range vms {
		exists[vm.Name] = true
		if live[vm.Name] || !strings.HasPrefix(vm.Name, l.vmPrefix+"-") {
			continue
		}
		created := parseTime(vm.CreatedAt)
		if created == 0 || time.Since(time.UnixMilli(created)) < l.orphanAfter {
			continue
		}
		if _, err := l.exe.run(ctx, "rm "+vm.Name); err != nil && !strings.Contains(err.Error(), "not found") {
			log.Printf("reconcile: rm orphan %s: %v", vm.Name, err)
			continue
		}
		log.Printf("reconcile: deleted orphan VM %s", vm.Name)
		changed = true
		for _, w := range ws {
			if w.VM == vm.Name {
				s.note(w.ThreadID, "Worker %s was still around although the hub had it as deleted; deleted it now.", vm.Name)
			}
		}
	}
	for _, w := range ws {
		// "creating" may not be listed yet; "deleted" is already right.
		if w.State == "deleted" || w.State == "creating" || exists[w.VM] {
			continue
		}
		s.setWorker(w.ThreadID, "deleted", "")
		s.note(w.ThreadID, "Worker %s no longer exists on exe.dev.", w.VM)
		changed = true
	}
	if changed {
		l.forgetVMs()
		s.broker.Publish(Event{Type: "vms"})
	}
}
