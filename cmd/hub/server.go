package main

import (
	"bytes"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed web
var webFS embed.FS

//go:embed assets
var assetsFS embed.FS

const (
	maxBody    = 64 << 10
	maxText    = 32 << 10 // message text; longer content goes to the object store (hub log/diff/attach)
	maxWait    = 10 * time.Minute
	defaultMax = 200
)

// Event is broadcast to the web UI (over SSE) and to long-polling agents
// whenever something in a thread changes.
type Event struct {
	Type      string `json:"type"` // thread | message | artifact | vms
	ThreadID  int64  `json:"thread_id"`
	MessageID int64  `json:"message_id,omitempty"`
}

type Broker struct {
	mu   sync.Mutex
	subs map[chan Event]struct{}
}

func (b *Broker) Subscribe() (chan Event, func()) {
	ch := make(chan Event, 64)
	b.mu.Lock()
	if b.subs == nil {
		b.subs = map[chan Event]struct{}{}
	}
	b.subs[ch] = struct{}{}
	b.mu.Unlock()
	return ch, func() {
		b.mu.Lock()
		delete(b.subs, ch)
		b.mu.Unlock()
	}
}

func (b *Broker) Publish(e Event) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- e:
		default: // slow subscriber; it re-reads state on its next wake-up
		}
	}
}

type Server struct {
	store     *Store
	broker    *Broker
	publicURL string
	notifyURL string
	http      *http.Client
	launcher  *Launcher // nil unless the hub may start worker VMs
	blobs     *Blobs    // nil unless attachments are configured
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok "+build.Version+"\n") })
	mux.HandleFunc("GET /api/threads", s.listThreads)
	mux.HandleFunc("POST /api/threads", s.createThread)
	mux.HandleFunc("GET /api/threads/{id}", s.getThread)
	mux.HandleFunc("POST /api/threads/{id}/messages", s.postMessage)
	mux.HandleFunc("POST /api/threads/{id}/status", s.postStatus)
	mux.HandleFunc("POST /api/threads/{id}/artifacts", s.postArtifact)
	mux.HandleFunc("POST /api/threads/{id}/state", s.postState)
	mux.HandleFunc("POST /api/threads/{id}/attachments", s.postAttachment)
	mux.HandleFunc("GET /api/attachments/{id}", s.getAttachment)
	mux.HandleFunc("GET /api/threads/{id}/inbox", s.getInbox)
	mux.HandleFunc("GET /api/messages/{id}/reply", s.getReply)
	mux.HandleFunc("GET /api/threads/{id}/listen", s.listen)
	mux.HandleFunc("POST /api/threads/{id}/ack", s.ack)
	mux.HandleFunc("GET /api/events", s.events)
	mux.HandleFunc("GET /api/me", s.me)
	mux.HandleFunc("GET /api/config", s.config)
	mux.HandleFunc("GET /api/version", s.versionInfo)
	mux.HandleFunc("GET /api/push/key", s.pushKey)
	mux.HandleFunc("POST /api/push/subscribe", s.pushSubscribe)
	mux.HandleFunc("POST /api/push/unsubscribe", s.pushUnsubscribe)
	mux.HandleFunc("POST /api/push/test", s.pushTest)
	mux.HandleFunc("POST /api/tasks", s.createTask)
	mux.HandleFunc("POST /api/threads/{id}/worker", s.workerAction)
	mux.HandleFunc("GET /api/vms", s.listVMs)
	mux.HandleFunc("POST /api/vms/{name}", s.vmAction)
	mux.HandleFunc("GET /bootstrap.sh", s.bootstrap)
	mux.HandleFunc("GET /dl/hub", s.downloadSelf)

	static, _ := fs.Sub(webFS, "web")
	mux.Handle("GET /", http.FileServerFS(static))
	return s.auth(mux)
}

// auth lets a request through if exe.dev's proxy vouched for it (a logged-in
// browser, a VM token, or a peer integration), or if it comes straight from
// this machine. Everything else is refused, so the port is safe even if it
// is reachable some other way (for example, on a tailnet).
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			next.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("X-ExeDev-Email") != "" || r.Header.Get("X-Exedev-Source-Vm") != "" {
			next.ServeHTTP(w, r)
			return
		}
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() && r.Header.Get("X-Forwarded-For") == "" {
			next.ServeHTTP(w, r)
			return
		}
		httpError(w, http.StatusUnauthorized, "unauthorized: reach the hub through exe.dev (https://<vm>.exe.xyz or a peer integration) or from localhost")
	})
}

