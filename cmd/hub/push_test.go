package main

import (
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func testPushSub(t *testing.T, endpoint string) (p256dh, auth string) {
	t.Helper()
	k, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	a := make([]byte, 16)
	rand.Read(a)
	return base64.RawURLEncoding.EncodeToString(k.PublicKey().Bytes()), base64.RawURLEncoding.EncodeToString(a)
}

func TestPushSubscribeAPI(t *testing.T) {
	ts := newTestServer(t)
	if code, out := call(t, ts, "GET", "/api/push/key", nil); code != 200 || out["publicKey"] == "" {
		t.Fatalf("key: %d %v", code, out)
	}
	_, k1 := call(t, ts, "GET", "/api/push/key", nil)
	_, k2 := call(t, ts, "GET", "/api/push/key", nil)
	if k1["publicKey"] != k2["publicKey"] {
		t.Fatal("VAPID key changes between calls")
	}
	// Exactly what a browser's PushSubscription.toJSON() produces.
	browser := `{"endpoint":"https://push.example/browser","expirationTime":null,"keys":{"p256dh":"x","auth":"y"}}`
	req, _ := http.NewRequest("POST", ts.URL+"/api/push/subscribe", strings.NewReader(browser))
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("browser-shaped subscription rejected: %v %v", resp, err)
	}
	bad := map[string]any{"endpoint": "http://insecure.example", "keys": map[string]string{"p256dh": "x", "auth": "y"}}
	if code, _ := call(t, ts, "POST", "/api/push/subscribe", bad); code != 400 {
		t.Fatalf("http endpoint accepted: %d", code)
	}
	good := map[string]any{"endpoint": "https://push.example/abc", "keys": map[string]string{"p256dh": "x", "auth": "y"}}
	if code, _ := call(t, ts, "POST", "/api/push/subscribe", good); code != 200 {
		t.Fatalf("subscribe: %d", code)
	}
	if code, _ := call(t, ts, "POST", "/api/push/subscribe", good); code != 200 {
		t.Fatalf("resubscribe: %d", code)
	}
	if code, _ := call(t, ts, "POST", "/api/push/subscribe", good, "X-Exedev-Source-Vm", "vm1"); code != 403 {
		t.Fatalf("VM may subscribe: %d", code)
	}
	if code, _ := call(t, ts, "POST", "/api/push/unsubscribe", good); code != 200 {
		t.Fatalf("unsubscribe: %d", code)
	}
}

func TestPushAllDeliversAndPrunes(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	var okHits, goneHits atomic.Int32
	push := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/gone" {
			goneHits.Add(1)
			w.WriteHeader(http.StatusGone)
			return
		}
		if r.Header.Get("Authorization") == "" || r.Header.Get("Content-Encoding") != "aes128gcm" {
			t.Errorf("not a VAPID/encrypted push: %v", r.Header)
		}
		okHits.Add(1)
		w.WriteHeader(http.StatusCreated)
	}))
	defer push.Close()
	s := &Server{store: store, broker: &Broker{}, http: push.Client()}
	ctx := context.Background()
	for _, path := range []string{"/ok", "/gone"} {
		p, a := testPushSub(t, path)
		if err := store.AddPushSub(ctx, push.URL+path, p, a, "test"); err != nil {
			t.Fatal(err)
		}
	}
	n := s.pushAll(ctx, pushPayload{Title: "t", Body: "b", ThreadID: 12, Tag: "thread-12", URL: pushURL(12)})
	if n != 1 || okHits.Load() != 1 || goneHits.Load() != 1 {
		t.Fatalf("delivered=%d ok=%d gone=%d", n, okHits.Load(), goneHits.Load())
	}
	subs, _ := store.PushSubs(ctx)
	if len(subs) != 1 {
		t.Fatalf("expired subscription not pruned: %d left", len(subs))
	}
}

func TestPushURL(t *testing.T) {
	if pushURL(12) != "/#/t/12" || pushURL(0) != "/" {
		t.Fatal(pushURL(12), pushURL(0))
	}
}

func TestManifestServed(t *testing.T) {
	ts := newTestServer(t)
	resp, err := http.Get(ts.URL + "/manifest.webmanifest")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 || resp.Header.Get("Content-Type") != "application/manifest+json" {
		t.Fatalf("%d %q", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
}

// An agent's ask or finish reaches a subscribed device as a push for that thread.
func TestEventsSendPush(t *testing.T) {
	store, err := OpenStore(filepath.Join(t.TempDir(), "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	hits := make(chan struct{}, 8)
	push := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits <- struct{}{}
		w.WriteHeader(http.StatusCreated)
	}))
	defer push.Close()
	api := httptest.NewServer((&Server{store: store, broker: &Broker{}, http: push.Client()}).routes())
	defer api.Close()
	p, a := testPushSub(t, "/dev")
	if err := store.AddPushSub(context.Background(), push.URL+"/dev", p, a, "test"); err != nil {
		t.Fatal(err)
	}
	_, out := call(t, &httptest.Server{URL: api.URL}, "POST", "/api/threads", map[string]string{"agent": "a1", "title": "task"})
	tid := int(out["thread"].(map[string]any)["id"].(float64))
	call(t, &httptest.Server{URL: api.URL}, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]string{"kind": "ask", "body": "ok?"})
	call(t, &httptest.Server{URL: api.URL}, "POST", fmt.Sprintf("/api/threads/%d/messages", tid), map[string]string{"kind": "say", "body": "quiet"})
	call(t, &httptest.Server{URL: api.URL}, "POST", fmt.Sprintf("/api/threads/%d/status", tid), map[string]string{"status": "done", "summary": "fin"})
	for i, what := range []string{"ask", "done"} {
		select {
		case <-hits:
		case <-time.After(5 * time.Second):
			t.Fatalf("no push for %s (%d)", what, i)
		}
	}
	select {
	case <-hits:
		t.Fatal("a plain say pushed")
	case <-time.After(300 * time.Millisecond):
	}
}

func TestUIHasRefreshButton(t *testing.T) {
	ts := newTestServer(t)
	for _, f := range []string{"/app.js", "/index.html"} {
		resp, err := http.Get(ts.URL + f)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(b), "refresh-btn") {
			t.Fatalf("%s has no refresh button", f)
		}
	}
}
