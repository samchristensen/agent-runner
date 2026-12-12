package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDriver stands in for OpenCode.
type fakeDriver struct {
	mu       sync.Mutex
	states   []turnState // State returns these in turn; the last one repeats
	waits    []error     // Wait returns these in turn, then nil
	sendErrs int         // the first sendErrs Sends fail
	onSend   func(id string)
	sent     []string
	texts    []string
	waited   int
}

func (f *fakeDriver) State(context.Context) (turnState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.states) == 0 {
		return turnState{state: stateIdle}, nil
	}
	s := f.states[0]
	if len(f.states) > 1 {
		f.states = f.states[1:]
	}
	return s, nil
}

func (f *fakeDriver) Send(_ context.Context, id, text string, _ []string) error {
	f.mu.Lock()
	hook := f.onSend
	fail := f.sendErrs > 0
	if fail {
		f.sendErrs--
	} else {
		f.sent = append(f.sent, id)
		f.texts = append(f.texts, text)
	}
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	if fail {
		return errors.New("connection refused")
	}
	return nil
}

func (f *fakeDriver) Steer(ctx context.Context, id, text string, files []string) error {
	return f.Send(ctx, id, text, files)
}

func (f *fakeDriver) Wait(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.waited++
	if len(f.waits) == 0 {
		return nil
	}
	err := f.waits[0]
	f.waits = f.waits[1:]
	return err
}

func (f *fakeDriver) Interrupt(context.Context) error { return errNotRunning }

func (f *fakeDriver) sentIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.sent...)
}

func fastTimings(t *testing.T) {
	t.Helper()
	g, r, p, s := unfinishedGrace, retryEvery, pollEvery, stallTimeout
	unfinishedGrace, retryEvery, pollEvery, stallTimeout = 0, 10*time.Millisecond, 10*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { unfinishedGrace, retryEvery, pollEvery, stallTimeout = g, r, p, s })
}

func newAgentRun(t *testing.T, d driver) (*agentRun, *httptest.Server) {
	t.Helper()
	ts := newTestServer(t)
	_, out := call(t, ts, "POST", "/api/threads", map[string]string{"agent": "opencode@w", "kind": "opencode"})
	tid := int64(out["thread"].(map[string]any)["id"].(float64))
	return &agentRun{c: &client{base: ts.URL}, tid: tid, d: d}, ts
}

func threadBodies(t *testing.T, ts *httptest.Server, tid int64) string {
	t.Helper()
	_, out := call(t, ts, "GET", fmt.Sprintf("/api/threads/%d", tid), nil)
	var b strings.Builder
	for _, m := range list(out["messages"]) {
		b.WriteString(str(m["body"]) + "\n")
	}
	return b.String()
}

func TestListenerPicksTheSessionUpWhereItIs(t *testing.T) {
	fastTimings(t)
	cases := []struct {
		name   string
		state  sessionState
		task   string
		sends  string // prefix of the one prompt sent, "" for none
		waits  int
		warned bool
	}{
		{"new session gets the task", stateNew, "fix it", "msg_hub%dtask", 1, false},
		{"resumed listener on a new session waits", stateNew, "", "", 0, false},
		{"finished turn: wait for the human", stateIdle, "fix it", "", 0, false},
		{"agent still working: follow it, send nothing", stateRunning, "fix it", "", 1, false},
		{"cut-off turn: resume it", stateUnfinished, "fix it", "msg_hub%drecover", 1, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeDriver{states: []turnState{{state: tc.state}, {state: stateIdle}}}
			a, ts := newAgentRun(t, f)
			a.recover(context.Background(), tc.task)
			sent := f.sentIDs()
			if tc.sends == "" {
				if len(sent) != 0 {
					t.Fatalf("sent %v, want nothing", sent)
				}
			} else if want := fmt.Sprintf(tc.sends, a.tid); len(sent) != 1 || !strings.HasPrefix(sent[0], want) {
				t.Fatalf("sent %v, want one prompt %s…", sent, want)
			}
			if f.waited != tc.waits {
				t.Fatalf("waited %d times, want %d", f.waited, tc.waits)
			}
			if got := strings.Contains(threadBodies(t, ts, a.tid), "cut off mid-turn"); got != tc.warned {
				t.Fatalf("warning posted: %v, want %v", got, tc.warned)
			}
			if tc.state == stateUnfinished && !strings.Contains(f.texts[0], "cut off") {
				t.Fatalf("recovery prompt: %q", f.texts[0])
			}
		})
	}
}

