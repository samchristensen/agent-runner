package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func getStatic(t *testing.T, ts *httptest.Server, path string) string {
	t.Helper()
	resp, err := http.Get(ts.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s: %d", path, resp.StatusCode)
	}
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// The web UI ships as embedded assets; these spot checks pin the layout
// decisions that are easy to regress by accident.
func TestWebAssets(t *testing.T) {
	ts := newTestServer(t)

	css := getStatic(t, ts, "/style.css")
	// An installed iOS app reports a zero safe-area inset, so the app has to
	// leave room for the pinned 14px strip itself. Otherwise the strip covers
	// the top of the thread header.
	if !strings.Contains(css, "padding-top: max(env(safe-area-inset-top), 14px)") {
		t.Error("style.css: #app must clear the 14px top strip")
	}
	if !strings.Contains(css, "height: max(env(safe-area-inset-top), 14px)") {
		t.Error("style.css: #top-cap must stay 14px tall at minimum")
	}

	js := getStatic(t, ts, "/app.js")
	// Long-pressing a message opens a menu to copy it.
	for _, want := range []string{"openMsgMenu", "data-mid=", "navigator.clipboard.writeText", `data-mm="copy"`} {
		if !strings.Contains(js, want) && !strings.Contains(getStatic(t, ts, "/"), want) {
			t.Errorf("message copy menu is missing %q", want)
		}
	}
	// Finished threads are collapsed on the dashboard and in the sidebar.
	for _, want := range []string{`data-fold="finishedOpen"`, `data-fold="sideFinishedOpen"`, "Open VMs"} {
		if !strings.Contains(js, want) {
			t.Errorf("app.js is missing %q", want)
		}
	}
}