// callerVM names the exe.dev VM a request came from through a peer
// integration (exe.dev sets the header and strips forgeries), or "".
// Requests from a VM are held to that VM's own threads and can never speak
// as the human; browsers, VM tokens, and localhost see everything.
func callerVM(r *http.Request) string { return r.Header.Get("X-Exedev-Source-Vm") }

// ownThread loads a thread and checks the caller may act on it. It writes
// the error response itself.
func (s *Server) ownThread(w http.ResponseWriter, r *http.Request, id int64) (Thread, bool) {
	t, err := s.store.GetThread(r.Context(), id)
	if err != nil {
		storeError(w, err)
		return t, false
	}
	if vm := callerVM(r); vm != "" && t.SourceVM != vm {
		httpError(w, http.StatusForbidden, fmt.Sprintf("thread %d belongs to another machine; VM %s can only use its own threads", id, vm))
		return t, false
	}
	return t, true
}

// publicLinks rewrites links an agent copied from inside its VM into ones
// that open anywhere: the GitHub integration host only works on exe.dev VMs.
var publicLinks = strings.NewReplacer(
	"https://github.int.exe.xyz/", "https://github.com/",
	"http://github.int.exe.xyz/", "https://github.com/",
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func httpError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func storeError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrNotFound) {
		httpError(w, http.StatusNotFound, "not found")
		return
	}
	if strings.HasPrefix(err.Error(), "invalid") || strings.Contains(err.Error(), "is not in thread") {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	log.Printf("error: %v", err)
	httpError(w, http.StatusInternalServerError, "internal error")
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	return readJSONMax(w, r, v, maxBody)
}

func readJSONMax(w http.ResponseWriter, r *http.Request, v any, limit int64) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		httpError(w, http.StatusBadRequest, "bad JSON: "+err.Error())
		return false
	}
	return true
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		httpError(w, http.StatusBadRequest, "bad id")
		return 0, false
	}
	return id, true
}

func waitParam(r *http.Request) time.Duration {
	secs, _ := strconv.Atoi(r.URL.Query().Get("wait"))
	return min(time.Duration(max(secs, 0))*time.Second, maxWait)
}

// withInbox adds unread human messages to an agent's write response, so an
// agent hears from you on whatever command it runs next.
func (s *Server) withInbox(r *http.Request, threadID int64, resp map[string]any) map[string]any {
	if r.URL.Query().Get("inbox") != "1" {
		return resp
	}
	inbox, err := s.store.Inbox(r.Context(), threadID, true)
	if err != nil {
		log.Printf("inbox %d: %v", threadID, err)
	}
	if inbox == nil {
		inbox = []Message{}
	}
	resp["inbox"] = inbox
	return resp
}

func (s *Server) listThreads(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > 1000 {
		limit = defaultMax
	}
	ts, err := s.store.ListThreads(r.Context(), r.URL.Query().Get("status"), callerVM(r), limit)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"threads": ts})
}

func (s *Server) createThread(w http.ResponseWriter, r *http.Request) {
	var in JoinInput
	if !readJSON(w, r, &in) {
		return
	}
	in.Agent = strings.TrimSpace(in.Agent)
	if in.Agent == "" || len(in.Agent) > 100 {
		httpError(w, http.StatusBadRequest, "agent name is required (max 100 chars)")
		return
	}
	if len(in.Title) > 300 {
		in.Title = in.Title[:300]
	}
	in.SourceVM = r.Header.Get("X-Exedev-Source-Vm")
	if in.Host == "" {
		in.Host = in.SourceVM
	}
	t, err := s.store.CreateThread(r.Context(), in)
	if err != nil {
		storeError(w, err)
		return
	}
	s.broker.Publish(Event{Type: "thread", ThreadID: t.ID})
	writeJSON(w, http.StatusCreated, map[string]any{"thread": t})
}

