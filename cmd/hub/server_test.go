package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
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

// Routes for the web UI only: VMs (workers included) get 403, the human gets
// the usual answer. This test hub has no launcher, so routing answers 503.
func TestUIOnlyRoutesRefuseVMs(t *testing.T) {
	ts := newTestServer(t)
	cases := []struct {
		method, path string
		body         any
		human        int
	}{
		{"GET", "/api/vms", nil, 200},
		{"GET", "/api/vms?fresh=1", nil, 200},
		{"GET", "/api/config", nil, 200},
		{"POST", "/api/route", map[string]string{"prompt": "fix the README typo"}, 503},
	}
	for _, c := range cases {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			code, out := call(t, ts, c.method, c.path, c.body, "X-Exedev-Source-Vm", "some-vm")
			if code != http.StatusForbidden {
				t.Fatalf("from a VM: got %d %v, want 403", code, out)
			}
			if msg, _ := out["error"].(string); !strings.Contains(msg, "only the human") {
				t.Errorf("from a VM: error %q should say only the human may", msg)
			}
			if code, out := call(t, ts, c.method, c.path, c.body, "X-ExeDev-Email", "me@example.com"); code != c.human {
				t.Fatalf("from the human: got %d %v, want %d", code, out, c.human)
			}
		})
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

func newBlobTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	blobs := &Blobs{store: &dirStore{root: t.TempDir()}, bucket: "test", maxUpload: 1 << 20}
	ts := httptest.NewServer((&Server{store: store, broker: &Broker{}, http: http.DefaultClient, blobs: blobs}).routes())
	t.Cleanup(ts.Close)
	return ts
}

func upload(t *testing.T, ts *httptest.Server, tid int, name, ctype, body string, hdr ...string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", fmt.Sprintf("%s/api/threads/%d/attachments?name=%s", ts.URL, tid, name), bytes.NewReader([]byte(body)))
	req.Header.Set("Content-Type", ctype)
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

func TestAttachmentsLiveInTheBlobStore(t *testing.T) {
	ts := newBlobTestServer(t)
	vm := []string{"X-Exedev-Source-Vm", "w1"}
	_, out := call(t, ts, "POST", "/api/threads", map[string]string{"agent": "a"}, vm...)
	tid := int(out["thread"].(map[string]any)["id"].(float64))

	// The agent uploads a screenshot and asks about it.
	png := "\x89PNG\r\n\x1a\nfake"
	code, out := upload(t, ts, tid, "shot.png", "image/png", png, vm...)
	if code != 201 {
		t.Fatalf("upload: %d %v", code, out)
	}
	aid := out["attachment"].(map[string]any)["id"]
	code, out = call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{
		"kind": "ask", "body": "Look right?", "attachments": []any{aid},
		"data": map[string]any{"choices": []string{"Yes", "No"}, "recommend": 1}}, vm...)
	if code != 201 {
		t.Fatalf("ask: %d %v", code, out)
	}
	m := out["message"].(map[string]any)
	if as := m["attachments"].([]any); len(as) != 1 || as[0].(map[string]any)["name"] != "shot.png" {
		t.Fatalf("attachments on message: %v", m["attachments"])
	}
	// An attachment can't be reused, or claimed from another thread.
	if code, _ := call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"body": "again", "attachments": []any{aid}}, vm...); code != 400 {
		t.Fatalf("reusing an attachment: %d, want 400", code)
	}

	// You see it (inline, since it's a PNG) and answer with a choice.
	resp, err := http.Get(fmt.Sprintf("%s/api/attachments/%v", ts.URL, aid))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if string(b) != png || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "inline") {
		t.Fatalf("download: %q %v", b, resp.Header)
	}
	qid := m["id"]
	call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"author": "human", "body": "Yes", "reply_to": qid, "data": map[string]any{"choice": 1, "label": "Yes"}})
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/messages/%v/reply", qid), nil, vm...)
	if out["reply"] == nil {
		t.Fatalf("no reply: %v", out)
	}

	// HTML never renders inline from the hub's origin.
	_, out = upload(t, ts, tid, "x.html", "text/html", "<script>alert(1)</script>", vm...)
	hid := out["attachment"].(map[string]any)["id"]
	resp, _ = http.Get(fmt.Sprintf("%s/api/attachments/%v", ts.URL, hid))
	resp.Body.Close()
	if resp.Header.Get("Content-Type") != "application/octet-stream" || !strings.HasPrefix(resp.Header.Get("Content-Disposition"), "attachment") {
		t.Fatalf("html served as %v", resp.Header)
	}
	// Agents can't upload as you, and other VMs can't read the file.
	if code, _ := upload(t, ts, tid, "a.png&author=human", "image/png", png, vm...); code != 403 {
		t.Fatalf("agent uploading as the human: %d, want 403", code)
	}
	req, _ := http.NewRequest("GET", fmt.Sprintf("%s/api/attachments/%v", ts.URL, aid), nil)
	req.Header.Set("X-Exedev-Source-Vm", "w2")
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("other VM reading attachment: %d", resp.StatusCode)
	}
	// diff and log content must be a file, never message text.
	if code, _ := call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"kind": "diff", "body": "Diff"}, vm...); code != 400 {
		t.Fatalf("diff without attachment: %d, want 400", code)
	}
}

