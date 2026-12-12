package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"
)

func newTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer((&Server{store: store, broker: &Broker{}, http: http.DefaultClient}).routes())
	t.Cleanup(ts.Close)
	return ts
}

func call(t *testing.T, ts *httptest.Server, method, path string, in any, hdr ...string) (int, map[string]any) {
	t.Helper()
	var body bytes.Buffer
	if in != nil {
		json.NewEncoder(&body).Encode(in)
	}
	req, _ := http.NewRequest(method, ts.URL+path, &body)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestAskAnswerFlow(t *testing.T) {
	ts := newTestServer(t)

	code, out := call(t, ts, "POST", "/api/threads", map[string]string{"agent": "a1", "title": "task"}, "X-Exedev-Source-Vm", "worker-1")
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	th := out["thread"].(map[string]any)
	if th["source_vm"] != "worker-1" || th["host"] != "worker-1" {
		t.Fatalf("source vm not recorded: %v", th)
	}
	tid := int(th["id"].(float64))

	_, out = call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]string{"kind": "ask", "body": "ok?"})
	qid := int(out["message"].(map[string]any)["id"].(float64))
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d", tid), nil)
	if s := out["thread"].(map[string]any)["status"]; s != "waiting" {
		t.Fatalf("status after ask = %v, want waiting", s)
	}

	// A long poll should wake up as soon as the answer lands.
	go func() {
		time.Sleep(200 * time.Millisecond)
		call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"author": "human", "body": "yes", "reply_to": qid})
	}()
	start := time.Now()
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/messages/%d/reply?wait=10", qid), nil)
	if out["reply"] == nil || time.Since(start) > 5*time.Second {
		t.Fatalf("reply not delivered promptly: %v", out)
	}
	if n := len(out["inbox"].([]any)); n != 1 {
		t.Fatalf("inbox len = %d, want 1", n)
	}

	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d", tid), nil)
	if s := out["thread"].(map[string]any)["status"]; s != "running" {
		t.Fatalf("status after answer = %v, want running", s)
	}
	// The reply was delivered, so the inbox is now empty.
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d/inbox", tid), nil)
	if n := len(out["inbox"].([]any)); n != 0 {
		t.Fatalf("inbox after delivery = %d, want 0", n)
	}
}

func TestAuthRejectsUnvouchedProxyTraffic(t *testing.T) {
	ts := newTestServer(t)
	if code, _ := call(t, ts, "GET", "/api/threads", nil, "X-Forwarded-For", "1.2.3.4"); code != 401 {
		t.Fatalf("got %d, want 401", code)
	}
	if code, _ := call(t, ts, "GET", "/api/threads", nil, "X-Forwarded-For", "1.2.3.4", "X-ExeDev-Email", "me@example.com"); code != 200 {
		t.Fatalf("got %d, want 200", code)
	}
}

func TestParseArgs(t *testing.T) {
	p, err := parseArgs([]string{"fix", "-t", "4", "-1", "test", "--json"}, map[string]string{"thread": "t"}, []string{"json"}, true)
	if err != nil {
		t.Fatal(err)
	}
	if p.vals["thread"] != "4" || !p.bools["json"] || fmt.Sprint(p.args) != "[fix -1 test]" {
		t.Fatalf("got %+v", p)
	}
}

func TestVMsAreHeldToTheirOwnThreads(t *testing.T) {
	ts := newTestServer(t)
	vm := func(name string) []string { return []string{"X-Exedev-Source-Vm", name} }
	_, out := call(t, ts, "POST", "/api/threads", map[string]string{"agent": "a"}, vm("w1")...)
	mine := int(out["thread"].(map[string]any)["id"].(float64))
	_, out = call(t, ts, "POST", "/api/threads", map[string]string{"agent": "b"}, vm("w2")...)
	theirs := int(out["thread"].(map[string]any)["id"].(float64))

	if code, _ := call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", theirs), map[string]string{"body": "x"}, vm("w1")...); code != 403 {
		t.Fatalf("posting to another VM's thread: %d, want 403", code)
	}
	if code, _ := call(t, ts, "GET", fmt.Sprintf("/api/threads/%d", theirs), nil, vm("w1")...); code != 403 {
		t.Fatalf("reading another VM's thread: %d, want 403", code)
	}
	if code, _ := call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", mine), map[string]string{"author": "human", "body": "x"}, vm("w1")...); code != 403 {
		t.Fatalf("agent posting as human: %d, want 403", code)
	}
	if code, _ := call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", mine), map[string]string{"body": "x"}, vm("w1")...); code != 201 {
		t.Fatalf("posting to own thread: %d, want 201", code)
	}
	_, out = call(t, ts, "GET", "/api/threads", nil, vm("w1")...)
	if n := len(out["threads"].([]any)); n != 1 {
		t.Fatalf("VM sees %d threads, want 1", n)
	}
	_, out = call(t, ts, "GET", "/api/me", nil, vm("w1")...)
	if out["vm"] != "w1" || len(out["threads"].([]any)) != 1 {
		t.Fatalf("/api/me = %v", out)
	}
	// The human (localhost here) sees everything and can answer anyone.
	_, out = call(t, ts, "GET", "/api/threads", nil)
	if n := len(out["threads"].([]any)); n != 2 {
		t.Fatalf("human sees %d threads, want 2", n)
	}
}

func TestIntegrationLinksBecomePublic(t *testing.T) {
	ts := newTestServer(t)
	_, out := call(t, ts, "POST", "/api/threads", map[string]string{"agent": "a"})
	id := int(out["thread"].(map[string]any)["id"].(float64))
	_, out = call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/artifacts", id), map[string]string{"kind": "pr", "url": "https://github.int.exe.xyz/o/r/pull/7"})
	if u := out["artifact"].(map[string]any)["url"]; u != "https://github.com/o/r/pull/7" {
		t.Fatalf("artifact url = %v", u)
	}
	_, out = call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", id), map[string]string{"body": "see https://github.int.exe.xyz/o/r/commit/abc"})
	if b := out["message"].(map[string]any)["body"]; b != "see https://github.com/o/r/commit/abc" {
		t.Fatalf("body = %v", b)
	}
}

func TestListenIsAtLeastOnce(t *testing.T) {
	ts := newTestServer(t)
	_, out := call(t, ts, "POST", "/api/threads", map[string]string{"agent": "a"})
	id := int(out["thread"].(map[string]any)["id"].(float64))
	call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", id), map[string]any{"author": "human", "body": "hi"})
	for i := 0; i < 2; i++ { // unacknowledged: delivered again
		_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d/listen", id), nil)
		if n := len(out["messages"].([]any)); n != 1 {
			t.Fatalf("poll %d: %d messages, want 1", i, n)
		}
	}
	mid := out["messages"].([]any)[0].(map[string]any)["id"]
	call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/ack", id), map[string]any{"upto": mid})
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d/listen", id), nil)
	if n := len(out["messages"].([]any)); n != 0 {
		t.Fatalf("after ack: %d messages, want 0", n)
	}
	// The ack also keeps the agent's inbox from repeating it.
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d/inbox", id), nil)
	if n := len(out["inbox"].([]any)); n != 0 {
		t.Fatalf("inbox after ack: %d, want 0", n)
	}
}