// A human message is acknowledged only once OpenCode has the prompt, so a
// listener that dies before that gets it again; and the prompt's id comes
// from the message, so sending it again can't duplicate it.
func TestListenerAcksOnlyWhatOpenCodeHas(t *testing.T) {
	fastTimings(t)
	f := &fakeDriver{sendErrs: 2}
	a, ts := newAgentRun(t, f)
	call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", a.tid), map[string]any{"author": "human", "body": "please also add tests"})
	unacked := func() int {
		_, out := call(t, ts, "GET", fmt.Sprintf("/api/threads/%d/listen", a.tid), nil)
		return len(list(out["messages"]))
	}
	var failedWhileUnacked []int
	f.onSend = func(string) { failedWhileUnacked = append(failedWhileUnacked, unacked()) }

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { a.run(ctx, ""); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for len(f.sentIDs()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond) // let the ack land
	cancel()
	<-done

	sent := f.sentIDs()
	if len(sent) != 1 || !strings.HasPrefix(sent[0], fmt.Sprintf("msg_hub%dm", a.tid)) {
		t.Fatalf("sent %v, want one prompt with an id from the message", sent)
	}
	if !strings.Contains(f.texts[0], "please also add tests") {
		t.Fatalf("prompt: %q", f.texts[0])
	}
	if len(failedWhileUnacked) < 3 || failedWhileUnacked[0] != 1 || failedWhileUnacked[1] != 1 {
		t.Fatalf("unacknowledged messages during the failed sends: %v, want 1 each", failedWhileUnacked)
	}
	if n := unacked(); n != 0 {
		t.Fatalf("%d messages still unacknowledged after OpenCode took the prompt", n)
	}
}

func TestTurnResumesWhenCutOff(t *testing.T) {
	fastTimings(t)
	f := &fakeDriver{waits: []error{errCrashed}}
	a, ts := newAgentRun(t, f)
	a.turn(context.Background(), "msg_first", "do the thing", nil, 0)
	sent := f.sentIDs()
	if len(sent) != 2 || sent[0] != "msg_first" || !strings.HasPrefix(sent[1], fmt.Sprintf("msg_hub%drecover", a.tid)) {
		t.Fatalf("sent %v, want the prompt then a recovery prompt", sent)
	}
	if !strings.Contains(threadBodies(t, ts, a.tid), "cut off mid-turn") {
		t.Fatal("no warning in the thread")
	}

	// It gives up on a turn that keeps dying.
	f = &fakeDriver{waits: []error{errCrashed, errCrashed, errCrashed, errCrashed, errCrashed}}
	a.d = f
	a.turn(context.Background(), "msg_again", "do the thing", nil, 0)
	if sent := f.sentIDs(); len(sent) != 4 {
		t.Fatalf("sent %d prompts, want the prompt and 3 recoveries", len(sent))
	}
	if st := a.c.threadStatus(a.tid); st != "idle" {
		t.Fatalf("status %q after giving up, want idle", st)
	}
}

func TestClassify(t *testing.T) {
	m := func(types ...string) []ocMessage {
		var out []ocMessage
		for _, ty := range types {
			out = append(out, ocMessage{Type: ty, Outcome: map[bool]string{true: "succeeded"}[ty == "idle"]})
		}
		return out
	}
	for _, tc := range []struct {
		msgs []ocMessage
		want sessionState
	}{
		{nil, stateNew},
		{m("model-switched"), stateNew},
		{m("idle", "assistant", "user"), stateIdle},
		{m("model-switched", "idle", "assistant"), stateIdle},
		{m("assistant", "user", "idle"), stateUnfinished},
		{m("user", "idle"), stateUnfinished},
		{m("synthetic", "idle"), stateUnfinished},
	} {
		if got := classify(tc.msgs).state; got != tc.want {
			t.Errorf("%v: %v, want %v", tc.msgs, got, tc.want)
		}
	}
}

func TestModelRef(t *testing.T) {
	if r := modelRef("litellm/claude-sonnet-5-5"); r["providerID"] != "litellm" || r["id"] != "claude-sonnet-5-5" || r["variant"] != "" {
		t.Fatal(r)
	}
	if r := modelRef("openrouter/x/y#high"); r["providerID"] != "openrouter" || r["id"] != "x/y" || r["variant"] != "high" {
		t.Fatal(r)
	}
	if modelRef("") != nil || modelRef("nomodel") != nil {
		t.Fatal("want nil")
	}
}

// fakeOpenCode is OpenCode's service API, just enough for the driver.
type fakeOpenCode struct {
	mu       sync.Mutex
	pid      int
	active   bool
	messages []map[string]any // newest first
	perms    []map[string]any
	forms    []map[string]any
	calls    []string
	bodies   map[string][]map[string]any
}

func (f *fakeOpenCode) serve(t *testing.T) *httptest.Server {
	f.bodies = map[string][]map[string]any{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if u, p, _ := r.BasicAuth(); u != "opencode" || p != "pw" {
			w.WriteHeader(401)
			return
		}
		key := r.Method + " " + r.URL.Path
		f.calls = append(f.calls, key)
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		f.bodies[key] = append(f.bodies[key], body)
		sid := "/api/session/ses_hubthread1"
		reply := func(v any) { json.NewEncoder(w).Encode(v) }
		switch key {
		case "GET /api/info":
			reply(map[string]any{"pid": f.pid})
		case "POST /api/session":
			reply(map[string]any{"data": map[string]any{"id": body["id"], "model": map[string]any{"providerID": "litellm", "id": "old"}}})
		case "GET /api/session/active":
			data := map[string]any{}
			if f.active {
				data["ses_hubthread1"] = map[string]any{"type": "running"}
			}
			reply(map[string]any{"data": data})
		case "GET " + sid + "/inbox":
			reply(map[string]any{"data": []any{}})
		case "GET " + sid + "/message":
			reply(map[string]any{"data": f.messages})
		case "GET " + sid + "/permission":
			reply(map[string]any{"data": f.perms})
		case "GET " + sid + "/form":
			reply(map[string]any{"data": f.forms})
		case "POST " + sid + "/permission/per_1/reply":
			f.perms = nil
			reply(map[string]any{})
		case "DELETE " + sid + "/form/frm_1":
			f.forms = nil
			reply(map[string]any{})
		case "POST " + sid + "/prompt", "POST " + sid + "/model":
			reply(map[string]any{"data": body})
		case "POST " + sid + "/interrupt":
			reply(map[string]any{"interrupted": f.active})
		default:
			t.Errorf("unexpected %s", key)
			w.WriteHeader(404)
		}
	}))
	t.Cleanup(ts.Close)
	t.Setenv("HUB_OPENCODE_URL", ts.URL)
	t.Setenv("HUB_OPENCODE_PASSWORD", "pw")
	return ts
}