func TestThreadStateAndKinds(t *testing.T) {
	ts := newTestServer(t)
	_, out := call(t, ts, "POST", "/api/threads", map[string]string{"agent": "a"})
	tid := int(out["thread"].(map[string]any)["id"].(float64))
	path := fmt.Sprintf("/api/threads/%d/state", tid)

	call(t, ts, "POST", path, map[string]any{"now": "Running tests", "plan": []map[string]any{{"text": "a"}, {"text": "b"}}})
	call(t, ts, "POST", path, map[string]any{"check": []int{2}, "add": []string{"c"}, "progress": map[string]any{"done": 1, "total": 3}})
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d", tid), nil)
	th := out["thread"].(map[string]any)
	plan := th["plan"].([]any)
	if th["now"] != "Running tests" || len(plan) != 3 || plan[1].(map[string]any)["done"] != true || th["progress"].(map[string]any)["total"] != 3.0 {
		t.Fatalf("state: %v", th)
	}
	if code, _ := call(t, ts, "POST", path, map[string]any{"check": []int{9}}); code != 400 {
		t.Fatalf("bad plan item: %d, want 400", code)
	}
	// "now" ends with the turn.
	call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/status", tid), map[string]string{"status": "idle"})
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d", tid), nil)
	if now := out["thread"].(map[string]any)["now"]; now != "" {
		t.Fatalf("now after idle = %q", now)
	}

	// Kinds are checked per author.
	if code, _ := call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"kind": "interrupt", "body": "x"}); code != 400 {
		t.Fatalf("agent interrupt: %d, want 400", code)
	}
	if code, _ := call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]any{"kind": "ask", "body": "x", "data": map[string]any{"choices": []string{"a"}, "recommend": 3}}); code != 400 {
		t.Fatalf("bad recommend: %d, want 400", code)
	}
}

func TestListenUrgent(t *testing.T) {
	ts := newTestServer(t)
	_, out := call(t, ts, "POST", "/api/threads", map[string]string{"agent": "a"})
	id := int(out["thread"].(map[string]any)["id"].(float64))
	call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", id), map[string]any{"author": "human", "body": "fyi"})
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d/listen?urgent=1", id), nil)
	if n := len(out["messages"].([]any)); n != 0 {
		t.Fatalf("urgent listen without interrupt: %d messages", n)
	}
	call(t, ts, "POST", fmt.Sprintf("/api/threads/%d/messages", id), map[string]any{"author": "human", "kind": "interrupt", "body": "stop that, do this"})
	_, out = call(t, ts, "GET", fmt.Sprintf("/api/threads/%d/listen?urgent=1", id), nil)
	if n := len(out["messages"].([]any)); n != 2 {
		t.Fatalf("urgent listen: %d messages, want 2 (everything unacknowledged)", n)
	}
}

func TestParsePlan(t *testing.T) {
	got := parsePlan("- [x] one\n2. [ ] two\nthree\n\n* [X] four")
	want := []PlanItem{{"one", true}, {"two", false}, {"three", false}, {"four", true}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %v", got)
	}
}