func (s *Server) getThread(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	t, ok := s.ownThread(w, r, id)
	if !ok {
		return
	}
	ms, err := s.store.Messages(r.Context(), id)
	if err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"thread": t, "messages": ms})
}

func (s *Server) postMessage(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Author  string          `json:"author"`
		Kind    string          `json:"kind"`
		Body    string          `json:"body"`
		Data    json.RawMessage `json:"data"`
		ReplyTo *int64          `json:"reply_to"`
		// Files uploaded first with POST /api/threads/{id}/attachments.
		Attachments []int64 `json:"attachments"`
		// Push notification: nil = the default for the kind (questions and
		// blockers notify, everything else doesn't).
		Notify *bool `json:"notify"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Author == "" {
		in.Author = "agent"
	}
	if in.Kind == "" {
		in.Kind = "say"
	}
	switch in.Author {
	case "agent":
		if !agentKinds[in.Kind] {
			httpError(w, http.StatusBadRequest, "kind must be one of say, ask, decide, blocked, diff, log")
			return
		}
	case "human":
		if callerVM(r) != "" {
			httpError(w, http.StatusForbidden, "agents can't post as the human")
			return
		}
		if !humanKinds[in.Kind] {
			httpError(w, http.StatusBadRequest, "kind must be say, interrupt, or stop")
			return
		}
	default:
		httpError(w, http.StatusBadRequest, "author must be agent or human")
		return
	}
	if in.Kind == "stop" && strings.TrimSpace(in.Body) == "" {
		in.Body = "Stop."
	}
	if strings.TrimSpace(in.Body) == "" {
		if len(in.Attachments) == 0 {
			httpError(w, http.StatusBadRequest, "body is required")
			return
		}
		in.Body = "📎"
	}
	if len(in.Body) > maxText {
		httpError(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("message text is over %d KiB; put long content in a file (hub log, hub diff, hub attach)", maxText>>10))
		return
	}
	if blobKinds[in.Kind] && len(in.Attachments) != 1 {
		httpError(w, http.StatusBadRequest, in.Kind+" messages need exactly one attachment holding the content")
		return
	}
	if len(in.Attachments) > 10 {
		httpError(w, http.StatusBadRequest, "at most 10 attachments per message")
		return
	}
	data, err := messageData(in.Kind, in.Data)
	if err != nil {
		httpError(w, http.StatusBadRequest, err.Error())
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	in.Body = publicLinks.Replace(in.Body)
	m, err := s.store.AddMessage(r.Context(), id, in.Author, in.Kind, in.Body, in.ReplyTo, data, in.Attachments...)
	if err != nil {
		storeError(w, err)
		return
	}
	s.broker.Publish(Event{Type: "message", ThreadID: id, MessageID: m.ID})
	if m.Author == "agent" {
		notify := m.Kind == "ask" || m.Kind == "blocked"
		if in.Notify != nil {
			notify = *in.Notify
		}
		if notify {
			title := map[string]string{"ask": "❓ %s asks", "blocked": "🚧 %s is blocked"}[m.Kind]
			if title == "" {
				title = "💬 %s"
			}
			s.notifyThread(id, title, m.Body)
		}
	}
	if m.Author == "human" {
		go s.wake(id)
	}
	resp := map[string]any{"message": m}
	if in.Author == "agent" {
		resp = s.withInbox(r, id, resp)
	}
	writeJSON(w, http.StatusCreated, resp)
}

// messageData checks and normalizes a message's kind-specific data.
func messageData(kind string, raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	if len(raw) > 32<<10 {
		return "", errors.New("data is too large (max 32 KiB)")
	}
	var obj map[string]any
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", errors.New("data must be a JSON object")
	}
	if kind == "ask" {
		var d struct {
			Choices   []string `json:"choices"`
			Recommend int      `json:"recommend"` // 1-based, 0 = none
			Confirm   bool     `json:"confirm"`
		}
		if err := json.Unmarshal(raw, &d); err != nil {
			return "", fmt.Errorf("ask data: %v", err)
		}
		if len(d.Choices) > 12 {
			return "", errors.New("at most 12 choices")
		}
		for i, c := range d.Choices {
			if strings.TrimSpace(c) == "" || len(c) > 300 {
				return "", fmt.Errorf("choice %d must be 1-300 characters", i+1)
			}
		}
		if d.Recommend < 0 || d.Recommend > len(d.Choices) {
			return "", fmt.Errorf("recommend must be a choice number (1-%d)", len(d.Choices))
		}
	}
	b, _ := json.Marshal(obj)
	return string(b), nil
}

func (s *Server) postStatus(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Status  string `json:"status"`
		Summary string `json:"summary"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	t, err := s.store.SetStatus(r.Context(), id, in.Status, publicLinks.Replace(in.Summary))
	if err != nil {
		storeError(w, err)
		return
	}
	s.broker.Publish(Event{Type: "thread", ThreadID: id})
	switch t.Status {
	case "done":
		s.notifyThread(id, "✅ %s finished", t.Summary)
	case "failed":
		s.notifyThread(id, "❌ %s failed", t.Summary)
	case "idle":
		s.notifyThread(id, "💬 %s is waiting for your next message", t.Summary)
	}
	writeJSON(w, http.StatusOK, s.withInbox(r, id, map[string]any{"thread": t}))
}

