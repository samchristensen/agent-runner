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