func (f *fakeOpenCode) set(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn()
}

func TestOpenCodeDriver(t *testing.T) {
	fastTimings(t)
	oc := &fakeOpenCode{pid: 100, active: true,
		perms: []map[string]any{{"id": "per_1", "action": "external_directory", "resources": []string{"/tmp"}}},
		forms: []map[string]any{{"id": "frm_1", "title": "Which one?"}},
		messages: []map[string]any{
			{"id": "msg_2", "type": "assistant", "content": []any{map[string]any{"type": "text", "text": "working"}}},
			{"id": "msg_1", "type": "user", "text": "go"},
		}}
	oc.serve(t)
	d, err := openOpenCode(context.Background(), driverOpts{session: "ses_hubthread1", model: "litellm/new", title: "T"})
	if err != nil {
		t.Fatal(err)
	}
	if b := oc.bodies["POST /api/session"][0]; b["id"] != "ses_hubthread1" || b["title"] != "T" {
		t.Fatalf("session create: %v", b)
	}
	if len(oc.bodies["POST /api/session/ses_hubthread1/model"]) != 1 {
		t.Fatal("the session's model wasn't switched to the one asked for")
	}
	if err := d.Send(context.Background(), "msg_hub1m5", "hello", []string{"/tmp/a.png"}); err != nil {
		t.Fatal(err)
	}
	if b := oc.bodies["POST /api/session/ses_hubthread1/prompt"][0]; b["id"] != "msg_hub1m5" || b["resume"] != true || b["delivery"] != "steer" {
		t.Fatalf("prompt: %v", b)
	}
	if st, _ := d.State(context.Background()); st.state != stateRunning {
		t.Fatalf("state %v, want running", st.state)
	}

	// Wait answers dialogs while the agent works and returns when it's idle.
	go func() {
		time.Sleep(150 * time.Millisecond)
		oc.set(func() {
			oc.active = false
			oc.messages = append([]map[string]any{{"id": "msg_3", "type": "idle", "outcome": "succeeded"}}, oc.messages...)
		})
	}()
	if err := d.Wait(context.Background()); err != nil {
		t.Fatalf("wait: %v", err)
	}
	if b := oc.bodies["POST /api/session/ses_hubthread1/permission/per_1/reply"]; len(b) != 1 || b[0]["decision"] != "once" {
		t.Fatalf("permission not approved: %v", b)
	}
	if len(oc.bodies["DELETE /api/session/ses_hubthread1/form/frm_1"]) != 1 {
		t.Fatal("form not declined")
	}

	// A failed turn is an error.
	oc.set(func() {
		oc.messages = append([]map[string]any{{"id": "msg_4", "type": "idle", "outcome": "failed", "error": map[string]any{"message": "rate limited"}}}, oc.messages...)
	})
	if err := d.Wait(context.Background()); err == nil || err.Error() != "rate limited" {
		t.Fatalf("wait after a failed turn: %v", err)
	}

	// The service restarts mid-turn: the turn is left unfinished.
	oc.set(func() {
		oc.messages = append([]map[string]any{{"id": "msg_5", "type": "user", "text": "next"}}, oc.messages...)
		oc.active = true
	})
	go func() {
		time.Sleep(100 * time.Millisecond)
		oc.set(func() { oc.active, oc.pid = false, 200 })
	}()
	start := time.Now()
	if err := d.Wait(context.Background()); !errors.Is(err, errCrashed) {
		t.Fatalf("wait across a service restart: %v, want errCrashed", err)
	}
	if time.Since(start) >= stallTimeout+100*time.Millisecond {
		t.Fatal("a restart should be noticed from the pid, before the stall timeout")
	}
	if st, _ := d.State(context.Background()); st.state != stateUnfinished {
		t.Fatalf("state %v, want unfinished", st.state)
	}

	// Same pid, but nothing runs the turn: cut off after the stall timeout.
	if err := d.Wait(context.Background()); !errors.Is(err, errCrashed) {
		t.Fatalf("wait on a stalled turn: %v, want errCrashed", err)
	}

	if err := d.Interrupt(context.Background()); !errors.Is(err, errNotRunning) {
		t.Fatalf("interrupt with nothing running: %v", err)
	}
}

