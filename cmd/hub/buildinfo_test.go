package main

import (
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestVersionIsReported(t *testing.T) {
	ts := newTestServer(t)

	resp, err := http.Get(ts.URL + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if got := strings.TrimSpace(string(body)); got != "ok "+build.Version {
		t.Fatalf("/healthz = %q, want %q (autodeploy matches on it)", got, "ok "+build.Version)
	}

	code, v := call(t, ts, "GET", "/api/version", nil)
	if code != 200 || v["version"] != build.Version || v["started_at"] == "" {
		t.Fatalf("/api/version = %d %v", code, v)
	}
	_, cfg := call(t, ts, "GET", "/api/config", nil)
	if b, _ := cfg["build"].(map[string]any); b == nil || b["version"] != build.Version {
		t.Fatalf("/api/config build = %v", cfg["build"])
	}
}

func TestBuildInfoLinksTheCommit(t *testing.T) {
	b := BuildInfo{Version: "abc1234", Commit: "abc1234def", CommitTime: "2026-12-12T04:00:00Z", Dirty: true}
	if s := b.String(); !strings.Contains(s, "abc1234def") || !strings.Contains(s, "uncommitted") {
		t.Fatalf("String() = %q", s)
	}
}