func (s *Server) postArtifact(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Kind  string `json:"kind"`
		URL   string `json:"url"`
		Label string `json:"label"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Kind == "" {
		in.Kind = "link"
	}
	if in.Kind != "pr" && in.Kind != "link" {
		httpError(w, http.StatusBadRequest, "kind must be pr or link")
		return
	}
	in.URL = publicLinks.Replace(in.URL)
	if !strings.HasPrefix(in.URL, "https://") && !strings.HasPrefix(in.URL, "http://") {
		httpError(w, http.StatusBadRequest, "url must start with http:// or https://")
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	a, err := s.store.AddArtifact(r.Context(), id, in.Kind, in.URL, in.Label)
	if err != nil {
		storeError(w, err)
		return
	}
	s.broker.Publish(Event{Type: "artifact", ThreadID: id})
	writeJSON(w, http.StatusCreated, s.withInbox(r, id, map[string]any{"artifact": a}))
}

// waitFor calls check until it reports true, re-checking whenever the
// thread changes, until the timeout or the client goes away.
func (s *Server) waitFor(ctx context.Context, threadID int64, timeout time.Duration, check func() (bool, error)) error {
	ch, unsub := s.broker.Subscribe()
	defer unsub()
	done, err := check()
	if err != nil || done || timeout == 0 {
		return err
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			_, err := check()
			return err
		case e := <-ch:
			if e.ThreadID != threadID {
				continue
			}
			if done, err := check(); err != nil || done {
				return err
			}
		}
	}
}

func (s *Server) getInbox(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	advance := r.URL.Query().Get("peek") != "1"
	var inbox []Message
	err := s.waitFor(r.Context(), id, waitParam(r), func() (bool, error) {
		var err error
		inbox, err = s.store.Inbox(r.Context(), id, advance)
		return len(inbox) > 0, err
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		storeError(w, err)
		return
	}
	if inbox == nil {
		inbox = []Message{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"inbox": inbox})
}

// listen long-polls for your messages that the thread's listener (hub
// agent) hasn't acknowledged yet. Unlike the inbox, it never marks anything
// delivered, so a response lost on the way is simply sent again.
func (s *Server) listen(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	// urgent=1 waits for an interrupt or stop, for listeners that can't
	// hand ordinary messages to a running agent.
	urgent := r.URL.Query().Get("urgent") == "1"
	var msgs []Message
	err := s.waitFor(r.Context(), id, waitParam(r), func() (bool, error) {
		var err error
		msgs, err = s.store.Listen(r.Context(), id)
		if !urgent {
			return len(msgs) > 0, err
		}
		for _, m := range msgs {
			if m.Kind == "interrupt" || m.Kind == "stop" {
				return true, err
			}
		}
		return false, err
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		storeError(w, err)
		return
	}
	if msgs == nil || (urgent && !hasUrgent(msgs)) {
		msgs = []Message{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
}

func (s *Server) ack(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	var in struct {
		Upto int64 `json:"upto"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if _, ok := s.ownThread(w, r, id); !ok {
		return
	}
	if err := s.store.Ack(r.Context(), id, in.Upto); err != nil {
		storeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) getReply(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(w, r)
	if !ok {
		return
	}
	q, err := s.store.GetMessage(r.Context(), id)
	if err != nil {
		storeError(w, err)
		return
	}
	if _, ok := s.ownThread(w, r, q.ThreadID); !ok {
		return
	}
	var reply *Message
	err = s.waitFor(r.Context(), q.ThreadID, waitParam(r), func() (bool, error) {
		var err error
		reply, err = s.store.Reply(r.Context(), id)
		return reply != nil, err
	})
	if err != nil && !errors.Is(err, context.Canceled) {
		storeError(w, err)
		return
	}
	resp := map[string]any{"question": q, "reply": reply}
	if reply != nil {
		// Hand over everything unread (the reply included), so nothing
		// you said gets skipped.
		inbox, err := s.store.Inbox(r.Context(), q.ThreadID, true)
		if err != nil {
			storeError(w, err)
			return
		}
		resp["inbox"] = inbox
	}
	writeJSON(w, http.StatusOK, resp)
}

// me tells a machine which threads are its own: an agent on a VM can find
// its thread without being told.
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	vm := callerVM(r)
	ts := []Thread{}
	if vm != "" {
		var err error
		if ts, err = s.store.ListThreads(r.Context(), "", vm, 20); err != nil {
			storeError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"vm": vm, "threads": ts})
}

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	if callerVM(r) != "" {
		httpError(w, http.StatusForbidden, "the event stream is for the web UI")
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		httpError(w, http.StatusInternalServerError, "streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	ch, unsub := s.broker.Subscribe()
	defer unsub()
	fmt.Fprint(w, "retry: 3000\n\n")
	flusher.Flush()
	ping := time.NewTicker(25 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-ping.C:
			fmt.Fprint(w, ": ping\n\n")
		case e := <-ch:
			b, _ := json.Marshal(e)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		flusher.Flush()
	}
}

// notifyThread tells the human: Web Push to their devices, else exe.dev's
// notify integration. It never blocks the request.
func (s *Server) notifyThread(threadID int64, titleFmt, body string) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		t, err := s.store.GetThread(ctx, threadID)
		if err != nil {
			log.Printf("notify: %v", err)
			return
		}
		title := fmt.Sprintf(titleFmt, t.Agent)
		if t.Title != "" {
			title += " · " + t.Title
		}
		if len(body) > 1500 {
			body = body[:1500] + "…"
		}
		// Web Push first: it opens the thread. exe.dev's notify (text only)
		// is the fallback when no device took the push.
		if s.pushAll(ctx, pushPayload{Title: title, Body: body, ThreadID: threadID, Tag: "thread-" + strconv.FormatInt(threadID, 10), URL: pushURL(threadID)}) > 0 {
			return
		}
		if s.notifyURL == "" {
			return
		}
		if s.publicURL != "" {
			body = strings.TrimSpace(body + "\n\n" + strings.TrimRight(s.publicURL, "/") + "/#/t/" + strconv.FormatInt(threadID, 10))
		}
		payload, _ := json.Marshal(map[string]string{"title": title, "body": body})
		req, _ := http.NewRequestWithContext(ctx, "POST", s.notifyURL, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.http.Do(req)
		if err != nil {
			log.Printf("notify: %v", err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode >= 300 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
			log.Printf("notify: %s: %s", resp.Status, b)
		}
	}()
}

// bootstrap serves the worker setup script (see assets/bootstrap.sh).
func (s *Server) bootstrap(w http.ResponseWriter, r *http.Request) {
	b, _ := assetsFS.ReadFile("assets/bootstrap.sh")
	w.Header().Set("Content-Type", "text/x-shellscript; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(b)
}

// downloadSelf serves this very binary, so workers get a CLI that matches
// the server. Workers run linux/amd64, like the hub VM.
func (s *Server) downloadSelf(w http.ResponseWriter, r *http.Request) {
	exe, err := os.Executable()
	if err != nil {
		storeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	http.ServeFile(w, r, exe)
}

func hasUrgent(ms []Message) bool {
	for _, m := range ms {
		if m.Kind == "interrupt" || m.Kind == "stop" {
			return true
		}
	}
	return false
}