func TestAgentUnit(t *testing.T) {
	l := &Launcher{hubURL: "https://hub.example"}
	start := l.agentUnit(7, "litellm/m", "Fix it", false, false)
	for _, want := range []string{
		"--unit=hub-opencode", "Restart=always", "serve --service", "--setenv=HUB_THREAD=7",
		"--unit=hub-agent", "Restart=on-failure", "StartLimitBurst", "HUB_OPENCODE_MANAGED=1",
		"StandardInput=file:$HOME/task.md", "--title 'Fix it' -", "--model 'litellm/m'",
	} {
		if !strings.Contains(start, want) {
			t.Errorf("launch script lacks %q:\n%s", want, start)
		}
	}
	if strings.Contains(start, "--harness") || strings.Contains(start, "stop hub-opencode") {
		t.Errorf("launch script:\n%s", start)
	}
	wake := l.agentUnit(7, "", "", true, true)
	if !strings.Contains(wake, "--resume") || strings.Contains(wake, "task.md") || !strings.Contains(wake, "systemctl stop hub-opencode") {
		t.Errorf("wake script:\n%s", wake)
	}
	if restart := l.agentUnit(7, "", "", true, false); strings.Contains(restart, "stop hub-opencode") {
		t.Errorf("restarting the listener must leave OpenCode running:\n%s", restart)
	}
}
