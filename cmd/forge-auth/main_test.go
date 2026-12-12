package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeForgejo records what reached it and plays the user admin API.
type fakeForgejo struct {
	mu      sync.Mutex
	users   map[string]bool
	created []string
	last    http.Header
	lastURL string
}

func newFake(t *testing.T) (*fakeForgejo, *httptest.Server) {
	f := &fakeForgejo{users: map[string]bool{"sam": true}}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if r.Header.Get("Authorization") == "token ADMIN" && r.Header.Get("Sudo") == "" {
			if strings.HasPrefix(r.URL.Path, "/api/v1/users/") && r.Method == "GET" {
				if f.users[strings.TrimPrefix(r.URL.Path, "/api/v1/users/")] {
					w.WriteHeader(200)
				} else {
					w.WriteHeader(404)
				}
				return
			}
			if r.URL.Path == "/api/v1/admin/users" && r.Method == "POST" {
				var in map[string]any
				json.NewDecoder(r.Body).Decode(&in)
				name := in["username"].(string)
				f.users[name] = true
				f.created = append(f.created, name)
				w.WriteHeader(201)
				return
			}
		}
		f.last = r.Header.Clone()
		f.lastURL = r.URL.Path
		w.WriteHeader(200)
	}))
	t.Cleanup(ts.Close)
	return f, ts
}

func do(t *testing.T, h http.Handler, method, path string, hdr ...string) (int, http.Header) {
	req := httptest.NewRequest(method, path, nil)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec.Code, rec.Header()
}

func TestIdentities(t *testing.T) {
	f, ts := newFake(t)
	s, _ := newShim(ts.URL, "me@example.com", "sam", "ADMIN", "forge.exe.xyz")
	cases := []struct {
		name     string
		hdr      []string
		code     int
		user     string
		sudo     string
		apiToken bool
	}{
		{"owner in a browser", []string{"X-ExeDev-Email", "Me@Example.com"}, 200, "sam", "", false},
		{"a VM", []string{"X-Exedev-Source-Vm", "hubw-3f96bf"}, 200, "hubw-3f96bf", "", false},
		{"someone else", []string{"X-ExeDev-Email", "other@example.com"}, 403, "", "", false},
		{"nobody", nil, 401, "", "", false},
		{"a VM named like the owner", []string{"X-Exedev-Source-Vm", "sam"}, 403, "", "", false},
		{"forged headers are replaced", []string{"X-Exedev-Source-Vm", "w1", "X-WEBAUTH-USER", "sam", "Authorization", "token stolen", "Sudo", "sam"}, 200, "w1", "", false},
	}
	for _, c := range cases {
		code, _ := do(t, s, "GET", "/org/repo", c.hdr...)
		if code != c.code {
			t.Errorf("%s: got %d, want %d", c.name, code, c.code)
			continue
		}
		if code != 200 {
			continue
		}
		if got := f.last.Get("X-WEBAUTH-USER"); got != c.user {
			t.Errorf("%s: user %q, want %q", c.name, got, c.user)
		}
		if f.last.Get("Authorization") != "" || f.last.Get("Sudo") != "" {
			t.Errorf("%s: a client credential reached Forgejo on a web request: %v", c.name, f.last)
		}
	}
	if strings.Join(f.created, ",") != "hubw-3f96bf,w1" {
		t.Errorf("created %v", f.created)
	}
}

func TestAPIRunsAsTheCallerViaSudo(t *testing.T) {
	f, ts := newFake(t)
	s, _ := newShim(ts.URL, "me@example.com", "sam", "ADMIN", "forge.exe.xyz")
	if code, _ := do(t, s, "POST", "/api/v1/repos/o/r/pulls", "X-Exedev-Source-Vm", "w1", "Authorization", "token mine", "Sudo", "sam"); code != 200 {
		t.Fatal(code)
	}
	if f.last.Get("Authorization") != "token ADMIN" || f.last.Get("Sudo") != "w1" {
		t.Fatalf("API as VM: %v", f.last)
	}
	do(t, s, "GET", "/api/v1/user", "X-ExeDev-Email", "me@example.com")
	if f.last.Get("Sudo") != "sam" {
		t.Fatalf("API as owner: %v", f.last)
	}
}

func TestCrossSiteAPIWritesAreRefused(t *testing.T) {
	_, ts := newFake(t)
	s, _ := newShim(ts.URL, "me@example.com", "sam", "ADMIN", "forge.exe.xyz")
	owner := []string{"X-ExeDev-Email", "me@example.com"}
	if code, _ := do(t, s, "POST", "/api/v1/admin/users", append(owner, "Origin", "https://evil.example")...); code != 403 {
		t.Fatalf("foreign origin: %d", code)
	}
	if code, _ := do(t, s, "DELETE", "/api/v1/repos/o/r", append(owner, "Sec-Fetch-Site", "cross-site")...); code != 403 {
		t.Fatalf("cross-site fetch: %d", code)
	}
	if code, _ := do(t, s, "POST", "/api/v1/repos/o/r/issues", append(owner, "Origin", "https://forge.exe.xyz")...); code != 200 {
		t.Fatalf("same origin: %d", code)
	}
	if code, _ := do(t, s, "POST", "/api/v1/repos/o/r/issues", owner...); code != 200 {
		t.Fatalf("no origin (curl, the hub): %d", code)
	}
}
